package vbind

import (
	"errors"
	"math/bits"
	"unsafe"

	"github.com/velox-io/json/gort"
)

const (
	mapBufHeadroom = 32
	mapBufMinBytes = 4 << 10 // 4 KiB
	mapBufMaxBytes = 1 << 20 // 1 MiB
)

const SlotBatchMax = 128

const slotBlockFloor = SlotBatchMax >> 2

// The initial EWMA block balances cold-type waste against immediate regrowth.
const slotBlockInitial = SlotBatchMax >> 1

// Recursive trees use smaller blocks to limit cross-parse backing chains.
const defaultSlotBatchRecursive = 32

// Recursive classes detach every slotDetachK Releases. The cadence bounds
// cross-parse backing chains: a pooled block pins every parse it served until
// reset, and a typed region pins structurally bounded backings, so a fixed
// cadence suffices.
const slotDetachK = 3

// The any-rooted classes detach on a document-byte budget instead: a published
// eface data word retains the whole decoded document behind it, so the mass
// pinned by an undetached block scales with input bytes. Charging decoded input
// since the last detach keeps live retention near one budget regardless of
// document size.
const detachDebtBudget = 32 << 10

// NoteParsedBytes charges one parse's input size against the budget policy;
// Release converts the accumulated total into a detach decision.
func (a *Allocator) NoteParsedBytes(srcLen int) {
	a.detachDebt += uint64(srcLen)
}

// Native SIMD stores may overshoot the final decoded string. This tail keeps
// those stores in bounds outside the per-string hot path. It also absorbs the
// '\0' reparse sentinel stored past textual numbers; only a final token can lack
// a trailing source separator, so the sentinel overhang is at most one byte.
const StrArenaTail = 64

// A fresh string arena covers several parses. A parse decodes at most srcLen
// bytes, and what a tree may copy again (TypeTree.StrArenaBound) is rare, so
// headroom past the bound counts in source bytes: a tree without copies gets
// strArenaAmortize*srcLen+StrArenaTail. A larger factor would
// amortize mallocgc further but hold more memory live when actual string
// content is small; 3 keeps steady-state live memory near srcLen per parse.
const strArenaAmortize = 3

// A fresh tape arena reserves several caller-computed bounds to amortize growth.
const tapeAmortize = 3

func mapBufCapFor(minBytes uint32) int {
	return max(min(max(int(minBytes)*mapBufHeadroom, mapBufMinBytes), mapBufMaxBytes), int(minBytes))
}

// DeferredDrainRecords is the capacity of Allocator.DeferredDrain in 24 byte
// UnmarshalRecord entries.
const DeferredDrainRecords = 16

// Allocator is single-owner mutable parse state. Reuse across parses requires
// exclusive access to every method.
type Allocator struct {
	Tree  *TypeTree
	Slots []SlotClass
	// DeferredDrain stages 24 byte UnmarshalRecord entries written by native
	// parsing and consumed by Go before Release. Only map values that require
	// deferred binding use a scannable slot instead of the noscan map buffer, so
	// their deferred heap writes remain visible to GC.
	DeferredDrain []byte

	MapBuf []byte
	// retained roots displaced backings until drains finish and stages fresh
	// backings for publication by a barriered release clear.
	retained []unsafe.Pointer

	// tapeHighWater is the largest completed native scan bound recorded through
	// NoteTapeBound. TapeHighWater exposes it as the next parse's sizing hint.
	tapeHighWater int

	// live holds backings native may keep carving from after a release point.
	live []unsafe.Pointer

	// byCadence and byBudget partition the detachable recursive slot classes by
	// policy, fixed at construction. Release drops a whole set at once.
	byCadence detachSet
	byBudget  detachSet

	// mapSweep holds the sweepable map slot classes, resolved at construction.
	// Release sweeps this list instead of rescanning every class: the map
	// classes are a small minority, and the predicate is a property of the
	// template, so it is decided once rather than per Release. The pointers
	// stay valid because Slots is allocated once and never reassigned.
	mapSweep []*SlotClass

	// cadenceLeft counts the Releases remaining before byCadence detaches.
	cadenceLeft uint32

	// detachable reports that byCadence or byBudget holds a class, fixed at
	// construction. Release skips both detach policies otherwise.
	detachable bool

	// detachDebt accumulates decoded input bytes since the last budget detach.
	detachDebt uint64

	// slotBatchMax is both the block ceiling and the standalone bypass threshold.
	// Recursive trees default to a smaller value to limit retained backing chains.
	slotBatchMax uint32

	// StrArena is a monotonic cross-parse bump view. CommitStrArena advances the
	// view; published Value document string-arena slices root older backings directly.
	StrArena []byte

	// TapeArena is a monotonic cross-parse bump view carved by native code.
	// Published Value document tape slices keep displaced backings reachable.
	TapeArena []uint64

	// growWatch holds, per slot class, the latest slice that outgrew its
	// backing since the last release point, which harvests each final length
	// into the class LenHint. Only a few classes outgrow per window, so
	// lookup scans.
	growWatch []growWatch

	// loose lists the standalone backings this parse allocated past the block
	// ceiling. Identity against this list proves a backing is allocator-owned,
	// so a grow off it may recycle it; caller-owned backings never match.
	// Each release point hands the survivors to the user and forgets them.
	loose []looseBacking

	// spares holds zeroed standalone backings no slice references. They
	// persist across parses so a stable document shape stops allocating the
	// intermediate steps of its doubling chains. spareBytes bounds them.
	spares     []looseBacking
	spareBytes int
}

