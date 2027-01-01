package vcopy

import (
	"math/big"
	"net/netip"
	"net/url"
	"reflect"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

type callbacks struct {
	F func() int
	C chan int
}

type hiddenLink struct {
	N    int
	next *hiddenLink
}

type embHidden struct {
	z      []int
	Shadow int // the holder's own Shadow hides it from JSON
}

type everything struct {
	A      int
	b      []int
	c      map[string]*int
	Skip   []string `json:"-"`
	When   time.Time
	Addr   netip.Addr
	Big    *big.Int
	URL    *url.URL
	Cx     complex128
	Up     uintptr
	cb     *callbacks
	any    any
	typ    reflect.Type
	count  atomic.Int64
	lazy   atomic.Pointer[int]
	link   *hiddenLink
	Arr    [2]struct{ p *int }
	Shadow int
	embHidden
}

func newEverything() *everything {
	n := 7
	e := &everything{
		A: 1, b: []int{1, 2}, c: map[string]*int{"k": &n}, Skip: []string{"s"},
		When: time.Now().In(time.FixedZone("Z", 3600)), Addr: netip.MustParseAddr("fe80::1%eth0"),
		Big: new(big.Int).Lsh(big.NewInt(3), 200), URL: &url.URL{Host: "h", User: url.UserPassword("u", "p")},
		Cx: 1 + 2i, Up: 9, cb: &callbacks{F: func() int { return 5 }, C: make(chan int, 1)},
		any: []any{map[string]int{"x": 1}}, typ: reflect.TypeFor[int](),
		Arr: [2]struct{ p *int }{{&n}, {nil}}, Shadow: 3, embHidden: embHidden{z: []int{4}, Shadow: 8},
	}
	e.count.Store(11)
	e.link = &hiddenLink{N: 1}
	e.link.next = &hiddenLink{N: 2, next: e.link}
	return e
}

func TestDeepCopy_AllFields(t *testing.T) {
	src := newEverything()
	for name, cp := range map[string]func() (*everything, error){
		"typed":  func() (*everything, error) { return DeepCopy(src) },
		"in any": func() (*everything, error) { v, err := DeepCopy([]any{src}); return v[0].(*everything), err },
	} {
		got, err := cp()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		runtime.GC()
		if got.cb == src.cb || got.cb.F() != 5 || got.cb.C != src.cb.C {
			t.Errorf("%s: hidden callbacks: %+v", name, got.cb)
		}
		if got.link == src.link || got.link.next.next != got.link || got.link.next.N != 2 {
			t.Errorf("%s: cycle through a hidden field", name)
		}
		if !got.When.Equal(src.When) || got.When != src.When || got.Addr != src.Addr || got.typ != src.typ {
			t.Errorf("%s: %v %v %v", name, got.When, got.Addr, got.typ)
		}
		if got.c["k"] == src.c["k"] || got.c["k"] != got.Arr[0].p {
			t.Errorf("%s: shared pointer identity", name)
		}
		want := newEverything()
		want.When, want.cb, got.cb = src.When, nil, nil
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, want)
		}
	}
	got, _ := DeepCopy(src)
	src.b[0], src.Skip[0], src.z[0] = 100, "changed", 100
	src.any.([]any)[0].(map[string]int)["x"] = 100
	src.Big.SetInt64(0)
	if got.b[0] != 1 || got.Skip[0] != "s" || got.z[0] != 4 || got.any.([]any)[0].(map[string]int)["x"] != 1 || got.Big.Sign() == 0 {
		t.Errorf("copy observed a change: %+v", got)
	}
}

type locked struct {
	Mu sync.Mutex
	N  int
	S  []int
}

func TestDeepCopy_Locks(t *testing.T) {
	src := []*locked{{N: 1, S: []int{1}}}
	src[0].Mu.Lock()
	got, err := DeepCopy(src)
	if err != nil || got[0].N != 1 || !got[0].Mu.TryLock() {
		t.Fatalf("%+v %v", got, err)
	}
	type plain struct {
		Mu sync.Mutex
		N  int
	}
	many := make([]plain, 3)
	many[1].Mu.Lock()
	many[1].N = 2
	cp, err := DeepCopy(many)
	if err != nil || cp[1].N != 2 || !cp[1].Mu.TryLock() {
		t.Fatalf("slice of locks: %v", err)
	}
	arr := &[2]plain{}
	arr[1].Mu.Lock()
	ca, err := DeepCopy(arr)
	if err != nil || !ca[1].Mu.TryLock() {
		t.Fatalf("array of locks: %v", err)
	}

	// CopyInto keeps the lock of its destination, held or not.
	from, to := &plain{N: 4}, &plain{N: 5}
	to.Mu.Lock()
	if err := CopyWith(nil, unsafe.Pointer(from), unsafe.Pointer(to), reflect.TypeFor[plain]()); err != nil {
		t.Fatal(err)
	}
	if to.N != 4 || to.Mu.TryLock() {
		t.Errorf("CopyWith changed the destination's lock, or N = %d", to.N)
	}
}

func TestDeepCopy_HiddenUnsafePointer(t *testing.T) {
	src := newEverything()
	src.lazy.Store(new(int))
	if _, err := DeepCopy(src); err == nil {
		t.Error("a set atomic.Pointer copied without an error")
	}
	if _, err := DeepCopy(struct{ F func() }{func() {}}); err == nil {
		t.Error("a visible func copied without an error")
	}
}
