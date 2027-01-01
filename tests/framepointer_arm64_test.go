package tests

// The runtime unwinds by saved frame pointers when it records a stack for the
// execution tracer or the block and mutex profiles. These tests hold the
// native calls to leaving that chain intact on arm64, where a Go caller keeps
// its saved R29 in the word below its SP.

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"runtime"
	"runtime/trace"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/internal/fpcheck"
	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/native/ndec"
)

// fpWalkHook walks the chain from both hook directions.
type fpWalkHook struct{ N int }

func (h *fpWalkHook) UnmarshalJSON([]byte) error { h.N++; return fpcheck.Walk() }

func (h fpWalkHook) MarshalJSON() ([]byte, error) { return []byte("1"), fpcheck.Walk() }

type fpWalkDoc struct {
	A []fpWalkHook
	F float64
}

const fpWalkJSON = `{"A":[1,1,1,1,1,1,1,1],"F":1.5}`

func TestUnmarshalHookFramePointerChain(t *testing.T) {
	if !ndec.Available {
		t.Skip("native ndec blob not mapped")
	}
	decodes := map[string]func(*fpWalkDoc) error{
		"unmarshal": func(d *fpWalkDoc) error { return vjson.Unmarshal([]byte(fpWalkJSON), d) },
		"decoder": func(d *fpWalkDoc) error {
			return vjson.NewDecoder(iotest.OneByteReader(strings.NewReader(fpWalkJSON))).Decode(d)
		},
	}
	for name, decode := range decodes {
		t.Run(name, func(t *testing.T) {
			// What a broken link holds varies with the registers of each run.
			for range 20 {
				var d fpWalkDoc
				if err := decode(&d); err != nil {
					t.Fatal(err)
				}
				if len(d.A) != 8 || d.A[7].N != 1 {
					t.Fatalf("hooks did not run: %+v", d)
				}
			}
		})
	}
}

func TestMarshalHookFramePointerChain(t *testing.T) {
	if !encvm.Available {
		t.Skip("native encvm blob not mapped")
	}
	doc := &fpWalkDoc{A: make([]fpWalkHook, 8), F: 1.5}
	encodes := map[string]func() ([]byte, error){
		"compact": func() ([]byte, error) { return vjson.Marshal(doc) },
		"indent":  func() ([]byte, error) { return vjson.MarshalIndent(doc, "", "  ") },
		"encoder": func() ([]byte, error) {
			var b bytes.Buffer
			err := vjson.NewEncoder(&b).Encode(doc)
			return b.Bytes(), err
		},
	}
	for name, encode := range encodes {
		t.Run(name, func(t *testing.T) {
			out, err := encode()
			if err != nil {
				t.Fatal(err)
			}
			if n := bytes.Count(out, []byte("1")); n != 9 {
				t.Fatalf("unexpected output %s", out)
			}
		})
	}
}

// fpBlockHook blocks in both hook directions, so the tracer and the block
// profiler record a stack that runs through the codec.
type fpBlockHook struct{ N int }

func fpBlock() {
	c := make(chan struct{})
	go func() { time.Sleep(time.Microsecond); close(c) }()
	<-c
}

func (h *fpBlockHook) UnmarshalJSON([]byte) error { fpBlock(); h.N++; return nil }

func (h fpBlockHook) MarshalJSON() ([]byte, error) { fpBlock(); return []byte("1"), nil }

const fpProfileEnv = "VJSON_FRAMEPOINTER_PROFILE"

// TestStackProfilesWithBlockingHooks runs in a child process, because following
// a broken chain is a fatal fault that a test cannot recover from.
func TestStackProfilesWithBlockingHooks(t *testing.T) {
	if !ndec.Available && !encvm.Available {
		t.Skip("no native blob mapped")
	}
	if mode := os.Getenv(fpProfileEnv); mode != "" {
		runStackProfile(t, mode)
		return
	}
	for _, mode := range []string{"trace", "block"} {
		t.Run(mode, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestStackProfilesWithBlockingHooks$", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), fpProfileEnv+"="+mode)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%.4000s", err, out)
			}
		})
	}
}

func runStackProfile(t *testing.T, mode string) {
	switch mode {
	case "trace":
		if err := trace.Start(io.Discard); err != nil {
			t.Fatal(err)
		}
		defer trace.Stop()
	case "block":
		runtime.SetBlockProfileRate(1)
		defer runtime.SetBlockProfileRate(0)
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	type doc struct {
		A []fpBlockHook
		F float64
	}
	src := []byte(`{"A":[1` + strings.Repeat(",1", 499) + `],"F":1.5}`)
	for range 4 {
		var d doc
		if err := vjson.Unmarshal(src, &d); err != nil {
			t.Fatal(err)
		}
		if err := vjson.NewDecoder(bytes.NewReader(src)).Decode(&d); err != nil {
			t.Fatal(err)
		}
		if _, err := vjson.Marshal(&d); err != nil {
			t.Fatal(err)
		}
		if _, err := vjson.MarshalIndent(&d, "", "  "); err != nil {
			t.Fatal(err)
		}
	}
}
