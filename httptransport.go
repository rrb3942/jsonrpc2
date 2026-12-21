package jsonrpc2

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
)

var (
	// ErrHTTPEmptyResponse indicates an empty JSON response body from a successful HTTP request.
	ErrHTTPEmptyResponse = errors.New("jsonrpc2/http: empty JSON response body")
	// ErrHTTPResponse indicates a non-2xx status without a decodable JSON-RPC reply.
	// Calls decode eligible application/json replies even on non-2xx statuses. A non-2xx
	// response without an eligible, decodable reply yields an error wrapping this one.
	// Notifications ignore the HTTP status.
	ErrHTTPResponse = errors.New("jsonrpc2/http: HTTP response error")
	// ErrHTTPNotJSON indicates a successful HTTP response without an application/json Content-Type.
	ErrHTTPNotJSON = errors.New("jsonrpc2/http: response Content-Type was not application/json")
)

// replyParseError marks a failure to parse a fully read HTTP reply body, so the
// pool does not mistake the parser's io.ErrUnexpectedEOF for a broken connection.
// For a close-delimited body (no Content-Length or chunked encoding), net/http
// treats a dropped connection as the end of the body, so a resulting parse
// failure is not retried.
type replyParseError struct{ err error }

func (e *replyParseError) Error() string { return e.err.Error() }
func (e *replyParseError) Unwrap() error { return e.err }

// httpTransport reads response bodies without a size limit, as net/http's client does.
type httpTransport struct {
	client *http.Client
	url    string
}

func (h *httpTransport) roundTrip(ctx context.Context, request []byte, notify, batch bool, capacity int) (Batch[*Response], error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url, bytes.NewReader(request))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	isJSON := isJSONMediaType(resp.Header.Get("Content-Type"))
	success := resp.StatusCode >= 200 && resp.StatusCode < 300

	var raw []byte
	if isJSON {
		raw, err = readBody(resp.Body, resp.ContentLength, 0)
		if err != nil {
			if !success && !notify {
				return nil, fmt.Errorf("%w (status: %s): %w", ErrHTTPResponse, resp.Status, err)
			}

			return nil, fmt.Errorf("http: failed to read response body: %w", err)
		}
	}

	if notify {
		return nil, nil
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}

	switch {
	case !success && (!isJSON || len(raw) == 0):
		return nil, fmt.Errorf("%w (status: %s)", ErrHTTPResponse, resp.Status)
	case !isJSON:
		err = ErrHTTPNotJSON
	case len(raw) == 0:
		err = ErrHTTPEmptyResponse
	default:
		var replies Batch[*Response]

		err = withJSONScanner(raw, func(dec *jsontext.Decoder) (readErr error) {
			replies, readErr = readResponses(dec, batch, capacity)
			return readErr
		})
		if err == nil {
			return replies, nil
		}

		err = &replyParseError{err: err}
		if success {
			return nil, err
		}
	}

	if !success {
		return nil, fmt.Errorf("%w (status: %s): %w", ErrHTTPResponse, resp.Status, err)
	}

	return nil, fmt.Errorf("%w (status: %s)", err, resp.Status)
}
