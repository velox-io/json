// RecBatch isolates recursive slice backings by capacity class, bounding the
// cross-parse backing chain between sibling allocations. Each
// RecBatchRow owns its backing, free bitmap, and free count. SlotClass selects
// the matrix through Block and carries element size, mode, flags, and detach
// group. Periodic group detachment bounds retained generations.
//
// Native opens a slice on a row 0 slot itself. Every growth is Go's: it moves
// elements that may hold the caller's pointers, which takes write barriers.
// Native code carries an inline growth that has none, and enters it only when
// the bitmap of the row it grows into shows a free slot. refillRow keeps those
// bitmaps empty, so native asks Go instead.
//
// A slot is never recycled. A result of an earlier parse may still use the
// backing a slice outgrows.

package vbind

import (
	"errors"
	"math/bits"
	"unsafe"

	"github.com/velox-io/json/gort"
)

// These constants are part of the Go/C ABI and must match
// BIND_RECBATCH_ROW_COUNT and BIND_RECBATCH_MAX_CAP in bind_bridge.h.
const (
	recBatchRows   = 8
	RecBatchMaxCap = 128
)

// Small-cap rows hold roughly 64 elements each to reduce refill frequency.
func recBatchRowSlots(rowIdx uint32) uint32 {
	if rowIdx < 4 {
		return 64 >> rowIdx
	}
	return 8
}

// A 64-slot row saturates the bitmap instead of shifting by the word width.
func recBatchRowSlotMask(rowIdx uint32) uint64 {
	slots := recBatchRowSlots(rowIdx)
	if slots >= 64 {
		return ^uint64(0)
	}
	return (uint64(1) << slots) - 1
}

// cap must be a power of two in [1, RecBatchMaxCap].
func recBatchRowIdx(cap uint32) uint32 {
	return uint32(bits.TrailingZeros32(cap))
}

func recBatchRowCap(rowIdx uint32) uint32 {
	return uint32(1) << rowIdx
}

// RecBatchRow owns one contiguous slots*cap typed array and its availability
// state. Slot i begins at Base + i*cap*ElemSize. Group detachment replaces the
// matrix as one generation instead of sweeping individual rows.
type RecBatchRow struct {
	Base      unsafe.Pointer // off 0  contiguous slots*cap element array; nil until refill
	Bitmap    uint64         // off 8  bit i: 1=free, 0=used; row 0 only, else 0
	FreeCount uint32         // off 16 slots not taken yet
	_         uint32         // off 20 pad to 24
}

// RecBatchMatrix groups the rows selected by SlotClass.Block. Native takes row 0
// slots; Go owns the other rows and every backing replacement.
type RecBatchMatrix struct {
	Rows [recBatchRows]RecBatchRow // 192B
}

// Compile-time ABI checks: array sizes must match the C struct sizes.
var (
	_ [unsafe.Sizeof(RecBatchRow{})]byte    = [24]byte{}
	_ [unsafe.Sizeof(RecBatchMatrix{})]byte = [192]byte{}
)

// RecBatch uses the same 48 byte SlotClass overlay as both bump modes.
func newRecBatchSlotClass(tpl SlotTemplate) RecBatchSlotClass {
	r := RecBatchSlotClass{
		RType:    tpl.RType,
		ElemSize: tpl.ElemSize,
		Mode:     slotRecBatch,
		Flags:    tpl.Flags,
		Group:    tpl.Group,
	}
	r.reset()
	return r
}

// Native code dereferences Block without a nil check, so detachment installs an
// empty matrix eagerly. Row backings remain lazy until their first refill.
func (r *RecBatchSlotClass) reset() {
	m := &RecBatchMatrix{}
	for i := range m.Rows {
		m.Rows[i] = RecBatchRow{
			Base:      nil,
			Bitmap:    0,
			FreeCount: 0,
		}
	}
	r.Block = unsafe.Pointer(m)
}

func (r *RecBatchSlotClass) matrix() *RecBatchMatrix {
	return (*RecBatchMatrix)(r.Block)
}

// RecBatch returns the recursive batch overlay. The caller must ensure that
// sc.Mode is slotRecBatch.
func (sc *SlotClass) RecBatch() *RecBatchSlotClass {
	return (*RecBatchSlotClass)(unsafe.Pointer(sc))
}

// IsRecBatch reports whether sc uses the RecBatchMatrix carve. Native carve
// writes block+offset+=elem_size directly, which is valid only for bump-style
// slots, so callers that assume a linear cursor must gate on this.
func (sc *SlotClass) IsRecBatch() bool {
	return sc.Mode == slotRecBatch
}

// refillRow stages the displaced base for reachability after it leaves the
// matrix, then stages the fresh base so Release can publish native writes into
// its slots. A nil allocator is used only before native can publish either base.
func (r *RecBatchSlotClass) refillRow(a *Allocator, rowIdx uint32) {
	row := &r.matrix().Rows[rowIdx]
	if a != nil && row.Base != nil {
		a.retained = append(a.retained, row.Base)
	}
	slots := recBatchRowSlots(rowIdx)
	cap := recBatchRowCap(rowIdx)
	row.Base = gort.UnsafeNewArray(r.RType, int(cap)*int(slots))
	if a != nil {
		a.retained = append(a.retained, row.Base)
	}
	row.FreeCount = slots
	if rowIdx == 0 {
		row.Bitmap = recBatchRowSlotMask(0)
	}
}

func (r *RecBatchSlotClass) slotAddr(rowIdx, i uint32) unsafe.Pointer {
	cap := recBatchRowCap(rowIdx)
	row := &r.matrix().Rows[rowIdx]
	return unsafe.Add(row.Base, uintptr(i)*uintptr(cap)*uintptr(r.ElemSize))
}

func (r *RecBatchSlotClass) take(rowIdx uint32) (unsafe.Pointer, bool) {
	row := &r.matrix().Rows[rowIdx]
	if row.FreeCount == 0 {
		return nil, false
	}
	// Slots go out in order, natively from row 0 too.
	i := recBatchRowSlots(rowIdx) - row.FreeCount
	row.Bitmap &^= 1 << i
	row.FreeCount--
	return r.slotAddr(rowIdx, i), true
}

// ServeRefill moves hdr into a slot of row rowIdx, replacing the row when it is
// exhausted. A nil hdr.Data opens an empty slice.
func (r *RecBatchSlotClass) ServeRefill(a *Allocator, rowIdx uint32, hdr *gort.SliceHeader) error {
	bk, ok := r.take(rowIdx)
	if !ok {
		a.statsRecBatchRefill((*SlotClass)(unsafe.Pointer(r)))
		r.refillRow(a, rowIdx)
		if bk, ok = r.take(rowIdx); !ok {
			return errors.New("vbind: RecBatch refill left row empty")
		}
	}
	(*SlotClass)(unsafe.Pointer(r)).moveSlice(hdr, bk, int(recBatchRowCap(rowIdx)))
	return nil
}

// ServeBypass grows beyond the matrix into a standalone typed backing, staged
// for publication. The displaced backing stays rooted by its matrix or by its
// own retained entry until Release.
func (r *RecBatchSlotClass) ServeBypass(a *Allocator, nextCap uint32, hdr *gort.SliceHeader) error {
	a.statsRecBatchBypass((*SlotClass)(unsafe.Pointer(r)))
	bk := gort.UnsafeNewArray(r.RType, int(nextCap))
	a.retained = append(a.retained, bk)
	(*SlotClass)(unsafe.Pointer(r)).moveSlice(hdr, bk, int(nextCap))
	return nil
}
