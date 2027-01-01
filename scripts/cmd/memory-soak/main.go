// Command memory-soak runs a mixed Velox workload for minutes to days and
// fails when memory keeps growing or a decoded result changes. See README.md.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/velox-io/json/native/encvm"
	"github.com/velox-io/json/native/ndec"
)

const (
	batchOps    = 100  // operations per injected leak
	retainEvery = 1000 // one result in this many is kept and verified later
	retainSlots = 16   // kept results per worker, a fixed number
	// stallLimit is far beyond any batch: a worker that takes longer hangs.
	stallLimit = 2 * time.Minute
)

type config struct {
	duration, interval time.Duration
	workers            int
	seed               uint64
	workloads          []workload
	heapFloor          float64
	rssFloor           float64
	maxHeap            uint64
	leakBytes          int
	profileDir         string
}

const (
	statusPass         = "pass"
	statusInsufficient = "insufficient_samples"
	statusInconclusive = "inconclusive"
	statusGrowth       = "growth"
	statusCorruption   = "corruption"
	statusStalled      = "stalled"
	statusInterrupted  = "interrupted"
)

// Exit code 2 is also what usage errors and Go runtime crashes return.
var exitCodes = map[string]int{
	statusPass: 0, statusGrowth: 1, statusCorruption: 1, statusStalled: 2,
	statusInsufficient: 3, statusInconclusive: 3, statusInterrupted: 130,
}

func main() {
	var cfg config
	flag.DurationVar(&cfg.duration, "duration", 5*time.Minute, "how long to run")
	flag.DurationVar(&cfg.interval, "interval", 0, "time between samples (default duration/360, at least 5s)")
	flag.IntVar(&cfg.workers, "workers", 32, "concurrent goroutines")
	flag.Uint64Var(&cfg.seed, "seed", 1, "workload seed")
	flag.StringVar(&cfg.profileDir, "profiles", "", "directory for heap profiles (default: a new temporary directory)")
	flag.IntVar(&cfg.leakBytes, "inject-leak-bytes", 0, fmt.Sprintf("leak this many bytes per batch of %d operations, to prove that detection works", batchOps))
	procs := flag.Int("procs", 0, "GOMAXPROCS (default: leave unchanged)")
	heapFloor := flag.Float64("heap-floor-mib", 4, "smallest sustained heap rise reported as growth")
	rssFloor := flag.Float64("rss-floor-mib", 32, "smallest sustained rise of resident memory reported as growth")
	maxHeap := flag.Uint64("max-heap-mib", 4096, "stop at once when the live heap exceeds this")
	only := flag.String("only", "", "comma separated workloads to run (default all: "+workloadNames()+")")
	flag.Parse()

	cfg.heapFloor, cfg.rssFloor, cfg.maxHeap = *heapFloor*(1<<20), *rssFloor*(1<<20), *maxHeap<<20
	if cfg.interval == 0 {
		cfg.interval = max(5*time.Second, cfg.duration/360)
	}
	usage := func(err error) {
		fmt.Fprintln(os.Stderr, "memory-soak:", err)
		os.Exit(2)
	}
	var err error
	if cfg.workloads, err = selectWorkloads(*only); err != nil {
		usage(err)
	}
	if cfg.interval < 0 || cfg.duration/cfg.interval < minPoints+minPoints/4 {
		usage(fmt.Errorf("duration must cover at least %d intervals", minPoints+minPoints/4))
	}
	if cfg.workers < 1 || cfg.leakBytes < 0 || cfg.heapFloor <= 0 || cfg.rssFloor <= 0 || *procs < 0 {
		usage(errors.New("workers and floors must be positive, procs and inject-leak-bytes not negative"))
	}
	if cfg.profileDir == "" {
		cfg.profileDir, err = os.MkdirTemp("", "memory-soak-")
	} else {
		err = os.MkdirAll(cfg.profileDir, 0o755)
	}
	if err != nil {
		usage(err)
	}
	if *procs > 0 {
		runtime.GOMAXPROCS(*procs)
	}
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt, syscall.SIGTERM)
	code := run(cfg, os.Stdout, interrupt)
	if code == exitCodes[statusStalled] {
		// The runtime prints every goroutine and exits with 2. A profile would
		// have to stop the world, which a worker stuck in native code prevents.
		signal.Reset(syscall.SIGQUIT)
		_ = syscall.Kill(os.Getpid(), syscall.SIGQUIT)
		time.Sleep(10 * time.Second)
	}
	os.Exit(code)
}

