//go:build linux || windows

#include "textflag.h"

// 每次进入都重置循环预算。生成的叶函数不改动栈，也不回调 Go。
// Reset the loop budget at each entry. Generated leaves never adjust SP or call Go.
TEXT ·enterCode(SB),NOSPLIT,$0-20
    MOVQ entry+0(FP), AX
    MOVQ slots+8(FP), DI
    MOVL $65536, R8
    CALL AX
    MOVL AX, ret+16(FP)
    RET
