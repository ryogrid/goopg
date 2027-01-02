package executor

import (
	"strings"
	"unsafe"

	"github.com/goopg/goopg/internal/optimizer"
)

// aggTransKind says how advanceGroup does the transition of an aggregate. It is chosen
// once, as ExecBuildAggTrans does it.
type aggTransKind uint8

const (
	transGeneral aggTransKind = iota // applyAgg
	transNone                        // the state is that of an aggregate before it
	transCountStar
	transCount
	transSum // or avg, except of floats and money
	transMin
	transMax
	transVariance // or stddev and so on, of int2 or int4
)

func transitionOf(calls []optimizer.AggregateCall, i int) aggTransKind {
	call := &calls[i]
	if call.UserAgg != nil && call.SharedStateSlot >= 0 {
		// Only the first of the aggregates that share a state calls the function; the
		// others get the state before finishAgg. M0097-0035.
		for j := range calls[:i] {
			if calls[j].SharedStateSlot == call.SharedStateSlot {
				return transNone
			}
		}
	}
	if aggTransitionsDisabled || call.UserAgg != nil || call.Distinct || call.Filter != nil || call.WithinGroup || len(call.OrderBy) > 0 || len(call.WithinGroupOrderBy) > 0 {
		return transGeneral
	}
	name := normalizeAggName(call.Name)
	if call.Star || call.Arg == nil {
		if call.Star && name == "count" {
			return transCountStar
		}
		return transGeneral
	}
	switch name {
	case "count":
		return transCount
	case "sum", "avg":
		if t := call.InputType.Name; floatAggInput(t) == notFloat && t != "money" {
			return transSum
		}
	case "min":
		return transMin
	case "max":
		return transMax
	}
	if isVarianceAgg(name) && inputIsInt32(call.InputType.Name) {
		return transVariance
	}
	return transGeneral
}

// plainStates are the states of a group of a hashAgg of plain aggregates, from the first.
func (o *aggregateOp) plainStates(first *plainAggState) []plainAggState {
	if first == nil {
		return nil
	}
	return unsafe.Slice(first, len(o.plan.Aggs))
}

// advanceGroup runs the transitions of one input row.
func (o *aggregateOp) advanceGroup(gr *groupRuntime, slot TupleSlot) error {
	return o.advanceStates(gr, o.plainStates(gr.plain), slot)
}

