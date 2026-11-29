package jsonrpc2

import (
	"io"
	"math"
)

// readBody caps the initial allocation from the reported length, as
// internal/saferio.ReadData does for an untrusted size.
func readBody(body io.Reader, sizeHint, maxBytes int64) ([]byte, error) {
	const (
		maxSizeHint     = 1 << 20
		initialCapacity = 4096
	)

	capacity := int64(initialCapacity)
	if sizeHint >= 0 {
		capacity = min(sizeHint, maxSizeHint) + 1
	}

	if maxBytes > 0 && maxBytes < capacity {
		capacity = maxBytes + 1
	}

	var limiter io.LimitedReader
	if maxBytes > 0 {
		limiter = io.LimitedReader{R: body, N: maxBytes}
		if maxBytes < math.MaxInt64 {
			limiter.N++
		}

		body = &limiter
	}

	buf := make([]byte, 0, capacity)
	for {
		if len(buf) == cap(buf) {
			next := int64(cap(buf)) * 2
			if maxBytes > 0 && maxBytes < next {
				next = maxBytes + 1
			}

			buf = append(make([]byte, 0, next), buf...)
		}

		n, err := body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]

		if maxBytes > 0 && int64(len(buf)) > maxBytes {
			return nil, ErrJSONTooLarge
		}

		if err == io.EOF {
			return buf, nil
		}

		if err != nil {
			return nil, err
		}
	}
}
