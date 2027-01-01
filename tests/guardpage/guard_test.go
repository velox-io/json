//go:build darwin || linux

// Package guardpage runs the shipped native blobs over buffers that end, or
// start, exactly at an inaccessible page, so one byte read or written outside
// a documented bound faults instead of passing silently.
//
// A fault inside the blob is a runtime throw that no recover sees, and
// debug.SetPanicOnFault does not change that: the faulting PC has no Go
// function. Every sweep therefore runs in a child process that records the
// case it is about to run in a shared file mapping. When the child dies the
// parent reports that case with the fault line, then resumes after it.
package guardpage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

const (
	envSweep = "GUARDPAGE_SWEEP"
	envLog   = "GUARDPAGE_LOG"
	envFrom  = "GUARDPAGE_FROM"

	logSize = 1 << 16
	// maxFaults bounds how many faulting cases one sweep reports.
	maxFaults = 5
)

var pageSize = syscall.Getpagesize()

// region is accessible memory with an inaccessible page on each side.
type region struct{ mem []byte }

func newRegion(size int) *region {
	n := (size + pageSize - 1) / pageSize * pageSize
	all, err := syscall.Mmap(-1, 0, n+2*pageSize,
		syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		panic(fmt.Sprintf("mmap: %v", err))
	}
	for _, guard := range [][]byte{all[:pageSize], all[pageSize+n:]} {
		if err := syscall.Mprotect(guard, syscall.PROT_NONE); err != nil {
			panic(fmt.Sprintf("mprotect: %v", err))
		}
	}
	return &region{mem: all[pageSize : pageSize+n : pageSize+n]}
}

// tail returns the n bytes that end slack bytes before the upper guard.
func (r *region) tail(n, slack int) []byte {
	end := len(r.mem) - slack
	return r.mem[end-n : end : end]
}

// head returns the n bytes that start offset bytes after the lower guard.
func (r *region) head(n, offset int) []byte {
	return r.mem[offset : offset+n : offset+n]
}

// upperGuard is the address of the first inaccessible byte above r.
func (r *region) upperGuard() uintptr {
	return uintptr(unsafe.Pointer(unsafe.SliceData(r.mem))) + uintptr(len(r.mem))
}

// words views the last n T values before the upper guard.
func words[T any](r *region, n int) []T {
	var zero T
	b := r.tail(max(n, 1)*int(unsafe.Sizeof(zero)), 0)
	return unsafe.Slice((*T)(unsafe.Pointer(unsafe.SliceData(b))), n)
}

// cases numbers and records the cases of one sweep in the child.
type cases struct {
	log  []byte
	n    uint64
	from uint64
}

// run records the case, then calls f. Cases before the resume point are
// counted and skipped.
func (c *cases) run(input []byte, f func(), label ...string) {
	i := c.n
	c.n++
	if i < c.from {
		return
	}
	text := c.log[32:]
	n := 0
	for _, part := range label {
		n += copy(text[n:], part)
		n += copy(text[n:], " ")
	}
	binary.LittleEndian.PutUint64(c.log[8:], uint64(n))
	binary.LittleEndian.PutUint64(c.log[16:], uint64(copy(text[n:], input)))
	binary.LittleEndian.PutUint64(c.log[0:], i+1)
	f()
}

type crash struct {
	index  uint64 // ordinal of the case that was running
	anchor uintptr
	label  string
	input  []byte
	stderr string
}

var (
	faultLine = regexp.MustCompile(`(?m)^(\[signal .*|fatal error: .*|panic: .*)$`)
	faultPC   = regexp.MustCompile(`(?m)^\[signal .* addr=(0x[0-9a-f]+) pc=(0x[0-9a-f]+)\]$`)
)

func (c *crash) String() string {
	in := c.input
	if len(in) > 200 {
		in = append(append(append([]byte{}, in[:100]...), "..."...), in[len(in)-100:]...)
	}
	return fmt.Sprintf("case %d: %s\ninput (%d bytes): %q\n%s", c.index, c.label, len(c.input), in,
		strings.Join(faultLine.FindAllString(c.stderr, 4), "\n"))
}

