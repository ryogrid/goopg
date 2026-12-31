package jit

import "time"

// Instrumentation is JitInstrumentation.
type Instrumentation struct {
	CreatedFunctions int
	Generation       time.Duration
	Deform           time.Duration // included in Generation
	Inlining         time.Duration
	Optimization     time.Duration
	Emission         time.Duration
}

// Add is InstrJitAgg.
func (i *Instrumentation) Add(o Instrumentation) {
	i.CreatedFunctions += o.CreatedFunctions
	i.Generation += o.Generation
	i.Deform += o.Deform
	i.Inlining += o.Inlining
	i.Optimization += o.Optimization
	i.Emission += o.Emission
}

// Total is the time spent on the JIT, as EXPLAIN shows it.
func (i *Instrumentation) Total() time.Duration {
	return i.Generation + i.Inlining + i.Optimization + i.Emission
}
