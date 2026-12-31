package jit

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"slices"
)

// Class is the kind of the values that a register holds (03 §2). Each register has a
// null flag as well.
type Class uint8

const (
	ClassNone Class = iota // only the null flag
	ClassBool              // 0 or 1
	ClassInt               // int2, int4, int8, oid
	ClassTime              // microseconds since 2000-01-01: date, timestamp, timestamptz
	ClassDec               // mantissa and scale of a numeric
	ClassStr               // where a string is, and its length in bytes
	numClasses
)

// ColumnKind says how the stored form of a column becomes a value.
type ColumnKind uint8

const (
	ColumnOpaque ColumnKind = iota // no value: stepped over, or tested for NULL
	ColumnBool
	ColumnInt2
	ColumnInt4
	ColumnInt8
	ColumnOid // unsigned
	ColumnDate
	ColumnTimestamp // or timestamptz
	ColumnNumeric
	ColumnText // varlena: text, varchar, bpchar
	ColumnName
	ColumnChar // "char"
	numColumnKinds
)

var columnKinds = [numColumnKinds]struct {
	class Class
	len   int16 // attlen, 0 for any
}{
	ColumnBool:      {ClassBool, 1},
	ColumnInt2:      {ClassInt, 2},
	ColumnInt4:      {ClassInt, 4},
	ColumnInt8:      {ClassInt, 8},
	ColumnOid:       {ClassInt, 4},
	ColumnDate:      {ClassTime, 4},
	ColumnTimestamp: {ClassTime, 8},
	ColumnNumeric:   {ClassDec, -1},
	ColumnText:      {ClassStr, -1},
	ColumnName:      {ClassStr, 64},
	ColumnChar:      {ClassStr, 1},
}

// Class is the class of the values of such a column, ClassNone if it has none.
func (k ColumnKind) Class() Class { return columnKinds[k].class }

// Column is what deforming needs of an attribute (CompactAttribute).
type Column struct {
	Len   int16 // attlen, -1 for a varlena
	Align uint8 // attalignby
	Kind  ColumnKind
}

// Reg is the number of a register: PostgreSQL's resvalue and resnull of a step.
type Reg uint16

// Op is the operation of a step. The names and the meaning are those of ExprEvalOp
// (execExpr.h); a step that has an operand of PostgreSQL's in memory names a register.
type Op uint8

const (
	EEOP_DONE_RETURN           Op = iota // the row passes; the last step
	EEOP_SCAN_FETCHSOME                  // locate the columns before Num
	EEOP_INNER_VAR                       // Out = column Num of the row, in a block (RowBlock)
	EEOP_OUTER_VAR                       // Out = constant Num, a column of the outer row
	EEOP_SCAN_VAR                        // Out = column Num
	EEOP_CONST                           // Out = constant Num
	EEOP_PARAM_EXEC                      // the same, but the constant is written at each rescan
	EEOP_PARAM_EXTERN                    // likewise
	EEOP_ASSIGN_TMP                      // Out = Args[0]
	EEOP_FUNCEXPR_STRICT_1               // Out = Fn(Args[0])
	EEOP_FUNCEXPR_STRICT_2               // Out = Fn(Args[0], Args[1])
	EEOP_BOOL_AND_STEP_FIRST             // Args[0] is the argument, Args[1] anynull
	EEOP_BOOL_AND_STEP                   //
	EEOP_BOOL_AND_STEP_LAST              //
	EEOP_BOOL_OR_STEP_FIRST              //
	EEOP_BOOL_OR_STEP                    //
	EEOP_BOOL_OR_STEP_LAST               //
	EEOP_BOOL_NOT_STEP                   // Out = NOT Args[0]
	EEOP_QUAL                            // reject the row unless Args[0] is true
	EEOP_JUMP                            // to step Jump
	EEOP_JUMP_IF_NULL                    // if Args[0] is NULL
	EEOP_JUMP_IF_NOT_NULL                //
	EEOP_JUMP_IF_NOT_TRUE                // if Args[0] is false or NULL
	EEOP_NULLTEST_ISNULL                 // Out = Args[0] IS NULL
	EEOP_NULLTEST_ISNOTNULL              //
	EEOP_BOOLTEST_IS_TRUE                // Out = Args[0] IS TRUE
	EEOP_BOOLTEST_IS_NOT_TRUE            //
	EEOP_BOOLTEST_IS_FALSE               //
	EEOP_BOOLTEST_IS_NOT_FALSE           //
	EEOP_SCALARARRAYOP                   // Out = Args[0] = ANY (list Num), or <> ALL if Negate
	EEOP_GROUP_LOOKUP                    // the group of Keys, whose states the next steps take (LookupTupleHashEntry)
	EEOP_AGG_PLAIN_TRANS                 // the new state of aggregate Num, from Args[0] (Agg)
	numOps
)