// fault returns the faulting address and the Go function that faulted. An
// empty name means the PC is outside Go code, which here is the mapped blob.
func (c *crash) fault() (addr uint64, goFunc string, ok bool) {
	m := faultPC.FindStringSubmatch(c.stderr)
	if m == nil {
		return 0, "", false
	}
	addr, _ = strconv.ParseUint(m[1], 0, 64)
	pc, _ := strconv.ParseUint(m[2], 0, 64)
	// Parent and child run one executable at different load addresses.
	if f := runtime.FuncForPC(uintptr(pc) - c.anchor + anchor()); f != nil {
		goFunc = f.Name()
	}
	return addr, goFunc, true
}

func (c *crash) inNative() bool {
	_, goFunc, ok := c.fault()
	return ok && goFunc == ""
}

// anchor is a code address that locates the executable in this process.
func anchor() uintptr { return reflect.ValueOf(newRegion).Pointer() }

// spawn runs one sweep in a child from the given case on. It returns nil when
// the sweep finishes.
func spawn(t *testing.T, sweep string, from uint64) *crash {
	t.Helper()
	path := filepath.Join(t.TempDir(), "case")
	if err := os.WriteFile(path, make([]byte, logSize), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestSweepChild$", "-test.count=1", "-test.timeout=20m")
	cmd.Env = append(os.Environ(), envSweep+"="+sweep, envLog+"="+path,
		envFrom+"="+strconv.FormatUint(from, 10), "GOTRACEBACK=single",
		"GODEBUG=gcshrinkstackoff=1")
	var stderr, stdout bytes.Buffer
	cmd.Stderr, cmd.Stdout = &stderr, &stdout
	runErr := cmd.Run()
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	started := binary.LittleEndian.Uint64(log[0:])
	if runErr == nil {
		if started == 0 {
			t.Fatalf("sweep %s ran no case:\n%s", sweep, stdout.String())
		}
		t.Logf("%s: %d cases", sweep, started)
		return nil
	}
	if started == 0 {
		t.Fatalf("sweep %s failed before its first case: %v\n%s%s", sweep, runErr, stdout.String(), stderr.String())
	}
	ln, in := binary.LittleEndian.Uint64(log[8:]), binary.LittleEndian.Uint64(log[16:])
	return &crash{
		index:  started - 1,
		anchor: uintptr(binary.LittleEndian.Uint64(log[24:])),
		label:  string(log[32 : 32+ln]),
		input:  log[32+ln : 32+ln+in],
		stderr: stderr.String() + stdout.String(),
	}
}

// sweep runs every case of the named sweep and fails for each one that dies.
func sweep(t *testing.T, name string) {
	t.Helper()
	t.Parallel()
	var from uint64
	for range maxFaults {
		c := spawn(t, name, from)
		if c == nil {
			return
		}
		t.Errorf("%s", c)
		from = c.index + 1
	}
	t.Errorf("stopped after %d failing cases", maxFaults)
}

// TestSweepChild is the child side of spawn; it does nothing on its own.
func TestSweepChild(t *testing.T) {
	name := os.Getenv(envSweep)
	if name == "" {
		t.Skip("runs only as the child of another test")
	}
	f, err := os.OpenFile(os.Getenv(envLog), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	log, err := syscall.Mmap(int(f.Fd()), 0, logSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	from, err := strconv.ParseUint(os.Getenv(envFrom), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := sweeps[name]
	if !ok {
		t.Fatalf("no sweep %q", name)
	}
	binary.LittleEndian.PutUint64(log[24:], uint64(anchor()))
	growStack()
	body(&cases{log: log, from: from})
}

// growStack leaves the goroutine a large stack. The runtime reports a fault
// on the faulting goroutine's stack; if that report has to grow the stack it
// dies on the blob's frame before it prints the fault address.
//
//go:noinline
func growStack() {
	var pad [64 << 10]byte // larger locals move to the heap
	runtime.KeepAlive(&pad)
}