// looseBacking is a standalone typed array of cap elements of class sc.
type looseBacking struct {
	sc   *SlotClass
	data unsafe.Pointer
	cap  int
}

// spareMaxBytes bounds the zeroed backings a pooled Allocator keeps. Footprint
// charges them, so a parser holding many spares leaves the hot slot for
// sync.Pool, where GC may reclaim it.
const spareMaxBytes = 1 << 20

// growWatch snapshots a slice header for harvest at Release. The data and cap
// snapshot validate the read: a header relocated by a parent grow still holds
// the copied final value, while an unrelated overwrite fails the identity check.
// shared records that a second slice of the class outgrew in the same parse.
// One slice length cannot predict a population: a short slice outgrowing a
// block tail would take the length of an unrelated long sibling.
type growWatch struct {
	sc     *SlotClass
	hdr    *gort.SliceHeader
	data   unsafe.Pointer
	cap    int
	shared bool
}

// A detach set drops its slot backings as one unit. Typed overlay pointers let
// Release skip non-recursive slots and mode switching. Map classes join no set:
// their slots hold redundant copies of published *hmap, swept per Release
// instead, so map blocks run to cursor exhaustion.
type detachSet struct {
	bumps  []*RecBumpSlotClass
	batchs []*RecBatchSlotClass
}

func (d *detachSet) reset() {
	for _, r := range d.bumps {
		r.reset()
	}
	for _, r := range d.batchs {
		r.reset()
	}
}

// detachSetFor selects the policy a recursive class follows. The builder marks
// the any SCC's members, whose regions retain whole documents.
func (a *Allocator) detachSetFor(tpl SlotTemplate) *detachSet {
	if tpl.Flags&SlotAnyGroup != 0 {
		return &a.byBudget
	}
	return &a.byCadence
}

// The parent block is a scannable array of map pointers, so each wired parent
// keeps its inner allocation reachable. On the two-block path, scannable dirPtr
// fields in the inner units also keep the group block reachable.
func initMapSlotBlock(rtype, block unsafe.Pointer, esz uintptr, batch int) {
	plan := gort.PlanMapSlots(rtype)
	inner := gort.UnsafeNewArray(plan.InnerType, batch)
	var groupBlock unsafe.Pointer
	if plan.GroupOff == 0 && plan.GroupType != nil {
		groupBlock = gort.UnsafeNewArray(plan.GroupType, batch)
	}
	gort.InitMapSlots(block, inner, groupBlock, esz, plan, batch)
}

// Map slots are initialized as ready map pointers. Their scannable parent block
// roots the inner allocations without a separate retained handle.
func newBumpSlotClass(tpl SlotTemplate, initial uint32) BumpSlotClass {
	slotCount := tpl.Batch
	b := BumpSlotClass{
		RType:    tpl.RType,
		ElemSize: tpl.ElemSize,
		Mode:     slotBump,
		Flags:    tpl.Flags,
		Cap:      slotCount,
	}
	if tpl.IsStream {
		// An empty bump range makes native yield before the first element so Go can
		// install the fixed batch buffer. Cap carries the requested batch size.
		return b
	}
	b.Block = gort.UnsafeNewArray(tpl.RType, int(slotCount))
	b.Limit = slotCount * tpl.ElemSize
	if tpl.Flags&SlotIsMap != 0 {
		initMapSlotBlock(tpl.RType, b.Block, uintptr(tpl.ElemSize), int(slotCount))
	} else {
		// Only slice growth consumes the EWMA seed.
		b.MuBlock = initial
	}
	return b
}

// Recursive bump slots use Offset and Limit but reserve the shared overlay's
// trailing state for the SCC group ID instead of EWMA data.
func newRecBumpSlotClass(tpl SlotTemplate) RecBumpSlotClass {
	slotCount := tpl.Batch
	r := RecBumpSlotClass{
		Block:    gort.UnsafeNewArray(tpl.RType, int(slotCount)),
		RType:    tpl.RType,
		ElemSize: tpl.ElemSize,
		Mode:     slotRecBump,
		Flags:    tpl.Flags,
		Offset:   0,
		Limit:    slotCount * tpl.ElemSize,
		Group:    tpl.Group,
	}
	if tpl.Flags&SlotIsMap != 0 {
		initMapSlotBlock(tpl.RType, r.Block, uintptr(tpl.ElemSize), int(slotCount))
	}
	return r
}

