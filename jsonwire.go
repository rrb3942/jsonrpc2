package jsonrpc2

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
)

var wireJSONOptions = jsontext.AllowDuplicateNames(true)

func marshal(value any) ([]byte, error) {
	return jsonv2.Marshal(value, wireJSONOptions)
}

func unmarshal(data []byte, target any) error {
	return jsonv2.Unmarshal(data, target, wireJSONOptions)
}
