//go:build !race

package jsonrpc2

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type chunkReader struct {
	io.Reader
	size int
}

func (r chunkReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(len(p), r.size)])
}

func TestStreamSlowFeed(t *testing.T) {
	const (
		size  = 4 << 20
		chunk = 1448
		ratio = 10
	)

	input := `{"jsonrpc":"2.0","method":"echo","params":["` + strings.Repeat("x", size) + `"]}`
	scanTime := func(reader io.Reader) time.Duration {
		t.Helper()

		start := time.Now()
		msg, err := newStreamScanner(reader, 0, 0).next()
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.Len(t, msg.spans, 1)
		assert.Len(t, msg.raw, len(input))

		return elapsed
	}

	baseline := scanTime(strings.NewReader(input))
	slow := scanTime(chunkReader{Reader: strings.NewReader(input), size: chunk})
	assert.Less(t, slow, ratio*baseline, "small reads took %s, single-read baseline took %s", slow, baseline)
}
