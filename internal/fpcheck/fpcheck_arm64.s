#include "textflag.h"

// func links(maxLink uintptr) (link, saved uintptr)
TEXT ·links(SB), NOSPLIT, $0-24
	MOVD maxLink+0(FP), R3
	MOVD $0, R1
	MOVD (R29), R2
	SUB  R29, R2, R0        // a falling link wraps past maxLink
	CMP  R3, R0
	BHI  done
	TST  $7, R2
	BNE  done
	MOVD (R2), R1
	SUB  R29, R1

done:
	MOVD R0, link+8(FP)
	MOVD R1, saved+16(FP)
	RET

// func scribblePC() uintptr
TEXT ·scribblePC(SB), NOSPLIT, $0-8
	MOVD $scribble<>(SB), R0
	MOVD R0, ret+0(FP)
	RET

// The value is odd, so it is never a valid frame pointer.
TEXT scribble<>(SB), NOSPLIT|NOFRAME, $0-0
	MOVD $1, R0
	SUB  $16, RSP
	STP  (R0, R0), (RSP)
	ADD  $16, RSP
	RET

// func walk(maxLink, maxDepth uintptr) (depth, at, next uintptr)
TEXT ·walk(SB), NOSPLIT, $0-40
	MOVD maxLink+0(FP), R3
	MOVD maxDepth+8(FP), R4
	MOVD $0, R0             // depth
	MOVD R29, R1            // at

loop:
	MOVD $0, R2             // next
	CMP  R4, R0
	BEQ  done
	MOVD (R1), R2
	CBZ  R2, done
	TST  $7, R2
	BNE  done
	SUB  R1, R2, R5         // a falling link wraps past maxLink
	CBZ  R5, done
	CMP  R3, R5
	BHI  done
	MOVD R2, R1
	ADD  $1, R0
	B    loop

done:
	MOVD R0, depth+16(FP)
	MOVD R1, at+24(FP)
	MOVD R2, next+32(FP)
	RET
