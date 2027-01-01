package vjson

import (
	"encoding/json"

	"github.com/velox-io/json/vbind"
	"github.com/velox-io/json/vcopy"
)

type Number = json.Number
type RawMessage = json.RawMessage
type Marshaler = json.Marshaler
type Unmarshaler = json.Unmarshaler

// DeepCopy produces a deep copy of v using the precompiled type descriptors
// shared with the marshal/unmarshal path. It is substantially faster than a
// reflect-driven deep copy and avoids the JSON roundtrip entirely.
//
// Every struct field is copied, unexported ones and those tagged json:"-"
// included; package vcopy lists the few types it shares or leaves alone. Fields
// that JSON sees must not hold a chan, func or unsafe.Pointer. Scalars are returned by value; slices, maps, and pointers
// are freshly allocated. Strings are copied to new backing storage. A cyclic
// graph copies into the same cycle over the new allocations. A value nested
// more than 500000 levels deep returns an error; see [vcopy.DeepCopy].
func DeepCopy[T any](v T) (T, error) {
	return vcopy.DeepCopy(v)
}

// CopyInto deep-copies src into *dst using the vjson type system. It is the
// allocation-light variant of DeepCopy: the result is written in place,
// avoiding the final reflect.Value boxing. The existing contents of *dst are
// replaced, not merged.
func CopyInto[T any](src T, dst *T) error {
	return vcopy.CopyInto(src, dst)
}

// DefineVariantCases defines the fallback variant case set for T.
// See vbind.DefineVariantCases for the full contract.
func DefineVariantCases[T any, D any]() { vbind.DefineVariantCases[T, D]() }

// DefineVariantCasesAt defines the variant case set for one variant field of T,
// named by its Go field name. See vbind.DefineVariantCasesAt for the full contract.
func DefineVariantCasesAt[T any, D any](fieldName string) {
	vbind.DefineVariantCasesAt[T, D](fieldName)
}

// DefineKindofCases defines the JSON kind case set for T.
// See vbind.DefineKindofCases for the full contract.
func DefineKindofCases[T any, D any]() { vbind.DefineKindofCases[T, D]() }
