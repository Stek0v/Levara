//go:build !purego && go1.27

#include "textflag.h"

// Four independent NEON accumulators, 16 floats per iteration.
// func dotBlocks(x, y *float32, blocks int) float32
TEXT ·dotBlocks(SB), NOSPLIT, $0-28
	MOVD	x+0(FP), R0
	MOVD	y+8(FP), R1
	MOVD	blocks+16(FP), R2
	VEOR	V0.B16, V0.B16, V0.B16
	VEOR	V1.B16, V1.B16, V1.B16
	VEOR	V2.B16, V2.B16, V2.B16
	VEOR	V3.B16, V3.B16, V3.B16

loop:
	VLD1.P	64(R0), [V4.S4, V5.S4, V6.S4, V7.S4]
	VLD1.P	64(R1), [V16.S4, V17.S4, V18.S4, V19.S4]
	VFMLA	V4.S4, V16.S4, V0.S4
	VFMLA	V5.S4, V17.S4, V1.S4
	VFMLA	V6.S4, V18.S4, V2.S4
	VFMLA	V7.S4, V19.S4, V3.S4
	SUBS	$1, R2
	BNE	loop

	VFADD	V0.S4, V1.S4, V0.S4
	VFADD	V2.S4, V3.S4, V2.S4
	VFADD	V0.S4, V2.S4, V0.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	VFADDP	V0.S4, V0.S4, V0.S4
	FMOVS	F0, ret+24(FP)
	RET
