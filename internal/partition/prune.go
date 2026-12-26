package partition

import "slices"

// Pruning: which partitions can hold rows that satisfy a set of clauses. The
// clauses are matched to the key by the optimizer; this is the part of
// partprune.c below that, from the matched clauses to the partitions.

// Cmp is a btree strategy. NoCmp stands for <> of a list key, and for a step
// that has no values.
type Cmp int8

const (
	NoCmp Cmp = iota
	CmpLT
	CmpLE
	CmpEq
	CmpGE
	CmpGT
)

// Arg is what a key column is compared with: a value, or an expression that has
// one when the plan runs.
type Arg struct {
	Value Value
	Expr  any
	// Compare orders a bound against a value of another type of the operator
	// family; nil if the column's own function does.
	Compare func(env Env, bound, arg Value) (int, error)
}

// Clause is PartClauseInfo: column Key of the key, compared with Arg.
type Clause struct {
	Key int
	Op  Cmp
	Ne  bool // the operator is <>, and Op is CmpEq
	Arg Arg
}

// Combine says what a step does with the results of others.
type Combine int8

const (
	NoCombine Combine = iota // the step compares values
	Union                    // of no steps: all partitions
	Intersect
)

// Step is a PartitionPruneStepOp or a PartitionPruneStepCombine. Its number is
// its index in the list.
type Step struct {
	Op       Cmp
	Args     []Arg
	NullKeys uint32 // the columns that must be NULL

	Combine Combine
	Sources []int
}

// StepList is the part of GeneratePruningStepsContext that collects steps.
type StepList struct {
	Key   *Key
	Steps []Step
}

func (s *StepList) add(st Step) int {
	s.Steps = append(s.Steps, st)
	return len(s.Steps) - 1
}

// AddCombine is gen_prune_step_combine.
func (s *StepList) AddCombine(c Combine, sources []int) int {
	return s.add(Step{Combine: c, Sources: sources})
}

// AddClauses is the last part of gen_partprune_steps_internal: the steps for
// clauses that all hold. byKey has the comparisons of each column; nullKeys and
// notNullKeys are the columns with IS NULL and IS NOT NULL.
func (s *StepList) AddClauses(byKey [][]Clause, nullKeys, notNullKeys uint32) []int {
	all := uint32(1)<<len(s.Key.Cols) - 1
	switch {
	case nullKeys != 0 && (s.Key.Strategy != Hash || nullKeys == all):
		return []int{s.add(Step{NullKeys: nullKeys})}
	case slices.ContainsFunc(byKey, func(c []Clause) bool { return len(c) > 0 }):
		return s.addComparisons(byKey, nullKeys)
	case notNullKeys == all:
		return []int{s.add(Step{})}
	}
	return nil
}

// addComparisons is gen_prune_steps_from_opexps.
func (s *StepList) addComparisons(byKey [][]Clause, nullKeys uint32) []int {
	var byOp [CmpGT + 1][]Clause // in the order of the columns
	for i, clauses := range byKey {
		if len(clauses) == 0 {
			// A range needs a prefix of the key, a hash all of it.
			if s.Key.Strategy == Range {
				break
			}
			if s.Key.Strategy == Hash && nullKeys&(1<<i) == 0 {
				return nil
			}
		}
		next := true
		for _, c := range clauses {
			byOp[c.Op] = append(byOp[c.Op], c)
			next = next && c.Op != CmpLT && c.Op != CmpGT
		}
		if !next {
			break
		}
	}
	var out []int
	if s.Key.Strategy == Hash {
		eq := byOp[CmpEq]
		if len(eq) == 0 {
			return nil
		}
		last := slices.IndexFunc(eq, func(c Clause) bool { return c.Key == eq[len(eq)-1].Key })
		for _, c := range eq[last:] {
			out = s.addWithPrefix(out, CmpEq, c, nullKeys, eq[:last], nil)
		}
		return out
	}
	for op := CmpLT; op <= CmpGT; op++ {
		for _, c := range byOp[op] {
			var prefix []Clause
			valid := true
			for key := 0; key < c.Key && valid; key++ {
				n := len(prefix)
				of := func(op Cmp) {
					for _, p := range byOp[op] {
						if p.Key == key {
							prefix = append(prefix, p)
						}
					}
				}
				of(CmpEq)
				if op == CmpLT || op == CmpLE {
					of(CmpLE)
				}
				if op == CmpGT || op == CmpGE {
					of(CmpGE)
				}
				valid = len(prefix) > n
			}
			if !valid {
				break
			}
			out = s.addWithPrefix(out, op, c, 0, prefix, nil)
		}
	}
	return out
}

// addWithPrefix is get_steps_using_prefix: a step for every combination of one
// clause for each column in prefix, followed by last.
func (s *StepList) addWithPrefix(out []int, op Cmp, last Clause, nullKeys uint32, prefix []Clause, args []Arg) []int {
	if len(prefix) == 0 {
		if last.Ne {
			op = NoCmp
		}
		return append(out, s.add(Step{Op: op, Args: append(slices.Clone(args), last.Arg), NullKeys: nullKeys}))
	}
	n := 1
	for n < len(prefix) && prefix[n].Key == prefix[0].Key {
		n++
	}
	for _, c := range prefix[:n] {
		out = s.addWithPrefix(out, op, last, nullKeys, prefix[n:], append(slices.Clone(args), c.Arg))
	}
	return out
}

