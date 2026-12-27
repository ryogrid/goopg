package executor

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/partition"
)

// What the optimizer needs of the executor for partition pruning: the values
// that the clauses compare a partition key with.

func init() {
	optimizer.PruneEnv = pruneEnv
	optimizer.EvalPruneArg = evalPruneArg
	optimizer.PruneArrayElements = pruneArrayElements
	optimizer.EvalConstBool = evalConstBool
}

func pruneEnv(im *catalog.InMemory, s optimizer.PlannerSettings) partition.Env {
	ctx := NewContext()
	ctx.Catalog = im
	ctx.GetSetting = func(name string) (string, bool) {
		v := ""
		switch strings.ToLower(name) {
		case "timezone":
			v = s.TimeZone
		case "datestyle":
			v = s.DateStyle
		case "timezone_abbreviations":
			v = s.TimezoneAbbreviations
		case "intervalstyle":
			v = s.IntervalStyle
		}
		return v, v != ""
	}
	return ctx
}

func partitionPruningOn(ctx *Context) bool {
	if ctx.GetSetting == nil {
		return true
	}
	v, ok := ctx.GetSetting("enable_partition_pruning")
	return !ok || !strings.EqualFold(v, "off")
}

// prunedPartitions are the partitions that the plan n does not read with the values
// ctx has. They need no lock.
func prunedPartitions(ctx *Context, n optimizer.Node) map[uint32]bool {
	if n == nil || !partitionPruningOn(ctx) {
		return nil
	}
	return optimizer.PrunedPartitions(n, ctx)
}

// recoverPrune turns a panic of the evaluator into an error: the clause is then
// not used, and fails or not where the plan evaluates it.
func recoverPrune(err *error) {
	if r := recover(); r != nil {
		*err = &ExecError{Code: "XX000", Message: "could not evaluate an expression for partition pruning"}
	}
}

func evalConstBool(env partition.Env, e optimizer.Expr) (value, ok bool) {
	var err error
	defer func() { ok = ok && err == nil }()
	defer recoverPrune(&err)
	d, err := evalExpr(e, nil, env.(*Context))
	if err != nil || d.Kind != KindBool {
		return false, false
	}
	return d.BoolValue(), true
}

func evalPruneArg(env partition.Env, key *partition.Key, i int, e optimizer.Expr, from, to string) (arg partition.Arg, err error) {
	defer recoverPrune(&err)
	ctx := env.(*Context)
	d, err := evalExpr(e, nil, ctx)
	if err != nil {
		return arg, err
	}
	return pruneArgOf(ctx, key, i, d, from, to)
}

// pruneArgOf makes d, of type from, what column i of the key is compared with.
// The comparison is that of operands of the types of the key and to.
func pruneArgOf(ctx *Context, key *partition.Key, i int, d Datum, from, to string) (partition.Arg, error) {
	var arg partition.Arg
	if d.IsNull() {
		arg.Value.Kind = partition.Null
		return arg, nil
	}
	typ := key.Cols[i].Type
	var err error
	switch {
	case from == optimizer.UnknownTypeName && d.Kind == KindString:
		// The type of the operator has no length or precision.
		if isCharType(typ.Name) && len(typ.Args) > 0 {
			typ.Name = "bpchar"
		}
		typ.Args = nil
		d, err = typedFieldInput(ctx, typ, d.StringValue(), 0)
	case from == optimizer.UnknownTypeName:
		if !typ.IsArray {
			d, err = evalCast(d, typ.Name, 0, ctx)
		}
	case from == "bpchar" && to == "text":
		d = NewStringDatum(strings.TrimRight(d.StringValue(), " "))
	case from != to:
		d, err = evalCastTyped(d, to, from, 0, ctx)
	}
	if err != nil {
		return arg, err
	}
	name := typ.Name
	switch {
	case typ.IsArray || from == optimizer.UnknownTypeName:
	case to == "timestamptz" && isPlainTimeTypeName(name):
		arg.Value.Int = d.Int
		arg.Compare = func(env partition.Env, bound, arg partition.Value) (int, error) {
			b := Datum{Kind: KindTime, Int: bound.Int}
			if name == "date" {
				b.TimeSub = TimeSubDate
			}
			b, err := evalCast(b, "timestamptz", 0, env.(*Context))
			return cmp.Compare(b.Int, arg.Int), err
		}
		return arg, nil
	case (name == "timestamptz" || name == "timestamp with time zone") && to != "timestamptz":
		if d, err = evalCast(d, "timestamptz", 0, ctx); err != nil {
			return arg, err
		}
	}
	if arg.Value, err = partitionValue(ctx, key, i, d); err != nil {
		return arg, err
	}
	if kept, ok := arg.Value.V.(Datum); ok {
		arg.Value.V = kept.MaterializeArena()
	}
	return arg, nil
}

