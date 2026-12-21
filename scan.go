package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"net"
	"sync"
)

const jsonWhitespace = " \t\r\n"

// Each byte of the longest envelope field name can occupy at most one \uXXXX escape.
const maxQuotedFieldName = len(`""`) + len(`\u0000`)*max(
	len(wireVersionMember), len(wireMethodMember), len(wireParamsMember), len(wireIDMember),
)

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
	from      net.Addr
	raw       json.RawMessage
	spans     []span
	batch     bool
	overLimit bool
}

type jsonScanner struct {
	decoder jsontext.Decoder
	reader  bytes.Buffer
}

var jsonScanners = sync.Pool{New: func() any { return new(jsonScanner) }}

func (s *jsonScanner) reset(raw []byte) {
	s.reader = *bytes.NewBuffer(raw)
	s.decoder.Reset(&s.reader, wireJSONOptions)
}

func scan(raw []byte, from net.Addr, maxBatch int) (message, error) {
	var msg message

	err := withJSONScanner(raw, func(dec *jsontext.Decoder) error {
		var err error

		msg, err = walk(dec, 0, maxBatch)
		if err == nil {
			msg.raw = raw[:dec.InputOffset()]
			msg.from = from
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
func walk(dec *jsontext.Decoder, origin int64, maxBatch int) (message, error) {
	switch dec.PeekKind() {
	case '{':
		s, err := walkElement(dec, origin, '{')
		return message{spans: []span{s}}, err
	case '[':
		if _, err := dec.ReadToken(); err != nil {
			return message{}, err
		}

		msg := message{batch: true}

		for kind := dec.PeekKind(); kind != ']'; kind = dec.PeekKind() {
			// Use walkElement past the limit so decoding errors match those of recorded elements.
			s, err := walkElement(dec, origin, kind)
			if err != nil {
				return message{}, err
			}

			if maxBatch > 0 && len(msg.spans) == maxBatch {
				msg.overLimit = true
			} else {
				msg.spans = append(msg.spans, s)
			}
		}

		_, err := dec.ReadToken()

		return msg, err
	default:
		// ReadValue consumes a cached peek error. SkipValue peeks again
		// and can replace a transient transport error with a later read.
		_, err := dec.ReadValue()
		return message{}, err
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

		field := envelopeField(key)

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

func envelopeField(quoted []byte) uint8 {
	name := quoted[1 : len(quoted)-1]
	if bytes.IndexByte(quoted, '\\') >= 0 {
		if len(quoted) > maxQuotedFieldName {
			return 0
		}

		var buf [maxQuotedFieldName]byte

		// The literal was validated by the decoder.
		name, _ = jsontext.AppendUnquote(buf[:0], quoted)
	}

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
