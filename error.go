package jsonrpc2

import (
	"errors"
)

// Predefined JSON-RPC 2.0 errors as defined by the specification.
// See: https://www.jsonrpc.org/specification#error_object
var (
	ErrParseError       = NewError(-32700, "Parse error")       // Invalid JSON was received by the server. An error occurred on the server while parsing the JSON text.
	ErrInvalidRequest   = NewError(-32600, "Invalid Request")   // The JSON sent is not a valid Request object.
	ErrMethodNotFound   = NewError(-32601, "Method not found")  // The method does not exist / is not available.
	ErrInvalidParams    = NewError(-32602, "Invalid params")    // Invalid method parameter(s).
	ErrInternalError    = NewError(-32603, "Internal error")    // Internal JSON-RPC error.
	ErrServerOverloaded = NewError(-32000, "Server overloaded") // Reserved for implementation-defined server-errors (-32000 to -32099).

	// ErrMessageTooLarge refuses a message over the byte-size limit, or a batch over
	// MaxBatch.
	//
	// A byte-size refusal has no Data. It is sent best-effort before a stream closes.
	// If excess request data exceeds socket buffers, the client write may reset before
	// reading the reply; clients must still treat a plain connection error as a
	// transport failure. Packet servers send it best-effort and continue serving.
	//
	// A batch-limit refusal carries a string in Data, and [errors.Is] with
	// [ErrBatchTooLarge] recognizes it. Stream and packet serving continue after it,
	// and HTTP returns status 200.
	//
	// A later call on the connection may receive the response to an oversized
	// notification; use Call when exact attribution matters. It may also receive the
	// response to a notification batch over MaxBatch; see Readme.md § Message size
	// limits.
	ErrMessageTooLarge = NewError(-32001, "Message too large")
)

// Error represents a JSON-RPC 2.0 error object as defined in the specification.
// It encapsulates a numeric code, a descriptive message, and optional,
// application-defined data.
//
// This type implements the standard Go `error` interface via its [Error.Error] method,
// allowing it to be used in standard Go error handling patterns. It also supports
// comparison using [errors.Is], by error code and, for [ErrBatchTooLarge], by Data
// (see [Error.Is]).
//
// Use the constructor functions [NewError] or [NewErrorWithData] to create valid
// instances. Access the error details using the [Error.Code], [Error.Message],
// and [Error.Data] fields (note: Data is of type [ErrorData]). Check if an
// Error instance is uninitialized using [Error.IsZero].
//
// A server's Invalid Request errors for invalid request envelopes and invalid batch
// elements carry the request scanner's diagnostic in Data. Empty-batch and
// notification-policy errors carry their own data or none.
//
// See: https://www.jsonrpc.org/specification#error_object
//
//nolint:govet // Field order matches spec examples for clarity, not strict requirement.
type Error struct {
	present bool      // Internal flag to distinguish zero value from explicitly set error.
	Code    int64     `json:"code"`          // A number indicating the error type. Standard codes are predefined.
	Message string    `json:"message"`       // A string providing a short description of the error.
	Data    ErrorData `json:"data,omitzero"` // Optional additional information about the error.
}

// NewError creates a new [Error] instance with the specified code and message.
// The Data field will be absent.
//
// Example:
//
//	appErr := jsonrpc2.NewError(-32002, "Application specific error")
//	fmt.Printf("Code: %d, Message: %s\n", appErr.Code, appErr.Message)
//	// Output: Code: -32002, Message: Application specific error
func NewError(code int64, msg string) Error {
	return Error{present: true, Code: code, Message: msg}
}

// NewErrorWithData creates a new [Error] instance with the specified code, message,
// and additional data. The provided `data` value will be wrapped in an [ErrorData] struct.
// The `data` should be marshalable to JSON.
//
// Example:
//
//	details := map[string]any{"field": "username", "issue": "cannot be empty", "attempt": 3}
//	paramErr := jsonrpc2.NewErrorWithData(-32602, "Invalid params", details)
//
//	// To access the data later (after receiving an error response):
//	var receivedDetails map[string]any
//	if err := paramErr.Data.Unmarshal(&receivedDetails); err == nil {
//	    fmt.Printf("Issue with field '%s': %s (attempt %v)\n",
//	        receivedDetails["field"], receivedDetails["issue"], receivedDetails["attempt"])
//	}
//	// Output: Issue with field 'username': cannot be empty (attempt 3)
func NewErrorWithData(code int64, msg string, data any) Error {
	return Error{present: true, Code: code, Message: msg, Data: NewErrorData(data)}
}

// asError converts a standard Go error into a jsonrpc2 [Error] suitable for responses.
// If the input error `e` can be unwrapped to a jsonrpc2 [Error] using [errors.As],
// that specific [Error] is returned. Otherwise, it wraps the original error's message
// within a standard [ErrInternalError], using the error message as the `data` field.
// This function is primarily used internally by the server implementation.
func asError(e error) Error {
	var je Error

	if errors.As(e, &je) {
		return je
	}

	// If it's not already a jsonrpc2.Error, wrap it.
	// TODO: Consider mapping common Go errors (e.g., context.DeadlineExceeded) to specific RPC errors.
	return ErrInternalError.WithData(e.Error())
}

