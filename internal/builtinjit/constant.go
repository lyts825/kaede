package builtinjit

import (
	"context"
	"io"
	"math"
)

// Only consider short scripts after frontend selection, borrow checking
// and inlining. Follow known forward edges, never a loop or heap access.
// Record each print at its original position, even if the slot is written
// again. No output is visible until every operation has been proved safe.
type constantPrint struct {
	ins  *instruction
	bits uint64
}

const maxConstantOps = 32

func (c *compiler) constantMain(ctx context.Context, out io.Writer) (bool, error) {
	var values [maxConstantOps]uint64
	var defined uint32
	var prints [6]constantPrint
	n := 0
	for pc := 0; pc < len(c.code); pc++ {
		i := &c.code[pc]
		if i.x.kind != invalid && defined&(1<<i.x.slot) == 0 {
			return false, nil
		}
		if i.op == "print" || i.op == "endl" {
			if n == len(prints) {
				return false, nil
			}
			prints[n] = constantPrint{i, values[i.x.slot]}
			n++
			continue
		}
		var x uint64
		switch i.op {
		case "jump", "zero", "nonzero":
			if i.loopGuard || i.target <= pc || i.target > len(c.code) ||
				i.op != "jump" && i.x.kind != boolean {
				return false, nil
			}
			if i.op == "jump" || (values[i.x.slot] == 0) == (i.op == "zero") {
				pc = i.target - 1
			}
			continue
		case "literal":
			if defined&(1<<i.dst.slot) != 0 {
				return false, nil
			}
			x = i.bits
		case "move":
			x = values[i.x.slot]
			if i.dst.kind == real && i.x.kind != real {
				x = math.Float64bits(float64(int64(x)))
			} else if i.dst.kind == boolean || i.x.kind == real && i.dst.kind != real {
				return false, nil
			}
		case "extend_u":
			x = uint64(uint32(values[i.x.slot]))
		case "==", "!=", "<", "<=", ">", ">=":
			if defined&(1<<i.y.slot) == 0 || i.x.kind != i.y.kind || i.x.kind != integer && i.x.kind != wide {
				return false, nil
			}
			if constantComparison(i.op, int64(values[i.x.slot]), int64(values[i.y.slot])) {
				x = 1
			}
		case "+", "-", "*", "/":
			if defined&(1<<i.y.slot) == 0 || i.x.kind != i.dst.kind || i.y.kind != i.dst.kind {
				return false, nil
			}
			if i.dst.kind == real {
				var ok bool
				x, ok = constantFloat(i.op, values[i.x.slot], values[i.y.slot])
				if !ok {
					return false, nil
				}
				break
			}
			if i.op == "/" || i.dst.kind != integer && i.dst.kind != wide {
				return false, nil
			}
			// Two signed 32-bit values, including their product, fit int64.
			// Leave wider operands and any possible trap to native code.
			a, b := int64(values[i.x.slot]), int64(values[i.y.slot])
			if a != int64(int32(a)) || b != int64(int32(b)) {
				return false, nil
			}
			switch i.op {
			case "+":
				x = uint64(a + b)
			case "-":
				x = uint64(a - b)
			case "*":
				x = uint64(a * b)
			}
			if !i.wrap && i.dst.kind == integer && uint64(int32(x)) != x {
				return false, nil
			}
		default:
			return false, nil
		}
		if i.dst.kind == integer {
			x = uint64(int32(x))
		}
		values[i.dst.slot] = x
		defined |= 1 << i.dst.slot
	}
	return true, writeConstants(ctx, out, prints[:n], int32(values[c.result.slot]))
}

func constantComparison(op string, a, b int64) bool {
	switch op {
	case "==":
		return a == b
	case "!=":
		return a != b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	default:
		return a >= b
	}
}

// Match one scalar SSE2 operation per instruction. Keep the rounded
// binary64 bits in the slot before consuming them in another operation.
func constantFloat(op string, x, y uint64) (uint64, bool) {
	a, b := math.Float64frombits(x), math.Float64frombits(y)
	var z float64
	switch op {
	case "+":
		z = a + b
	case "-":
		z = a - b
	case "*":
		z = a * b
	case "/":
		if b == 0 {
			return 0, false
		}
		z = a / b
	}
	return math.Float64bits(z), !math.IsNaN(z) && !math.IsInf(z, 0)
}

// Match the native entry and per-event cancellation checks, including
// std::endl. A write failure takes precedence over the main return value.
func writeConstants(ctx context.Context, out io.Writer, prints []constantPrint, status int32) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var o scriptOutput
	var err error
	for _, v := range prints {
		i := v.ins
		e := event{op: i.op, x: value{kind: i.x.kind}, text: i.text, unsigned: i.wrap}
		err = o.write(out, &e, []uint64{v.bits})
		if err != nil {
			break
		}
		if err = ctx.Err(); err != nil {
			break
		}
	}
	if flush := o.flush(out); err == nil {
		err = flush
	}
	if err == nil && status != 0 {
		return &ExitError{status}
	}
	return err
}
