package stream_test

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	vjson "github.com/velox-io/json"
	"github.com/velox-io/json/stream"
)

type ignoredLeaf struct{ N int }

type ignoredElem struct {
	ID  int
	Sub vjson.Stream[ignoredLeaf]
}

// A handler may go on without consuming an item. When the element holds a
// stream itself, only Decode moves the parser past it, so such an item used to
// be handed out forever.
func TestIgnoredItemsAdvance(t *testing.T) {
	type doc struct {
		Items vjson.Stream[ignoredElem]
		Tail  string
	}
	const in = `{"Items":[{"ID":1,"Sub":[{"N":1},{"N":2}]},{"ID":2,"Sub":[]},{"ID":3,"Sub":[{"N":3}]}],"Tail":"end"}`
	run := func(t *testing.T, in string, handle func(stream.Scope[ignoredElem]) error, check func(*doc, error)) {
		t.Helper()
		for name, decode := range map[string]func(*doc) error{
			"unmarshal": func(v *doc) error { return vjson.Unmarshal([]byte(in), v) },
			"decoder": func(v *doc) error {
				return vjson.NewDecoder(iotest.OneByteReader(strings.NewReader(in))).Decode(v)
			},
		} {
			var v doc
			v.Items.OnRead(handle)
			done := make(chan error, 1)
			go func() { done <- decode(&v) }()
			select {
			case err := <-done:
				check(&v, err)
			case <-time.After(20 * time.Second):
				t.Fatalf("%s: no result", name)
			}
		}
	}

	seen, leaves := 0, 0
	run(t, in, func(s stream.Scope[ignoredElem]) error {
		seen, leaves = 0, 0
		for it := range s.Iter() {
			seen++
			it.Target().Sub.OnRead(func(s stream.Scope[ignoredLeaf]) error {
				for range s.Iter() {
					leaves++
				}
				return nil
			})
		}
		return nil
	}, func(v *doc, err error) {
		if err != nil || seen != 3 || leaves != 3 || v.Tail != "end" {
			t.Errorf("ignore all: %d items, %d leaves, tail %q, err %v", seen, leaves, v.Tail, err)
		}
	})

	// Mixing ignored and decoded items keeps each one's own fields.
	var ids []int
	run(t, in, func(s stream.Scope[ignoredElem]) error {
		ids = nil
		for it := range s.Iter() {
			if len(ids)%2 == 0 {
				ids = append(ids, 0)
				continue
			}
			if err := it.Decode(); err != nil {
				return err
			}
			ids = append(ids, it.Target().ID)
		}
		return nil
	}, func(v *doc, err error) {
		if err != nil || len(ids) != 3 || ids[1] != 2 || v.Tail != "end" {
			t.Errorf("mixed: ids %v, tail %q, err %v", ids, v.Tail, err)
		}
	})

	// An error inside an ignored item still fails the parse, and so does one
	// its nested handler returns.
	ignore := func(s stream.Scope[ignoredElem]) error {
		for range s.Iter() {
		}
		return nil
	}
	run(t, `{"Items":[{"ID":1,"Sub":[{"N":1}]},{"ID":x}]}`, ignore, func(_ *doc, err error) {
		if err == nil {
			t.Error("malformed ignored item: no error")
		}
	})
	stop := errors.New("stop")
	run(t, in, func(s stream.Scope[ignoredElem]) error {
		for it := range s.Iter() {
			it.Target().Sub.OnRead(func(stream.Scope[ignoredLeaf]) error { return stop })
		}
		return nil
	}, func(_ *doc, err error) {
		if !errors.Is(err, stop) {
			t.Errorf("nested handler error: %v", err)
		}
	})

	// A nested handler may break the outer loop.
	run(t, in, func(s stream.Scope[ignoredElem]) error {
		seen = 0
		for it := range s.Iter() {
			seen++
			it.Target().Sub.OnRead(func(stream.Scope[ignoredLeaf]) error { return s.Break() })
		}
		return nil
	}, func(v *doc, err error) {
		if err != nil || seen != 1 || v.Tail != "end" {
			t.Errorf("outer break: %d items, tail %q, err %v", seen, v.Tail, err)
		}
	})
}