// Fn is the function of an EEOP_FUNCEXPR_STRICT step. The class of the arguments
// selects the variant.
type Fn uint8

const (
	FnNone     Fn = iota
	FnEq          // the comparisons take two registers of the same class but bool
	FnNe          //
	FnLt          // strings are compared as memcmp does, as in the C collation
	FnLe          //
	FnGt          //
	FnGe          //
	FnAdd         // the arithmetic takes two integers or two decimals
	FnSub         //
	FnMul         //
	FnNeg         // unary minus
	FnIntToDec    // the cast int8 to numeric, with scale 0
	FnIntToInt    // the cast of an integer to one of the width
	numFns
)

// IsComparison reports whether f is one of the six comparisons.
func (f Fn) IsComparison() bool { return f >= FnEq && f <= FnGe }

// Step is ExprEvalStep.
type Step struct {
	Op     Op
	Fn     Fn
	Width  uint8   // of the type of an integer result: 2, 4 or 8
	Trim   [2]bool // compare Args[i], a bpchar, without its trailing blanks
	Negate bool
	Out    Reg
	Args   [2]Reg
	Num    int
	Jump   int // always forward
}

// Const describes a constant. Its value is not part of the program (Value).
type Const struct {
	Class Class
	// Elems is 0 for a single value. For an IN list it is 1 plus the number of its
	// elements, or listSorted if there are more than MaxLinearElems.
	Elems uint8
}

// MaxLinearElems is the length up to which an IN list is compared element by element, and
// so known to the code. A longer one is searched by halves: MIN_ARRAY_SIZE_FOR_HASHED_SAOP
// - 1.
const (
	MaxLinearElems = 8
	listSorted     = 255
)

// Sorted reports whether c is a list whose length the code does not know.
func (c Const) Sorted() bool { return c.Elems == listSorted }

// AggFn is the transition function of an aggregate.
type AggFn uint8

const (
	AggCountStar AggFn = iota // counts all rows, without an argument
	AggCount                  // counts the rows for which the argument, a bool, is true
	AggSum                    // of integers or decimals, with their number: also for avg
	AggMin                    // the later one of two that are equal, as decimals can differ in the scale
	AggMax                    //
	numAggFns
)

// Agg is an aggregate of the program. All but AggCountStar are strict. The step
// EEOP_AGG_PLAIN_TRANS computes the new state in registers. It is stored when the row
// passes, so that a redo in a later step finds all states without the row.
type Agg struct {
	Fn    AggFn
	Class Class // of the argument, ClassNone without one
}

// KernelKind is the kind of loop around a program (03 §5).
type KernelKind uint8

const (
	KernelScan     KernelKind = iota // K1: filter the tuples of a page and extract columns
	KernelJoin                       // K4: the join filter for an outer row and a block of inner rows
	KernelAgg                        // K2, with Keys K3: filter the tuples of a page and aggregate them
	KernelAggBatch                   // aggregate rows of any origin, whose groups are known, in a block
	numKernelKinds
)

// Aggregates reports whether the program has transitions, and no selection vector.
func (k KernelKind) Aggregates() bool { return k == KernelAgg || k == KernelAggBatch }