func workloadNames() string {
	names := make([]string, len(workloads))
	for i, w := range workloads {
		names[i] = w.name
	}
	return strings.Join(names, ",")
}

func selectWorkloads(only string) ([]workload, error) {
	if only == "" {
		return workloads, nil
	}
	var picked []workload
next:
	for _, name := range strings.Split(only, ",") {
		for _, w := range workloads {
			if w.name == name {
				picked = append(picked, w)
				continue next
			}
		}
		return nil, fmt.Errorf("unknown workload %q, have %s", name, workloadNames())
	}
	return picked, nil
}

type kept struct {
	check verify
	name  string
	op    uint64
}

// worker keeps its state across the pauses for sampling. Its operation n runs
// on the random stream (seed, id<<48|n), so a failure names what to replay.
type worker struct {
	id   uint64
	ops  uint64
	kept uint64 // thousands of operations already represented in held
	pcg  rand.PCG
	held [retainSlots]kept
}

type leakNode struct {
	next *leakNode
	data []byte
}

type soak struct {
	cfg     config
	workers []worker
	weights int
	stop    atomic.Bool

	mu      sync.Mutex
	failure string // the first one; it ends the run
	leaked  *leakNode
}

func (s *soak) fail(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failure == "" {
		s.failure = fmt.Sprintf(format, args...)
	}
	s.stop.Store(true)
}

func (s *soak) pick(n int) workload {
	for _, w := range s.cfg.workloads {
		if n -= w.weight; n < 0 {
			return w
		}
	}
	panic("weights do not add up")
}

func (s *soak) work(w *worker) {
	current := ""
	defer func() {
		if v := recover(); v != nil {
			s.fail("%s: worker %d op %d: panic: %v\n%s", current, w.id, w.ops, v, debug.Stack())
		}
	}()
	r := rand.New(&w.pcg) //nolint:gosec // the workload must be reproducible
	for !s.stop.Load() {
		w.ops++
		w.pcg.Seed(s.cfg.seed, w.id<<48|w.ops)
		load := s.pick(r.IntN(s.weights))
		current = load.name
		check, err := load.run(r)
		if err != nil {
			s.fail("%s: worker %d op %d: %v", load.name, w.id, w.ops, err)
			return
		}
		if check != nil && !check() {
			s.fail("%s: worker %d op %d: result differs right after the call", load.name, w.id, w.ops)
			return
		}
		// Some operations have no result, so take the next one that has.
		if check != nil && w.ops/retainEvery != w.kept {
			w.kept = w.ops / retainEvery
			slot := &w.held[w.kept%retainSlots]
			if !s.verifyKept(w, slot) {
				return
			}
			*slot = kept{check, load.name, w.ops}
		}
		if n := s.cfg.leakBytes; n > 0 && w.ops%batchOps == 0 {
			s.mu.Lock()
			s.leaked = &leakNode{s.leaked, make([]byte, n)}
			s.mu.Unlock()
		}
	}
}

func (s *soak) verifyKept(w *worker, k *kept) bool {
	if k.check == nil || k.check() {
		return true
	}
	s.fail("%s: worker %d op %d: retained result changed by op %d", k.name, w.id, k.op, w.ops)
	return false
}

// runFor lets all workers run for d, or until a failure or a signal. All
// workers have returned when it returns true.
func (s *soak) runFor(d time.Duration, interrupt <-chan os.Signal) (quiescent, interrupted bool) {
	s.stop.Store(false)
	var wg sync.WaitGroup
	for i := range s.workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.work(&s.workers[i])
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-done: // only a failure ends the workers early
	case <-interrupt:
		interrupted = true
		signal.Reset(os.Interrupt, syscall.SIGTERM) // a second signal kills
	}
	s.stop.Store(true)
	select {
	case <-done:
		return true, interrupted
	case <-time.After(stallLimit):
		return false, interrupted
	}
}

// metrics are the judged series, in report order.
var metrics = []string{"heap_alloc_bytes", "heap_objects", "heap_inuse_bytes", "resident_bytes", "goroutines"}

func (c config) floor(metric string) float64 {
	switch metric {
	case "heap_objects":
		return c.heapFloor / 64 // the byte floor in small objects
	case "heap_inuse_bytes":
		return 2 * c.heapFloor // whole spans are coarser than objects
	case "resident_bytes":
		return c.rssFloor
	case "goroutines":
		return 4
	}
	return c.heapFloor
}

