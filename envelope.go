package jsonrpc2

import (
	"bytes"
	"encoding/json"
	"fmt"
)

var requestMemberNames = [...]string{"jsonrpc", "method", "params", "id"}

var (
	errMalformedRequest    = fmt.Errorf("%w: malformed request object", ErrDecoding)
	errRequestMemberCase   = fmt.Errorf("%w: incorrect case for request member name", ErrDecoding)
	errRequestMethodString = fmt.Errorf("%w: request requires a method string", ErrDecoding)
	errRequestVersion      = fmt.Errorf("%w: missing jsonrpc member (%w)", ErrDecoding, ErrWrongProtocolVersion)
)

// checkRequestMembers inspects the wire names after decoding. §2 Conventions in
// docs/jsonrpc-2.0-specification.md recommends case-sensitive member matching.
// The alias check covers bytes.EqualFold variants only because encoding/json
// can let a folded alias overwrite an exact member. A decoder configured with
// looser name matching can still map other aliases onto Params or ID, outside
// the scope of this check.
func checkRequestMembers(raw []byte) error {
	raw = trimJSONLeft(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return errMalformedRequest
	}

	raw = trimJSONLeft(raw[1:])
	if len(raw) != 0 && raw[0] == '}' {
		return finishRequestMembers(raw, false, false)
	}

	// §4 Request object requires a version and a string method. Track the last
	// exact method occurrence to match encoding/json's handling of duplicate keys.
	var hasVersion, methodString bool

	for {
		if len(raw) == 0 || raw[0] != '"' {
			return errMalformedRequest
		}

		end := endJSONString(raw)
		if end == 0 {
			return errMalformedRequest
		}

		key := raw[1 : end-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			var name string
			if err := json.Unmarshal(raw[:end], &name); err != nil {
				return errMalformedRequest
			}

			key = []byte(name)
		}

		raw = trimJSONLeft(raw[end:])
		if len(raw) == 0 || raw[0] != ':' {
			return errMalformedRequest
		}

		raw = trimJSONLeft(raw[1:])
		if len(raw) == 0 {
			return errMalformedRequest
		}

		switch string(key) {
		case "jsonrpc":
			hasVersion = true
		case "method":
			methodString = raw[0] == '"'
		case "params", "id":
		default:
			for _, name := range requestMemberNames {
				if bytes.EqualFold(key, []byte(name)) {
					return errRequestMemberCase
				}
			}
		}

		end = endRequestValue(raw)
		if end == 0 {
			return errMalformedRequest
		}

		raw = trimJSONLeft(raw[end:])
		if len(raw) == 0 {
			return errMalformedRequest
		}

		switch raw[0] {
		case '}':
			return finishRequestMembers(raw, hasVersion, methodString)
		case ',':
			raw = trimJSONLeft(raw[1:])
		default:
			return errMalformedRequest
		}
	}
}

func finishRequestMembers(raw []byte, hasVersion, methodString bool) error {
	if len(trimJSONLeft(raw[1:])) != 0 {
		return errMalformedRequest
	}

	if !hasVersion {
		return errRequestVersion
	}

	if !methodString {
		return errRequestMethodString
	}

	return nil
}

func trimJSONLeft(raw []byte) []byte {
	for i, c := range raw {
		switch c {
		case ' ', '\t', '\n', '\r':
		default:
			return raw[i:]
		}
	}

	return raw[len(raw):]
}

func endRequestValue(raw []byte) int {
	switch raw[0] {
	case '"':
		return endJSONString(raw)
	case '{', '[':
		return endRequestContainer(raw)
	}

	for i, c := range raw {
		switch c {
		case ',', '}', ' ', '\t', '\n', '\r':
			return i
		}
	}

	return 0
}

func endRequestContainer(raw []byte) int {
	// The decoder handles the syntax within values. Track nesting here to find
	// the next top-level member even when a value contains braces or commas.
	depth := 1

	for i := 1; i < len(raw); i++ {
		switch raw[i] {
		case '"':
			end := endJSONString(raw[i:])
			if end == 0 {
				return 0
			}

			i += end - 1
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				if (raw[0] == '{') != (raw[i] == '}') {
					return 0
				}

				return i + 1
			}
		}
	}

	return 0
}

func endJSONString(raw []byte) int {
	// Search for quotes in bulk so large string values do not require a branch
	// for each byte. A quote ends the string if its preceding backslashes pair off.
	for start := 1; start < len(raw); {
		offset := bytes.IndexByte(raw[start:], '"')
		if offset < 0 {
			return 0
		}

		quote := start + offset

		firstSlash := quote
		for firstSlash > start && raw[firstSlash-1] == '\\' {
			firstSlash--
		}

		if (quote-firstSlash)%2 == 0 {
			return quote + 1
		}

		start = quote + 1
	}

	return 0
}
