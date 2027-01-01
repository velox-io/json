//go:build arm64 && !windows && vj_encvmlink && !vj_noencvm

#include "textflag.h"

// Linked-syso trampolines, used only by instrumentation PGO collection (see
// encvm_init_linked.go). The instrumented artifact is linked by Go's linker,
// so these call the exported symbols directly instead of through function
// pointers into a mapped blob. The frame and the SUB keep C away from the
// saved frame pointers; see trampoline_arm64.s.
//
// stackReserve commits Go stack headroom for the exec chains; the
// instrumented C frames only grow past the production ones.

TEXT ·stackReserve(SB), $256-0
    RET

// func vjVMExecFull(ctx unsafe.Pointer)
// C: void vj_vm_exec_full(VjExecCtx *ctx)
TEXT ·vjVMExecFull(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   vj_vm_exec_full(SB)
	ADD  $16, RSP
	RET

// func vjVMExecFast(ctx unsafe.Pointer)
// C: void vj_vm_exec_fast(VjExecCtx *ctx)
TEXT ·vjVMExecFast(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   vj_vm_exec_fast(SB)
	ADD  $16, RSP
	RET

// func vjVMExecCompact(ctx unsafe.Pointer)
// C: void vj_vm_exec_compact(VjExecCtx *ctx)
TEXT ·vjVMExecCompact(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   vj_vm_exec_compact(SB)
	ADD  $16, RSP
	RET
