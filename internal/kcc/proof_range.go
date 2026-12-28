package kcc

import (
	"cmp"
	"maps"
	"math"
	"math/big"
)

// A numeric value denotes the immutable value of a computation, not a slot.
// A store replaces the slot's number. Facts about its old value still apply to
// saved lengths and previously passed arguments, never to a new unknown value.
// Endpoints are immutable and arbitrary precision, including SIZE_MAX on x64.
type interval struct{ lo, hi *big.Int }
type origin struct {
	initial    interval
	unsignedOf *number // only a non-narrowing conversion of a signed value
}
type number struct {
	k   kind
	id  *origin
	off int64
}
type difference struct{ x, y *origin }
type calculation struct {
	op   string
	x, y number
}
type rangeProof struct {
	// Most loop guards narrow just the counter. Immutable endpoints
	// can be copied with the branch, without sharing a mutable map.
	first    *origin
	bound    interval
	limits   map[*origin]interval
	edges    map[difference]int64 // x-y <= limit
	excluded map[[2]number]bool
	computed map[calculation]number
}

var (
	zeroInt   = big.NewInt(0)
	oneInt    = big.NewInt(1)
	fullRange = [...]interval{
		{big.NewInt(math.MinInt32), big.NewInt(math.MaxInt32)},
		{zeroInt, big.NewInt(math.MaxUint32)},
		{big.NewInt(math.MinInt64), big.NewInt(math.MaxInt64)},
		{zeroInt, new(big.Int).SetUint64(math.MaxUint64)},
		signedByte:    {big.NewInt(math.MinInt8), big.NewInt(math.MaxInt8)},
		unsignedByte:  {zeroInt, big.NewInt(math.MaxUint8)},
		signedShort:   {big.NewInt(math.MinInt16), big.NewInt(math.MaxInt16)},
		unsignedShort: {zeroInt, big.NewInt(math.MaxUint16)},
		plainChar:     {big.NewInt(math.MinInt8), big.NewInt(math.MaxUint8)},
	}
)

func num(n int64) number { return number{off: n} }
func constantNumber(k kind, n int64) number {
	if k > u64 {
		return narrowLiteral(k, n)
	}
	if k == u64 && n < 0 {
		v := new(big.Int).SetUint64(uint64(n))
		return bounded(k, v, v)
	}
	return number{k: k, off: literalValue(k, n)}
}
func bounded(k kind, lo, hi *big.Int) number {
	if lo.Cmp(hi) == 0 && lo.IsInt64() {
		return number{k: k, off: lo.Int64()}
	}
	return number{k: k, id: &origin{initial: interval{lo, hi}}}
}
func unknownNumber(k kind) number { r := fullRange[k]; return bounded(k, r.lo, r.hi) }
func lowerInt(a, b *big.Int) *big.Int {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}
func upperInt(a, b *big.Int) *big.Int {
	if a.Cmp(b) > 0 {
		return a
	}
	return b
}

// Proof endpoints are immutable. Loop entry, step and exit tests often
// produce the same small endpoints even when the operand is symbolic.
func endpoint(n int64) *big.Int {
	switch n {
	case 0:
		return zeroInt
	case 1:
		return oneInt
	}
	return big.NewInt(n)
}

func addInt(a *big.Int, d int64) *big.Int {
	if d == 0 {
		return a
	}
	if a.IsInt64() {
		x := a.Int64()
		y := x + d
		if d > 0 && y > x || d < 0 && y < x {
			return endpoint(y)
		}
	}
	return new(big.Int).Add(a, big.NewInt(d))
}

// Compare a+d with b without constructing a new interval. Bounds outside
// int64 (in particular SIZE_MAX) retain the full precision of the proof.
func compareShifted(a *big.Int, d int64, b *big.Int) int {
	if d == 0 {
		return a.Cmp(b)
	}
	if a.IsInt64() && b.IsInt64() {
		x := a.Int64()
		y := x + d
		if d > 0 && y < x {
			return 1
		}
		if d < 0 && y > x {
			return -1
		}
		return cmp.Compare(y, b.Int64())
	}
	return addInt(a, d).Cmp(b)
}

