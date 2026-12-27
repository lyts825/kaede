package kcc

import "math"

// opConst does not read x. During parsing this tag distinguishes an evaluated
// expression from a raw literal for the pre-optimization instruction budget.
const foldedExpression = -1

type constantValue struct {
	value  int64
	folded bool
}

func literalValue(k kind, v int64) int64 {
	switch k {
	case i32:
		return int64(int32(v))
	case u32:
		return int64(uint32(v))
	}
	return v
}

// k is the promoted operand type. For shifts the count retains its own type.
// Unsigned results wrap at k's width. Leave overflow, invalid shifts and
// divisions that might trap in the original control flow.
func foldInteger(op opcode, k kind, x, y int64) (int64, bool) {
	lo, hi, width := int64(math.MinInt64), int64(math.MaxInt64), 64
	if !k.wide() {
		lo, hi, width = math.MinInt32, math.MaxInt32, 32
	}
	signed := !k.unsigned()
	x = literalValue(k, x)
	if op != opShl && op != opShr {
		y = literalValue(k, y)
	}
	var v int64
	switch op {
	case opAdd:
		if signed && (y > 0 && x > hi-y || y < 0 && x < lo-y) {
			return 0, false
		}
		v = x + y
	case opSub:
		if signed && (y < 0 && x > hi+y || y > 0 && x < lo+y) {
			return 0, false
		}
		v = x - y
	case opMul:
		v = x * y
		if signed && (v < lo || v > hi || y == -1 && x == lo || y != 0 && v/y != x) {
			return 0, false
		}
	case opDiv, opRem:
		if y == 0 || signed && x == lo && y == -1 {
			return 0, false
		}
		if op == opDiv {
			if signed {
				v = x / y
			} else {
				v = int64(uint64(x) / uint64(y))
			}
		} else {
			if signed {
				v = x % y
			} else {
				v = int64(uint64(x) % uint64(y))
			}
		}
	case opAnd:
		v = x & y
	case opOr:
		v = x | y
	case opXor:
		v = x ^ y
	case opShl, opShr:
		if y < 0 || y >= int64(width) || signed && x < 0 {
			return 0, false
		}
		if op == opShl {
			if signed && x > hi>>y {
				return 0, false
			}
			v = x << y
		} else {
			v = int64(uint64(x) >> y)
		}
	default:
		return 0, false
	}
	return literalValue(k, v), true
}
