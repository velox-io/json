//go:build !vj_nolookup

#include "textflag.h"

// Trampolines from Go ABI0 to ARM64 C ABI for the ndec_lookup C API.
// AAPCS64 and Apple arm64 pass integer arguments identically, args in X0..X2
// and the return in X0, so one blob built for linux/arm64 serves every
// arm64 OS. After the call, X0 moves into the return slot at NAME+off(FP).
//
// The blob is mapped at runtime, not linked, so each trampoline loads its
// entry point from a c* function-pointer var and calls through it. R16 is
// the AAPCS64 IP0 scratch register, caller save in both ABIs.
//
// On arm64 a Go function keeps the R29 it was entered with in the word right
// below its SP, and C code stores its own frame from SP down. Branching to C on
// the caller's SP therefore overwrites that word, the caller returns with a
// garbage R29, and the runtime faults when the execution tracer or the block
// profiler unwinds by frame pointer. So each trampoline keeps C below both
// words:
//
//   - the BL makes the assembler open a 16-byte frame even for $0. It holds LR
//     at 0(RSP), and its upper word is the caller's saved R29
//   - the assembler saves the trampoline's own R29 at -8(RSP); SUB $16 puts
//     that word above the SP that C receives
//   - the runtime's traceback expects the return address at 0(RSP), so LR is
//     stored again at the lowered RSP
//
// C takes no stack arguments, so it never stores at or above that SP.

// func vjLookupSizeFor(cfg *Config) uintptr
// C: size_t ndec_lookup_size_for(const ndec_lookup_config *cfg)
// Args: cfg=X0. Ret: X0.
TEXT ·vjLookupSizeFor(SB), NOSPLIT, $0-16
	MOVD cfg+0(FP), R0
	MOVD ·cLookupSizeFor(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	MOVD R0, ret+8(FP)
	RET

// func vjLookupScratchSize() uintptr
// C: size_t ndec_lookup_scratch_size(void)
// Ret: X0.
TEXT ·vjLookupScratchSize(SB), NOSPLIT, $0-8
	MOVD ·cLookupScratchSize(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	MOVD R0, ret+0(FP)
	RET

// func vjLookupInit(storage unsafe.Pointer, storageSize uintptr, cfg *Config) int32
// C: int ndec_lookup_init(ndec_lookup *storage, size_t storage_size,
//                         const ndec_lookup_config *cfg)
// Args: X0=storage, X1=storageSize, X2=cfg. Ret: X0 (int -> low 32 bits).
TEXT ·vjLookupInit(SB), NOSPLIT, $0-28
	MOVD storage+0(FP), R0
	MOVD storageSize+8(FP), R1
	MOVD cfg+16(FP), R2
	MOVD ·cLookupInit(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	MOVW R0, ret+24(FP)
	RET

// func vjLookupGetTier(storage unsafe.Pointer) uint32
// C: ndec_lookup_tier ndec_lookup_get_tier(const ndec_lookup *l)
// Args: X0=storage. Ret: X0 (int -> low 32 bits).
TEXT ·vjLookupGetTier(SB), NOSPLIT, $0-12
	MOVD storage+0(FP), R0
	MOVD ·cLookupGetTier(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	MOVW R0, ret+8(FP)
	RET

// func vjLookupFootprint(storage unsafe.Pointer) uintptr
// C: size_t ndec_lookup_footprint(const ndec_lookup *l)
// Args: X0=storage. Ret: X0.
TEXT ·vjLookupFootprint(SB), NOSPLIT, $0-16
	MOVD storage+0(FP), R0
	MOVD ·cLookupFootprint(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	MOVD R0, ret+8(FP)
	RET