func judgeAll(cfg config, history map[string]*series) map[string]trend {
	trends := map[string]trend{}
	for _, name := range metrics {
		trends[name] = history[name].judge(cfg.floor(name))
	}
	return trends
}

// trendStatus reduces the verdicts to the worst one.
func trendStatus(trends map[string]trend) string {
	status := statusPass
	for _, t := range trends {
		switch t.Verdict {
		case verdictGrowth:
			return statusGrowth
		case verdictInsufficient:
			status = statusInsufficient
		case verdictInconclusive:
			if status == statusPass {
				status = statusInconclusive
			}
		}
	}
	return status
}

func run(cfg config, w io.Writer, interrupt <-chan os.Signal) int {
	out := json.NewEncoder(w)
	emit := func(event map[string]any) {
		event["utc"] = time.Now().UTC()
		if err := out.Encode(event); err != nil {
			panic(err)
		}
	}
	s := &soak{cfg: cfg, workers: make([]worker, cfg.workers)}
	for i := range s.workers {
		s.workers[i].id = uint64(i)
	}
	names := []string{}
	for _, l := range cfg.workloads {
		s.weights += l.weight
		names = append(names, l.name)
	}
	history := map[string]*series{}
	for _, name := range metrics {
		history[name] = newSeries()
	}
	start := time.Now()
	emit(map[string]any{
		"event": "start", "pid": os.Getpid(), "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"revision": revision(), "native_decoder": ndec.Available, "native_encoder": encvm.Available,
		"gomaxprocs": runtime.GOMAXPROCS(0), "memory_limit_bytes": debug.SetMemoryLimit(-1),
		"duration_seconds": cfg.duration.Seconds(), "interval_seconds": cfg.interval.Seconds(),
		"workers": cfg.workers, "seed": cfg.seed, "workloads": names, "profiles": cfg.profileDir,
		"heap_floor_bytes": cfg.heapFloor, "rss_floor_bytes": cfg.rssFloor, "inject_leak_bytes": cfg.leakBytes,
	})

	var lastGC uint32
	var ops uint64
	sample := func() error {
		// The kept results must survive a collection. Then drop them: a small
		// result can pin a large arena, so what they hold varies far more than
		// the leaks this looks for.
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		withKept := m.HeapAlloc
		for i := range s.workers {
			w := &s.workers[i]
			for j := range w.held {
				s.verifyKept(w, &w.held[j])
				w.held[j] = kept{}
			}
		}
		// Two cycles empty sync.Pool. FreeOSMemory runs the second one and
		// returns free pages, so RSS excludes memory the runtime merely keeps.
		runtime.GC()
		debug.FreeOSMemory()
		runtime.ReadMemStats(&m)
		goroutines := runtime.NumGoroutine()
		rawRSS, err := rss()
		if err != nil {
			return err
		}
		resident := residentBytes(rawRSS, &m)
		ops = 0
		for i := range s.workers {
			ops += s.workers[i].ops
		}
		for name, v := range map[string]float64{
			"heap_alloc_bytes": float64(m.HeapAlloc), "heap_objects": float64(m.HeapObjects),
			"heap_inuse_bytes": float64(m.HeapInuse), "resident_bytes": float64(resident), "goroutines": float64(goroutines),
		} {
			history[name].add(float64(ops), v)
		}
		var maxPause uint64
		for i := lastGC; i < m.NumGC; i++ {
			maxPause = max(maxPause, m.PauseNs[i%uint32(len(m.PauseNs))])
		}
		trends := judgeAll(cfg, history)
		verdicts := map[string]string{}
		for name, t := range trends {
			verdicts[name] = t.Verdict
		}
		emit(map[string]any{
			"event": "sample", "elapsed_seconds": time.Since(start).Seconds(), "sample": history["resident_bytes"].samples, "ops": ops,
			"heap_alloc_bytes": m.HeapAlloc, "heap_objects": m.HeapObjects, "heap_inuse_bytes": m.HeapInuse,
			"heap_alloc_with_retained_bytes": withKept, "heap_released_bytes": m.HeapReleased, "go_sys_bytes": m.Sys,
			"goroutines": goroutines, "rss_bytes": rawRSS, "resident_bytes": resident,
			"total_alloc_bytes": m.TotalAlloc, "num_gc": m.NumGC, "gc_since_last_sample": m.NumGC - lastGC,
			"gc_pause_total_ns": m.PauseTotalNs, "gc_pause_max_ns": maxPause,
			"heap_slope_per_op": trends["heap_alloc_bytes"].SlopePerOp, "verdicts": verdicts,
		})
		lastGC = m.NumGC
		if m.HeapAlloc > cfg.maxHeap {
			return errHeapLimit
		}
		return nil
	}

	finish := func(status, detail string) int {
		if status == statusPass || status == statusInterrupted || status == statusStalled {
			// Nothing to investigate, or no way to.
		} else if err := writeProfile(cfg.profileDir, "end", pprof.Lookup("heap")); err != nil {
			detail += " (heap profile: " + err.Error() + ")"
		}
		elapsed := time.Since(start).Seconds()
		emit(map[string]any{
			"event": "summary", "status": status, "detail": detail, "exit_code": exitCodes[status],
			"elapsed_seconds": elapsed, "ops": ops, "ops_per_second": float64(ops) / elapsed,
			"samples": history["resident_bytes"].samples, "trends": judgeAll(cfg, history), "profiles": cfg.profileDir,
		})
		return exitCodes[status]
	}

	baseline := false
	for {
		left := cfg.duration - time.Since(start)
		quiescent, interrupted := s.runFor(min(cfg.interval, max(left, 0)), interrupt)
		if !quiescent {
			return finish(statusStalled, fmt.Sprintf("workers did not stop within %v", stallLimit))
		}
		err := sample()
		if s.failure != "" {
			return finish(statusCorruption, s.failure)
		}
		select {
		case <-interrupt: // arrived while sampling
			interrupted = true
		default:
		}
		if interrupted {
			return finish(statusInterrupted, "stopped by a signal; this is not a pass")
		}
		if errors.Is(err, errHeapLimit) {
			return finish(statusGrowth, err.Error())
		}
		if err != nil {
			return finish(statusInsufficient, err.Error())
		}
		elapsed := time.Since(start)
		if !baseline && elapsed >= cfg.duration/5 {
			baseline = true
			if err := writeProfile(cfg.profileDir, "baseline", pprof.Lookup("heap")); err != nil {
				fmt.Fprintln(os.Stderr, "memory-soak: baseline profile:", err)
			}
		}
		if elapsed >= cfg.duration {
			return finish(trendStatus(judgeAll(cfg, history)), "")
		}
	}
}