// advanceStates is advanceGroup for the plain states of the group, if it has such. It
// does not read the group then, which is seldom in the cache if there are many.
func (o *aggregateOp) advanceStates(gr *groupRuntime, plain []plainAggState, slot TupleSlot) error {
	o.currentRowVersion++
	for i, trans := range o.transitions {
		if trans == transNone {
			continue
		}
		var st *sumState
		var value *Datum
		if plain != nil {
			st, value = &plain[i].sumState, &plain[i].value
		} else {
			st, value = &gr.aggs[i].sumState, &gr.aggs[i].value
		}
		call := &o.plan.Aggs[i]
		if trans <= transCountStar {
			if trans == transCountStar {
				st.count++
				st.hasValue = true
				continue
			}
			err := o.withState(gr, plain, i, func(st *aggRuntime) error { return o.applyAgg(st, call, slot, i) })
			if err != nil {
				return err
			}
			continue
		}
		arg, err := o.aggArg(i, slot)
		if err != nil {
			return err
		}
		if arg.Kind == KindNull {
			continue
		}
		switch {
		case trans == transCount:
			st.count++
			st.hasValue = true
		case trans == transMin:
			err = o.extremum(st, value, arg, call, -1)
		case trans == transMax:
			err = o.extremum(st, value, arg, call, 1)
		case trans == transVariance && arg.Kind == KindInt && arg.Int == int64(int32(arg.Int)):
			if plain != nil {
				plain[i].variance.addInt32(st, arg.Int)
			} else {
				gr.aggs[i].addInt32(st, arg.Int)
			}
		case trans == transSum && (arg.Kind == KindInt || arg.Kind == KindNumeric):
			err = st.add(arg, call)
		default: // an interval or NaN
			err = o.withState(gr, plain, i, func(st *aggRuntime) error {
				return o.applyAggTo(st, call, o.aggLowerName(i, call.Name), *arg, slot, i)
			})
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// withState calls f with the whole state of aggregate i.
func (o *aggregateOp) withState(gr *groupRuntime, plain []plainAggState, i int, f func(*aggRuntime) error) error {
	if plain == nil {
		return f(&gr.aggs[i])
	}
	st := &o.hashed.scratch[i]
	plain[i].load(st)
	err := f(st)
	plain[i].store(st)
	return err
}

// aggArg is the first argument of aggregate i, until the next call. With several grouping
// sets it is evaluated once for each row, see applyAgg.
func (o *aggregateOp) aggArg(i int, slot TupleSlot) (*Datum, error) {
	if o.aggArgShare && o.aggArgSeen[i] == o.aggArgRow {
		return &o.aggArgVal[i], nil
	}
	node := o.aggArgNodes[i]
	for node != noExpr && o.aggExprs[node].Kind == ExprCase {
		var err error
		if node, err = fastCaseArm(o.aggExprs, o.aggExprs[node].caseInfo, slot, o.ctx); err != nil {
			return nil, err
		}
	}
	if node == noExpr {
		return &NullDatum, nil
	}
	if p := fastOperandPtr(o.aggExprs, node, slot, o.ctx); p != nil {
		checkDeformPoison(*p)
		return p, nil
	}
	var err error
	if o.argVal, err = evalFastExpr(o.aggExprs, node, slot, o.ctx); err != nil {
		return nil, err
	}
	if o.aggArgShare && o.argVal.Buf == nil && o.argVal.ArenaID == 0 {
		o.aggArgVal[i], o.aggArgSeen[i] = o.argVal, o.aggArgRow
	}
	return &o.argVal, nil
}

// add is the transition of sum and avg for an integer or a numeric.
func (st *sumState) add(arg *Datum, call *optimizer.AggregateCall) error {
	if arg.Kind == KindInt {
		r := st.sum + arg.Int
		if (st.sum^r)&(arg.Int^r) < 0 { // the sum has a sign that neither has
			if err := st.spillIntSum(call); err != nil {
				return err
			}
			r = arg.Int
		}
		st.sum = r
	} else if err := st.addNumeric(arg, call); err != nil {
		return err
	}
	st.count++
	st.hasValue = true
	return nil
}

func (st *sumState) addNumeric(arg *Datum, call *optimizer.AggregateCall) error {
	sum := &st.numericSum
	if !st.hasValue || sum.Kind != KindNumeric {
		*sum = Datum{Kind: KindNumeric, Scale: arg.Scale}
	}
	// numericAdd for two mantissas of 64 bits with the same scale, in place.
	if (sum.Flags|arg.Flags)&flagBigNumeric == 0 && sum.Scale == arg.Scale {
		if r, ok := addInt64Overflow(sum.Int, arg.Int); ok {
			sum.Int = r
			return nil
		}
	}
	s, err := numericAdd(*sum, *arg)
	if err != nil {
		return &ExecError{Code: "22003", Pos: call.Pos(), Message: err.Error()}
	}
	if isBigNumeric(s) && call.InputType.Name == "money" { // cash_pl
		return &ExecError{Code: "22003", Message: "money out of range"}
	}
	*sum = s
	return nil
}

// addInt32 is the transition of var_pop, stddev_samp and so on for an int2 or int4.
func (v *varianceState) addInt32(st *sumState, x int64) {
	v.intExact, v.int128On = true, true
	v.sx128.addInt64(x)
	v.sxx128.addUint64(uint64(x * x))
	st.count++
}

// extremum is the transition of min (sign -1) and max (1).
func (o *aggregateOp) extremum(st *sumState, value, arg *Datum, call *optimizer.AggregateCall, sign int) error {
	if st.hasValue {
		cmp, ok := 0, false
		if c := o.recordArg(call.Arg, *arg, *value); c != nil {
			// record_larger / record_smaller compare with record_cmp, which
			// fails on a column whose type has no ordering (M0150-0166).
			var err error
			if cmp, err = c.compare(*arg, *value, false); err != nil {
				return err
			}
			ok = true
		} else if arg.Kind == value.Kind {
			cmp, ok = fastCompareDatum(arg, value)
		}
		if !ok {
			var err error
			if cmp, err = compareValues(o.ctx, *arg, *value, call.Pos(), call.Arg); err != nil {
				return err
			}
		}
		if cmp*sign < 0 || cmp == 0 && identicalDatum(*arg, *value) {
			return nil
		}
	}
	// What the state keeps must not be in memory that the next page takes (M0073-0004).
	*value = o.retain(*arg)
	st.hasValue = true
	return nil
}

// finishPlainGroup is finalizeGroup for a group of plain aggregates.
func (o *aggregateOp) finishPlainGroup(gr *groupRuntime, plain []plainAggState) (Row, error) {
	out := make(Row, 0, len(gr.groupValues)+len(plain)+len(gr.passthroughVals))
	out = append(out, gr.groupValues...)
	for i := range plain {
		st := &plain[i]
		switch trans := o.transitions[i]; {
		case trans == transCountStar || trans == transCount:
			out = append(out, NewIntDatum(st.count))
			continue
		case trans == transMin || trans == transMax: // NULL without a value
			out = append(out, st.value)
			continue
		case trans == transSum && st.numericSum.Kind == KindNumeric && st.sum == 0 && st.floatSpecial == floatSpecialNone &&
			o.aggLowerName(i, o.plan.Aggs[i].Name) == "sum":
			out = append(out, st.numericSum)
			continue
		}
		full := &o.hashed.scratch[i]
		st.load(full)
		d, err := o.finishAgg(full, &o.plan.Aggs[i])
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return append(out, gr.passthroughVals...), nil
}

// recordArg returns the record comparer of a min / max argument when both
// values are records, nil when they are not or the columns are not known.
func (o *aggregateOp) recordArg(e optimizer.Expr, a, b Datum) *recordComparer {
	if !isRecordPair(a, b) {
		return nil
	}
	c, seen := o.records[e]
	if !seen {
		if o.records == nil {
			o.records = map[optimizer.Expr]*recordComparer{}
		}
		c = newRecordComparer(o.ctx, e, e)
		o.records[e] = c
	}
	return c
}

// isRecordPair reports two values in the text form of a record.
func isRecordPair(a, b Datum) bool {
	return a.Kind == KindString && b.Kind == KindString && strings.HasPrefix(a.StringValue(), "(") && strings.HasPrefix(b.StringValue(), "(")
}
