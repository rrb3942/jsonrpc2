package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"net"
	"sync"
)

const jsonWhitespace = " \t\r\n"

const (
	fieldVersion = 1 << iota
	fieldMethod
	fieldParams
	fieldID
)

type extent struct {
	start, end int
}

func (e extent) bytes(raw []byte, base int) []byte {
	start, end := e.start-base, e.end-base
	return raw[start:end:end]
}

type span struct {
	extent
	method, params, id extent
	invalid, seen      uint8
	duplicate, object  bool
}

type message struct {
	from  net.Addr
	raw   json.RawMessage
	spans []span
	batch bool
}

type jsonScanner struct {
	decoder jsontext.Decoder
	reader  bytes.Buffer
}

var jsonScanners = sync.Pool{New: func() any { return new(jsonScanner) }}

func (s *jsonScanner) reset(raw []byte) {
	s.reader = *bytes.NewBuffer(raw)
	resetJSONDecoder(&s.decoder, &s.reader)
}

func resetJSONDecoder(dec *jsontext.Decoder, r io.Reader) {
	dec.Reset(r, wireJSONOptions)
}

func scan(raw []byte, from net.Addr) (message, error) {
	msg := message{from: from, raw: raw}

	err := withJSONScanner(raw, func(dec *jsontext.Decoder) error {
		spans, batch, err := walk(dec, 0)
		if err == nil {
			msg.raw, msg.spans, msg.batch = raw[:dec.InputOffset()], spans, batch
		}

		return err
	})
	if err != nil {
		return message{from: from, raw: raw}, err
	}

	return msg, nil
}

func withJSONScanner(raw []byte, read func(*jsontext.Decoder) error) error {
	//nolint:errcheck // The pool contains only *jsonScanner values.
	scanner := jsonScanners.Get().(*jsonScanner)

	scanner.reset(raw)
	defer func() {
		scanner.reset(nil) // Release the caller's buffer before pooling.
		jsonScanners.Put(scanner)
	}()

	err := read(&scanner.decoder)
	if err != nil || len(bytes.TrimLeft(raw[scanner.decoder.InputOffset():], jsonWhitespace)) != 0 {
		if syntaxErr := unmarshal(raw, new(json.RawMessage)); syntaxErr != nil {
			return syntaxErr
		}
	}

	return err
}

// walk retains offsets because subsequent decoder reads can overwrite returned bytes.
func walk(dec *jsontext.Decoder, origin int64) (spans []span, batch bool, err error) {
	switch dec.PeekKind() {
	case '{':
		s, err := walkElement(dec, origin, '{')
		return []span{s}, false, err
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return nil, false, err
		}

		for kind := dec.PeekKind(); kind != ']'; kind = dec.PeekKind() {
			s, err := walkElement(dec, origin, kind)
			if err != nil {
				return nil, false, err
			}

			spans = append(spans, s)
		}

		_, err := dec.ReadToken()

		return spans, true, err
	default:
		// ReadValue consumes a cached peek error. SkipValue peeks again
		// and can replace a transient transport error with a later read.
		_, err := dec.ReadValue()
		return nil, false, err
	}
}

func walkElement(dec *jsontext.Decoder, origin int64, kind jsontext.Kind) (span, error) {
	var element span

	if kind != '{' {
		raw, err := dec.ReadValue()
		end := int(dec.InputOffset() - origin)
		element.extent = extent{end - len(raw), end}

		return element, err
	}

	if _, err := dec.ReadToken(); err != nil {
		return element, err
	}

	element.object = true
	element.start = int(dec.InputOffset() - origin - 1)

	for dec.PeekKind() != '}' {
		key, err := dec.ReadValue()
		if err != nil {
			return element, err
		}

		field := envelopeField(unquoteRequestString(key))

		raw, err := dec.ReadValue()
		if err != nil {
			return element, err
		}

		if element.seen&field != 0 {
			element.duplicate = true
		}

		element.seen |= field
		end := int(dec.InputOffset() - origin)
		value := extent{end - len(raw), end}

		switch field {
		case fieldVersion:
			if !isProtocolVersion(raw) {
				element.invalid |= field
			}
		case fieldMethod:
			if raw.Kind() != '"' || len(raw) == len(`""`) {
				element.invalid |= field
			}

			element.method = value
		case fieldParams:
			if raw.Kind() != '{' && raw.Kind() != '[' {
				element.invalid |= field
			}

			element.params = value
		case fieldID:
			if valueKind := raw.Kind(); valueKind != '0' && valueKind != 'n' && valueKind != '"' {
				element.invalid |= field
			}

			element.id = value
		}
	}

	_, err := dec.ReadToken()
	element.end = int(dec.InputOffset() - origin)

	return element, err
}

func envelopeField(name []byte) uint8 {
	switch string(name) {
	case wireVersionMember:
		return fieldVersion
	case wireMethodMember:
		return fieldMethod
	case wireParamsMember:
		return fieldParams
	case wireIDMember:
		return fieldID
	default:
		return 0
	}
}

func requestString(raw []byte) string {
	return string(unquoteRequestString(raw))
}

func unquoteRequestString(raw []byte) []byte {
	if bytes.IndexByte(raw, '\\') < 0 {
		return raw[1 : len(raw)-1]
	}

	// The literal was validated by the decoder.
	decoded, _ := jsontext.AppendUnquote(nil, raw)

	return decoded
}

func (s *span) validationError() error {
	switch {
	case !s.object:
		return errMalformedRequest
	case s.duplicate:
		return errDuplicateRequestMember
	case s.seen&fieldVersion == 0:
		return errRequestVersion
	case s.invalid&fieldVersion != 0:
		return errWrongProtoVerDecode
	case s.seen&fieldMethod == 0 || s.invalid&fieldMethod != 0:
		return errRequestMethodString
	case s.invalid&fieldParams != 0:
		return errInvalidParamDecode
	case s.invalid&fieldID != 0:
		return errInvalidIDType
	default:
		return nil
	}
}

func (s *span) request(own []byte, base int) *Request {
	req := &Request{Jsonrpc: Version{present: true}, Method: requestString(s.method.bytes(own, base))}
	if s.params.end != 0 {
		req.Params = NewParamsRaw(s.params.bytes(own, base))
	}

	if s.id.end != 0 {
		req.ID = idFromRaw(s.id.bytes(own, base))
	}

	return req
}

func idFromRaw(raw jsontext.Value) ID {
	switch raw.Kind() {
	case 'n':
		return NewNullID()
	case '"':
		return NewID(requestString(raw))
	default:
		return NewID(json.Number(raw))
	}
}