// stepResult is PruneStepResult. offsets has an entry for each of
// BoundInfo.Indexes.
type stepResult struct {
	offsets             []bool
	scanNull, scanOther bool // scanOther: the default partition
}

func (r *stepResult) addRange(from, to int) {
	for i := from; i <= to; i++ {
		r.offsets[i] = true
	}
}

// nindexes is the number of offsets. Without Indexes, a hash has one for each
// partition.
func (b *BoundInfo) nindexes() int {
	if b.Strategy == Hash && b.Indexes == nil {
		return len(b.Datums)
	}
	return len(b.Indexes)
}

// Matching is get_matching_partitions: which of Parts can hold rows that
// satisfy the steps. value gives the argument of a step for column i of the
// key; a NULL satisfies no comparison.
func (d *Desc) Matching(env Env, steps []Step, value func(i int, a *Arg) (Arg, error)) ([]bool, error) {
	out := make([]bool, len(d.Parts))
	b := d.Bounds
	if len(steps) == 0 {
		for i := range out {
			out[i] = true
		}
		return out, nil
	}
	results := make([]*stepResult, len(steps))
	for i := range steps {
		r, err := d.runStep(env, &steps[i], results, value)
		if err != nil {
			return nil, err
		}
		results[i] = r
	}
	last := results[len(steps)-1]
	other := last.scanOther
	for i, in := range last.offsets {
		if !in {
			continue
		}
		part := i
		if b.Strategy != Hash || b.Indexes != nil {
			part = b.Indexes[i]
		}
		if part < 0 {
			// Keys that no partition is for, unless there is a default one.
			other = true
			continue
		}
		out[part] = true
	}
	if last.scanNull && b.NullIndex >= 0 {
		out[b.NullIndex] = true
	}
	if other && b.DefaultIndex >= 0 {
		out[b.DefaultIndex] = true
	}
	return out, nil
}

func (d *Desc) runStep(env Env, st *Step, results []*stepResult, value func(i int, a *Arg) (Arg, error)) (*stepResult, error) {
	b := d.Bounds
	res := &stepResult{offsets: make([]bool, b.nindexes())}
	hasDefault := b.DefaultIndex >= 0
	switch {
	case st.Combine != NoCombine && len(st.Sources) == 0:
		res.addRange(0, len(res.offsets)-1)
		res.scanOther, res.scanNull = hasDefault, b.NullIndex >= 0
		return res, nil
	case st.Combine != NoCombine:
		for n, s := range st.Sources {
			from := results[s]
			if n == 0 || st.Combine == Union {
				for i, in := range from.offsets {
					res.offsets[i] = res.offsets[i] || in
				}
				res.scanNull = res.scanNull || from.scanNull
				res.scanOther = res.scanOther || from.scanOther
				continue
			}
			for i, in := range from.offsets {
				res.offsets[i] = res.offsets[i] && in
			}
			res.scanNull = res.scanNull && from.scanNull
			res.scanOther = res.scanOther && from.scanOther
		}
		return res, nil
	}

	// perform_pruning_base_step.
	args := make([]Arg, 0, len(st.Args))
	for i, n := 0, 0; i < len(d.Key.Cols) && n < len(st.Args); i++ {
		if st.NullKeys&(1<<i) != 0 {
			continue
		}
		a, err := value(i, &st.Args[n])
		if err != nil {
			return nil, err
		}
		if a.Value.Kind == Null {
			return res, nil
		}
		args = append(args, a)
		n++
	}
	switch b.Strategy {
	case Hash:
		return res, d.matchHash(env, st, args, res)
	case List:
		return res, d.matchList(env, st, args, res)
	}
	return res, d.matchRange(env, st, args, res)
}

// matchHash is get_matching_hash_bounds.
func (d *Desc) matchHash(env Env, st *Step, args []Arg, res *stepResult) error {
	vals := make([]Value, len(d.Key.Cols))
	n := 0
	for i := range vals {
		if st.NullKeys&(1<<i) != 0 {
			vals[i].Kind = Null
			continue
		}
		if n == len(args) {
			res.addRange(0, len(res.offsets)-1)
			return nil
		}
		vals[i] = args[n].Value
		n++
	}
	h, err := d.Key.Hash(env, vals)
	if err != nil {
		return err
	}
	if at := d.Bounds.hashIndex(h); at >= 0 {
		if d.Bounds.Indexes != nil {
			at = int(h % uint64(d.Bounds.greatestModulus))
		}
		res.offsets[at] = true
	}
	return nil
}