func (i interval) fixed() bool { return i.lo.Cmp(i.hi) == 0 }
func (i interval) fits(k kind) bool {
	r := fullRange[k]
	return i.lo.Cmp(r.lo) >= 0 && i.hi.Cmp(r.hi) <= 0
}
func (r *rangeProof) bounds(id *origin) interval {
	if r.first == id {
		return r.bound
	}
	if b, ok := r.limits[id]; ok {
		return b
	}
	return id.initial
}
func (r *rangeProof) span(x number) interval {
	if x.id == nil {
		v := endpoint(x.off)
		return interval{v, v}
	}
	b := r.bounds(x.id)
	return interval{addInt(b.lo, x.off), addInt(b.hi, x.off)}
}
func (r *rangeProof) exact(x number) (int64, bool) {
	if x.id == nil {
		return x.off, true
	}
	b := r.bounds(x.id)
	if b.fixed() {
		if v := addInt(b.lo, x.off); v.IsInt64() {
			return v.Int64(), true
		}
	}
	return 0, false
}

// Test the shifted endpoints in place. A nonzero offset never changes
// whether an interval is a singleton, or the order of its endpoints.
func (r *rangeProof) fitsNumber(x number, k kind) bool {
	if x.id == nil {
		n := big.NewInt(x.off)
		return (interval{n, n}).fits(k)
	}
	b, target := r.bounds(x.id), fullRange[k]
	return compareShifted(b.lo, x.off, target.lo) >= 0 && compareShifted(b.hi, x.off, target.hi) <= 0
}

func (r *rangeProof) copy() rangeProof {
	return rangeProof{first: r.first, bound: r.bound, limits: maps.Clone(r.limits), edges: maps.Clone(r.edges),
		excluded: maps.Clone(r.excluded), computed: maps.Clone(r.computed)}
}

func (r *rangeProof) typedNumber(x number, t proofType) number {
	if !t.logical {
		return r.convertNumber(x, t.k)
	}
	if r.equal(x, num(0)) {
		return num(0)
	}
	if r.less(x, num(0), true) || r.less(num(0), x, true) {
		return num(1)
	}
	if r.less(num(0), x, false) && r.less(x, num(1), false) {
		return r.convertNumber(x, i32)
	}
	return bounded(i32, zeroInt, oneInt)
}

func (r *rangeProof) convertNumber(x number, k kind) number {
	if x.k == k {
		return x
	}
	if x.id == nil && k <= u64 {
		return constantNumber(k, x.off)
	}
	if k != plainChar && r.fitsNumber(x, k) {
		x.k = k
		return x
	}
	b := r.span(x)
	if k == plainChar {
		if b.lo.Sign() < 0 || b.hi.Cmp(fullRange[signedByte].hi) > 0 {
			return unknownNumber(k)
		}
		x.k = k
		return x
	}
	if b.fixed() {
		return constantNumber(k, b.lo.Int64())
	}
	v := unknownNumber(k)
	if !x.k.unsigned() && k.unsigned() && (!x.k.wide() || k.wide()) {
		original := x // Only this branch needs to retain an input.
		v.id.unsignedOf = &original
	}
	return v
}

// Keep offsets small enough that subtraction, negation and adding one cannot
// overflow. If a relation is too expensive to represent, drop the precision.
const maxOffset = 1 << 45