// Clearing the limits forces the next native access to yield for a fresh block.
// Published maps keep their inner allocations reachable after detachment.
func (r *RecBumpSlotClass) reset() {
	r.Block = nil
	r.Offset = 0
	r.Limit = 0
}

// AllocOption is applied after recursion-aware defaults are selected.
type AllocOption func(*Allocator)

// WithSlotBatchMax sets the block ceiling and bypass threshold; values
// outside [1, SlotBatchMax] restore the tree-aware default.
func WithSlotBatchMax(n uint32) AllocOption {
	return func(a *Allocator) { a.SetSlotBatchMax(n) }
}

// SetSlotBatchMax overrides the block ceiling for blocks installed from now
// on; values outside [1, SlotBatchMax] restore the tree-aware default. Blocks
// already installed keep their size.
func (a *Allocator) SetSlotBatchMax(n uint32) {
	switch {
	case n == 0 || n > SlotBatchMax:
		if a.Tree.GroupCount > 0 {
			n = defaultSlotBatchRecursive
		} else {
			n = SlotBatchMax
		}
	}
	a.slotBatchMax = n
}

func NewAllocator(tt *TypeTree, opts ...AllocOption) *Allocator {
	a := &Allocator{Tree: tt}
	a.SetSlotBatchMax(0)
	for _, o := range opts {
		o(a)
	}

	a.DeferredDrain = make([]byte, DeferredDrainRecords*24)

	a.MapBuf = make([]byte, mapBufCapFor(tt.MapBufMinBytes))

	a.cadenceLeft = slotDetachK

	initial := a.slotBatchMax >> 1
	a.Slots = make([]SlotClass, len(tt.Slots))
	for i := range tt.Slots {
		tpl := tt.Slots[i]
		// Bump, RecBump, and RecBatch share one 48 byte C ABI overlay.
		switch tpl.Mode {
		case slotRecBatch:
			r := (*RecBatchSlotClass)(unsafe.Pointer(&a.Slots[i]))
			*r = newRecBatchSlotClass(tpl)
			d := a.detachSetFor(tpl)
			d.batchs = append(d.batchs, r)
		case slotRecBump:
			r := (*RecBumpSlotClass)(unsafe.Pointer(&a.Slots[i]))
			*r = newRecBumpSlotClass(tpl)
			if tpl.Flags&SlotIsMap == 0 {
				d := a.detachSetFor(tpl)
				d.bumps = append(d.bumps, r)
			}
		default:
			*(*BumpSlotClass)(unsafe.Pointer(&a.Slots[i])) = newBumpSlotClass(tpl, initial)
		}
		// Only a map class holds a consumed *hmap, and a zero ElemSize class has
		// no entries, so the sweep list skips both.
		if tpl.Flags&SlotIsMap != 0 && a.Slots[i].ElemSize != 0 {
			a.mapSweep = append(a.mapSweep, &a.Slots[i])
		}
		// Release clears each fresh backing through a barriered pointer store after
		// native may have published interior pointers from it.
		if b := a.Slots[i].Block; b != nil {
			a.retained = append(a.retained, b)
		}
	}
	a.detachable = len(a.byCadence.bumps)+len(a.byCadence.batchs)+
		len(a.byBudget.bumps)+len(a.byBudget.batchs) != 0
	a.ensureStatsSlots()
	return a
}

// Retain stages a backing until a release clears the entry through Go's pointer
// deletion barrier. A newly installed backing needs that later shade because
// native publishes interior pointers outside Go's write barriers. A displaced
// backing needs immediate GC-visible reachability until drains copy pointers
// out of noscan staging buffers.
func (a *Allocator) Retain(ptr unsafe.Pointer) {
	a.retained = append(a.retained, ptr)
}

// Release requires native drains to have finished with temporary backings. Its
// barriered clear publishes native writes into staged backings, then StageLive
// republishes the backings retained for later parses.
func (a *Allocator) Release() {
	for i := range a.retained {
		a.retained[i] = nil
	}
	a.retained = a.retained[:0]

	a.settleGrowth()

	if len(a.mapSweep) != 0 {
		a.sweepMapSlots()
	}

	// Recursive backings chain across parses: a published header inside a pooled
	// block pins its element backing, and each element pins that parse's decoded
	// content, so the block retains every parse it served. The cadence breaks
	// that chain for structurally bounded backings; the budget breaks it for the
	// any-rooted ones, whose eface-published regions retain whole documents.
	if a.detachable {
		if a.cadenceLeft--; a.cadenceLeft == 0 {
			a.cadenceLeft = slotDetachK
			a.byCadence.reset()
		}
		if a.detachDebt >= detachDebtBudget {
			a.detachDebt = 0
			a.byBudget.reset()
		}
	}

	a.StageLive()
}

