package builtinjit

import (
	"context"
	"io"
	"slices"
)

// REPL binds one frontend and one safety policy for the entire session.
// Session.EvalWithOptions still allows the caller to switch engines on
// individual inputs, without sharing any cached proof between frontends.
type REPL struct {
	state   Session
	options Options
	stats   Stats
	recent  [4]*preparedInput
	next    int
}

type preparedInput struct {
	source  string
	stats   Stats
	image   *image
	initial []uint64 // only the private suffix, never a snapshot of globals
}

func NewREPL(options Options) *REPL {
	options.Stats = nil
	return &REPL{options: options}
}

func (r *REPL) Reset() {
	*r = REPL{options: r.options}
}

func (r *REPL) Eval(ctx context.Context, source string, out io.Writer, report *Stats) error {
	opt := r.options
	opt.Stats = report
	if opt.Mode == Builtin || opt.Mode == "" {
		return r.state.EvalWithOptions(ctx, source, out, opt)
	}
	if opt.Stats == nil {
		opt.Stats = &r.stats
	}
	return r.state.execute(ctx, source, out, true, opt, r)
}

func (r *REPL) lookup(source string) *preparedInput {
	for _, p := range r.recent {
		if p != nil && p.source == source {
			return p
		}
	}
	return nil
}

// A checked statement group is proved for every possible value of each
// global. A new declaration can change names, types or slot numbering and
// therefore invalidates every prepared input. Keep the retained size bounded
// separately from the compiler's single-input limits.
func (r *REPL) changed(c *compiler) bool {
	return len(r.state.globals) != len(c.scopes[0]) || r.state.functions.count() != c.functions.count()
}

func (r *REPL) prepare(source string, st Stats, c *compiler, a *image, slots []uint64) *preparedInput {
	if st.Engine != KCC || c.unchecked || r.changed(c) || len(source) > 8192 || len(slots) > 4096 || len(a.events) > 256 || len(a.code) > 32768 {
		return nil
	}
	return &preparedInput{source, st, a, slices.Clone(slots[len(r.state.data):])}
}

func (r *REPL) remember(c *compiler, p *preparedInput) {
	if r.changed(c) {
		r.recent = [4]*preparedInput{}
		r.next = 0
	} else if p != nil {
		r.recent[r.next] = p
		r.next = (r.next + 1) % len(r.recent)
	}
}

func (p *preparedInput) run(ctx context.Context, globals []uint64, out io.Writer) error {
	// A fresh frame, arena and executable mapping are owned by this run.
	// A trap or failed output must leave committed global values intact.
	slots := make([]uint64, len(globals)+len(p.initial))
	copy(slots, globals)
	copy(slots[len(globals):], p.initial)
	if err := p.image.run(ctx, slots, out); err != nil {
		return err
	}
	copy(globals, slots)
	return nil
}
