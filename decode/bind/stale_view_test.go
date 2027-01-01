package bind

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"unsafe"

	"github.com/velox-io/json/native/ndec"
	"github.com/velox-io/json/value"
	"github.com/velox-io/json/vbind"
)

// The machine block is noscan memory, but Go stores into its pointer fields
// still run write barriers, which read the old value. A view may therefore
// outlive a drive only while a Go root holds the backing it names.

type staleViewHost struct {
	Kind string `json:"kind"`
	Case any    `json:",embed" vjson:"variant=kind"`
}

type staleViewCase struct {
	A []int `json:"a"`
}

func init() {
	vbind.DefineVariantCases[staleViewHost, struct {
		_ staleViewCase `case:"c"`
	}]()
}

type staleViewValue struct {
	V value.Value
	Z []int
}

// inCrashProbe runs body in a child process, so a fault or a runtime throw
// fails one test instead of ending the package run.
func inCrashProbe(t *testing.T, body func()) {
	t.Helper()
	if os.Getenv("VJ_CRASH_PROBE") == t.Name() {
		body()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=60s")
	cmd.Env = append(os.Environ(), "VJ_CRASH_PROBE="+t.Name())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("child process: %v\n%.1500s", err, out)
	}
}

// viewsRooted reports the first machine view that names memory the Parser no
// longer roots.
func viewsRooted(t *testing.T, p *Parser) {
	t.Helper()
	m := machineOf(p)
	if m.Alloc.ValueTape != nil {
		t.Error("ValueTape outlives the drive")
	}
	base := uintptr(unsafe.Pointer(unsafe.SliceData(p.structural)))
	for i, c := range m.CursorPair() {
		if c != nil && uintptr(c)-base > uintptr(cap(p.structural))*4 {
			t.Errorf("cursor[%d] outlives the drive and is no structural cursor", i)
		}
	}
}

func TestDriveLeavesNoTapeViews(t *testing.T) {
	needNativeBinder(t)
	mismatch := []byte(`{"kind":"c","a":[1,"x"]}`)
	val := []byte(`{"V":[1,2,3],"Z":[1]}`)

	drives := []struct {
		name string
		run  func(p *Parser, in []byte, dst any) error
	}{
		{"contiguous", func(p *Parser, in []byte, dst any) error { return p.Unmarshal(in, dst) }},
		{"feed", func(p *Parser, in []byte, dst any) error { return p.UnmarshalFeed(bytes.NewReader(in), dst) }},
	}
	for _, d := range drives {
		t.Run(d.name+"/value", func(t *testing.T) {
			p, _ := NewParser[staleViewValue]()
			if err := d.run(p, val, &staleViewValue{}); err != nil {
				t.Fatal(err)
			}
			viewsRooted(t, p)
		})
		t.Run(d.name+"/phase2 error", func(t *testing.T) {
			p, _ := NewParser[staleViewHost]()
			if err := d.run(p, mismatch, &staleViewHost{}); err == nil {
				t.Fatal("want a type mismatch")
			}
			viewsRooted(t, p)
		})
	}
	t.Run("decoder/value", func(t *testing.T) {
		d := NewDecoder(bytes.NewReader(append(val, val...)))
		for range 2 {
			if err := d.Decode(&staleViewValue{}); err != nil {
				t.Fatal(err)
			}
			viewsRooted(t, d.parser)
		}
	})
	t.Run("decoder/phase2 error", func(t *testing.T) {
		d := NewDecoder(bytes.NewReader(mismatch))
		if err := d.Decode(&staleViewHost{}); err == nil {
			t.Fatal("want a type mismatch")
		}
		viewsRooted(t, d.parser)
	})
}

// A mismatch inside an inline case aborts the walk on the merged tape. The
// words there are no window offsets, so the next Decode must not resume from
// them.
func TestDecoderDoesNotResumeFromTapeCursor(t *testing.T) {
	inCrashProbe(t, func() {
		in := `{"kind":"c","a":["x",4294967295,4294967295,4294967295]}` + "\n" + `{"kind":"c","a":[5]}`
		d := NewDecoder(strings.NewReader(in))
		var v staleViewHost
		err := d.Decode(&v)
		if err == nil {
			t.Fatal("want a type mismatch")
		}
		if again := d.Decode(&v); useGoCore() {
			return // The Go engine binds whole values, so it knows the boundary.
		} else if again == nil || again.Error() != err.Error() {
			t.Errorf("second Decode: %v, want the sticky %v", again, err)
		}
		if d.More() {
			t.Error("More after a sticky error")
		}
	})
}

