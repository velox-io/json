package main

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"testing"
	"time"
)

func testConfig(t *testing.T, loads ...workload) config {
	return config{
		duration: 3 * time.Second, interval: 50 * time.Millisecond, workers: 4, seed: 1, workloads: loads,
		heapFloor: 4 << 20, rssFloor: 1 << 40, maxHeap: 1 << 30, profileDir: t.TempDir(),
	}
}

// soakOnce returns the exit code and the last event.
func soakOnce(t *testing.T, cfg config, interrupt <-chan os.Signal) (int, map[string]any) {
	t.Helper()
	var out bytes.Buffer
	code := run(cfg, &out, interrupt)
	lines := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	var last map[string]any
	if err := json.Unmarshal(lines[len(lines)-1], &last); err != nil {
		t.Fatal(err)
	}
	if last["event"] != "summary" {
		t.Fatalf("last event is %v", last)
	}
	return code, last
}

func TestInjectedLeakFailsTheRun(t *testing.T) {
	cfg := testConfig(t, workloads[0])
	cfg.leakBytes = 64 << 10
	code, last := soakOnce(t, cfg, nil)
	if code != 1 || last["status"] != statusGrowth {
		t.Fatalf("exit %d, %v", code, last)
	}
	if _, err := os.Stat(cfg.profileDir + "/end.pprof"); err != nil {
		t.Error(err)
	}
}

func TestHeapLimitStopsTheRun(t *testing.T) {
	cfg := testConfig(t, workloads[0])
	cfg.maxHeap = 1
	if code, last := soakOnce(t, cfg, nil); code != 1 || last["samples"] != 1.0 {
		t.Fatalf("exit %d, %v", code, last)
	}
}

func TestSignalIsNeverAPass(t *testing.T) {
	interrupt := make(chan os.Signal, 1)
	time.AfterFunc(200*time.Millisecond, func() { interrupt <- syscall.SIGTERM })
	if code, last := soakOnce(t, testConfig(t, workloads[0]), interrupt); code != 130 || last["status"] != statusInterrupted {
		t.Fatalf("exit %d, %v", code, last)
	}
}

func TestDamagedRetainedResultFailsTheRun(t *testing.T) {
	load := workload{"damage", 1, func(*rand.Rand) (verify, error) {
		checks := 0
		return func() bool { checks++; return checks == 1 }, nil
	}}
	cfg := testConfig(t, load)
	cfg.workers = 1
	code, last := soakOnce(t, cfg, nil)
	if code != 1 || last["status"] != statusCorruption || !strings.Contains(last["detail"].(string), "retained result changed") {
		t.Fatalf("exit %d, %v", code, last)
	}
}

func TestPanicFailsTheRun(t *testing.T) {
	load := workload{"boom", 1, func(*rand.Rand) (verify, error) { panic("boom") }}
	if code, last := soakOnce(t, testConfig(t, load), nil); code != 1 || last["status"] != statusCorruption {
		t.Fatalf("exit %d, %v", code, last)
	}
}

// Memory that Go does not manage must show up in the judged resident size, and
// released heap must not.
func TestResidentBytesSeesMemoryOutsideTheHeap(t *testing.T) {
	info, _ := debug.ReadBuildInfo()
	for _, kv := range info.Settings {
		if kv.Key == "-race" && kv.Value == "true" {
			t.Skip("the race detector's shadow memory is resident memory outside the heap")
		}
	}
	const size = 128 << 20
	measure := func() int64 {
		debug.FreeOSMemory()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		raw, err := rss()
		if err != nil {
			t.Fatal(err)
		}
		return residentBytes(raw, &m)
	}
	touch := func(b []byte) {
		for i := 0; i < len(b); i += 4096 {
			b[i] = 1
		}
	}
	before := measure()
	touch(make([]byte, size))
	if d := measure() - before; d > size/4 {
		t.Errorf("released heap still counts %d bytes", d)
	}
	mapped, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	before = measure()
	touch(mapped)
	if d := measure() - before; d < size*3/4 {
		t.Errorf("%d mapped bytes raised the resident size by %d", size, d)
	}
	if err := syscall.Munmap(mapped); err != nil {
		t.Fatal(err)
	}
}

func TestTrendStatusTakesTheWorstVerdict(t *testing.T) {
	cases := []struct {
		want     string
		verdicts []string
	}{
		{statusPass, []string{verdictFlat, verdictHighWater}},
		{statusInconclusive, []string{verdictFlat, verdictInconclusive}},
		{statusInsufficient, []string{verdictInconclusive, verdictInsufficient}},
		{statusGrowth, []string{verdictInsufficient, verdictGrowth, verdictFlat}},
	}
	for _, c := range cases {
		trends := map[string]trend{}
		for i, v := range c.verdicts {
			trends[metrics[i]] = trend{Verdict: v}
		}
		if got := trendStatus(trends); got != c.want {
			t.Errorf("%v: got %s, want %s", c.verdicts, got, c.want)
		}
	}
}
