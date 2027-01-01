//go:build darwin && arm64

#include "textflag.h"

// void pthread_jit_write_protect_np(int enabled)
//
// Calls into libSystem. The BL gives this function a frame, and SUB $16 puts
// the R29 it saves at -8(RSP) above the SP that C receives, so C cannot
// overwrite it or the one the caller keeps below its own SP. Traceback expects
// the return address at 0(RSP), so LR is stored there again.
TEXT ·pthreadJitWriteProtect(SB), NOSPLIT, $0-4
	MOVW enabled+0(FP), R0
	SUB  $16, RSP
	MOVD R30, (RSP)
	BL   _pthread_jit_write_protect_np(SB)
	ADD  $16, RSP
	RET
