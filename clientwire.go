package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
)

var errResponseObject = fmt.Errorf("%w: expected response object", ErrDecoding)
var errResponseMember = fmt.Errorf("%w: invalid response member", ErrDecoding)
var errResponseArray = fmt.Errorf("%w: unexpected batch response", ErrDecoding)

func appendRequest(dst []byte, value any) ([]byte, error) {
	switch request := value.(type) {
	case *Request:
		if request == nil {
			return append(dst, nullValue...), nil
		}

		var err error

		dst = append(append(dst, `{"jsonrpc":`...), quotedProtocolVersion...)

		dst, err = jsontext.AppendQuote(append(dst, `,"method":`...), request.Method)
		if err != nil {
			return nil, err
		}

		if !request.Params.IsZero() {
			dst, err = appendWireValue(append(dst, `,"params":`...), request.Params.Value())
			if err != nil {
				return nil, err
			}
		}

		if !request.ID.IsZero() {
			dst, err = appendWireID(append(dst, `,"id":`...), request.ID)
			if err != nil {
				return nil, err
			}
		}

		return append(dst, '}'), nil
	case *Notification:
		return appendRequest(dst, (*Request)(request))
	case Batch[*Request]:
		return appendRequestBatch(dst, request)
	case Batch[*Notification]:
		return appendRequestBatch(dst, request)
	default:
		return appendWireValue(dst, value)
	}
}

func appendRequestBatch[T Batchable](dst []byte, requests Batch[T]) ([]byte, error) {
	dst = append(dst, '[')

	for i, request := range requests {
		if i > 0 {
			dst = append(dst, ',')
		}

		var err error

		dst, err = appendRequest(dst, request)
		if err != nil {
			return nil, err
		}
	}

	return append(dst, ']'), nil
}

// finishResponseFrame drains any remaining tokens after a typed response error.
func finishResponseFrame(dec *jsontext.Decoder, err error) (bool, error) {
	if !errors.Is(err, ErrDecoding) {
		return false, err
	}

	for dec.StackDepth() != 0 {
		if _, readErr := dec.ReadToken(); readErr != nil {
			return false, readErr
		}
	}

	return true, err
}

func readResponses(dec *jsontext.Decoder, batch bool, capacity int) (Batch[*Response], error) {
	if dec.PeekKind() != '[' {
		resp, err := readResponse(dec)
		if err != nil {
			return nil, err
		}

		return Batch[*Response]{resp}, nil
	}

	if !batch {
		// Consume the complete value so the next stream call starts at the next frame.
		if err := dec.SkipValue(); err != nil {
			return nil, err
		}

		return nil, errResponseArray
	}

	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}

	responses := make(Batch[*Response], 0, capacity)

	for dec.PeekKind() != ']' {
		resp, err := readResponse(dec)
		if err != nil {
			return nil, err
		}

		responses = append(responses, resp)
	}

	_, err := dec.ReadToken()

	return responses, err
}

func readResponse(dec *jsontext.Decoder) (*Response, error) {
	start, err := dec.ReadToken()
	if err != nil {
		return nil, err
	}

	if start.Kind() != '{' {
		return nil, errResponseObject
	}

	resp := new(Response)

	for dec.PeekKind() != '}' {
		name, nameErr := dec.ReadToken()
		if nameErr != nil {
			return nil, nameErr
		}

		switch name.String() {
		case "error":
			resp.Error, err = readResponseError(dec)
		case wireIDMember:
			resp.ID, err = readResponseID(dec)
		case wireVersionMember:
			var raw jsontext.Value

			raw, err = dec.ReadValue()
			if err == nil {
				if !isProtocolVersion(raw) {
					err = errWrongProtoVerDecode
				} else {
					resp.Jsonrpc = Version{present: true}
				}
			}
		case "result":
			var raw jsontext.Value

			raw, err = dec.ReadValue()
			if err == nil {
				resp.Result = NewResult(json.RawMessage(bytes.Clone(raw)))
			}
		default:
			err = dec.SkipValue()
		}

		if err != nil {
			return nil, err
		}
	}

	_, err = dec.ReadToken()

	return resp, err
}

func readResponseID(dec *jsontext.Decoder) (ID, error) {
	raw, err := dec.ReadValue()
	if err != nil {
		return ID{}, err
	}

	switch raw.Kind() {
	case '0', '"', 'n':
		return idFromRaw(raw), nil
	default:
		return ID{}, errInvalidIDType
	}
}

func readResponseError(dec *jsontext.Decoder) (Error, error) {
	start, err := dec.ReadToken()
	if err != nil {
		return Error{}, err
	}

	rpcErr := NewError(0, "")
	if start.Kind() == 'n' {
		return rpcErr, nil
	}

	if start.Kind() != '{' {
		return Error{}, errResponseMember
	}

	for dec.PeekKind() != '}' {
		name, nameErr := dec.ReadToken()
		if nameErr != nil {
			return Error{}, nameErr
		}

		key := name.String()

		raw, valueErr := dec.ReadValue()
		if valueErr != nil {
			return Error{}, valueErr
		}

		switch key {
		case "code":
			if raw.Kind() == 'n' {
				rpcErr.Code = 0
				continue
			}

			code, codeErr := strconv.ParseInt(string(raw), decimalBase, 64)
			if codeErr != nil {
				return Error{}, errResponseMember
			}

			rpcErr.Code = code
		case "message":
			switch raw.Kind() {
			case '"':
				rpcErr.Message = requestString(raw)
			case 'n':
				rpcErr.Message = ""
			default:
				return Error{}, errResponseMember
			}
		case "data":
			rpcErr.Data = NewErrorData(json.RawMessage(bytes.Clone(raw)))
		}
	}

	_, err = dec.ReadToken()

	return rpcErr, err
}
