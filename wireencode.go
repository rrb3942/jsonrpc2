package jsonrpc2

import (
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"strconv"
)

const decimalBase = 10

var errInvalidWireID = errors.New("jsonrpc2: invalid JSON id number")

func appendWireID(dst []byte, id ID) ([]byte, error) {
	switch value := id.Value().(type) {
	case nil:
		return append(dst, nullValue...), nil
	case int64:
		return strconv.AppendInt(dst, value, decimalBase), nil
	case json.Number:
		if value == "" {
			return append(dst, '0'), nil
		}
		// Programmatically constructed IDs can contain an invalid number.
		first := value[0]

		last := value[len(value)-1]
		if (first != '-' && (first < '0' || first > '9')) || last < '0' || last > '9' || !jsontext.Value(value).IsValid(wireJSONOptions) {
			return nil, errInvalidWireID
		}

		return append(dst, value...), nil
	default:
		return appendWireValue(dst, value)
	}
}

func appendWireValue(dst []byte, value any) ([]byte, error) {
	switch raw := value.(type) {
	case RawResponse:
		return appendWireValue(dst, json.RawMessage(raw))
	case json.RawMessage:
		if raw == nil {
			return append(dst, nullValue...), nil
		}

		return append(dst, raw...), nil
	default:
		encoded, err := marshal(value)
		if err != nil {
			return nil, err
		}

		return append(dst, encoded...), nil
	}
}

func appendResponse(dst []byte, value any) ([]byte, error) {
	switch value := value.(type) {
	case *Response:
		if value == nil {
			return append(dst, nullValue...), nil
		}

		var err error

		dst = append(append(dst, `{"jsonrpc":`...), quotedProtocolVersion...)
		if !value.Result.IsZero() {
			dst, err = appendWireValue(append(dst, `,"result":`...), value.Result.Value())
			if err != nil {
				return nil, err
			}
		}

		if !value.Error.IsZero() {
			dst, err = appendResponseError(append(dst, `,"error":`...), &value.Error)
			if err != nil {
				return nil, err
			}
		}

		dst, err = appendWireID(append(dst, `,"id":`...), value.ID)
		if err != nil {
			return nil, err
		}

		return append(dst, '}'), nil
	case []any:
		dst = append(dst, '[')

		for i, element := range value {
			if i > 0 {
				dst = append(dst, ',')
			}

			var err error

			dst, err = appendResponse(dst, element)
			if err != nil {
				return nil, err
			}
		}

		return append(dst, ']'), nil
	default:
		return appendWireValue(dst, value)
	}
}

func appendResponseError(dst []byte, rpcErr *Error) ([]byte, error) {
	dst, err := appendWireValue(append(dst, `{"code":`...), rpcErr.Code)
	if err != nil {
		return nil, err
	}

	dst, err = appendWireValue(append(dst, `,"message":`...), rpcErr.Message)
	if err != nil {
		return nil, err
	}

	if !rpcErr.Data.IsZero() {
		dst, err = appendWireValue(append(dst, `,"data":`...), rpcErr.Data.Value())
		if err != nil {
			return nil, err
		}
	}

	return append(dst, '}'), nil
}
