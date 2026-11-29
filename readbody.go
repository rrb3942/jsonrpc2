package jsonrpc2

import "io"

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

	buf := make([]byte, 0, capacity)
	for {
		if len(buf) == cap(buf) {
			next := cap(buf) * 2
			buf = append(make([]byte, 0, next), buf...)
		}

		n, err := body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]

		if err == io.EOF {
			return buf, nil
		}

		if err != nil {
			return nil, err
		}
	}
}