// settleGrowth ends the growth observation window at a release point, where
// the grown slices are published. Harvesting and forgetting them keeps the
// allocator from rooting published memory, which a stream otherwise pins
// batch after batch until the document ends.
func (a *Allocator) settleGrowth() {
	if len(a.growWatch) != 0 {
		a.harvestGrowHints()
	}
	// Surviving standalone backings now belong to published values.
	if len(a.loose) != 0 {
		clear(a.loose)
		a.loose = a.loose[:0]
	}
}

// harvestGrowHints turns each watched header's final length into the next
// window's prediction and drops the watch, so no user memory stays pinned.
func (a *Allocator) harvestGrowHints() {
	for i := range a.growWatch {
		w := &a.growWatch[i]
		w.sc.LenHint = 0
		if h := w.hdr; !w.shared && h.Data == w.data && uint(h.Len) <= uint(w.cap) {
			w.sc.LenHint = uint32(h.Len)
		}
		*w = growWatch{}
	}
	a.growWatch = a.growWatch[:0]
}

// watchGrow records hdr as the latest outgrowing slice of sc. A repeated grow
// of one slice keeps its header address; a different address is a sibling.
func (a *Allocator) watchGrow(sc *SlotClass, hdr *gort.SliceHeader) {
	w := growWatch{sc: sc, hdr: hdr, data: hdr.Data, cap: hdr.Cap}
	for i := range a.growWatch {
		if old := &a.growWatch[i]; old.sc == sc {
			w.shared = old.shared || old.hdr != hdr
			*old = w
			return
		}
	}
	a.growWatch = append(a.growWatch, w)
}

// sweepMapSlots nils consumed map header slots. The map class is consumed
// only by map open: native reads the prewired *hmap and copies it to the
// destination, or PinMap stores a live user map a merge stages into. Either
// way the slot is the sole scannable root that survives until the drain.
// Once drains finish, the copy is redundant: the user graph roots every live
// map, so the copy only pins dropped documents. *map pointee cells live in a
// distinct class (see builder.registerSlotClass) and are never swept. Typed
// nil stores keep the deletion barrier: the old hmap stays reachable through
// the live staged block at sweep time. Unconsumed slots keep their prewired
// hmaps, rooting the inner block until exhaustion, and an exhausted block
// pins nothing. Never call mid-parse: before the drain the slot copy is the
// only scannable root of a nested map, so ReleaseScoped must stay sweep-free.
func (a *Allocator) sweepMapSlots() {
	for _, sc := range a.mapSweep {
		if sc.Block == nil {
			continue
		}
		base := sc.Block
		// The bound and stride are loop invariant, but the pointer store may alias
		// the class fields, so the compiler must reload them every iteration
		// unless they are copied out first.
		end := uintptr(sc.Offset)
		step := uintptr(sc.ElemSize)
		for off := uintptr(0); off < end; off += step {
			*(*unsafe.Pointer)(unsafe.Add(base, off)) = nil
		}
	}
}

// RetainMark records the current retention height so a later ReleaseScoped can
// drop everything staged above it.
func (a *Allocator) RetainMark() int {
	return len(a.retained)
}

// RetainedCount reports backings staged for release or continued native use.
func (a *Allocator) RetainedCount() int {
	return len(a.retained) + len(a.live)
}

// ReleaseScoped publishes and drops backings staged since mark while a stream
// continues parsing. Callers must first drain every staging buffer that can hold
// pointers into those backings. StageLive republishes backings that native may
// continue writing so a later release can publish those subsequent writes.
func (a *Allocator) ReleaseScoped(mark int) {
	if mark < 0 || mark > len(a.retained) {
		return
	}
	for i := mark; i < len(a.retained); i++ {
		a.retained[i] = nil
	}
	a.retained = a.retained[:mark]
	a.settleGrowth()
	a.StageLive()
}

// StageLive republishes every backing native may still carve from through Go
// pointer stores. This covers carried-over blocks whose spare capacity lets the
// parse continue using the existing allocation. The set includes current slot
// blocks, RecBatch row backings, and both arenas.
func (a *Allocator) StageLive() {
	live := a.live[:0]
	for i := range a.Slots {
		sc := &a.Slots[i]
		if sc.Mode == slotRecBatch {
			// The matrix is plain data reachable from Block; what native
			// carves from are the row backings.
			m := sc.RecBatch().matrix()
			for r := range m.Rows {
				if b := m.Rows[r].Base; b != nil {
					live = append(live, b)
				}
			}
			continue
		}
		if sc.Block != nil {
			live = append(live, sc.Block)
		}
	}
	// Native interns strings and tape words into these arenas by raw cursor,
	// and bound values alias them.
	if a.StrArena != nil {
		live = append(live, unsafe.Pointer(unsafe.SliceData(a.StrArena)))
	}
	if a.TapeArena != nil {
		live = append(live, unsafe.Pointer(unsafe.SliceData(a.TapeArena)))
	}
	for i := len(live); i < len(a.live); i++ {
		a.live[i] = nil
	}
	a.live = live
}

