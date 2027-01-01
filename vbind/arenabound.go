package vbind

// Bounds on what one bind writes into its arenas.
//
// Native bumps both arenas without a capacity check, so these bounds are what
// keeps its writes inside Go memory. Each charges a write to the source token
// it came from.
//
// A phase 1 walk over n source bytes writes each token once, at most n string
// bytes and n+1 tape words in total. A string costs its body plus a sentinel
// against two quotes, and kept number text costs a sentinel against the
// delimiter after it. A merged tape spends an open, a lead seam, and a close
// against two braces, and per entry a key and a seam against two quotes and a
// colon, so a value of b bytes never takes more than b+1 words.
//
// Phase 2 then binds the taped entries by walking them again, and such a walk
// writes a second time in two ways:
//
//   - It copies a discriminator, or the body of a `,string` string, each time
//     it binds one.
//   - A host it meets collects a merged tape of its own by copying entries of
//     the tape being read. That tape holds the same tokens, so b+1 bounds it
//     again.
//
// Each walk is one case descent below the last, and native refuses more than
// MaxCaseDescents of them. How many a type can reach is a property of the
// type, so ordinary trees reserve for their own nesting and only recursive
// ones take the cap.

// MaxCaseDescents mirrors BIND_REBIND_STACK_SIZE: the case descents native
// nests before it reports the depth error.
const MaxCaseDescents = 4

// maxCaseWalks counts the walks of one parse that can meet the same token: the
// outermost one and one per descent.
const maxCaseWalks = MaxCaseDescents + 1

// StrArenaBound reports the string arena bytes a bind of n source bytes needs.
func (t *TypeTree) StrArenaBound(n int) int {
	return (1+t.StrCopies)*n + StrArenaTail
}

// TapeBound reports the tape words a bind of n source bytes needs, read from
// the start of a value or up to any point inside it.
func (t *TypeTree) TapeBound(n int) int {
	return t.TapeLevels*(n+1) + tapeBoundSlack
}

// TapeBoundFrom reports the tape words needed once used of them are written and
// n source bytes remain. It serves long values whose tape stays far below
// their size.
//
// One remaining byte ends at most three phase 1 words: a brace may close a
// host whose tape is still unopened, and a digit writes two words and a seam. A
// merged tape copied from w words takes at most 3w/2, as an entry of two words
// gains one seam.
func (t *TypeTree) TapeBoundFrom(used, n int) int {
	first := used + 3*n
	return first + (t.TapeLevels-1)*(3*first+1)/2 + tapeBoundSlack
}

const tapeBoundSlack = 64

// arenaBounds holds the TypeTree fields computeArenaBounds settles.
type arenaBounds struct {
	strCopies         int
	tapeBindStrCopies int
	tapeLevels        int
}

// polyCaseRef is one case type a poly field can bind.
type polyCaseRef struct {
	typeIdx uint32
	// descends reports that the case may bind through a case descent. A variant
	// may wait for its discriminator. A kindof case knows its kind at the field,
	// so the current walk binds it unless the type is cold.
	descends bool
}

// polyCaseRefs lists the cases of a poly field, or nil for any other field.
func (b *builder) polyCaseRefs(f *BindField) []polyCaseRef {
	if f.Flags&uint32(TagVariant|TagKindof|TagInlineVariant) == 0 {
		return nil
	}
	pt := &b.polys[f.Flags>>fieldFlagPolyIdxShift]
	var out []polyCaseRef
	for i := range int(pt.CaseCount) {
		// A kindof table leaves the rtype of an unregistered kind nil.
		if pt.CaseRType(i) == nil {
			continue
		}
		ti := uint32(pt.CaseTypeIdx(i))
		out = append(out, polyCaseRef{ti, f.Flags&uint32(TagKindof) == 0 || b.types[ti].flags&bindFlagCold != 0})
	}
	return out
}

// childTypes lists the types a walk of typeIdx reaches without a case descent.
func (b *builder) childTypes(typeIdx uint32) []uint32 {
	t := &b.types[typeIdx]
	switch t.Kind {
	case KindPointer, KindSlice, KindStream, KindArray, KindMap:
		return []uint32{uint32(t.child)}
	case KindStruct:
		out := make([]uint32, t.Struct().FieldCount)
		for i := range out {
			out[i] = uint32(b.fields[uint32(t.child)+uint32(i)].Type)
		}
		return out
	}
	return nil
}

// computeArenaBounds derives how often one parse can write the same token.
// Child and BindField.Type must still be indexes.
//
// Both properties are longest paths over the type graph, computed as fixpoints
// that saturate at the native limit, which is where a recursive type ends up.
func (b *builder) computeArenaBounds() arenaBounds {
	out := arenaBounds{tapeLevels: 1}
	if len(b.polys) == 0 && !b.tapeBindMayAppendStrings() {
		return out
	}
	n := len(b.types)
	// copies[t] counts the copies of one member value of an object that tape
	// walks bind into t. Only an inline variant hands the member on to a
	// further walk, as its case unfolds from the same object.
	copies := make([]int, n)
	// levels[t] counts the merged tapes that can hold the same source bytes
	// while binding t.
	levels := make([]int, n)
	for changed := true; changed; {
		changed = false
		raise := func(v *int, to int) {
			if to = min(to, maxCaseWalks); to > *v {
				*v, changed = to, true
			}
		}
		for i := range b.types {
			t := &b.types[i]
			for _, c := range b.childTypes(uint32(i)) {
				raise(&levels[i], levels[c])
			}
			if t.Kind != KindStruct {
				continue
			}
			if t.flags&bindFlagMayPhase2 != 0 {
				raise(&levels[i], 1)
			}
			for k := range t.Struct().FieldCount {
				f := &b.fields[uint32(t.child)+k]
				if f.Flags&uint32(TagVDisc) != 0 || b.quotedString(f) {
					raise(&copies[i], 1)
				}
				for _, c := range b.polyCaseRefs(f) {
					above := 0
					if c.descends {
						above = 1
					}
					raise(&levels[i], above+levels[c.typeIdx])
					if FieldHasInlineVariant(f) {
						raise(&copies[i], 1+copies[c.typeIdx])
					}
				}
			}
		}
	}

	// The JSON walk binds into the arena in place, so only values a case
	// descent rebinds are copied there. A tape bind copies everywhere.
	taped := make([]bool, n)
	var mark func(uint32)
	mark = func(t uint32) {
		if taped[t] {
			return
		}
		taped[t] = true
		for _, c := range b.childTypes(t) {
			mark(c)
		}
		if b.types[t].Kind == KindStruct {
			for k := range b.types[t].Struct().FieldCount {
				for _, c := range b.polyCaseRefs(&b.fields[uint32(b.types[t].child)+k]) {
					mark(c.typeIdx)
				}
			}
		}
	}
	for i := range b.types {
		if t := &b.types[i]; t.Kind == KindStruct {
			for k := range t.Struct().FieldCount {
				for _, c := range b.polyCaseRefs(&b.fields[uint32(t.child)+k]) {
					if c.descends {
						mark(c.typeIdx)
					}
				}
			}
		}
	}
	for i := range b.types {
		out.tapeBindStrCopies = max(out.tapeBindStrCopies, copies[i])
		out.tapeLevels = max(out.tapeLevels, levels[i])
		inline := b.types[i].Kind == KindStruct && b.typeMeta[i].StructMeta().InlineVariantIdx != 0xFFFF
		if taped[i] || inline {
			out.strCopies = max(out.strCopies, copies[i])
		}
	}
	return out
}
