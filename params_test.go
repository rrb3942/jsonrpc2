package jsonrpc2

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewParamsArray(t *testing.T) {
	t.Parallel()

	arr := []int{1, 2, 3}
	params := NewParamsArray(arr)

	if params.Value() == nil {
		t.Fatal("NewParamsArray resulted in nil value")
	}

	if !reflect.DeepEqual(params.Value(), arr) {
		t.Errorf("Expected value %v, got %v", arr, params.Value())
	}
}

func TestNewParamsObject(t *testing.T) {
	t.Parallel()

	obj := map[string]string{"key": "value"}
	params := NewParamsObject(obj)

	if params.Value() == nil {
		t.Fatal("NewParamsObject resulted in nil value")
	}

	if !reflect.DeepEqual(params.Value(), obj) {
		t.Errorf("Expected value %v, got %v", obj, params.Value())
	}
}

func TestNewParamsRaw(t *testing.T) {
	t.Parallel()

	raw := json.RawMessage(`[1, "test"]`)
	params := NewParamsRaw(raw)

	// Note: NewParamsRaw currently calls NewParamsArray, so the internal value
	// will be the raw message itself, not wrapped in another layer.
	// This might be unexpected based on the name, but we test the current behavior.
	if params.Value() == nil {
		t.Fatal("NewParamsRaw resulted in nil value")
	}

	// Check if the underlying value is indeed the raw message
	if !reflect.DeepEqual(params.Value(), raw) {
		t.Errorf("Expected value %v, got %v", raw, params.Value())
	}

	// Additionally, test RawMessage method for consistency
	retrievedRaw := params.RawMessage()
	if retrievedRaw == nil {
		t.Error("RawMessage() returned nil unexpectedly")
	} else if string(retrievedRaw) != string(raw) {
		t.Errorf("RawMessage() expected %s, got %s", string(raw), string(retrievedRaw))
	}
}