// Carve returns a pointer into a typed slot backing. The result stays
// GC-visible through that backing until its owning result is released.
func (a *Allocator) Carve(slotClassIdx int32) (unsafe.Pointer, error) {
	sc := &a.Slots[slotClassIdx]
	if sc.Offset >= sc.Limit {
		a.installBlock(sc, a.slotBatchMax)
	}
	slot := unsafe.Add(unsafe.Pointer(sc.Block), uintptr(sc.Offset))
	sc.Offset += sc.ElemSize
	return slot, nil
}

// CarveSlice takes n contiguous elements. RecBatch slots and requests above
// the block ceiling use standalone typed arrays; other requests use bump space.
func (a *Allocator) CarveSlice(slotClassIdx int32, n int) (unsafe.Pointer, error) {
	sc := &a.Slots[slotClassIdx]
	if sc.Mode == slotRecBatch {
		bk := gort.UnsafeNewArray(sc.RType, n)
		a.retained = append(a.retained, bk)
		return bk, nil
	}
	elemSize := uintptr(sc.ElemSize)
	needBytes := uintptr(n) * elemSize
	if uintptr(sc.Offset)+needBytes <= uintptr(sc.Limit) {
		slot := unsafe.Add(unsafe.Pointer(sc.Block), uintptr(sc.Offset))
		sc.Offset += uint32(needBytes)
		return slot, nil
	}
	if n > int(a.slotBatchMax) {
		bk := gort.UnsafeNewArray(sc.RType, n)
		a.retained = append(a.retained, bk)
		return bk, nil
	}
	a.installBlock(sc, a.slotBatchMax)
	slot := unsafe.Add(unsafe.Pointer(sc.Block), uintptr(sc.Offset))
	sc.Offset += uint32(needBytes)
	return slot, nil
}

// installBlock installs a caller-sized bump backing and resets the cursor. The
// displaced backing remains rooted until drains finish. The fresh backing stays
// staged until a release publishes native interior-pointer stores into it.
func (a *Allocator) installBlock(sc *SlotClass, n uint32) {
	if sc.Block != nil {
		a.retained = append(a.retained, sc.Block)
	}
	sc.Block = gort.UnsafeNewArray(sc.RType, int(n))
	a.retained = append(a.retained, sc.Block)
	sc.Offset = 0
	sc.Limit = n * sc.ElemSize
	if sc.ElemSize == 0 {
		// A saturated limit makes the stationary cursor model Go's shared address
		// semantics for zero-sized values while keeping BLOCK_FULL false.
		sc.Limit = ^uint32(0)
	}
	sc.Len = 0
	sc.Cap = n

	if sc.Flags&SlotIsMap != 0 {
		// Scannable parent map pointers root every initialized inner unit.
		initMapSlotBlock(sc.RType, sc.Block, uintptr(sc.ElemSize), int(n))
	}
}

// ServeNewBlock installs an allocator-ceiling backing for BLOCK_FULL. The native
// ABI reserves need for alternative sizing policies.
func (a *Allocator) ServeNewBlock(ci, need uint32) error {
	if int(ci) >= len(a.Slots) {
		return errors.New("vbind: BLOCK_FULL class idx out of range")
	}
	a.statsNewBlock(ci)
	a.installBlock(&a.Slots[ci], a.slotBatchMax)
	return nil
}

// PinMap roots a live user map that native merges into. Its staged entries sit
// in the noscan map buffer until the drain, and native may drop the user's edge
// to the map first, so the map takes the next cell of its class through a
// barriered store: the barrier marks it for a cycle in progress, and the cell
// roots it until sweepMapSlots clears the consumed cells at Release. The
// prewired hmap the cell held goes unused.
func (a *Allocator) PinMap(ci uint32, hmap unsafe.Pointer) {
	sc := &a.Slots[ci]
	if sc.Offset >= sc.Limit {
		a.installBlock(sc, a.slotBatchMax)
	}
	*(*unsafe.Pointer)(unsafe.Add(sc.Block, uintptr(sc.Offset))) = hmap
	sc.Offset += sc.ElemSize
}

