//go:build !race

// The race detector keeps several bytes for each byte of stack, which at this
// depth takes gigabytes.

package vcopy

import (
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
)

// Nesting to the limit must fit half the runtime's stack limit, and more must
// be an error. A child process runs it: an overflow cannot be recovered.
func TestDeepCopy_DepthLimit(t *testing.T) {
	if os.Getenv("VCOPY_DEPTH") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDeepCopy_DepthLimit$")
		cmd.Env = append(os.Environ(), "VCOPY_DEPTH=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out[:min(len(out), 2000)])
		}
		return
	}
	debug.SetMaxStack(600 << 20) // stacks grow by doubling
	for name, wrap := range map[string]func(any) any{
		"slice":  func(v any) any { return []any{v} },
		"map":    func(v any) any { return map[string]any{"k": v} },
		"struct": func(v any) any { return anyBox{v} },
		"ptr":    func(v any) any { return &v },
		"array":  func(v any) any { return [2]any{nil, v} },
	} {
		var v any
		for range maxDepth / 4 {
			v = wrap(v)
		}
		if _, err := DeepCopy(v); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		for range maxDepth {
			v = wrap(v)
		}
		if _, err := DeepCopy(v); err == nil || !strings.Contains(err.Error(), "nesting depth exceeds limit") {
			t.Errorf("%s: got error %v", name, err)
		}
		v = nil
		runtime.GC()
	}
}
