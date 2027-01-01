//go:build arm64 && vj_ndeclink && !vj_nondec

#include "textflag.h"

// Linked-syso trampolines, used only by instrumentation PGO collection (see
// ndec_init_linked.go). The instrumented artifact is linked by Go's linker,
// so these call the exported symbols directly instead of through function
// pointers into a mapped blob. The frame and the SUB keep C away from the
// saved frame pointers; see trampoline_arm64.s.
//
// stackReserve commits Go stack headroom for the deeper entries; the
// instrumented C frames only grow past the production ones.

TEXT ·stackReserve(SB), $256-0
    RET

// func vjNdecDOMParseCounted(ctx unsafe.Pointer)
// C: void ndec_dom_parse_counted(NdecDomContext *ctx)
TEXT ·vjNdecDOMParseCounted(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_dom_parse_counted(SB)
	ADD  $16, RSP
	RET

// func vjNdecDOMBuild(ctx unsafe.Pointer)
// C: void ndec_dom_build(NdecDomContext *ctx)
TEXT ·vjNdecDOMBuild(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_dom_build(SB)
	ADD  $16, RSP
	RET

// func vjNdecBindParse(ctx unsafe.Pointer)
// C: void ndec_bind_parse(NdecBindContext *ctx)
TEXT ·vjNdecBindParse(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_bind_parse(SB)
	ADD  $16, RSP
	RET

// func vjNdecBindParseStream(ctx unsafe.Pointer)
// C: void ndec_bind_parse_stream(NdecBindMachine *ctx)
TEXT ·vjNdecBindParseStream(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_bind_parse_stream(SB)
	ADD  $16, RSP
	RET

// func vjNdecWindowScan(ctx unsafe.Pointer)
// C: void ndec_window_scan(NdecWindowScanCtx *ctx)
TEXT ·vjNdecWindowScan(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_window_scan(SB)
	ADD  $16, RSP
	RET

// func vjNdecFmtParse(ctx unsafe.Pointer)
// C: void ndec_fmt_parse(NdecFmtContext *ctx)
TEXT ·vjNdecFmtParse(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_fmt_parse(SB)
	ADD  $16, RSP
	RET

// func vjNdecValid(ctx unsafe.Pointer)
// C: void ndec_valid(NdecValidContext *ctx)
TEXT ·vjNdecValid(SB), NOSPLIT, $0-8
	MOVD ctx+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   ndec_valid(SB)
	ADD  $16, RSP
	RET