// ServeSliceGrow handles growth for a non-recursive bump slice. Requests above
// slotBatchMax bypass the shared block and EWMA. Smaller requests take a whole
// EWMA-sized block; close returns the unused tail to sibling slices. A final
// length observed on an earlier parse sizes the first grow past it directly,
// skipping the doubling chain a stable document shape would repeat.
func (a *Allocator) ServeSliceGrow(sc *SlotClass, hdr *gort.SliceHeader) error {
	a.statsSliceGrow(sc)

	// A ceiling below four must still serve one element: native asks again for
	// an open slice of no capacity.
	floor := max(a.slotBatchMax>>2, 1)
	needCap := uint32(max(hdr.Len*2, int(floor)))
	// A zero length grow is block exhaustion at array open, shared by every
	// slice of the class; only a slice outgrowing its backing trains or
	// consumes the prediction. The hint predicts one slice, so the first
	// outgrowing slice consumes it and its siblings double as usual.
	if hdr.Len > 0 {
		if hint := sc.LenHint; hint != 0 {
			sc.LenHint = 0
			if hint > uint32(hdr.Len) {
				needCap = hint
			}
		}
		defer a.watchGrow(sc, hdr)
	}

	if needCap > a.slotBatchMax {
		data, dataCap := a.takeSpare(sc, int(needCap))
		if data == nil {
			data, dataCap = gort.UnsafeNewArray(sc.RType, int(needCap)), int(needCap)
		}
		// Native stores into a reused spare bypass write barriers exactly as
		// into a fresh array, so both are staged for the barriered release.
		a.retained = append(a.retained, data)
		old, oldCap := hdr.Data, hdr.Cap
		sc.moveSlice(hdr, data, dataCap)
		a.retireLoose(sc, old, oldCap)
		a.loose = append(a.loose, looseBacking{sc: sc, data: data, cap: dataCap})
		return nil
	}

	// The template block is sized by Batch, far below real usage, so training
	// on its first grow would feed EWMA a tiny sample and let beta=0.5 pull
	// MuBlock into a stable low fixed point. Gate training on reaching the
	// floor capacity, i.e. after one real EWMA-sized block has run.
	if sc.Cap >= floor {
		const beta = 0.5
		sample := sc.Len + uint32(hdr.Len)
		sc.Aux = uint32(beta*float64(sample) + (1-beta)*float64(sc.Aux))
	}

	blockCap := min(uint32(max(int(sc.Aux), int(needCap))), a.slotBatchMax)

	a.installBlock(sc, blockCap)
	data := sc.Block
	// Reserving the whole block prevents sibling allocations until close returns
	// the unused tail. The grown slice is the new block's borrower.
	sc.BorrowStart, sc.Offset = sc.Offset, sc.Limit

	sc.moveSlice(hdr, data, int(blockCap))
	return nil
}

// moveSlice points hdr at the zeroed backing data and moves its elements
// there. A nil hdr.Data opens an empty slice.
//
// The elements may hold pointers that only the old backing keeps alive, and
// the new backing may already have been scanned, so the copy has to mark them.
// Rooting the old backing would not do: another destination may share it, and
// native would then overwrite its elements without a barrier.
func (sc *SlotClass) moveSlice(hdr *gort.SliceHeader, data unsafe.Pointer, dataCap int) {
	switch {
	case hdr.Data == nil:
		hdr.Len = 0
	case hdr.Len == 0:
	case sc.Flags&SlotNoPtr != 0:
		gort.Memmove(data, hdr.Data, uintptr(hdr.Len)*uintptr(sc.ElemSize))
	default:
		gort.TypedSliceCopy(sc.RType, data, hdr.Len, hdr.Data, hdr.Len)
	}
	hdr.Data = data
	hdr.Cap = dataCap
}

// OpenSlice, GrowSlice, and CloseSlice are the slice protocol of a binder
// running in Go, the counterpart of native array_begin, the slice grow
// check, and array_close. Both binders keep one ledger: an open charges the
// whole borrowed bump tail, and the close returns what the slice left
// unwritten.

// OpenSlice gives the empty slice hdr of class sc its first backing.
func (a *Allocator) OpenSlice(sc *SlotClass, hdr *gort.SliceHeader) {
	if sc.Mode == slotRecBatch {
		*hdr = gort.SliceHeader{}
		_ = sc.RecBatch().ServeRefill(a, 0, hdr)
		return
	}
	if sc.Offset == sc.Limit {
		*hdr = gort.SliceHeader{}
		_ = a.ServeSliceGrow(sc, hdr)
		return
	}
	*hdr = gort.SliceHeader{Data: unsafe.Add(sc.Block, uintptr(sc.Offset)), Cap: int(sc.Cap - sc.Len)}
	sc.BorrowStart, sc.Offset = sc.Offset, sc.Limit
}

