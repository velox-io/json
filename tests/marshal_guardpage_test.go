//go:build !windows

package tests

import (
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"unsafe"

	vjson "github.com/velox-io/json"
)

// The native encoder reads caller bytes with 16 and 32 byte loads. Each input
// here ends at an unmapped page, so a load past its last byte faults. A fault
// in native code kills the process, hence the child.
func TestMarshalReadsNothingPastInput_GuardPage(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, in []byte)
	}{
		{"bytes", func(t *testing.T, in []byte) { marshalMatchesStdlib(t, struct{ B []byte }{in}) }},
		{"string", func(t *testing.T, in []byte) {
			marshalMatchesStdlib(t, struct{ S string }{unsafe.String(&in[0], len(in))})
		}},
		{"raw", func(t *testing.T, in []byte) {
			for i := range in {
				in[i] = '7'
			}
			marshalMatchesStdlib(t, struct{ R json.RawMessage }{in})
		}},
		{"number", func(t *testing.T, in []byte) {
			for i := range in {
				in[i] = '7'
			}
			marshalMatchesStdlib(t, struct{ N json.Number }{json.Number(unsafe.String(&in[0], len(in)))})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if os.Getenv("VJ_CRASH_PROBE") == t.Name() {
				for n := 1; n <= 200; n++ {
					in := make([]byte, n)
					for i := range in {
						in[i] = 'a' + byte(i*7%26)
					}
					guarded, cleanup := allocAtPageEnd(in)
					tc.run(t, guarded)
					cleanup()
				}
				return
			}
			cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=60s")
			cmd.Env = append(os.Environ(), "VJ_CRASH_PROBE="+t.Name())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("child process: %v\n%.900s", err, out)
			}
		})
	}
}

func marshalMatchesStdlib[T any](t *testing.T, v T) {
	t.Helper()
	got, err := vjson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("got %s\nwant %s", got, want)
	}
}