var errHeapLimit = errors.New("live heap exceeds -max-heap-mib")

func writeProfile(dir, name string, p *pprof.Profile) error {
	f, err := os.Create(filepath.Join(dir, name+".pprof"))
	if err != nil {
		return err
	}
	return errors.Join(p.WriteTo(f, 0), f.Close())
}

// rss returns the resident set size in bytes.
func rss() (uint64, error) {
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/self/statm")
		if err != nil {
			return 0, err
		}
		var size, resident uint64
		if _, err := fmt.Sscan(string(b), &size, &resident); err != nil {
			return 0, fmt.Errorf("statm: %w", err)
		}
		return resident * uint64(os.Getpagesize()), nil
	}
	b, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(os.Getpid())).Output() //nolint:gosec // fixed arguments
	if err != nil {
		return 0, fmt.Errorf("ps: %w", err)
	}
	kib, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || kib > math.MaxInt64>>10 {
		return 0, fmt.Errorf("ps: unexpected output %q", b)
	}
	return kib << 10, nil
}

// residentBytes is the judged resident memory. The kernel on macOS keeps
// counting pages that the runtime has released until it needs them, which
// makes RSS there a high-water mark, so take the released bytes off. Those
// include heap address space never touched, so the result carries an offset
// and may be negative: only its trend means something.
func residentBytes(rss uint64, m *runtime.MemStats) int64 {
	if runtime.GOOS != "darwin" {
		return int64(rss)
	}
	return int64(rss) - int64(m.HeapReleased)
}

// revision names the commit, when the binary was built inside the repository.
func revision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev, dirty := "", ""
	for _, kv := range info.Settings {
		switch {
		case kv.Key == "vcs.revision":
			rev = kv.Value
		case kv.Key == "vcs.modified" && kv.Value == "true":
			dirty = "+dirty"
		}
	}
	return rev + dirty
}