func isPlainTimeTypeName(name string) bool {
	return name == "date" || name == "timestamp" || name == "timestamp without time zone"
}

func pruneArrayElements(env partition.Env, e optimizer.Expr, elem string) (out []optimizer.Expr, err error) {
	defer recoverPrune(&err)
	d, err := evalExpr(e, nil, env.(*Context))
	if err != nil || d.IsNull() {
		return nil, err
	}
	a, ok := parseMDArrayText(d.StringValue(), ',')
	if !ok {
		return nil, &ExecError{Code: "22P02", Message: "malformed array literal: \"" + d.StringValue() + "\""}
	}
	out = make([]optimizer.Expr, len(a.elems))
	for i, x := range a.elems {
		if !x.Quoted && strings.EqualFold(x.Text, "null") {
			out[i] = &optimizer.NullConst{}
			continue
		}
		out[i] = &optimizer.CastExpr{Operand: &optimizer.StringConst{Value: x.Text}, TargetType: elem, SourceType: optimizer.UnknownTypeName}
	}
	return out, nil
}

// appendPruning is PartitionPruneState: which members of an Append are read. nil
// means all.
type appendPruning struct {
	info          *optimizer.PartitionPrune
	initial, exec map[uint32]bool
}

// start is called each time the Append is opened, as the values can have changed
// since. An error in one of them is left to the scans, which evaluate the
// condition too.
func (p *appendPruning) start(ctx *Context) {
	p.initial, p.exec = nil, nil
	if partitionPruningOn(ctx) {
		p.initial, p.exec = p.info.Initial.Matching(ctx), p.info.Exec.Matching(ctx)
	}
}

// excludes reports whether the member that scans the partition is not needed.
func (p *appendPruning) excludes(partition uint32) bool {
	return p != nil && partition != 0 && (p.initial != nil && !p.initial[partition] || p.exec != nil && !p.exec[partition])
}

// newAppendPruning is that of the Append p: for all members, or for some, and what
// has to be started.
func newAppendPruning(p *optimizer.SetOp) (whole *appendPruning, byMember map[optimizer.Node]*appendPruning, starts []*appendPruning) {
	if p.Prune.Members == nil {
		whole = &appendPruning{info: p.Prune}
		return whole, nil, []*appendPruning{whole}
	}
	byMember = map[optimizer.Node]*appendPruning{}
	made := map[*optimizer.PartitionPrune]*appendPruning{}
	for i, m := range optimizer.AppendMembers(p) {
		info := p.Prune.Members[i]
		if info == nil {
			continue
		}
		if made[info] == nil {
			made[info] = &appendPruning{info: info}
			starts = append(starts, made[info])
		}
		byMember[m] = made[info]
	}
	return nil, byMember, starts
}

func (o *setOp) setPruning() {
	whole, byMember, starts := newAppendPruning(o.plan)
	o.starts = starts
	o.pruneMembers(whole, byMember)
}

func (o *setOp) pruneMembers(p *appendPruning, byMember map[optimizer.Node]*appendPruning) {
	plans := [2]optimizer.Node{o.plan.Left, o.plan.Right}
	for i, side := range [2]Operator{o.left, o.right} {
		own := p
		if m := byMember[plans[i]]; m != nil {
			own = m
		}
		if w, ok := side.(*instrumentedOp); ok {
			side = w.inner
		}
		if link, ok := side.(*setOp); ok {
			link.pruneMembers(own, byMember)
		} else if own != nil {
			o.pruning[i], o.tables[i] = own, optimizer.MemberTable(plans[i])
		}
	}
}

// explainPruned is the plan as EXPLAIN shows it: without the members that initial
// pruning removes. What ANALYZE has recorded for nodes that are copied for that
// is recorded for the copies too.
func explainPruned(root optimizer.Node, ctx *Context, stats nodeStatsTable) optimizer.Node {
	if !partitionPruningOn(ctx) {
		return root
	}
	out, moved := optimizer.PruneInitially(root, ctx)
	if moved == nil {
		return root
	}
	carryOver(stats, moved)
	carryOver(ctx.GatherWorkerStats, moved)
	carryOver(ctx.SubPlanStats, moved)
	carryOver(ctx.MemoizeStats, moved)
	carryOver(ctx.MemoizeWorkerStats, moved)
	carryOver(ctx.HashJoinStats, moved)
	carryOver(ctx.GatherLaunched, moved)
	carryOver(ctx.SortStats, moved)
	carryOver(ctx.StorageStats, moved)
	carryOver(ctx.HashAggStats, moved)
	carryOver(ctx.SortWorkerStats, moved)
	return out
}

func carryOver[K comparable, V any, M ~map[K]V](m M, moved func(any) any) {
	for _, old := range slices.Collect(maps.Keys(m)) {
		if at, ok := moved(old).(K); ok && at != old {
			m[at] = m[old]
		}
	}
}
