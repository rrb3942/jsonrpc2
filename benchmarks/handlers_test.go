package benchmarks

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"unsafe"

	"github.com/bytedance/sonic/ast"
	jrpc "github.com/rrb3942/jsonrpc2"
)

type stagedField struct {
	key   string
	value any
}

// stageVisitor walks params with sonic's ast visitor, collecting root fields
// in order and building nested maps and slices.
type stageVisitor struct {
	fields []stagedField
	stack  []any
	keys   []string
	key    string
	root   bool
}

func (s *stageVisitor) stage(raw []byte) error {
	clear(s.fields)
	clear(s.stack[:cap(s.stack)])
	clear(s.keys[:cap(s.keys)])
	s.fields, s.stack, s.keys = s.fields[:0], s.stack[:0], s.keys[:0]
	s.key, s.root = "", false
	// The server owns these params and leaves their bytes unchanged, so
	// strings kept by the visitor may share the request buffer.
	doc := unsafe.String(unsafe.SliceData(raw), len(raw))
	return ast.Preorder(doc, s, &ast.VisitorOptions{OnlyNumber: true})
}

func (s *stageVisitor) add(v any) {
	if len(s.stack) == 0 {
		s.fields = append(s.fields, stagedField{s.key, v})
		return
	}
	last := len(s.stack) - 1
	switch top := s.stack[last].(type) {
	case map[string]any:
		key := len(s.keys) - 1
		top[s.keys[key]] = v
		s.keys = s.keys[:key]
	case []any:
		s.stack[last] = append(top, v)
	}
}

func (s *stageVisitor) OnNull() error                            { s.add(nil); return nil }
func (s *stageVisitor) OnBool(v bool) error                      { s.add(v); return nil }
func (s *stageVisitor) OnString(v string) error                  { s.add(v); return nil }
func (s *stageVisitor) OnInt64(_ int64, v json.Number) error     { s.add(v); return nil }
func (s *stageVisitor) OnFloat64(_ float64, v json.Number) error { s.add(v); return nil }

func (s *stageVisitor) OnObjectBegin(capacity int) error {
	if !s.root && len(s.stack) == 0 {
		s.root = true
		return nil
	}
	s.stack = append(s.stack, make(map[string]any, capacity))
	return nil
}

func (s *stageVisitor) OnObjectKey(key string) error {
	if len(s.stack) == 0 {
		s.key = key
	} else {
		s.keys = append(s.keys, key)
	}
	return nil
}

func (s *stageVisitor) OnObjectEnd() error {
	if len(s.stack) != 0 {
		s.pop()
	}
	return nil
}

func (s *stageVisitor) OnArrayBegin(capacity int) error {
	s.root = true
	s.stack = append(s.stack, make([]any, 0, capacity))
	return nil
}

func (s *stageVisitor) OnArrayEnd() error {
	s.pop()
	return nil
}

func (s *stageVisitor) pop() {
	last := len(s.stack) - 1
	v := s.stack[last]
	s.stack = s.stack[:last]
	s.add(v)
}

const recordHandled = "record handled"

type typedResult struct {
	Status   string
	Inserted int
}

// paramsLen is a sink that keeps the RawMessage() read live.
var paramsLen int

var errUnexpectedMethod = errors.New("unexpected fixture method")

func withHandlers(b *testing.B, bench func(*testing.B, string, func() jrpc.Handler)) {
	b.Helper()
	for _, kind := range []struct {
		name string
		new  func() jrpc.Handler
	}{
		{"raw", rawHandler},
		{"stage", stageHandler},
		{"typed", typedHandler},
	} {
		b.Run("handler="+kind.name, func(b *testing.B) {
			bench(b, kind.name, kind.new)
		})
	}
}

func rawHandler() jrpc.Handler {
	return jrpc.NewFuncHandler(func(_ context.Context, req *jrpc.Request) (any, error) {
		paramsLen = len(req.Params.RawMessage())
		return recordHandled, nil
	})
}

func stageHandler() jrpc.Handler {
	var visitor stageVisitor
	return jrpc.NewFuncHandler(func(_ context.Context, req *jrpc.Request) (any, error) {
		return recordHandled, visitor.stage(req.Params.RawMessage())
	})
}

func typedHandler() jrpc.Handler {
	return jrpc.NewFuncHandler(func(_ context.Context, req *jrpc.Request) (any, error) {
		var err error
		switch req.Method {
		case "cdr":
			err = req.Params.Unmarshal(new(cdrRow))
		case "lrn":
			err = req.Params.Unmarshal(new(lrnRow))
		case "sum":
			err = req.Params.Unmarshal(new([]int))
		default:
			return nil, errUnexpectedMethod
		}
		return typedResult{Status: recordHandled, Inserted: 1}, err
	})
}
