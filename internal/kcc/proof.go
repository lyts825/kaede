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
		return fmt.Errorf("%w: no source files to check", ErrUnsupported)
	}
	if len(sources) > MaxProgramSources {
		return fmt.Errorf("%w: more than 1024 translation units", ErrUnsupported)
	}
	if !supportedTarget(target) {
		return fmt.Errorf("%w: target %s", ErrUnsupported, target)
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
			return fmt.Errorf("%w: source is limited to 1 MiB per file and 16 MiB across all checked files", ErrUnsupported)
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
	c := checker{size: u64, sourceProof: true, budget: proofBudget}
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
	size        kind
	sourceProof bool // Apply C/C++ source rules beyond the script proof subset.
	budget      int
	file        string
	stack       []*procedure
	trace       []*expression
	order       []*procedure
	jitUses     map[*procedure]bool
	jitWrites   map[*variable]bool
	jitRoot     jitBounds
	jitHere     *jitBounds
	elements    []element // unused cells, private to this analysis
}

func (c *checker) charge(at token, n int) {
	c.budget -= n
	if c.budget < 0 {
		at.fail("memory checking exceeded the analysis budget. Split the function or simplify its control flow")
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
				at := c.trace[i].at
				f := c.stack[i]
				file := f.unit.name
				if file != "" {
					file += ":"
				}
				err = fmt.Errorf("%w\n  call site %s%d:%d (%s)", err, file, at.line, at.column, f.at.s)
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
					f.at.fail("function %s has multiple external definitions", f.at.s)
				}
				public[f.at.s] = f
			}
			defs = append(defs, f)
			if len(defs) > 4096 {
				f.at.fail("combined checking exceeds the limit of 4096 functions")
			}
		}
	}
	if len(defs) == 0 {
		token{line: 1, column: 1}.fail("no function definition available to check")
	}
	for _, f := range defs {
		c.file = f.unit.name
		for _, e := range f.calls {
			d := f.unit.funcs[e.at.s]
			if d.body == nil && !d.static {
				d = public[e.at.s]
			}
			if d == nil || d.body == nil {
				e.at.fail("call to %s lacks a function definition to check. Borrowing and deallocation cannot be verified", e.at.s)
			}
			if !sameSignature(e.callee, d) {
				e.at.fail("function %s has inconsistent declarations and definitions across files", e.at.s)
			}
			e.callee = d
		}
		c.liveness(f.body, liveSet{}, liveSet{}, liveSet{})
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
	if len(f.params) == 0 {
		c.invoke(newProofState(c), f, nil, nil)
		return
	}
	c.checkArguments(f)
}

func (c *checker) checkArguments(f *procedure) {
	var local [2]value
	args := local[:0]
	for _, v := range f.params {
		if v.typ.mode != numberForm {
			v.at.fail("cannot prove the lifetime and capacity of external parameter %s. Provide a caller that can be checked", v.at.s)
		}
		args = append(args, numeric(unknownNumber(v.typ.k)))
	}
	c.invoke(newProofState(c), f, nil, args)
}

func (c *checker) acyclic(f *procedure, depth int) {
	c.file = f.unit.name
	if depth >= 64 {
		f.at.fail("call depth exceeds 64 levels")
	}
	if f.visit == 1 {
		f.at.fail("recursive call to %s lacks a verifiable lifetime contract", f.at.s)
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
