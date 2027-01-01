//go:build !vj_noencvm && !vj_encvmlink

#include "textflag.h"

// Trampolines from Go ABI0 to ARM64 C ABI for the encvm entries.
// AAPCS64 and Apple arm64 pass integer arguments identically, the single
// context pointer travels in X0, and the entries return void, so one blob
// built for linux/arm64 serves every arm64 OS with zero adaptation.
//
// The blob is mapped at runtime, not linked, so each trampoline loads its
// entry point from a c* function-pointer var and calls through it. R16 is the
// AAPCS64 IP0 scratch register, caller save in both ABIs.
//
// On arm64 a Go function keeps the R29 it was entered with in the word right
// below its SP, and C code stores its own frame from SP down. Branching to C on
// the caller's SP therefore overwrites that word, the caller returns with a
// garbage R29, and the runtime faults when the execution tracer or the block
// profiler unwinds by frame pointer. So each trampoline is a real call:
//
//   - the BL makes the assembler open a 16-byte frame even for $0. It holds LR
//     at 0(RSP), and its upper word is the caller's saved R29
//   - the assembler saves the trampoline's own R29 at -8(RSP); SUB $16 puts
//     that word above the SP that C receives
//   - the runtime's traceback expects the return address at 0(RSP), so LR is
//     stored again at the lowered RSP
//
// C takes no stack arguments, so it never stores at or above that SP. These 32
// bytes come out of the nosplit headroom (STACK_BUDGET in native/common.mk).
//
// stackReserve commits Go stack headroom for the exec chains; the canonical
// blob runs the same frames on every OS, so one budget (developed against
// the linux chain) serves every consumer.

TEXT ·stackReserve(SB), $256-0
    RET

// func vjVMExecFull(ctx unsafe.Pointer)
// C: void vj_vm_exec_full(VjExecCtx *ctx)
TEXT ·vjVMExecFull(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	MOVD ·cVMExecFull(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	RET

// func vjVMExecFast(ctx unsafe.Pointer)
// C: void vj_vm_exec_fast(VjExecCtx *ctx)
TEXT ·vjVMExecFast(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	MOVD ·cVMExecFast(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	RET

// func vjVMExecCompact(ctx unsafe.Pointer)
// C: void vj_vm_exec_compact(VjExecCtx *ctx)
TEXT ·vjVMExecCompact(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	MOVD ·cVMExecCompact(SB), R16
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   (R16)
	ADD  $16, RSP
	RET