// Input whose every byte is a structural fills the index buffer as far as a
// scan can. The cursor must still read as structural at each value and at the
// end, or the Decoder would drop a live window and lose its position.
func TestDecoderKeepsWindowOnDenseStructurals(t *testing.T) {
	needNativeBinder(t)
	for _, tc := range []struct{ values, chunk, window int }{
		{1, 1 << 20, 0},
		{500, 1 << 20, 0},     // one window holds everything
		{500, 7, 0},           // many small mounts over one buffer
		{3000, 1 << 20, 64},   // windows that fill up exactly
		{3000, 1 << 20, 4096}, // the index buffer regrows between values
	} {
		in := bytes.Repeat([]byte("[[]]"), tc.values)
		d := NewDecoder(&chunkReader{data: in, chunk: tc.chunk}, WithBufferSize(tc.window))
		for i := range tc.values {
			var v [][]int
			if err := d.Decode(&v); err != nil {
				t.Fatalf("%+v: value %d: %v", tc, i, err)
			}
			if len(v) != 1 || v[0] == nil {
				t.Fatalf("%+v: value %d = %v", tc, i, v)
			}
			p, m := d.parser, machineOf(d.parser)
			if d.fs.liveFor != m || m.HasTapeCursor(p.structural) {
				t.Fatalf("%+v: value %d dropped the live window", tc, i)
			}
			at := (uintptr(m.CursorPair()[0]) - uintptr(unsafe.Pointer(&p.structural[0]))) / 4
			if spare := uintptr(cap(p.structural)) - at; spare < 64 {
				t.Fatalf("%+v: value %d: cursor %d slots below the capacity", tc, i, spare)
			}
		}
		if err := d.Decode(new([][]int)); err != io.EOF {
			t.Fatalf("%+v: after the last value: %v", tc, err)
		}
	}
}

// With an error skipper the Decoder recovers from the same mismatch at the
// next line.
func TestDecoderSkipsPastPhase2Error(t *testing.T) {
	in := `{"kind":"c","a":["x",4294967295,4294967295]}` + "\n" + `{"kind":"c","a":[5]}` + "\n"
	d := NewDecoder(&chunkReader{data: []byte(in), chunk: 5}, WithSkipErrors(func(error) bool { return true }))
	var v staleViewHost
	if err := d.Decode(&v); err == nil {
		t.Fatal("want a type mismatch")
	}
	if !useGoCore() {
		viewsRooted(t, d.parser)
		if machineOf(d.parser).Ctx.Src != nil {
			t.Error("the machine keeps a view of a window the Decoder unmounted")
		}
	}
	v = staleViewHost{}
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	if c, ok := v.Case.(staleViewCase); !ok || len(c.A) != 1 || c.A[0] != 5 {
		t.Errorf("got %+v", v)
	}
}

// Growing the tape arena at a window edge retires the backing ValueTape names.
// Inside a stream scope the next batch boundary releases that backing, so the
// view must go with it.
func TestFeedTapeGrowthDropsValueTape(t *testing.T) {
	needNativeBinder(t)
	p, _ := NewParser[staleViewValue]()
	m := machineOf(p)
	p.alloc.TapeArena = make([]uint64, 8)
	m.Alloc.TapeArena = unsafe.SliceData(p.alloc.TapeArena)
	m.Alloc.ValueTape = unsafe.SliceData(p.alloc.TapeArena)
	f := &feedState{r: strings.NewReader(`{"V":1}`), win: make([]byte, 64+ndec.BindScanPad)}
	p.feed = f
	if err := f.fill(); err != nil {
		t.Fatal(err)
	}
	if err := f.mountWindow(p, m); err != nil {
		t.Fatal(err)
	}
	if cap(p.alloc.TapeArena) == 8 {
		t.Fatal("the mount did not grow the tape arena")
	}
	if m.Alloc.ValueTape != nil {
		t.Error("ValueTape still names the retired tape arena")
	}
	runtime.KeepAlive(f)
}
