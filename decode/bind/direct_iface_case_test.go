package bind

import (
	"reflect"
	"strings"
	"testing"

	"github.com/velox-io/json/decode/dom"
	"github.com/velox-io/json/vbind"
)

// Go stores a type that is one pointer in the interface word itself. Both
// binders box such a struct or array as a pointer to it, so the caller would
// read the address of the slot as the pointer. These types must not build.

type (
	dcPtr   struct{ P *int }
	dcMap   struct{ M map[string]int }
	dcArr   struct{ A [1]*int }
	dcArr2  [1][1]*int
	dcNest  struct{ S struct{ A [1]dcPtr } }
	dcFirst struct {
		_ struct{}
		P *int
	}
	dcLast struct {
		P *int
		_ struct{}
	}
	dcPad struct {
		P *int
		_ byte
	}
	dcMapHook map[string]int
	dcMapText map[string]int
	dcPtrHook struct{ P *int }
)

func (m *dcMapHook) UnmarshalJSON([]byte) error { return nil }
func (m *dcMapText) UnmarshalText([]byte) error { return nil }
func (h *dcPtrHook) UnmarshalJSON([]byte) error { return nil }

type dcSibling[C any] struct {
	T string
	V any `vjson:"variant=T"`
}
type dcInline[C any] struct {
	T string
	V any `json:",embed" vjson:"variant=T"`
}
type dcKindof[C any] struct {
	V any `vjson:"kindof"`
}

func dcRefused[C any](t *testing.T, advice string) {
	t.Helper()
	vbind.DefineVariantCases[dcSibling[C], struct {
		_ C `case:"c"`
	}]()
	vbind.DefineKindofCases[dcKindof[C], struct{ object C }]()
	name := reflect.TypeFor[C]().String()
	var s dcSibling[C]
	var k dcKindof[C]
	for _, err := range []error{Unmarshal([]byte(`{"T":"c","V":{}}`), &s), Unmarshal([]byte(`{"V":{}}`), &k)} {
		if err == nil || !strings.Contains(err.Error(), "targets "+name+",") || !strings.Contains(err.Error(), advice) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestDirectIfaceCasesRefused(t *testing.T) {
	const pointer, hook = "Use the pointer type *bind.dc", "unmarshal method is not supported"
	dcRefused[dcPtr](t, pointer)
	dcRefused[dcMap](t, pointer)
	dcRefused[dcArr](t, pointer)
	dcRefused[dcArr2](t, pointer)
	dcRefused[dcNest](t, pointer)
	dcRefused[dcMapHook](t, hook)
	dcRefused[dcMapText](t, hook)
	dcRefused[dcPtrHook](t, hook)

	vbind.DefineVariantCases[dcInline[dcPtr], struct {
		_ dcPtr `case:"c"`
	}]()
	var in dcInline[dcPtr]
	if err := Unmarshal([]byte(`{"T":"c"}`), &in); err == nil || !strings.Contains(err.Error(), "such as `_ byte`") {
		t.Errorf("inline: %v", err)
	}
}

func dcBinds[C any](t *testing.T, val string, get func(any) int) {
	t.Helper()
	vbind.DefineVariantCases[dcSibling[C], struct {
		_ C `case:"c"`
	}]()
	for _, doc := range []string{`{"T":"c","V":` + val + `}`, `{"V":` + val + `,"T":"c"}`} {
		var h, hv dcSibling[C]
		if err := Unmarshal([]byte(doc), &h); err != nil {
			t.Errorf("%T %s: %v", *new(C), doc, err)
			continue
		}
		v, err := dom.Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if err = UnmarshalValue(v, &hv); err != nil {
			t.Errorf("%T %s from a Value: %v", *new(C), doc, err)
			continue
		}
		if a, b := get(h.V), get(hv.V); a != 7 || b != 7 {
			t.Errorf("%T %s: %d and %d, want 7", *new(C), doc, a, b)
		}
	}
}

// What the errors advise has to bind.
func TestDirectIfaceCaseAdvice(t *testing.T) {
	dcBinds[*dcPtr](t, `{"P":7}`, func(v any) int { return *v.(*dcPtr).P })
	dcBinds[*dcMap](t, `{"M":{"k":7}}`, func(v any) int { return v.(*dcMap).M["k"] })
	dcBinds[*dcArr](t, `{"A":[7]}`, func(v any) int { return *v.(*dcArr).A[0] })
	dcBinds[*dcArr2](t, `[[7]]`, func(v any) int { return *v.(*dcArr2)[0][0] })
	dcBinds[*dcNest](t, `{"S":{"A":[{"P":7}]}}`, func(v any) int { return *v.(*dcNest).S.A[0].P })
	dcBinds[*dcFirst](t, `{"P":7}`, func(v any) int { return *v.(*dcFirst).P })
	dcBinds[dcPad](t, `{"P":7}`, func(v any) int { return *v.(dcPad).P })
	dcBinds[dcLast](t, `{"P":7}`, func(v any) int { return *v.(dcLast).P })
	dcBinds[map[string]int](t, `{"k":7}`, func(v any) int { return v.(map[string]int)["k"] })
	dcBinds[**int](t, `7`, func(v any) int { return **v.(**int) })

	vbind.DefineVariantCases[dcInline[dcPad], struct {
		_ dcPad `case:"c"`
	}]()
	var in dcInline[dcPad]
	if err := Unmarshal([]byte(`{"T":"c","P":7}`), &in); err != nil || *in.V.(dcPad).P != 7 {
		t.Errorf("inline with a second field: %v", err)
	}
}

// Whether a sizeless field changes the representation depends on the
// toolchain. The case binds or is refused; it never binds wrongly.
func TestDirectIfaceCaseSizelessField(t *testing.T) {
	vbind.DefineVariantCases[dcSibling[dcFirst], struct {
		_ dcFirst `case:"c"`
	}]()
	var h dcSibling[dcFirst]
	err := Unmarshal([]byte(`{"T":"c","V":{"P":7}}`), &h)
	switch {
	case err != nil && !strings.Contains(err.Error(), "bare pointer"):
		t.Error(err)
	case err == nil && *h.V.(dcFirst).P != 7:
		t.Errorf("P = %d", *h.V.(dcFirst).P)
	}
}
