package bind

import (
	"io"
	"strings"
	"testing"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/vbind"
)

type failedHost struct {
	A   heldSibling `json:"a"`
	B   heldInline  `json:"b"`
	Bad int         `json:"bad"`
}

type failedOuter struct {
	T string `json:"t"`
	D any    `json:",embed" vjson:"variant=t"`
}

func init() {
	vbind.DefineVariantCases[failedOuter, struct {
		_ failedHost `case:"a"`
	}]()
}

// A failed bind leaves in the destination what it bound before the error. The
// next bind on the Parser must not change it.
func TestFailedParseKeepsBoundCaseValues(t *testing.T) {
	const fields = `"a":{"d":{"v":[1,"one"]},"t":"a"},"b":{"t":"a","v":[2,"two"]}`
	other := `{"a":{"d":{"v":{"x":[7,7,7,7,7,7]}},"t":"a"},"b":{"t":"a","v":{"y":[8,8,8,8]}},"bad":1}`
	// The Go engine publishes no Value of a failed bind, so its values are empty.
	want := [2]string{`[1,"one"]`, `[2,"two"]`}
	if useGoCore() {
		want = [2]string{}
	}
	check := func(t *testing.T, h *failedHost) {
		t.Helper()
		a, _ := h.A.D.(heldCase)
		b, _ := h.B.D.(heldCase)
		if got := [2]string{a.V.String(), b.V.String()}; got != want {
			t.Errorf("values are %q, want %q", got, want)
		}
	}
	p, err := NewParser[failedHost]()
	if err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"mismatch":  `{` + fields + `,"bad":"x"}`,
		"syntax":    `{` + fields + `,"bad":?}`,
		"truncated": `{` + fields + `,"bad":1`,
	} {
		for path, bind := range map[string]func(string, *failedHost) error{
			"contiguous": func(s string, v *failedHost) error { return p.Unmarshal([]byte(s), v) },
			"feed":       func(s string, v *failedHost) error { return p.UnmarshalFeed(strings.NewReader(s), v) },
		} {
			t.Run(name+"/"+path, func(t *testing.T) {
				var h, next failedHost
				if err := bind(bad, &h); err == nil {
					t.Fatal("no error")
				}
				check(t, &h)
				if err := bind(other, &next); err != nil {
					t.Fatal(err)
				}
				check(t, &h)
			})
		}
	}
	t.Run("decoder", func(t *testing.T) {
		d := NewDecoder(strings.NewReader(`{` + fields + `,"bad":"x"}` + other))
		var h, next failedHost
		if err := d.Decode(&h); err == nil {
			t.Fatal("no error")
		}
		check(t, &h)
		if err := d.Decode(&next); err != nil && err != io.EOF {
			t.Fatal(err)
		}
		check(t, &h)
	})
	t.Run("value", func(t *testing.T) {
		q, err := NewParser[failedOuter]()
		if err != nil {
			t.Fatal(err)
		}
		bad, err := dom.Parse([]byte(`{"t":"a",` + fields + `,"bad":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		good, err := dom.Parse([]byte(`{"t":"a",` + other[1:]))
		if err != nil {
			t.Fatal(err)
		}
		var h, next failedOuter
		if err = q.UnmarshalValue(bad, &h); err == nil {
			t.Fatal("no error")
		}
		c, _ := h.D.(failedHost)
		check(t, &c)
		if err = q.UnmarshalValue(good, &next); err != nil {
			t.Fatal(err)
		}
		check(t, &c)
	})
}
