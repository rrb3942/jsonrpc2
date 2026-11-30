//go:build linux

package jsonrpc2

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerListenUnixpacket(t *testing.T) {
	const largePayload = 8 * 1024
	for _, tt := range []struct {
		name           string
		payloadSize    int
		maxMessageSize int64
		tooLarge       bool
	}{
		{name: "round_trip", payloadSize: largePayload},
		{name: "message_limit", payloadSize: largePayload, maxMessageSize: largePayload / 2, tooLarge: true},
		{name: "record_limit", payloadSize: DefaultPacketBufferSize, tooLarge: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "rpc")
			if len(path) >= len(syscall.RawSockaddrUnix{}.Path) {
				//nolint:usetesting // The default test directory can exceed the socket path limit.
				dir, err := os.MkdirTemp("/tmp", "rpc-")
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })

				path = filepath.Join(dir, "rpc")
			}

			server := NewServer(NewFuncHandler(func(_ context.Context, req *Request) (any, error) {
				var args []string

				err := req.Params.Unmarshal(&args)

				return args, err
			}))
			server.MaxMessageSize = tt.maxMessageSize

			ctx, cancel := context.WithCancel(t.Context())
			uri := "unixpacket://" + path

			done := make(chan error, 1)
			go func() { done <- server.ListenAndServe(ctx, uri) }()

			t.Cleanup(func() {
				cancel()

				select {
				case err := <-done:
					assert.ErrorIs(t, err, net.ErrClosed)
				case <-time.After(2 * time.Second):
					t.Error("unixpacket listener did not stop")
				}
			})

			var client *TransportClient

			require.Eventually(t, func() bool {
				var err error

				client, err = DialTransport(ctx, uri)

				return err == nil
			}, 2*time.Second, 10*time.Millisecond, "unixpacket listener at %s", path)

			defer client.Close()

			want := []string{strings.Repeat("x", tt.payloadSize)}
			resp, err := client.CallWithTimeout(t.Context(), 2*time.Second, NewRequestWithParams(int64(1), "echo", NewParamsArray(want)))
			require.NoError(t, err)

			if tt.tooLarge {
				assert.ErrorIs(t, resp.Error, ErrMessageTooLarge)
				return
			}

			var got []string
			require.NoError(t, resp.Unmarshal(&got))
			assert.Equal(t, want, got)
		})
	}
}
