package kcc

import (
	"errors"
	"fmt"

	"kaede/internal/platform"
)

const (
	MaxProgramBytes   = 16 << 20
	MaxProgramSources = 1024
	proofBudget       = 8_000_000
)

// Source is one complete translation unit. Name is used only for diagnostics.
// Callers must compile exactly Data using the same language, target and headers.
type Source struct {
	Name string
	Data []byte
	CPP  bool
}

// CheckProgram verifies all calls inside the supplied program. An external
// declaration alone conveys neither a lifetime nor a length contract.
func CheckProgram(sources []Source, target string) error {
	if len(sources) == 0 {
		return fmt.Errorf("%w: 没有可检查的源码", ErrUnsupported)
	}
	if len(sources) > MaxProgramSources {
		return fmt.Errorf("%w: 翻译单元超过 1024 个", ErrUnsupported)
	}
	if !supportedTarget(target) {
		return fmt.Errorf("%w: 目标 %s", ErrUnsupported, target)
	}
	simple := true
	var names map[string]bool
	if len(sources) > 1 {
		names = make(map[string]bool)
	}
	var total int
	for _, src := range sources {
		total += len(src.Data)
		if len(src.Data) > MaxSourceBytes || total > MaxProgramBytes {
			return fmt.Errorf("%w: 每个源文件最多 1 MiB，联合检查最多 16 MiB", ErrUnsupported)
		}
		funcs, err := checkedFunctions(src.Data, src.CPP, target)
		if err != nil {
			if errors.Is(err, ErrMemorySafety) {
				return sourceError(src.Name, err)
			}
			simple = false
		}
		if simple && names != nil {
			// The fast parser emits only external definitions. Let the
			// program checker locate an ambiguous definition or excess.
			for _, f := range funcs {
				if names[f.name] || len(names) >= 4096 {
					simple = false
					break
				}
				names[f.name] = true
			}
		}
	}
	if simple {
		return nil
	}
	return checkExtended(sources, target)
}

func checkExtended(sources []Source, target string) error {
	c := checker{size: u64, budget: proofBudget}
	if target == platform.WASITarget {
		c.size = u32
	}
	return c.check(sources, target)
}

func sourceError(name string, err error) error {
	if name == "" {
		return err
	}
	return fmt.Errorf("%s:%w", name, err)
}

type checker struct {
	size      kind
	budget    int
	file      string
	stack     []*procedure
	trace     []token
	order     []*procedure
	jitUses   map[*procedure]bool
	jitWrites map[*variable]bool
}

func (c *checker) charge(at token, n int) {
	c.budget -= n
	if c.budget < 0 {
		at.fail("内存检查超出分析预算，请拆分函数或简化控制流")
	}
}

func (c *checker) check(sources []Source, target string) (err error) {
	defer func() {
		if v := recover(); v != nil {
			e, ok := v.(parseError)
			if !ok {
				panic(v)
			}
			err = sourceError(c.file, e.error)
			for i := len(c.trace) - 1; i >= 0; i-- {
				at := c.trace[i]
				f := c.stack[i]
				file := f.unit.name
				if file != "" {
					file += ":"
				}
				err = fmt.Errorf("%w\n  调用位置 %s%d:%d (%s)", err, file, at.line, at.column, f.at.s)
			}
			if !errors.Is(err, ErrMemorySafety) {
				err = fmt.Errorf("%w: %v", ErrUnsupported, err)
			}
		}
	}()
	var defs []*procedure
	public := make(map[string]*procedure)
	for _, src := range sources {
		c.file = src.Name
		u := parseProof(src, target)
		c.charge(token{line: 1, column: 1}, u.tokens*4)
		for _, f := range u.definitions {
			if !f.static {
				if public[f.at.s] != nil {
					f.at.fail("函数 %s 有多个外部定义", f.at.s)
				}
				public[f.at.s] = f
			}
			defs = append(defs, f)
			if len(defs) > 4096 {
				f.at.fail("联合检查的函数数超过 4096 个")
			}
		}
	}
	if len(defs) == 0 {
		token{line: 1, column: 1}.fail("缺少可检查的函数定义")
	}
	for _, f := range defs {
		c.file = f.unit.name
		for _, e := range f.calls {
			d := f.unit.funcs[e.at.s]
			if d.body == nil && !d.static {
				d = public[e.at.s]
			}
			if d == nil || d.body == nil {
				e.at.fail("调用 %s 缺少可检查的函数定义，无法证明借用及释放行为", e.at.s)
			}
			if !sameSignature(e.callee, d) {
				e.at.fail("函数 %s 的跨文件声明与定义不一致", e.at.s)
			}
			e.callee = d
		}
		c.liveness(f.body, nil, nil, nil)
	}
	for i := len(defs) - 1; i >= 0; i-- {
		c.acyclic(defs[i], 0)
	}
	// Callers come first. Even a helper mentioned only inside sizeof or a
	// dead branch must receive a check. Each actual call is still analyzed.
	for i := len(c.order) - 1; i >= 0; i-- {
		f := c.order[i]
		if f.checked {
			continue
		}
		c.checkRoot(f)
	}
	return nil
}

// Check a callable entry for all possible values of its integer arguments.
func (c *checker) checkRoot(f *procedure) {
	c.file = f.unit.name
	var args []value
	for _, v := range f.params {
		if v.typ.mode != numberForm {
			v.at.fail("无法证明外部参数 %s 的生命周期与容量，请提供可检查的调用方", v.at.s)
		}
		args = append(args, numeric(unknownNumber(v.typ.k)))
	}
	c.invoke(newProofState(c), f, token{}, args)
}

func (c *checker) acyclic(f *procedure, depth int) {
	c.file = f.unit.name
	if depth >= 64 {
		f.at.fail("调用深度超过 64 层")
	}
	if f.visit == 1 {
		f.at.fail("递归调用 %s 缺少可验证的生命周期契约", f.at.s)
	}
	if f.visit == 2 {
		return
	}
	f.visit = 1
	for _, e := range f.calls {
		c.acyclic(e.callee, depth+1)
	}
	f.visit = 2
	c.order = append(c.order, f)
}
