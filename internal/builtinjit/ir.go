// Package builtinjit 将数值型 C++ 子集和 Wasm 热点循环编译为宿主机器码。每个值占用一个固定的 8 字节槽。
// Package builtinjit compiles a numeric C++ subset and hot Wasm loops to native code. Each value occupies a fixed 8-byte slot.
package builtinjit

import (
	"fmt"
	"maps"

	"kaede/internal/kcc/jitir"
)

// 限制单次编译和会话保留的中间代码。跳转和槽偏移都能用有符号 32 位数表示。
// Bound both new and retained IR. All branch and slot offsets fit in signed 32 bits.
const (
	MaxSource = 1 << 20
	maxOps    = 32768
	maxSlots  = 32768
	maxDepth  = 128
)

// A source has at most MaxSource bytes. Positions fit in 32 bits even
// at EOF and are repeated in every token, instruction and runtime event.
type position struct{ line, column int32 }

func sourcePosition(line, column int) position {
	return position{int32(line), int32(column)}
}

type CompileError struct {
	position
	detail string
}

func (e *CompileError) Error() string {
	return fmt.Sprintf("%d:%d: %s", e.line, e.column, e.detail)
}

// 只有编译诊断可中断递归下降。编译器自身的异常仍交给 Go 处理。
// Only compilation diagnostics abort recursive descent. Internal faults still propagate.
func (at position) fail(format string, args ...any) {
	panic(&CompileError{at, fmt.Sprintf(format, args...)})
}

type kind uint8

const (
	invalid kind = iota
	boolean
	integer
	wide
	real
	// Only signatures and persisted session variables need these tags.
	// Native instructions use integer/wide plus the operation's signedness.
	unsignedInt
	unsignedWide
	// Storage-only tags for LP64 aliases retained between REPL inputs.
	nativeLong
	nativeUnsignedLong
)

type value struct {
	slot int
	kind kind
}

type binding struct {
	value
	constant bool
}

// 每条指令至多写入一个槽。target 是指令序号，只有代码生成器负责计算字节偏移。
// Each instruction writes at most one slot. Only the emitter translates target indices into byte offsets.
type instruction struct {
	op         string
	at         position
	dst, x, y  value
	bits       uint64
	target     int
	text       string
	wrap       bool  // Wasm and unsigned KCC integers wrap at operand width.
	when       int8  // 条件更新的真分支为 1，假分支为 -1。Guarded update on true (1) or false (-1).
	loopGuard  bool  // 仅标记 for 和 while 的入口条件。Only mark the entry test of a for or while loop.
	heapProven bool  // KCC proved the subscript and its allocation together.
	fixedIndex int32 // One-based literal element, only usable with heapProven.
}

type routine struct {
	code     []instruction
	slots    int
	params   []value
	result   value
	checked  bool // This definition and all its inlined callees passed KCC.
	native   bool // Contains a loop or heap allocation, including inlined code.
	template jitir.Template
}

const shortHelper = 3

// Keep small file helpers together. Retained REPL definitions should
// not reserve instruction space for the lifetime of the session.
func (c *compiler) helper(small bool) *routine {
	if c.interactive || !small {
		return new(routine)
	}
	body := new(struct {
		routine
		args [2]value
		ops  [shortHelper]instruction
	})
	body.params, body.code = body.args[:0], body.ops[:0]
	return &body.routine
}

// A single definition is copied by value with the snapshot. Create a
// map only for a second definition, preserving REPL copy-on-write.
type routines struct {
	name   string
	single *routine
	many   map[string]*routine
}

func (r *routines) count() int {
	if r.single != nil {
		return 1
	}
	return len(r.many)
}

func (r *routines) get(name string) *routine {
	if r.many != nil {
		return r.many[name]
	}
	if name == r.name {
		return r.single
	}
	return nil
}

type scope map[string]binding

// 会话只保留顶层变量和已检查的函数体。函数不捕获调用方的局部变量。
// A session keeps only top-level variables and checked function bodies. Functions have no captures.
type Session struct {
	globals   scope
	data      []uint64
	functions routines
	ops       int
}

type loop struct {
	next   int
	breaks []int
}

type compiler struct {
	*routine
	tokens          []token
	scopes          []scope
	locals          *fileLocals
	functions       routines
	constants       map[value]uint64 // Literal const locals of this compilation, never a runtime sample.
	retained        int
	loop            *loop
	depth           uint16 // enter checks maxDepth before descending.
	interactive     bool
	sharedGlobals   bool
	sharedFunctions bool
	unchecked       bool // Includes dependencies retained by earlier REPL inputs.
	mixed           bool // Both frontends contributed, not a KCC safety proof.
	pending         map[jitir.Template]token
}

func (c *compiler) allocate(k kind) value {
	if c.slots >= maxSlots {
		c.here().fail("variables and temporaries exceed the limit of %d", maxSlots)
	}
	v := value{c.slots, k}
	c.slots++
	return v
}

func (c *compiler) emit(i instruction) int {
	if len(c.code) >= maxOps {
		i.at.fail("expanded program exceeds the limit of %d instructions", maxOps)
	}
	c.code = append(c.code, i)
	return len(c.code) - 1
}

func (c *compiler) literal(k kind, bits uint64) value {
	dst := c.allocate(k)
	c.emit(instruction{op: "literal", at: c.here().position, dst: dst, bits: bits})
	return dst
}

func (c *compiler) assign(at position, dst, src value) {
	if src.kind == real && (dst.kind == wide || dst.kind == integer) {
		at.fail("the built-in JIT does not support conversion from double to an integer")
	}
	c.emit(instruction{op: "move", at: at, dst: dst, x: src})
}