// WithData creates and returns a *new* [Error] instance based on the receiver `e`,
// but with its data field replaced by the provided `data` value (wrapped in [ErrorData]).
// The original error `e` remains unchanged. This is useful for adding context to
// predefined errors.
//
// Example:
//
//	// Add specific details to a standard error
//	detailedErr := jsonrpc2.ErrInvalidRequest.WithData("Request must include 'id' field for non-notifications")
//	fmt.Println(detailedErr.Code)    // Output: -32600
//	fmt.Println(detailedErr.Message) // Output: Invalid Request
//	// detailedErr.Data now contains "Request must include 'id' field for non-notifications"
func (e Error) WithData(data any) Error {
	// Create a new Error, preserving Code and Message, but setting new Data.
	return NewErrorWithData(e.Code, e.Message, data)
}

// Is reports whether the target error `t` is considered equivalent to this [Error] `e`.
// Two non-zero errors (created via NewError methods or Unmarshaled) are equivalent
// when their [Error.Code] fields are equal. This allows using [errors.Is] to check
// if an error matches one of the predefined error types (like [ErrInvalidParams],
// [ErrMethodNotFound], etc.) regardless of the message or data content.
//
// The one other match is [ErrBatchTooLarge]: a non-zero Error with the
// [ErrMessageTooLarge] code and the batch-limit string in Data, as a server sends
// when it refuses a batch over MaxBatch.
//
// Example:
//
//	func handleRequest(params any) error {
//	    if params == nil {
//	        // Return a specific instance of InvalidParams with details
//	        return jsonrpc2.ErrInvalidParams.WithData("Parameters cannot be null")
//	    }
//	    // ... process params ...
//	    return nil
//	}
//
//	err := handleRequest(nil)
//	if errors.Is(err, jsonrpc2.ErrInvalidParams) {
//	    // This block will execute because the codes match (-32602)
//	    fmt.Println("Handling Invalid Parameters error...")
//	    // We can still access the specific error details if needed:
//	    if rpcErr, ok := err.(jsonrpc2.Error); ok {
//	        fmt.Printf("  Details: %v\n", rpcErr.Data.RawMessage()) // Output: Details: "Parameters cannot be null"
//	    }
//	}
func (e Error) Is(t error) bool {
	// Check if target is Error or *Error
	switch jerr := t.(type) {
	case Error:
		// Compare codes only if both errors are considered 'present' (not zero value)
		return e.present && jerr.present && e.Code == jerr.Code
	case *Error:
		// Compare codes only if both errors are considered 'present' (not zero value)
		return e.present && jerr.present && e.Code == jerr.Code
	}

	return t == ErrBatchTooLarge && e.isBatchLimit()
}

// isBatchLimit reports whether e is the refusal of a batch over MaxBatch.
func (e Error) isBatchLimit() bool {
	if !e.present || e.Code != ErrMessageTooLarge.Code {
		return false
	}

	// Received Data is raw JSON, which another encoder may escape differently.
	// Data set by WithData holds the Go value, which Unmarshal does not accept.
	text, ok := e.Data.Value().(string)
	if !ok && e.Data.Unmarshal(&text) != nil {
		return false
	}

	return text == batchLimitErrorData
}

// IsZero reports whether the Error instance is the zero value.
// A zero-value Error typically indicates that no error was present in a
// JSON-RPC response or that the Error struct was not initialized correctly.
// Errors created using [NewError] or [NewErrorWithData] will not be zero.
func (e *Error) IsZero() bool {
	// Check the internal 'present' flag.
	return !e.present
}

// Error implements the standard Go `error` interface.
// It returns the [Error.Message] string, making the [Error] type usable
// wherever a standard `error` is expected.
// Note: This means the Code and Data are not included in the basic error string.
// Use type assertion or errors.As to access the full Error details if needed.
func (e Error) Error() string {
	return e.Message
}

// UnmarshalJSON implements the [encoding/json.Unmarshaler] interface.
// This custom unmarshaler ensures that the internal flag is set
// correctly when an Error object is successfully unmarshaled from JSON,
// distinguishing it from a zero-value Error struct.
func (e *Error) UnmarshalJSON(b []byte) error {
	var tmp struct {
		Data    ErrorData `json:"data"`
		Message string    `json:"message"`
		Code    int64     `json:"code"`
	}

	if err := unmarshal(b, &tmp); err != nil {
		return err // Return underlying unmarshal error
	}

	// Successfully unmarshaled, populate the receiver Error.
	e.present = true // Mark as present/initialized.
	e.Code = tmp.Code
	e.Message = tmp.Message
	e.Data = tmp.Data

	return nil
}
