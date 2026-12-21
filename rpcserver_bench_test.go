package jsonrpc2

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func BenchmarkHandleRequest(b *testing.B) {
	const largeString = `text with a brace } and an escaped quote \" `

	largeParams := `{"jsonrpc":"2.0","method":"sum","params":{"items":[{"text":"` +
		strings.Repeat(largeString, (64<<10)/len(largeString)) + `"}]},"id":1}`

	for _, tt := range []struct{ name, request string }{
		{"small", `{"jsonrpc":"2.0","method":"sum","params":[1,2,3],"id":1}`},
		{"largeParams", largeParams},
	} {
		b.Run(tt.name, func(b *testing.B) {
			server := NewStreamServer(nil, NewFuncHandler(func(context.Context, *Request) (any, error) {
				return 6, nil
			}))
			ctx := b.Context()

			raw := json.RawMessage(tt.request)
			handle := func() any {
				msg, err := scan(raw, nil, 0)
				if err != nil {
					b.Fatal(err)
				}

				return server.handleSpan(ctx, msg.raw, &msg.spans[0], false)
			}

			if response, ok := handle().(*Response); !ok || !response.Error.IsZero() {
				b.Fatal("benchmark request did not succeed")
			}

			b.ReportAllocs()

			for b.Loop() {
				handle()
			}
		})
	}
}