// GrowSlice moves the full slice hdr of class sc, whose Len equals its Cap,
// to a larger backing. A RecBatch slice takes the row of the next power of
// two, so a caller-sized capacity still lands in a slot that holds it.
func (a *Allocator) GrowSlice(sc *SlotClass, hdr *gort.SliceHeader) {
	if sc.Mode != slotRecBatch {
		_ = a.ServeSliceGrow(sc, hdr)
		return
	}
	r := sc.RecBatch()
	next := uint32(1) << bits.Len32(uint32(hdr.Cap))
	if next > RecBatchMaxCap {
		_ = r.ServeBypass(a, next, hdr)
		return
	}
	_ = r.ServeRefill(a, recBatchRowIdx(next), hdr)
}

// CloseSlice commits the first n elements at data to the class ledger and
// reports whether the unwritten tail returned; see SlotClass.CommitBump. A
// failed bind closes its open slices the same way, as their written elements
// stay charged.
func (a *Allocator) CloseSlice(sc *SlotClass, data unsafe.Pointer, n int) bool {
	if sc.Mode != slotBump {
		return false
	}
	return sc.CommitBump(data, uintptr(data)+uintptr(n)*uintptr(sc.ElemSize), n)
}

// takeSpare removes and returns the smallest spare of sc holding at least n
// elements, or nil when none fits.
func (a *Allocator) takeSpare(sc *SlotClass, n int) (unsafe.Pointer, int) {
	best := -1
	for i := range a.spares {
		s := &a.spares[i]
		if s.sc == sc && s.cap >= n && (best < 0 || s.cap < a.spares[best].cap) {
			best = i
		}
	}
	if best < 0 {
		return nil, 0
	}
	s := a.spares[best]
	last := len(a.spares) - 1
	a.spares[best] = a.spares[last]
	a.spares[last] = looseBacking{}
	a.spares = a.spares[:last]
	a.spareBytes -= s.cap * int(sc.ElemSize)
	return s.data, s.cap
}

// retireLoose recycles data after its only slice moved off it. A grow is the
// sole event that abandons a standalone backing: the copy leaves no element
// behind, deferred records were flushed before the grow yield, and a closed
// map region keeps its hmap rather than its parent slot. Clearing zeroes the
// array for its next slice and drops any stale pointer from GC tracing.
func (a *Allocator) retireLoose(sc *SlotClass, data unsafe.Pointer, n int) {
	if data == nil {
		return
	}
	for i := range a.loose {
		if a.loose[i].data != data {
			continue
		}
		last := len(a.loose) - 1
		a.loose[i] = a.loose[last]
		a.loose[last] = looseBacking{}
		a.loose = a.loose[:last]
		bytes := n * int(sc.ElemSize)
		if a.spareBytes+bytes > spareMaxBytes {
			return
		}
		sc.ClearBacking(data, uintptr(bytes))
		a.spares = append(a.spares, looseBacking{sc: sc, data: data, cap: n})
		a.spareBytes += bytes
		return
	}
}

// ClearBacking zeroes n bytes of a backing of this class. A pointerless class
// keeps its element alignment, which for a 4-byte scalar puts an odd element
// count off the word grid, so it clears without the barrier; a pointer-bearing
// type is word sized by construction.
func (sc *SlotClass) ClearBacking(data unsafe.Pointer, n uintptr) {
	if sc.Flags&SlotNoPtr != 0 {
		gort.MemclrNoHeapPointers(data, n)
		return
	}
	gort.MemclrHasPointers(data, n)
}

// EnsureStrArena reserves need bytes for a parse of srcLen source bytes. It
// preserves its monotonic cursor across parses. Published Value documents keep
// displaced backings reachable; retained stages a fresh backing for
// publication at the next release.
func (a *Allocator) EnsureStrArena(srcLen, need int) {
	if cap(a.StrArena) >= need {
		return
	}
	newCap := need + (strArenaAmortize-1)*srcLen
	a.StrArena = gort.MakeDirtyBytes(newCap, newCap)
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(a.StrArena)))
}

// EnsureStrArenaExact reserves need bytes without the cross-parse amortization
// headroom, for trees that install scoped arena views: the level-zero view
// backs only root content, but contiguous parses have no string-arena growth
// yield, so the full remaining-input bound must hold from the first native run.
func (a *Allocator) EnsureStrArenaExact(need int) {
	if cap(a.StrArena) >= need {
		return
	}
	a.StrArena = gort.MakeDirtyBytes(need, need)
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(a.StrArena)))
}

// CommitStrArena advances past bytes written by one parse. Successful parses
// publish this region; failed parses seal it so destination pointers already
// written by that parse cannot enter the next parse's generation.
func (a *Allocator) CommitStrArena(used int) {
	a.StrArena = a.StrArena[used:]
}

// CommitTapeArena advances by native TapeUsed and must run only after success.
// An error leaves the view unchanged so the next parse may overwrite partial data.
func (a *Allocator) CommitTapeArena(used int) {
	a.TapeArena = a.TapeArena[used:]
}