// compareArgs is partition_rbound_datum_cmp for arguments, which may be of
// other types than the key, and fewer.
func (k *Key) compareArgs(env Env, bound []Value, args []Arg) (int, error) {
	for i := range args {
		if bound[i].Kind != Finite {
			return int(bound[i].Kind), nil
		}
		var c int
		var err error
		if args[i].Compare != nil {
			c, err = args[i].Compare(env, bound[i], args[i].Value)
		} else {
			c, err = k.Cols[i].compare(env, bound[i], args[i].Value)
		}
		if c != 0 || err != nil {
			return c, err
		}
	}
	return 0, nil
}

func (b *BoundInfo) searchArgs(env Env, k *Key, args []Arg) (at int, equal bool, err error) {
	at, last, err := b.search(func(i int) (int, error) { return k.compareArgs(env, b.Datums[i], args) })
	return at, last == 0 && at >= 0, err
}

// matchList is get_matching_list_bounds.
func (d *Desc) matchList(env Env, st *Step, args []Arg, res *stepResult) error {
	b := d.Bounds
	hasDefault := b.DefaultIndex >= 0
	if st.NullKeys != 0 {
		if b.NullIndex >= 0 {
			res.scanNull = true
		} else {
			res.scanOther = hasDefault
		}
		return nil
	}
	// A list does not cover the values between two of its own, so that only an
	// equality can leave out the default partition.
	res.scanOther = hasDefault
	n := len(b.Datums)
	if n == 0 {
		return nil
	}
	if len(args) == 0 {
		res.addRange(0, n-1)
		return nil
	}
	at, equal, err := b.searchArgs(env, d.Key, args)
	if err != nil {
		return err
	}
	switch st.Op {
	case NoCmp:
		res.addRange(0, n-1)
		if equal {
			res.offsets[at] = false
		}
	case CmpEq:
		if equal {
			res.offsets[at] = true
			res.scanOther = false
		}
	case CmpGE, CmpGT:
		if at < 0 {
			at = 0
		} else if !equal || st.Op == CmpGT {
			at++
		}
		res.addRange(at, n-1)
	case CmpLE, CmpLT:
		if equal && st.Op == CmpLT {
			at--
		}
		res.addRange(0, at)
	}
	return nil
}

// matchRange is get_matching_range_bounds.
func (d *Desc) matchRange(env Env, st *Step, args []Arg, res *stepResult) error {
	b := d.Bounds
	hasDefault := b.DefaultIndex >= 0
	n := len(b.Datums)
	if n == 0 || st.NullKeys != 0 {
		res.scanOther = hasDefault
		return nil
	}
	from, to := 0, n
	if len(args) == 0 {
		// PostgreSQL leaves out a gap at either end. The intersection with a step
		// that finds only the keys of the gap is then empty, and the rows of the
		// default partition are lost: `a IS NOT NULL AND (a > 7 OR a > 8)`.
		res.scanOther = hasDefault
		res.addRange(from, to)
		return nil
	}
	prefix := len(args) < len(d.Key.Cols)
	if prefix {
		res.scanOther = hasDefault
	}
	at, equal, err := b.searchArgs(env, d.Key, args)
	if err != nil {
		return err
	}
	// Several bounds can start with the same values: move to the last one in
	// the direction of step.
	run := func(at, step int) (int, error) {
		for at+step >= 0 && at+step < n {
			c, err := d.Key.compareArgs(env, b.Datums[at+step], args)
			if err != nil {
				return 0, err
			}
			if c != 0 {
				break
			}
			at += step
		}
		return at, nil
	}
	inclusive := st.Op == CmpLE || st.Op == CmpGE
	switch st.Op {
	case CmpEq:
		if !equal || !prefix {
			res.offsets[at+1] = true
			return nil
		}
		if from, err = run(at, -1); err != nil {
			return err
		}
		if b.Datums[from][len(args)].Kind == MinValue {
			from++
		}
		if to, err = run(at, 1); err != nil {
			return err
		}
		res.addRange(from, to+1)
		return nil
	case CmpGE, CmpGT:
		switch {
		case at < 0:
		case equal && prefix && inclusive:
			from, err = run(at, -1)
		case equal && prefix:
			from, err = run(at, 1)
			from++
		default:
			from = at + 1
		}
	case CmpLE, CmpLT:
		switch {
		case at < 0:
			to = 0
		case equal && prefix && inclusive:
			to, err = run(at, 1)
			to++
		case equal && prefix:
			to, err = run(at, -1)
		case !equal || inclusive:
			to = at + 1
		default:
			to = at
		}
	}
	if err != nil {
		return err
	}
	// Do not take the default partition for the keys beyond MINVALUE or
	// MAXVALUE, which do not exist. PostgreSQL looks at the last column that is
	// compared instead of the first: but there are keys beyond (5, MAXVALUE),
	// and it loses those of the default partition.
	if from < n && b.Indexes[from] < 0 && b.Datums[from][0].Kind == MinValue {
		from++
	}
	if to >= 1 && b.Indexes[to] < 0 && b.Datums[to-1][0].Kind == MaxValue {
		to--
	}
	res.addRange(from, to)
	return nil
}