// OverBlock reports whether the rows of the kernel are in a RowBlock, not on a page.
func (k KernelKind) OverBlock() bool { return k == KernelJoin || k == KernelAggBatch }

// The limits of a program (03 §3.4); compiling takes longer than linear time.
const (
	MaxSteps         = 512
	MaxListElems     = 4096 // of all IN lists together
	MaxColumns       = 200
	MaxResults       = 64
	MaxAggs          = 64
	MaxOptimized     = 16 // columns up to which PGJIT_OPT3 has an effect: 0.1 s for 16, 0.6 s for 64
	MaxNumericDigits = 5  // base-10000 digits that a kernel reads; more give redo
	MaxNumericScale  = 16383
)

// KernelProgram is the counterpart of ExprState: the steps that decide about one row, as
// the executor makes them and a Provider translates them. It is not changed after New.
//
// The verdict of a row is reject (EEOP_QUAL), pass (EEOP_DONE_RETURN), or redo: a step
// that cannot give the exact result, for whatever reason, ends the program with it.
type KernelProgram struct {
	Kind    KernelKind
	Columns []Column // of the tuple, up to the last one that is fetched; of a block, only Kind
	Consts  []Const
	Regs    []Class
	Steps   []Step
	Results []Reg // the output columns of a row that passes, each set by EEOP_SCAN_VAR
	Aggs    []Agg // of KernelAgg and KernelAggBatch

	// Keys are the grouping columns of KernelAgg, none without GROUP BY, and Groups the
	// room for them, a power of 2. KernelAggBatch has only Groups.
	Keys   []Reg
	Groups int

	// NoBitmap makes less code, which leaves tuples with a null bitmap to redo. It is not
	// part of the key: programs that differ only in this share an Entry.
	NoBitmap bool

	key string
}

// NewKernelProgram returns p, which is complete, after checking it. An error is a program
// above the limits or a mistake of the executor.
func NewKernelProgram(p KernelProgram) (*KernelProgram, error) {
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("jit: invalid program: %w", err)
	}
	p.key = p.makeKey()
	return &p, nil
}

// Key implements Program.
func (p *KernelProgram) Key() string { return p.key }

// Functions implements Program. PostgreSQL has one function for the qual, or without one
// for the projection, and one that deforms the tuple for it. An aggregate has one more
// for the transitions, and with GROUP BY two for the hash and the comparison of the keys.
func (p *KernelProgram) Functions() (expressions, deforms int) {
	if len(p.Columns) > 0 && !p.Kind.OverBlock() {
		deforms = 1
	}
	expressions = 1
	if p.Kind == KernelAgg && slices.ContainsFunc(p.Steps, func(s Step) bool { return s.Op == EEOP_QUAL }) {
		expressions++
	}
	if len(p.Keys) > 0 {
		expressions += 2
	}
	return expressions, deforms
}

// RedoBitmaps reports whether NoBitmap has an effect.
func (p *KernelProgram) RedoBitmaps() bool {
	return p.NoBitmap && !p.Kind.OverBlock() && len(p.Columns) > 0
}

