package wasirun

import (
	"encoding/binary"
	"math/bits"
)

// 小函数只展开一层。按序读一次形参的函数可以直接消费调用栈上的实参。
// 重复读取或乱序读形参时，实参必须全是连续的短 local.get。
// Inline one level only. A prefix that reads every parameter once in order
// consumes the caller's stack directly. Otherwise require plain local arguments.
type inlineFunc struct {
	target           *functionSite
	code             section
	gets             uint64 // 需重映射的操作数字节。Offsets of parameter bytes to remap.
	typeID           uint32
	arity            byte
	ref              byte // 内联体中唯一 call 的位置加一。One-based call offset, zero if absent.
	called, repeated bool
}

func inlineCandidate(body section, params []byte) inlineFunc {
	if len(body) < 2 || len(body) > 64 || body[0] != 0 || body[len(body)-1] != 0xb || len(params) > 8 {
		return inlineFunc{}
	}
	for _, t := range params {
		if t < 0x7c || t > 0x7f {
			return inlineFunc{}
		}
	}
	code := body[1 : len(body)-1]
	var gets, prefix uint64
	var ref byte
	for s := code; len(s) != 0; {
		off := len(code) - len(s)
		op := s[0]
		switch {
		case op == 0x20:
			if len(s) < 2 || int(s[1]) >= len(params) {
				return inlineFunc{}
			}
			gets |= 1 << (off + 1)
			if off == 2*int(s[1]) {
				prefix |= 1 << (off + 1)
			}
			s = s[2:]
			continue
		case op == 0x10 && ref == 0:
			ref = byte(off + 1)
		case op == 0x1a || op == 0x1b || op >= 0x28 && op <= 0x3e || op >= 0x41 && op <= 0xc4:
		default:
			return inlineFunc{}
		}
		if _, err := s.instruction(); err != nil {
			return inlineFunc{}
		}
	}
	if prefix == gets && bits.OnesCount64(prefix) == len(params) {
		if ref != 0 {
			ref -= byte(2 * len(params))
		}
		return inlineFunc{code: code[2*len(params):], ref: ref}
	}
	return inlineFunc{code: code, gets: gets, arity: byte(len(params)), ref: ref}
}

type inlinePass struct {
	hasMix bool
	calls  int
	first  uint32
	funcs  []inlineFunc
	budget int
}

func (p *inlinePass) target(index uint32, repeated bool) *functionSite {
	if p == nil || p.calls == 0 || index < p.first || index-p.first >= uint32(len(p.funcs)) {
		return nil
	}
	f := p.funcs[index-p.first].target
	// 给每个短函数单独设限，避免高扇入调用点挤占改写预算。
	// Limit expansion per helper as well as across the whole module.
	if f != nil && f.reg != nil {
		if !repeated || f.uses >= 12 {
			return nil
		}
		f.uses++
	}
	if f != nil {
		p.calls--
	}
	return f
}

// 只在解码过的 call 处替换，不修改函数表、导出或 ref.func。每次替换至少
// 扣掉一个单位，限制恒等函数和空函数的展开次数。
// Replace decoded direct calls only. Leave function identity intact for tables,
// exports and ref.func. Charge even empty expansions against the module budget.
// 同时返回展开后保留的 call 的位置加一。Return its one-based offset in the edited body.
func (p *inlinePass) expand(out section, original, before section, run int, next *int) (section, int) {
	idx, n := binary.Uvarint(before[1:])
	if idx < uint64(p.first) || idx-uint64(p.first) >= uint64(len(p.funcs)) {
		return out, 0
	}
	f := &p.funcs[idx-uint64(p.first)]
	if f.code == nil || int(f.arity) > run || p.budget < len(f.code)+1 {
		return out, 0
	}
	p.budget -= len(f.code) + 1
	off := len(original) - len(before)
	args := off - 2*int(f.arity)
	if out == nil {
		out = make(section, 0, len(original)+len(f.code))
	}
	out = append(out, original[*next:args]...)
	*next = off + 1 + n
	base := len(out)
	out = append(out, f.code...)
	for mask := f.gets; mask != 0; mask &= mask - 1 {
		i := base + bits.TrailingZeros64(mask)
		out[i] = original[args+2*int(out[i])+1]
	}
	if f.ref != 0 {
		return out, base + int(f.ref)
	}
	return out, 0
}