// GrowStrArenaPreserve grows the streaming driver's arena while keeping every
// byte below used at the same offset: tape string entries and pending drains
// resolve their offsets against the new base. The displaced backing joins
// retained because typed strings published earlier in this parse still point
// into it. need counts what one decode takes and what may be copied again;
// headroom covers further decodes only, as copies are rare. It returns the
// displaced base, or nil when no growth happened.
func (a *Allocator) GrowStrArenaPreserve(used, need, decode int) unsafe.Pointer {
	if cap(a.StrArena) >= need {
		return nil
	}
	// At least doubling keeps the growths of one value within the machine's
	// provenance table.
	newCap := max(need+(strArenaAmortize-1)*min(need, decode), 2*cap(a.StrArena))
	grown := gort.MakeDirtyBytes(int(newCap), int(newCap))
	copy(grown, a.StrArena[:used])
	displaced := unsafe.Pointer(unsafe.SliceData(a.StrArena))
	a.retained = append(a.retained, displaced)
	a.StrArena = grown
	return displaced
}

// GrowTapeArenaPreserve grows the streaming driver's tape arena while keeping
// every word below used at the same offset, so container indices and seam
// distances written before the growth remain valid. The displaced backing is
// staged in retained, matching GrowStrArenaPreserve: a stale base pointer in
// the write-barrier buffer still names a live span when Release's barriered
// clear shades it. limit caps the headroom; the caller rejects a need past it.
func (a *Allocator) GrowTapeArenaPreserve(used, need, limit int) {
	if cap(a.TapeArena) >= need {
		return
	}
	grown := make([]uint64, a.tapeArenaCap(need, limit))
	copy(grown, a.TapeArena[:used])
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(a.TapeArena)))
	a.TapeArena = grown
}

// InstallScopedStrView replaces the string arena view with a fresh backing for
// one stream scope, routing the backing through retained so the scoped release
// publishes native writes. The caller saves the displaced view and restores it
// at scope exit; a retired backing stays reachable only through published
// documents and user-visible string headers.
func (a *Allocator) InstallScopedStrView(need int) {
	view := gort.MakeDirtyBytes(need, need)
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(view)))
	a.StrArena = view
}

// InstallScopedTapeView is the tape counterpart of InstallScopedStrView.
func (a *Allocator) InstallScopedTapeView(words int) {
	view := make([]uint64, words)
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(view)))
	a.TapeArena = view
}

// ArenaViewCaps reports the current arena view capacities, for boundedness
// tests asserting that scoped views shrink as the parse proceeds.
func (a *Allocator) ArenaViewCaps() (str, tape int) {
	return cap(a.StrArena), cap(a.TapeArena)
}

// EnsureTapeArena reserves the caller-computed tape-word bound while preserving
// the monotonic cursor across parses. The caller must provide a valid bound
// because native writes rely on the reserved capacity. Published Value documents
// keep displaced backings reachable, and retained stages the fresh backing for
// publication at the next release. limit caps the headroom; the caller rejects
// words past it.
func (a *Allocator) EnsureTapeArena(words, limit int) {
	if cap(a.TapeArena) >= words {
		return
	}
	a.TapeArena = make([]uint64, a.tapeArenaCap(words, limit))
	a.retained = append(a.retained, unsafe.Pointer(unsafe.SliceData(a.TapeArena)))
}

// tapeArenaCap amortizes need within limit, so headroom alone never carries an
// arena past the largest capacity the caller accepts. Few documents fill more
// than one level of merged tapes, so headroom counts in levels.
func (a *Allocator) tapeArenaCap(need, limit int) int {
	return max(min(need+(tapeAmortize-1)*(need/max(a.Tree.TapeLevels, 1)), limit), need)
}

// TapeHighWater reports the largest completed native scan bound recorded by
// NoteTapeBound. The native scan recomputes the required bound when this sizing
// hint is insufficient.
func (a *Allocator) TapeHighWater() int { return a.tapeHighWater }

// Footprint reports resident scratch capacity that contributes to pooled parser
// size. It includes both arenas and the fixed map and drain buffers. SlotClass
// backings use fixed geometry, while oversized standalone arrays leave with
// retained at Release.
func (a *Allocator) Footprint() int {
	return cap(a.StrArena) + cap(a.TapeArena)*8 + cap(a.MapBuf) + cap(a.DeferredDrain) + a.spareBytes
}

// NoteTapeBound records the largest completed native scan bound. The bound is
// the capacity required before walking begins, while tape_used records only the
// words produced. CommitTapeArena advances the independent success-only cursor.
func (a *Allocator) NoteTapeBound(words int) {
	if words > a.tapeHighWater {
		a.tapeHighWater = words
	}
}