func (r *rangeProof) less(x, y number, strict bool) bool {
	// Compare just the upper and lower endpoints that can decide the
	// ordering. A literal used only by Cmp need not escape to the heap.
	var c int
	switch {
	case x.id == nil && y.id == nil:
		return x.off < y.off || !strict && x.off == y.off
	case x.id == nil:
		c = -compareShifted(r.bounds(y.id).lo, y.off, big.NewInt(x.off))
	case y.id == nil:
		c = compareShifted(r.bounds(x.id).hi, x.off, big.NewInt(y.off))
	default:
		d, ok := r.edges[difference{x.id, y.id}]
		if x.id == y.id {
			d, ok = 0, true
		}
		if ok && (d+x.off < y.off || !strict && d+x.off == y.off) {
			return true
		}
		// Only symbolic offsets are bounded by maxOffset. Subtracting
		// them here keeps the arbitrary-precision endpoints intact.
		c = compareShifted(r.bounds(x.id).hi, x.off-y.off, r.bounds(y.id).lo)
	}
	return c < 0 || !strict && c == 0
}
func (r *rangeProof) equal(x, y number) bool { return r.less(x, y, false) && r.less(y, x, false) }
func (r *rangeProof) distinct(x, y number) bool {
	x.k, y.k = 0, 0
	return r.excluded[[2]number{x, y}] || r.excluded[[2]number{y, x}] || r.less(x, y, true) || r.less(y, x, true)
}
func (r *rangeProof) restrict(x number, b interval) bool {
	a := r.span(x)
	lo, hi := upperInt(a.lo, b.lo), lowerInt(a.hi, b.hi)
	if lo.Cmp(hi) > 0 {
		return false
	}
	if x.id != nil && (lo.Cmp(a.lo) != 0 || hi.Cmp(a.hi) != 0) {
		narrowed := interval{addInt(lo, -x.off), addInt(hi, -x.off)}
		if r.first == nil || r.first == x.id {
			r.first, r.bound = x.id, narrowed
		} else {
			if r.limits == nil {
				r.limits = make(map[*origin]interval)
			}
			r.limits[x.id] = narrowed
		}
		// (unsigned)i < N also proves nonnegativity of i if N fits in
		// the original signed domain. Never invert a truncating cast.
		if original := x.id.unsignedOf; original != nil && narrowed.fits(original.k) {
			if !r.restrict(*original, narrowed) {
				return false
			}
		}
	}
	return true
}

// Add one difference constraint to a transitively closed graph. A shortest
// path that uses the new edge needs it at most once. A path whose cost would
// exceed the bounded graph budget simply does not become a proof.
func (r *rangeProof) addEdge(x, y *origin, d int64) {
	// The first edge has no other paths to extend.
	if r.edges == nil {
		r.edges = make(map[difference]int64)
		if x != y && d >= -maxOffset && d <= maxOffset {
			r.edges[difference{x, y}] = d
		}
		return
	}
	if len(r.edges) >= 256 {
		return
	}
	before, after := map[*origin]int64{x: 0}, map[*origin]int64{y: 0}
	for e, v := range r.edges {
		if e.y == x {
			before[e.x] = v
		}
		if e.x == y {
			after[e.y] = v
		}
	}
	if len(before)*len(after)+len(r.edges) > 512 {
		return
	}
	for a, l := range before {
		for b, h := range after {
			v := l + d + h
			if a != b && v >= -maxOffset && v <= maxOffset {
				key := difference{a, b}
				if old, ok := r.edges[key]; !ok || v < old {
					r.edges[key] = v
				}
			}
		}
	}
}

// Only a symbolic operand can be narrowed. For a guard such as i < n
// with literal n, construct n-1 directly. At the int64 limits use the
// same arbitrary-precision arithmetic as for two symbolic operands.
func (r *rangeProof) restrictOrder(x, y number, step int64) bool {
	if y.id == nil && y.off >= math.MinInt64+step {
		return r.restrict(x, interval{r.span(x).lo, endpoint(y.off - step)})
	}
	if x.id == nil && x.off <= math.MaxInt64-step {
		return r.restrict(y, interval{endpoint(x.off + step), r.span(y).hi})
	}
	a, b := r.span(x), r.span(y)
	return (x.id == nil || r.restrict(x, interval{a.lo, addInt(b.hi, -step)})) &&
		(y.id == nil || r.restrict(y, interval{addInt(a.lo, step), b.hi}))
}

