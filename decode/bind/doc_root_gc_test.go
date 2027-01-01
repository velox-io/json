package bind

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/value"
)

// docRootProbe runs check while a drive is in progress.
type docRootProbe struct{ check func() }

func (h *docRootProbe) UnmarshalJSON([]byte) error {
	h.check()
	return nil
}

type docRootHost struct {
	H docRootProbe
	A int
	V *struct{ X value.Value }
}

// The machine names the doc of a drive in noscan memory, and the store that
// replaces it hands the old pointer to the write barrier. Unless the parser
// roots the doc until then, the collector can free it first, and the process
// ends with "found pointer to free object". These inputs bind no Value, so
// nothing in the destination keeps the doc.
func TestParserRootsMachineValueDoc(t *testing.T) {
	needNativeBinder(t)
	p, err := NewParser[docRootHost]()
	if err != nil {
		t.Fatal(err)
	}
	const doc = `{"H":1,"A":1}`
	dec := NewDecoder(strings.NewReader(doc + doc))
	own := func() *Parser { return p }
	for _, tc := range []struct {
		name   string
		fail   bool
		parser func() *Parser
		run    func(dst *docRootHost) error
	}{
		{"contiguous", false, own, func(d *docRootHost) error { return p.Unmarshal([]byte(doc), d) }},
		{"feed", false, own, func(d *docRootHost) error { return p.UnmarshalFeed(strings.NewReader(doc), d) }},
		{"decoder", false, func() *Parser { return dec.parser }, func(d *docRootHost) error { return dec.Decode(d) }},
		{"decoder reuse", false, func() *Parser { return dec.parser }, func(d *docRootHost) error { return dec.Decode(d) }},
		{"mismatch", true, own, func(d *docRootHost) error { return p.Unmarshal([]byte(`{"H":1,"A":"x"}`), d) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slot := func() unsafe.Pointer {
				return (*ndec.BindMachine)(unsafe.Pointer(unsafe.SliceData(tc.parser().machine))).Alloc.ValueDoc
			}
			ran := false
			dst := docRootHost{H: docRootProbe{check: func() {
				ran = true
				if s := slot(); s == nil || s != unsafe.Pointer(tc.parser().doc) {
					t.Errorf("machine names doc %p, parser roots %p", s, tc.parser().doc)
				}
			}}}
			if err := tc.run(&dst); (err != nil) != tc.fail {
				t.Fatalf("error %v", err)
			}
			if !ran {
				t.Error("the hook did not run")
			}
			if s := slot(); s != nil || tc.parser().doc != nil {
				t.Errorf("after the drive the machine names doc %p, parser roots %p", s, tc.parser().doc)
			}
		})
	}
}