func (c *compiler) convert(at position, v value, k kind) value {
	if v.kind == k {
		return v
	}
	dst := c.allocate(k)
	c.assign(at, dst, v)
	return dst
}

func (c *compiler) branch(op string, condition value, target int) int {
	return c.emit(instruction{op: op, at: c.here().position, x: condition, target: target})
}

func (c *compiler) patch(index int) {
	c.code[index].target = len(c.code)
}

// 函数只能调用先前定义的函数。展开时平移局部槽和跳转目标，运行时无需操作宿主调用栈。
// Only earlier definitions are callable. Relocate slots and branches when inlining to avoid a native call stack.
func (c *compiler) inline(name token, f *routine, args []value) value {
	if f.template != nil {
		name.fail("%s requires KCC to verify borrowing at the call site. Wrap it in an integer function before using the builtin backend", name.s)
	}
	if len(args) != len(f.params) {
		name.fail("%s requires %d arguments", name.s, len(f.params))
	}
	if c.slots+f.slots > maxSlots || len(c.code)+len(args)+len(f.code) > maxOps {
		name.fail("expanding %s exceeds the built-in JIT compilation limit", name.s)
	}
	base := c.slots
	c.slots += f.slots
	c.native = c.native || f.native
	for i, v := range args {
		param := f.params[i]
		param.slot += base
		c.assign(name.position, param, v)
	}
	start := len(c.code)
	// The entire expansion was checked against maxOps above. Relocate
	// only the new copy, never the routine retained for another call.
	c.code = append(c.code, f.code...)
	for i := start; i < len(c.code); i++ {
		ins := &c.code[i]
		ins.dst.slot += base
		ins.x.slot += base
		ins.y.slot += base
		ins.target += start
	}
	result := f.result
	result.slot += base
	return result
}

func (s *Session) compile(source string, interactive bool) (*compiler, error) {
	return s.compileWith(source, interactive, Options{})
}

func (s *Session) compileWith(source string, interactive bool, opt Options) (c *compiler, err error) {
	defer func() {
		if r := recover(); r != nil {
			if e, ok := r.(*CompileError); ok {
				c, err = nil, e
				return
			}
			panic(r)
		}
	}()
	return s.selectEngine(source, interactive, opt)
}

// The entry routine and its scope stack live exactly as long as this
// snapshot. Retained helpers still own separate routines.
type compileInput struct {
	compiler
	entry routine
	first [2]scope
}

func (s *Session) snapshot(tokens []token, interactive bool) *compiler {
	return new(compileInput).init(s, tokens, interactive)
}

// A failed compilation or execution must leave the previous REPL input
// intact. Share immutable names until a new declaration needs a private map.
func (work *compileInput) init(s *Session, tokens []token, interactive bool) *compiler {
	work.routine = &work.entry
	work.slots = len(s.data)
	work.first[0] = s.globals
	work.scopes, work.functions = work.first[:1], s.functions
	work.sharedGlobals, work.sharedFunctions = s.globals != nil, s.functions.many != nil
	work.retained, work.tokens, work.interactive = s.ops, tokens, interactive
	return &work.compiler
}

// Short files can share token storage with the snapshot. Reserve space
// for a few output operations only on the smallest inputs. A compact
// loop may emit many more instructions, so let the frontend size it.
func (s *Session) start(source string, checked, interactive bool) (*compiler, bool) {
	if !interactive && len(source) <= 96 {
		var input *compileInput
		var tokens []token
		switch {
		case len(source) <= 36:
			w := new(struct {
				compileInput
				words [24]token
				ops   [4]instruction
			})
			input, tokens, w.entry.code = &w.compileInput, w.words[:0], w.ops[:0]
		case len(source) <= 72:
			w := new(struct {
				compileInput
				words [40]token
			})
			input, tokens = &w.compileInput, w.words[:0]
		default:
			w := new(struct {
				compileInput
				words [56]token
			})
			input, tokens = &w.compileInput, w.words[:0]
		}
		tokens, regions := scriptTokens(source, checked, tokens)
		return input.init(s, tokens, false), regions
	}
	tokens, regions := tokenize(source, checked, interactive)
	return s.snapshot(tokens, interactive), regions
}

func (c *compiler) retain(name token, f *routine) {
	c.retained += len(f.code) + len(f.params)
	if f.template != nil {
		c.retained += f.template.RetainedTokens()
	}
	if c.retained > maxOps {
		name.fail("total function size exceeds %d instructions", maxOps)
	}
	table := &c.functions
	if c.sharedFunctions {
		table.many = maps.Clone(table.many)
		c.sharedFunctions = false
	}
	if table.many == nil {
		if table.single == nil {
			table.name, table.single = name.s, f
			return
		}
		table.many = map[string]*routine{table.name: table.single}
		table.name, table.single = "", nil
	}
	table.many[name.s] = f
}

func (s *Session) commit(c *compiler, data []uint64) {
	globals := c.scopes[0]
	if c.sharedGlobals {
		// The named slots still form a compact prefix in their old order.
		next := append([]uint64(nil), data[:len(globals)]...)
		*s = Session{globals, next, c.functions, c.retained}
		return
	}
	next := make([]uint64, 0, len(globals))
	for name, b := range globals {
		next = append(next, data[b.slot])
		b.slot = len(next) - 1
		globals[name] = b
	}
	*s = Session{globals, next, c.functions, c.retained}
}