func TestParams_RawMessage(t *testing.T) {
	t.Parallel()
	//nolint:govet //Do not reorder struct
	tests := []struct {
		name   string
		params Params
		want   json.RawMessage
	}{
		{"With RawMessage", Params{value: json.RawMessage(`{"a":1}`)}, json.RawMessage(`{"a":1}`)},
		{"With Non-RawMessage", Params{value: []int{1, 2}}, nil},
		{"With Nil Value", Params{value: nil}, nil},
		{"Zero Value", Params{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.params.RawMessage(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Params.RawMessage() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParams_TypeHint(t *testing.T) {
	t.Parallel()
	//nolint:govet //Do not reorder struct
	tests := []struct {
		name   string
		params Params
		want   TypeHint
	}{
		{"Array", Params{value: json.RawMessage(`[1, 2]`)}, TypeArray},
		{"Object", Params{value: json.RawMessage(`{"a":1}`)}, TypeObject},
		{"Empty Raw", Params{value: json.RawMessage(``)}, TypeEmpty},
		{"Whitespace Raw", Params{value: json.RawMessage(`  `)}, TypeEmpty},
		{"Non-RawMessage", Params{value: []int{1, 2}}, TypeNotJSON},
		{"Nil Value", Params{value: nil}, TypeNotJSON},
		{"Zero Value", Params{}, TypeNotJSON},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.params.TypeHint(); got != tt.want {
				t.Errorf("Params.TypeHint() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParams_Unmarshal(t *testing.T) {
	t.Parallel()

	type testStruct struct {
		B string `json:"b"`
		A int    `json:"a"`
	}

	//nolint:govet //Do not reorder struct
	tests := []struct {
		name    string
		params  Params
		target  any
		want    any
		wantErr error
	}{
		{
			name:   "Unmarshal Object",
			params: Params{value: json.RawMessage(`{"a":1, "b":"hello"}`)},
			target: &testStruct{},
			want:   &testStruct{A: 1, B: "hello"},
		},
		{
			name:   "Case-sensitive object names",
			params: NewParamsRaw(json.RawMessage(`{"a":1,"A":2,"B":"ignored"}`)),
			target: new(testStruct),
			want:   new(testStruct{A: 1}),
		},
		{
			name:   "Duplicate object names",
			params: NewParamsRaw(json.RawMessage(`{"a":1,"a":2}`)),
			target: new(testStruct),
			want:   new(testStruct{A: 2}),
		},
		{
			name:   "Unmarshal Array",
			params: Params{value: json.RawMessage(`[1, 2, 3]`)},
			target: &[]int{},
			want:   &[]int{1, 2, 3},
		},
		{
			name:    "Unmarshal Wrong Type",
			params:  Params{value: json.RawMessage(`{"a": "not a number"}`)},
			target:  &testStruct{},
			wantErr: &jsonv2.SemanticError{},
		},
		{
			name:    "Unmarshal Invalid JSON",
			params:  Params{value: json.RawMessage(`{invalid`)},
			target:  &testStruct{},
			wantErr: &jsontext.SyntacticError{},
		},
		{
			name:    "Not RawMessage",
			params:  Params{value: []int{1, 2}},
			target:  &[]int{},
			wantErr: ErrNotRawMessage,
		},
		{
			name:    "Nil Value",
			params:  Params{value: nil},
			target:  &[]int{},
			wantErr: ErrNotRawMessage,
		},
		{
			name:    "Zero Value",
			params:  Params{},
			target:  &[]int{},
			wantErr: ErrNotRawMessage,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.params.Unmarshal(tt.target)

			_, syntax := errors.AsType[*jsontext.SyntacticError](tt.wantErr)
			_, semantic := errors.AsType[*jsonv2.SemanticError](tt.wantErr)

			switch {
			case syntax:
				assert.ErrorAs(t, err, new(*jsontext.SyntacticError), "Params.Unmarshal()")
			case semantic:
				assert.ErrorAs(t, err, new(*jsonv2.SemanticError), "Params.Unmarshal()")
			case tt.wantErr == nil:
				require.NoError(t, err, "Params.Unmarshal()")
				assert.Equal(t, tt.want, tt.target, "Params.Unmarshal()")
			default:
				assert.ErrorIs(t, err, tt.wantErr, "Params.Unmarshal()")
			}
		})
	}
}

func TestParams_IsZero(t *testing.T) {
	t.Parallel()
	//nolint:govet //Do not reorder struct
	tests := []struct {
		name   string
		params Params
		want   bool
	}{
		{"Zero Value", Params{}, true},
		{"Nil Value", Params{value: nil}, true},
		{"Empty RawMessage", Params{value: json.RawMessage("")}, true},
		{"Whitespace RawMessage", Params{value: json.RawMessage("   ")}, false}, // Whitespace is not zero length
		{"Non-Empty RawMessage", Params{value: json.RawMessage(`[]`)}, false},
		{"Non-RawMessage Value", Params{value: []int{}}, false}, // Non-raw is never zero by this definition
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := tt.params.IsZero(); got != tt.want {
				t.Errorf("Params.IsZero() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestParams_UnmarshalJSON(t *testing.T) {
	t.Parallel()
	//nolint:govet //Do not reorder struct
	tests := []struct {
		name    string
		data    []byte
		want    Params
		wantErr error
	}{
		{"Valid Object", []byte(`{"key":"value"}`), Params{value: json.RawMessage(`{"key":"value"}`)}, nil},
		{"Valid Array", []byte(`[1, 2, 3]`), Params{value: json.RawMessage(`[1, 2, 3]`)}, nil},
		{"Empty Object", []byte(`{}`), Params{value: json.RawMessage(`{}`)}, nil},
		{"Empty Array", []byte(`[]`), Params{value: json.RawMessage(`[]`)}, nil},
		{"Invalid JSON", []byte(`{invalid`), Params{}, &jsontext.SyntacticError{}},
		{"Not Object or Array (String)", []byte(`"string"`), Params{}, errInvalidParamDecode},
		{"Not Object or Array (Number)", []byte(`123`), Params{}, errInvalidParamDecode},
		{"Not Object or Array (Null)", []byte(`null`), Params{}, errInvalidParamDecode},
		{"Not Object or Array (Bool)", []byte(`true`), Params{}, errInvalidParamDecode},
		{"Empty Data", []byte(``), Params{}, &jsontext.SyntacticError{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var p Params

			err := jsonv2.Unmarshal(tt.data, &p)

			_, syntax := errors.AsType[*jsontext.SyntacticError](tt.wantErr)
			switch {
			case syntax:
				assert.ErrorAs(t, err, new(*jsontext.SyntacticError), "unmarshal %q", tt.data)
			case tt.wantErr == nil:
				require.NoError(t, err, "unmarshal %q", tt.data)
				assert.Equal(t, tt.want.Value(), p.Value(), "unmarshal %q", tt.data)
			default:
				assert.ErrorIs(t, err, tt.wantErr, "unmarshal %q", tt.data)
			}
		})
	}
}

func TestParams_MarshalJSON(t *testing.T) {
	t.Parallel()
	//nolint:govet //Do not reorder struct
	tests := []struct {
		name    string
		params  Params
		want    []byte
		wantErr bool
	}{
		{"From Raw Object", Params{value: json.RawMessage(`{"a":1}`)}, []byte(`{"a":1}`), false},
		{"From Raw Array", Params{value: json.RawMessage(`[1,2]`)}, []byte(`[1,2]`), false},
		{"From Go Slice", NewParamsArray([]int{1, 2, 3}), []byte(`[1,2,3]`), false},
		{"From Go Map", NewParamsObject(map[string]int{"a": 1}), []byte(`{"a":1}`), false},
		{"Nil Value", Params{value: nil}, []byte(`null`), false},
		{"Zero Value", Params{}, []byte(`null`), false},
		// Add a test case that might cause marshaling error if needed, e.g., channel
		{"Unsupported Type", Params{value: make(chan int)}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := json.Marshal(&tt.params)
			if (err != nil) != tt.wantErr {
				t.Errorf("MarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("MarshalJSON() got = %s, want %s", got, tt.want)
			}
		})
	}
}
