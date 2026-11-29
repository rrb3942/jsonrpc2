package jsonrpc2

import "fmt"

const (
	wireVersionMember = "jsonrpc"
	wireMethodMember  = "method"
	wireParamsMember  = "params"
	wireIDMember      = "id"
)

var (
	errDuplicateRequestMember = fmt.Errorf("%w: duplicate request member name", ErrDecoding)
	errMalformedRequest       = fmt.Errorf("%w: malformed request object", ErrDecoding)
	errRequestMethodString    = fmt.Errorf("%w: request requires a method string", ErrDecoding)
	errRequestVersion         = fmt.Errorf("%w: missing jsonrpc member (%w)", ErrDecoding, ErrWrongProtocolVersion)
)
