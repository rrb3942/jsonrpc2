package jsonrpc2

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"io"
	"math"
)

type streamScanner struct {
	limit    *io.LimitedReader
	readErr  error
	decoder  jsontext.Decoder
	kept     bytes.Buffer
	maxSize  int64
	maxBatch int
}

func newStreamScanner(r io.Reader, maxSize int64, maxBatch int) *streamScanner {
	scanner := &streamScanner{maxSize: maxSize, maxBatch: maxBatch}

	var input io.Reader = streamReadFunc(func(buf []byte) (int, error) {
		n, err := r.Read(buf)
		if scanner.readErr == nil && err != nil && err != io.EOF {
			scanner.readErr = err
		}

		return n, err
	})

	if maxSize > 0 {
		scanner.limit = &io.LimitedReader{R: input}
		input = scanner.limit
	}

	// Retain the original bytes because jsontext can invalidate its own buffer.
	scanner.decoder.Reset(io.TeeReader(input, &scanner.kept), wireJSONOptions)

	return scanner
}

func (s *streamScanner) next() (message, error) {
	origin := s.decoder.InputOffset()
	if s.limit != nil {
		// Account for read-ahead before adding the overflow probe byte.
		s.limit.N = s.maxSize - int64(s.kept.Len())
		if s.limit.N < math.MaxInt64 {
			s.limit.N++
		}
	}

	msg, err := walk(&s.decoder, origin, s.maxBatch)
	if err != nil {
		// jsontext can wrap a reader failure in a syntax error inside a value.
		if s.readErr != nil {
			return message{}, s.readErr
		}

		if s.limit != nil && s.limit.N == 0 && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
			return message{}, ErrJSONTooLarge
		}

		return message{}, err
	}

	size := s.decoder.InputOffset() - origin
	if s.limit != nil && size > s.maxSize {
		return message{}, ErrJSONTooLarge
	}

	msg.raw = bytes.Clone(s.kept.Next(int(size)))

	return msg, nil
}
