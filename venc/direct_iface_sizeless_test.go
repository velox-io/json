package venc

import (
	"testing"
)

// From go1.26 on an interface stores this struct as its bare pointer.
func TestMarshalPointerWithSizelessField(t *testing.T) {
	type T struct {
		_ struct{}
		P *int `json:"p"`
	}
	n := 7
	for _, c := range []struct {
		v    any
		want string
	}{
		{T{P: &n}, `{"p":7}`},
		{map[string]any{"a": T{P: &n}}, `{"a":{"p":7}}`},
		{[]any{T{P: &n}, T{}}, `[{"p":7},{"p":null}]`},
	} {
		got, err := Marshal(c.v)
		if err != nil || string(got) != c.want {
			t.Errorf("%s, %v; want %s", got, err, c.want)
		}
	}
}
