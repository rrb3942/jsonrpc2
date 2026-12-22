package jsonrpc2

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
)

var (
	// ErrEncoding identifies an error encoding a JSON-RPC message.
	ErrEncoding = errors.New("jsonrpc2: encoding error")
	// ErrDecoding identifies an error decoding a JSON-RPC message.
	ErrDecoding = errors.New("jsonrpc2: decoding error")
	// ErrJSONTooLarge indicates the incoming message exceeded its read limit.
	ErrJSONTooLarge = errors.New("jsonrpc2: JSON payload larger than configured read limit")
	// ErrBatchTooLarge identifies a batch over MaxBatch. The server passes it to
	// [Callbacks.OnDecodingError] when it refuses one, and a client matches the
	// received response's [Error] against it with [errors.Is].
	ErrBatchTooLarge = errors.New("jsonrpc2: " + batchLimitErrorData)
)

var wireJSONOptions = jsontext.AllowDuplicateNames(true)

func marshal(value any) ([]byte, error) {
	return jsonv2.Marshal(value, wireJSONOptions)
}

func unmarshal(data []byte, target any) error {
	return jsonv2.Unmarshal(data, target, wireJSONOptions)
}