func (p *KernelProgram) makeKey() string {
	b := []byte{1, byte(p.Kind)}
	num := func(v int) { b = binary.AppendUvarint(b, uint64(v)) }
	flag := func(v bool) {
		if v {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
	}
	num(len(p.Columns))
	for _, c := range p.Columns {
		num(int(c.Len) + 1)
		b = append(b, c.Align, byte(c.Kind))
	}
	num(len(p.Consts))
	for _, c := range p.Consts {
		b = append(b, byte(c.Class), c.Elems)
	}
	num(len(p.Regs))
	for _, c := range p.Regs {
		b = append(b, byte(c))
	}
	num(len(p.Steps))
	for _, s := range p.Steps {
		b = append(b, byte(s.Op), byte(s.Fn), s.Width)
		flag(s.Trim[0])
		flag(s.Trim[1])
		flag(s.Negate)
		num(int(s.Out))
		num(int(s.Args[0]))
		num(int(s.Args[1]))
		num(s.Num)
		num(s.Jump)
	}
	num(len(p.Results))
	for _, r := range p.Results {
		num(int(r))
	}
	num(len(p.Aggs))
	for _, a := range p.Aggs {
		b = append(b, byte(a.Fn), byte(a.Class))
	}
	num(p.Groups)
	for _, r := range p.Keys { // up to the end
		num(int(r))
	}
	return string(b)
}

// regSet is a set of registers.
type regSet []uint64

func (s regSet) add(r Reg)      { s[r/64] |= 1 << (r % 64) }
func (s regSet) has(r Reg) bool { return s[r/64]>>(r%64)&1 != 0 }

// validate checks all that a provider relies on: the limits, the classes, that jumps go
// forward and into the program, that no jump leaves out an EEOP_SCAN_FETCHSOME, and that
// each register is set on every way to a step that reads it.
func (p *KernelProgram) validate() error {
	switch {
	case p.Kind >= numKernelKinds:
		return fmt.Errorf("kernel kind %d", p.Kind)
	case len(p.Steps) == 0 || len(p.Steps) > MaxSteps:
		return fmt.Errorf("%d steps", len(p.Steps))
	case len(p.Columns) > MaxColumns:
		return fmt.Errorf("%d columns", len(p.Columns))
	case len(p.Results) > MaxResults:
		return fmt.Errorf("%d results", len(p.Results))
	case len(p.Regs) > 2*MaxSteps || len(p.Consts) > MaxSteps:
		return fmt.Errorf("%d registers, %d constants", len(p.Regs), len(p.Consts))
	case p.Steps[len(p.Steps)-1].Op != EEOP_DONE_RETURN:
		return fmt.Errorf("the last step is not EEOP_DONE_RETURN")
	}
	block := p.Kind.OverBlock()
	if p.Kind != KernelScan && len(p.Results) > 0 {
		return fmt.Errorf("results of a kernel that has none")
	}
	if agg := p.Kind.Aggregates(); agg != (len(p.Aggs)+len(p.Keys) > 0) || len(p.Aggs) > MaxAggs {
		return fmt.Errorf("%d aggregates", len(p.Aggs))
	}
	if err := p.validateGroups(); err != nil {
		return err
	}
	for i, c := range p.Columns {
		if block && c.Kind < numColumnKinds && c == (Column{Kind: c.Kind}) {
			continue
		}
		if block || c.Kind >= numColumnKinds || bits.OnesCount8(c.Align) != 1 || c.Align > 8 || c.Len < -1 || c.Len == 0 {
			return fmt.Errorf("column %d: %+v", i, c)
		}
		if want := columnKinds[c.Kind].len; want != 0 && want != c.Len {
			return fmt.Errorf("column %d: %+v", i, c)
		}
	}
	for i, c := range p.Consts {
		list := c.Elems != 0
		if c.Class == ClassNone || c.Class >= numClasses || list && c.Class == ClassBool || c.Elems > MaxLinearElems+1 && !c.Sorted() {
			return fmt.Errorf("constant %d: %+v", i, c)
		}
	}
	for i, c := range p.Regs {
		if c >= numClasses {
			return fmt.Errorf("register %d: class %d", i, c)
		}
	}

	set := make(regSet, (len(p.Regs)+63)/64) // on the way to the current step
	jumped := make([]regSet, len(p.Steps))   // on the jumps to a step
	reached := true
	fetched, maxJump, aggs, lookups := 0, 0, 0, 0
	if block {
		fetched = len(p.Columns)
	}
	for i, s := range p.Steps {
		if in := jumped[i]; in != nil {
			for w := range set {
				if reached {
					set[w] &= in[w]
				} else {
					set[w] = in[w]
				}
			}
			reached = true
		}
		if !reached {
			return fmt.Errorf("step %d cannot be reached", i)
		}
		if err := p.validateStep(&s, i, set, &fetched, maxJump); err != nil {
			return fmt.Errorf("step %d (%+v): %w", i, s, err)
		}
		if s.Op == EEOP_GROUP_LOOKUP {
			if lookups++; lookups > 1 || aggs > 0 || i < maxJump || len(p.Keys) == 0 {
				return fmt.Errorf("step %d is another lookup, late or conditional", i)
			}
		}
		if s.Op == EEOP_AGG_PLAIN_TRANS {
			if s.Num != aggs || i < maxJump {
				return fmt.Errorf("step %d for aggregate %d after %d, or conditional", i, s.Num, aggs)
			}
			aggs++
		}
		if s.jumps() {
			if s.Jump <= i || s.Jump >= len(p.Steps) {
				return fmt.Errorf("step %d jumps to %d", i, s.Jump)
			}
			maxJump = max(maxJump, s.Jump)
			out := slices.Clone(set)
			if s.isBoolStep() {
				out.add(s.Out)
			}
			if in := jumped[s.Jump]; in == nil {
				jumped[s.Jump] = out
			} else {
				for w := range in {
					in[w] &= out[w]
				}
			}
			reached = s.Op != EEOP_JUMP
		}
		if s.writes() {
			set.add(s.Out)
		}
	}
	// What the steps of AND and OR have in anynull is a flag, not a bool that can be NULL.
	anynull := make(regSet, len(set))
	for _, s := range p.Steps {
		if s.isBoolStep() {
			anynull.add(s.Args[1])
		}
	}
	for i, s := range p.Steps {
		if (s.writes() || s.isBoolStep()) && anynull.has(s.Out) {
			return fmt.Errorf("step %d writes to an anynull", i)
		}
	}
	if lookups == 0 && len(p.Keys) > 0 {
		return fmt.Errorf("keys without a lookup")
	}
	if aggs != len(p.Aggs) {
		return fmt.Errorf("%d aggregates, %d steps for them", len(p.Aggs), aggs)
	}
	if fetched != len(p.Columns) {
		return fmt.Errorf("%d columns, %d fetched", len(p.Columns), fetched)
	}
	for i, r := range p.Results {
		if int(r) >= len(p.Regs) || p.Regs[r] == ClassNone || !set.has(r) {
			return fmt.Errorf("result %d is register %d", i, r)
		}
		for _, s := range p.Steps {
			if s.writes() && s.Out == r && s.Op != EEOP_SCAN_VAR {
				return fmt.Errorf("result %d is not a column", i)
			}
		}
	}
	return nil
}

// jumps reports whether the step can go to s.Jump.
func (s *Step) jumps() bool {
	switch s.Op {
	case EEOP_JUMP, EEOP_JUMP_IF_NULL, EEOP_JUMP_IF_NOT_NULL, EEOP_JUMP_IF_NOT_TRUE,
		EEOP_BOOL_AND_STEP_FIRST, EEOP_BOOL_AND_STEP, EEOP_BOOL_OR_STEP_FIRST, EEOP_BOOL_OR_STEP:
		return true
	}
	return false
}

// isBoolStep reports whether s is a step of AND or OR.
func (s *Step) isBoolStep() bool {
	return s.Op >= EEOP_BOOL_AND_STEP_FIRST && s.Op <= EEOP_BOOL_OR_STEP_LAST
}

// writes reports whether the step sets Out before the next step. The steps of AND and OR
// but the last one set it only when they jump.
func (s *Step) writes() bool {
	switch s.Op {
	case EEOP_INNER_VAR, EEOP_OUTER_VAR, EEOP_SCAN_VAR, EEOP_CONST, EEOP_PARAM_EXEC, EEOP_PARAM_EXTERN, EEOP_ASSIGN_TMP,
		EEOP_FUNCEXPR_STRICT_1, EEOP_FUNCEXPR_STRICT_2,
		EEOP_BOOL_AND_STEP_LAST, EEOP_BOOL_OR_STEP_LAST, EEOP_BOOL_NOT_STEP,
		EEOP_NULLTEST_ISNULL, EEOP_NULLTEST_ISNOTNULL,
		EEOP_BOOLTEST_IS_TRUE, EEOP_BOOLTEST_IS_NOT_TRUE, EEOP_BOOLTEST_IS_FALSE, EEOP_BOOLTEST_IS_NOT_FALSE,
		EEOP_SCALARARRAYOP:
		return true
	}
	return false
}

func (p *KernelProgram) validateStep(s *Step, at int, set regSet, fetched *int, maxJump int) error {
	class := func(r Reg) Class {
		if int(r) >= len(p.Regs) {
			return numClasses
		}
		return p.Regs[r]
	}
	arg := func(i int, want ...Class) error {
		r := s.Args[i]
		if c := class(r); c == numClasses || !set.has(r) || len(want) > 0 && !slices.Contains(want, c) {
			return fmt.Errorf("argument %d", i)
		}
		return nil
	}
	out := func(want Class) error {
		if class(s.Out) != want {
			return fmt.Errorf("the result is not of class %d", want)
		}
		return nil
	}
	first := func(errs ...error) error {
		for _, err := range errs {
			if err != nil {
				return err
			}
		}
		return nil
	}
	if (s.Trim[0] || s.Trim[1]) && !(s.Fn.IsComparison() || s.Op == EEOP_SCALARARRAYOP && !s.Trim[1]) {
		return fmt.Errorf("nothing to trim")
	}
	if s.Fn != FnNone && s.Op != EEOP_FUNCEXPR_STRICT_1 && s.Op != EEOP_FUNCEXPR_STRICT_2 {
		return fmt.Errorf("a function")
	}
	switch s.Op {
	case EEOP_SCAN_FETCHSOME, EEOP_SCAN_VAR:
		if p.Kind.OverBlock() {
			return fmt.Errorf("there is no tuple")
		}
	case EEOP_INNER_VAR:
		if !p.Kind.OverBlock() {
			return fmt.Errorf("there is no block")
		}
	case EEOP_OUTER_VAR:
		if p.Kind != KernelJoin {
			return fmt.Errorf("there is no join")
		}
	case EEOP_QUAL:
		if p.Kind == KernelAggBatch {
			return fmt.Errorf("the rows have passed")
		}
	}
	switch s.Op {
	case EEOP_DONE_RETURN:
		if at != len(p.Steps)-1 {
			return fmt.Errorf("it is not the last step")
		}
		return nil
	case EEOP_SCAN_FETCHSOME:
		if s.Num <= *fetched || s.Num > len(p.Columns) || at < maxJump {
			return fmt.Errorf("%d columns after %d", s.Num, *fetched)
		}
		*fetched = s.Num
		return nil
	case EEOP_SCAN_VAR, EEOP_INNER_VAR:
		if s.Num < 0 || s.Num >= *fetched {
			return fmt.Errorf("the column has not been fetched")
		}
		if class(s.Out) == ClassNone {
			return nil
		}
		return out(p.Columns[s.Num].Kind.Class())
	case EEOP_CONST, EEOP_PARAM_EXEC, EEOP_PARAM_EXTERN, EEOP_OUTER_VAR:
		if s.Num < 0 || s.Num >= len(p.Consts) || p.Consts[s.Num].Elems != 0 {
			return fmt.Errorf("no such constant")
		}
		return out(p.Consts[s.Num].Class)
	case EEOP_ASSIGN_TMP:
		return first(arg(0), out(class(s.Args[0])))
	case EEOP_FUNCEXPR_STRICT_1:
		switch s.Fn {
		case FnNeg:
			return first(arg(0, ClassInt, ClassDec), out(class(s.Args[0])), s.checkWidth(class(s.Out)))
		case FnIntToDec:
			return first(arg(0, ClassInt), out(ClassDec))
		case FnIntToInt:
			return first(arg(0, ClassInt), out(ClassInt), s.checkWidth(ClassInt))
		}
		return fmt.Errorf("function %d", s.Fn)
	case EEOP_FUNCEXPR_STRICT_2:
		if class(s.Args[0]) != class(s.Args[1]) {
			return fmt.Errorf("arguments of two classes")
		}
		switch {
		case s.Fn.IsComparison():
			if (s.Trim[0] || s.Trim[1]) && class(s.Args[0]) != ClassStr {
				return fmt.Errorf("nothing to trim")
			}
			return first(arg(0, ClassInt, ClassTime, ClassDec, ClassStr), arg(1), out(ClassBool))
		case s.Fn == FnAdd || s.Fn == FnSub || s.Fn == FnMul:
			return first(arg(0, ClassInt, ClassDec), arg(1), out(class(s.Args[0])), s.checkWidth(class(s.Out)))
		}
		return fmt.Errorf("function %d", s.Fn)
	case EEOP_BOOL_AND_STEP_FIRST, EEOP_BOOL_OR_STEP_FIRST:
		// It sets anynull, which nothing else may set.
		if s.Args[0] == s.Args[1] || s.Args[1] == s.Out || class(s.Args[1]) != ClassBool {
			return fmt.Errorf("anynull")
		}
		set.add(s.Args[1])
		return first(arg(0, ClassBool), out(ClassBool))
	case EEOP_BOOL_AND_STEP, EEOP_BOOL_OR_STEP, EEOP_BOOL_AND_STEP_LAST, EEOP_BOOL_OR_STEP_LAST:
		return first(arg(0, ClassBool), arg(1, ClassBool), out(ClassBool))
	case EEOP_BOOL_NOT_STEP, EEOP_BOOLTEST_IS_TRUE, EEOP_BOOLTEST_IS_NOT_TRUE, EEOP_BOOLTEST_IS_FALSE, EEOP_BOOLTEST_IS_NOT_FALSE:
		return first(arg(0, ClassBool), out(ClassBool))
	case EEOP_QUAL:
		if at < maxJump {
			return fmt.Errorf("it is conditional")
		}
		return arg(0, ClassBool)
	case EEOP_JUMP_IF_NOT_TRUE:
		return arg(0, ClassBool)
	case EEOP_JUMP:
		return nil
	case EEOP_JUMP_IF_NULL, EEOP_JUMP_IF_NOT_NULL:
		return arg(0)
	case EEOP_NULLTEST_ISNULL, EEOP_NULLTEST_ISNOTNULL:
		return first(arg(0), out(ClassBool))
	case EEOP_SCALARARRAYOP:
		if s.Num < 0 || s.Num >= len(p.Consts) || p.Consts[s.Num].Elems == 0 {
			return fmt.Errorf("no such list")
		}
		if s.Trim[0] && p.Consts[s.Num].Class != ClassStr {
			return fmt.Errorf("nothing to trim")
		}
		return first(arg(0, p.Consts[s.Num].Class), out(ClassBool))
	case EEOP_GROUP_LOOKUP:
		for i, r := range p.Keys {
			if !set.has(r) {
				return fmt.Errorf("key %d is not set", i)
			}
		}
		return nil
	case EEOP_AGG_PLAIN_TRANS:
		if s.Num < 0 || s.Num >= len(p.Aggs) {
			return fmt.Errorf("no such aggregate")
		}
		return p.Aggs[s.Num].validate(arg)
	}
	return fmt.Errorf("unknown operation")
}

// validate checks a, where arg checks the class of argument i.
func (a Agg) validate(arg func(i int, want ...Class) error) error {
	ok := false
	switch a.Fn {
	case AggCountStar:
		if a.Class != ClassNone {
			return fmt.Errorf("an argument of count(*)")
		}
		return nil
	case AggCount:
		ok = a.Class == ClassBool
	case AggSum:
		ok = a.Class == ClassInt || a.Class == ClassDec
	case AggMin, AggMax:
		ok = a.Class == ClassInt || a.Class == ClassDec || a.Class == ClassTime
	}
	if !ok {
		return fmt.Errorf("aggregate %+v", a)
	}
	return arg(0, a.Class)
}

func (s *Step) checkWidth(c Class) error {
	if c == ClassInt && s.Width != 2 && s.Width != 4 && s.Width != 8 {
		return fmt.Errorf("width %d", s.Width)
	}
	return nil
}
