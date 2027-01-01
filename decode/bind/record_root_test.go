package bind

import (
	"encoding/json"
	"runtime"
	"testing"
	"weak"
)

// A deferred record names its target from noscan memory. The document or an
// earlier hook may drop the destination's only edge to that target before the
// record drains, so the drive itself has to keep it alive.

type rootedInner struct {
	Raw json.RawMessage
	Pad [13]*int
}

type rootedDoc struct {
	H rootedHook
	P *rootedInner
	A [2]*rootedInner
	S []rootedInner
}

// rootedHook collects while later records are pending and notes whether the
// target survived.
type rootedHook struct{}

var rootedProbe struct {
	target weak.Pointer[rootedInner]
	before func()
	ran    bool
	freed  bool
}

func (*rootedHook) UnmarshalJSON([]byte) error {
	if rootedProbe.before != nil {
		rootedProbe.before()
	}
	runtime.GC()
	runtime.GC()
	rootedProbe.ran = true
	rootedProbe.freed = rootedProbe.target.Value() == nil
	return nil
}

func TestPendingRecordTargetStaysAlive(t *testing.T) {
	fresh := func() *rootedInner { return &rootedInner{Raw: json.RawMessage("old")} }
	for _, tc := range []struct {
		name string
		doc  string
		dst  func() (*rootedDoc, *rootedInner)
		hook func(v *rootedDoc) // runs inside the first hook
	}{
		{"null drops the pointer", `{"H":1,"P":{"Raw":[1,2,3]},"P":null}`, func() (*rootedDoc, *rootedInner) {
			in := fresh()
			return &rootedDoc{P: in}, in
		}, nil},
		{"array tail drops the pointer", `{"H":1,"A":[{"Raw":[1,2,3]}],"A":[]}`, func() (*rootedDoc, *rootedInner) {
			in := fresh()
			return &rootedDoc{A: [2]*rootedInner{in}}, in
		}, nil},
		{"null drops the slice", `{"H":1,"S":[{"Raw":[1,2,3]}],"S":null}`, func() (*rootedDoc, *rootedInner) {
			s := make([]rootedInner, 1)
			return &rootedDoc{S: s}, &s[0]
		}, nil},
		{"hook drops the pointer", `{"H":1,"P":{"Raw":[1,2,3]}}`, func() (*rootedDoc, *rootedInner) {
			in := fresh()
			return &rootedDoc{P: in}, in
		}, func(v *rootedDoc) { v.P = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Without the root the drain writes into freed memory.
			inCrashProbe(t, func() {
				p, err := NewParser[rootedDoc]()
				if err != nil {
					t.Fatal(err)
				}
				rootedProbe.ran = false
				v := func() *rootedDoc {
					v, in := tc.dst()
					rootedProbe.target = weak.Make(in)
					return v
				}()
				rootedProbe.before = nil
				if tc.hook != nil {
					rootedProbe.before = func() { tc.hook(v) }
				}
				if err := p.Unmarshal([]byte(tc.doc), v); err != nil {
					t.Fatal(err)
				}
				if !rootedProbe.ran {
					t.Fatal("the hook did not run")
				}
				if rootedProbe.freed {
					t.Error("the target of a pending record was collected")
				}
				// The drive must let go again, or a pooled Parser pins it.
				if !collectable(func() bool { return rootedProbe.target.Value() == nil }) {
					t.Error("the Parser still roots the target after the drive")
				}
			})
		})
	}
}

type failingRootHook struct{ rootedInner }

func (*failingRootHook) UnmarshalJSON([]byte) error { panic("hook") }

// Exits that skip the drain, or leave it by a panic, release the roots too.
func TestAbandonedRecordsReleaseTargets(t *testing.T) {
	type doc struct {
		P *rootedInner
		F *failingRootHook
		N int
	}
	for _, tc := range []struct{ name, in string }{
		{"syntax error", `{"P":{"Raw":[1]},"N":}`},
		{"hook panic", `{"F":1,"P":{"Raw":[1]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewParser[doc]()
			if err != nil {
				t.Fatal(err)
			}
			gone := func() func() bool {
				v := &doc{P: new(rootedInner)}
				defer func() { _ = recover() }()
				g := weakGone(v.P)
				rootedProbe.target = weak.Make(v.P)
				if err := p.Unmarshal([]byte(tc.in), v); err == nil {
					t.Error("want a failure")
				}
				return g
			}()
			if gone == nil { // the panic skipped the return
				gone = func() bool { return rootedProbe.target.Value() == nil }
			}
			if !collectable(gone) {
				t.Error("the Parser still roots an abandoned target")
			}
			runtime.KeepAlive(p)
		})
	}
}
