package builtinjit

import (
	"math"
	"math/bits"
)

func literalDouble(i instruction) float64 {
	if i.dst.kind == real {
		return math.Float64frombits(i.bits)
	}
	return float64(int64(i.bits))
}

// 非零正规数的最低有效位对应的二进制指数。零可在任意尺度上表示。
// The exponent of the least significant set bit of a normal number. Zero fits any scale.
func binaryUnit(x float64) int {
	if x == 0 {
		return math.MaxInt
	}
	mantissa := math.Float64bits(x)&((1<<52)-1) | 1<<52
	return math.Ilogb(x) - 52 + bits.TrailingZeros64(mantissa)
}

// 以同一 2 的幂为单位，逐段证明每一步都能用 53 位精确表示。
// 段内同号，检查两端就能覆盖所有中间值。跨零时必须分别验证两段。
// Express the initial value and term unit as multiples of the same power of two.
// Each segment is monotone, so both endpoints bound every intermediate addition.
// Check both segments even if their final deltas cancel.
func exactSeries(entry uint64, unit float64, segments [2]int64) (uint64, bool) {
	x := math.Float64frombits(entry)
	if entry == 1<<63 || unit == 0 || math.IsNaN(unit) || math.IsInf(unit, 0) || math.IsNaN(x) || math.IsInf(x, 0) {
		return 0, false
	}
	power := min(binaryUnit(x), binaryUnit(unit))
	if power < -1022 {
		return 0, false
	}
	const limit = 1 << 53
	a, b := math.Ldexp(x, -power), math.Ldexp(unit, -power)
	if math.Abs(a) > limit || math.Abs(b) > limit {
		return 0, false
	}
	sum, step := int64(a), int64(b)
	bound := int64(limit) / int64(math.Abs(b))
	for _, n := range segments {
		if n < -bound || n > bound {
			return 0, false
		}
		sum += n * step
		if sum < -limit || sum > limit || math.IsInf(math.Ldexp(float64(sum), power), 0) {
			return 0, false
		}
	}
	return math.Float64bits(math.Ldexp(float64(sum), power)), true
}

// 固定加数不一定能与初值共用 53 位有效数字。对符号和指数相同的三个
// 连续值，浮点间距固定。若加数恰好落在两个刻度的中点，第一次舍入后
// 尾数为偶数，以后每步的刻度差仍与第二步相同。只跳过当前指数区间的
// 内部，边界和过零处逐次做加法。限制编译工作量，证明失败则保留原循环。
// With a constant addend, three consecutive values in the same signed binade
// have uniform spacing. In a halfway case the first rounded result is even,
// so the second stride in ULPs repeats. Stay strictly inside the binade.
// Take real additions at boundaries and bound the total work at compile time.
func repeatDouble(entry uint64, step float64, n int64) (uint64, bool) {
	const frac = uint64(1<<52 - 1)
	normal := func(x float64) bool {
		magnitude := math.Abs(x)
		return magnitude >= 0x1p-1022 && magnitude <= math.MaxFloat64
	}
	x := math.Float64frombits(entry)
	if !normal(step) || x != 0 && !normal(x) {
		return 0, false
	}
	for phase := 0; n > 0 && phase < 256; phase++ {
		prev := math.Float64bits(x)
		a := x + step
		if math.IsInf(a, 0) {
			return 0, false
		}
		n--
		if n == 0 || x == a {
			return math.Float64bits(a), true
		}
		x = a + step
		if math.IsInf(x, 0) {
			return 0, false
		}
		n--
		u, v := math.Float64bits(a), math.Float64bits(x)
		if n == 0 || a == x {
			return v, true
		}
		if prev>>52 != u>>52 || u>>52 != v>>52 || u>>52&0x7ff == 0 || u&frac == 0 || v&frac == 0 {
			continue
		}
		delta := int64(v - u)
		var count int64
		if delta > 0 {
			count = int64(frac-(v&frac)) / delta
		} else {
			count = int64((v&frac)-1) / -delta
		}
		count = min(count, n)
		x = math.Float64frombits(v + uint64(count*delta))
		n -= count
	}
	return math.Float64bits(x), n == 0
}