func (r *rangeProof) assumeOrder(x, y number, strict bool) bool {
	if x.id == nil && y.id == nil {
		return r.less(x, y, strict)
	}
	if !strict && r.distinct(x, y) {
		strict = true
	}
	if r.less(y, x, !strict) {
		return false
	}
	var step int64
	if strict {
		step = 1
	}
	if !r.restrictOrder(x, y, step) {
		return false
	}
	if x.id != nil && y.id != nil && x.id != y.id {
		r.addEdge(x.id, y.id, y.off-x.off-step)
	}
	for _, v := range []number{x, y} {
		if v.id == nil || v.id.unsignedOf == nil {
			continue
		}
		src := *v.id.unsignedOf
		if src.id != nil && r.bounds(v.id).fits(src.k) {
			r.addEdge(v.id, src.id, src.off)
			r.addEdge(src.id, v.id, -src.off)
		}
	}
	// A later guard such as n <= 4 also tightens i in an earlier i < n.
	// The graph already contains the transitive edges. Use a snapshot of
	// the endpoints so the result does not depend on map iteration order.
	for _, id := range []*origin{x.id, y.id} {
		if id == nil {
			continue
		}
		limit := r.bounds(id)
		for edge, d := range r.edges {
			if edge.y == id {
				v := number{id: edge.x}
				if !r.restrict(v, interval{r.bounds(edge.x).lo, addInt(limit.hi, d)}) {
					return false
				}
			}
			if edge.x == id {
				v := number{id: edge.y}
				if !r.restrict(v, interval{addInt(limit.lo, -d), r.bounds(edge.y).hi}) {
					return false
				}
			}
		}
	}
	return true
}
func (r *rangeProof) assume(x, y number, op string) bool {
	switch op {
	case "<":
		return r.assumeOrder(x, y, true)
	case "<=":
		return r.assumeOrder(x, y, false)
	case ">":
		return r.assumeOrder(y, x, true)
	case ">=":
		return r.assumeOrder(y, x, false)
	case "==":
		return !r.distinct(x, y) && r.assumeOrder(x, y, false) && r.assumeOrder(y, x, false)
	case "!=":
		if r.equal(x, y) {
			return false
		}
		if r.less(x, y, false) {
			return r.assumeOrder(x, y, true)
		}
		if r.less(y, x, false) {
			return r.assumeOrder(y, x, true)
		}
		if len(r.excluded) < 256 {
			if r.excluded == nil {
				r.excluded = make(map[[2]number]bool)
			}
			x.k, y.k = 0, 0
			r.excluded[[2]number{x, y}] = true
		}
		return true
	}
	panic("unexpected comparison")
}

func (r *rangeProof) common(x, y number) (number, number) {
	k := max(promoted(x.k), promoted(y.k))
	return r.convertNumber(x, k), r.convertNumber(y, k)
}

func (r *rangeProof) shiftNumber(x number, delta *big.Int, k kind) number {
	if x.id != nil && delta.IsInt64() && delta.Int64() >= -maxOffset && delta.Int64() <= maxOffset {
		d := x.off + delta.Int64()
		if d >= -maxOffset && d <= maxOffset {
			b, target := r.bounds(x.id), fullRange[k]
			if compareShifted(b.lo, d, target.lo) < 0 || compareShifted(b.hi, d, target.hi) > 0 {
				return unknownNumber(k)
			}
			return number{k: k, id: x.id, off: d}
		}
	}
	b := r.span(x)
	lo, hi := new(big.Int).Add(b.lo, delta), new(big.Int).Add(b.hi, delta)
	if !(interval{lo, hi}).fits(k) {
		return unknownNumber(k)
	}
	return bounded(k, lo, hi)
}

func (r *rangeProof) arithmetic(at token, op string, x, y number) number {
	if op != "<<" && op != ">>" {
		x, y = r.common(x, y)
	} else {
		x, y = r.convertNumber(x, promoted(x.k)), r.convertNumber(y, promoted(y.k))
	}
	k := x.k
	if x.id == nil && y.id == nil {
		if v, ok := foldInteger(binaryOperator(op).op, k, x.off, y.off); ok {
			return constantNumber(k, v)
		}
		at.fail("expression %s has undefined integer arithmetic. Cannot prove memory access safety", op)
	}
	a, b := r.span(x), r.span(y)
	if a.fixed() && b.fixed() {
		if v, ok := foldInteger(binaryOperator(op).op, k, a.lo.Int64(), b.lo.Int64()); ok {
			return constantNumber(k, v)
		}
		at.fail("expression %s has undefined integer arithmetic. Cannot prove memory access safety", op)
	}
	key := calculation{op, x, y}
	if existing, ok := r.computed[key]; ok {
		return existing
	}
	var lo, hi *big.Int
	switch op {
	case "+":
		if b.fixed() {
			return r.shiftNumber(x, b.lo, k)
		}
		if a.fixed() {
			return r.shiftNumber(y, a.lo, k)
		}
		lo, hi = new(big.Int).Add(a.lo, b.lo), new(big.Int).Add(a.hi, b.hi)
	case "-":
		if b.fixed() {
			return r.shiftNumber(x, new(big.Int).Neg(b.lo), k)
		}
		if x.id != nil && x.id == y.id {
			return constantNumber(k, x.off-y.off)
		}
		lo, hi = new(big.Int).Sub(a.lo, b.hi), new(big.Int).Sub(a.hi, b.lo)
		if r.less(y, x, true) {
			lo = upperInt(lo, oneInt)
		} else if r.less(y, x, false) {
			lo = upperInt(lo, zeroInt)
		}
	case "*":
		if a.fixed() && a.lo.Cmp(oneInt) == 0 {
			return y
		}
		if b.fixed() && b.lo.Cmp(oneInt) == 0 {
			return x
		}
		if a.lo.Sign() >= 0 && b.lo.Sign() >= 0 {
			lo, hi = new(big.Int).Mul(a.lo, b.lo), new(big.Int).Mul(a.hi, b.hi)
		}
	case "/":
		if a.lo.Sign() >= 0 && b.lo.Sign() > 0 {
			lo, hi = new(big.Int).Quo(a.lo, b.hi), new(big.Int).Quo(a.hi, b.lo)
		}
	case "%":
		if b.lo.Sign() > 0 {
			lo, hi = zeroInt, addInt(b.hi, -1)
			if a.lo.Sign() < 0 {
				lo = new(big.Int).Neg(hi)
			}
			if a.lo.Sign() >= 0 && a.hi.Cmp(b.lo) < 0 {
				return x
			}
		}
	case "&":
		if b.lo.Sign() >= 0 {
			lo, hi = zeroInt, b.hi
		}
		if a.lo.Sign() >= 0 {
			if hi == nil {
				lo, hi = zeroInt, a.hi
			} else {
				hi = lowerInt(hi, a.hi)
			}
		}
	}
	if lo != nil && (interval{lo, hi}).fits(k) {
		v := bounded(k, lo, hi)
		// Repeated pure computations, such as a[i % n] on both sides
		// of a store, refer to the same element until an operand changes.
		if v.id != nil && len(r.computed) < 256 {
			if r.computed == nil {
				r.computed = make(map[calculation]number)
			}
			r.computed[key] = v
			switch op {
			case "%":
				if y.id != nil {
					r.addEdge(v.id, y.id, y.off-1)
				}
			case "-", "/", "&":
				if x.id != nil && (op == "-" && b.lo.Sign() >= 0 || op != "-" && a.lo.Sign() >= 0) {
					d := x.off
					if op == "-" && b.lo.Sign() > 0 || op == "/" && a.lo.Sign() > 0 && b.lo.Cmp(oneInt) > 0 {
						d--
					}
					r.addEdge(v.id, x.id, d)
				}
			}
		}
		return v
	}
	return unknownNumber(k)
}
