package executor

import (
	"math/big"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// movingAggregate is the moving-aggregate implementation of an aggregate
// (pg_aggregate.aggminvtransfn): it can take a row out of the state again, so the
// state is kept when the frame head moves.
type movingAggregate struct {
	n int64 // transValueCount: the rows in the state

	// Of a built-in aggregate. call is its call with the argument in arg.
	family movingFamily
	call   optimizer.AggregateCall
	arg    MaterializedSlot
	one    [1]Datum // the argument
	trues  int64
	// The rows with the largest display scale (maxScaleCount of NumericAggState).
	scale     int32
	scaleRows int64
	// The rows that are no numbers.
	nan, posInf, negInf int64

	// Of a user's aggregate: its moving functions in the place of the plain ones,
	// and the same with the inverse transition function.
	forward, inverse *catalog.UserAggregate
	strict           bool
}

type movingFamily uint8

const (
	movingCount movingFamily = iota + 1
	movingSum
	movingVariance
	movingBool
)

// movingFamilyOf tells which built-in aggregates have an inverse transition function.
func movingFamilyOf(call *optimizer.AggregateCall) movingFamily {
	if call.InputType.IsArray {
		if strings.EqualFold(call.Name, "count") {
			return movingCount
		}
		return 0
	}
	exact := false
	switch call.InputType.Name {
	case "int2", "int4", "int8", "numeric", "int", "integer", "smallint", "bigint", "serial", "bigserial", "smallserial":
		exact = true
	}
	switch strings.ToLower(call.Name) {
	case "count":
		return movingCount
	case "sum":
		if exact || call.InputType.Name == "interval" || call.InputType.Name == "money" {
			return movingSum
		}
	case "avg":
		if exact || call.InputType.Name == "interval" {
			return movingSum
		}
	case "variance", "var_samp", "var_pop", "stddev", "stddev_samp", "stddev_pop":
		if exact {
			return movingVariance
		}
	case "bool_and", "every", "bool_or":
		return movingBool
	}
	return 0
}

// newMovingAggregate is what initialize_peragg does to choose the implementation. It
// returns nil for the plain one.
func (o *windowOp) newMovingAggregate(call *optimizer.AggregateCall) (*movingAggregate, error) {
	ua := call.UserAgg
	modifies := func(m string) bool { return m != "" && m != "read_only" }
	var m *movingAggregate
	switch {
	case ua != nil && ua.MInvFuncOID == 0:
	case ua != nil && modifies(ua.FinalFuncModify) && !modifies(ua.MFinalFuncModify):
		m = newMovingUserAggregate(ua, o.ctx) // the plain one cannot be used here
	case o.frame.StartKind == parser.FrameBoundUnboundedPreceding:
	case !o.mayRunTwice(call):
	case ua != nil:
		m = newMovingUserAggregate(ua, o.ctx)
	default:
		if f := movingFamilyOf(call); f != 0 {
			m = &movingAggregate{family: f, call: *call}
			m.call.Filter = nil
			if call.Arg != nil {
				m.call.Arg = &optimizer.ColumnRef{Type: optimizer.ExprType(call.Arg)}
			}
			m.arg.row = make(Row, 1)
		}
	}
	if ua != nil {
		final := ua.FinalFuncModify
		if m != nil {
			final = ua.MFinalFuncModify
		}
		if modifies(final) {
			return nil, &ExecError{Code: "0A000", Message: "aggregate function " + RegOutSession(o.ctx, "regprocedure", ua.OID) +
				" does not support use as a window function"}
		}
	}
	return m, nil
}

func newMovingUserAggregate(ua *catalog.UserAggregate, ctx *Context) *movingAggregate {
	f := *ua
	f.SType, f.SFuncOID, f.InitCond = ua.MSType, ua.MSFuncOID, ua.MInitCond
	if a := ua.Actual; a != nil {
		f.Actual = &catalog.AggregateTypes{State: a.MovingState, Args: a.Args}
	}
	f.FinalFuncOID, f.FinalFuncExtra = ua.MFinalFuncOID, ua.MFinalFuncExtra
	f.SFuncStrict = lookupAggFunc(&f, aggTransition, ctx).strict
	inv := f
	inv.SFuncOID = ua.MInvFuncOID
	return &movingAggregate{forward: &f, inverse: &inv, strict: f.SFuncStrict}
}

// mayRunTwice: the arguments are computed again to take a row out, which must give the
// same. PostgreSQL does not do it with subplans, as that may cost much.
func (o *windowOp) mayRunTwice(call *optimizer.AggregateCall) bool {
	ok := true
	for _, e := range append([]optimizer.Expr{call.Arg, call.Arg2, call.Filter}, call.ExtraArgs...) {
		if e == nil {
			continue
		}
		known := optimizer.WalkExprHostScope(e, func(e optimizer.Expr) {
			switch x := e.(type) {
			case *optimizer.SubqueryExpr, *optimizer.ExistsExpr:
				ok = false
			case *optimizer.InExpr:
				ok = ok && x.Plan == nil
			case *optimizer.FuncCall:
				ok = ok && !subPlanExprVolatile(x, o.ctx)
			}
		})
		ok = ok && known
	}
	return ok
}

// reset is initialize_windowaggregate.
func (a *windowAggregate) reset() {
	a.state = aggRuntime{}
	if m := a.moving; m != nil {
		m.n, m.trues, m.scale, m.scaleRows, m.nan, m.posInf, m.negInf = 0, 0, 0, 0, 0, 0, 0
	}
}

// addRow is advance_windowaggregate.
func (o *windowOp) addRow(a *windowAggregate) error {
	m := a.moving
	if m == nil {
		return o.aggHelper.applyAgg(&a.state, &a.call, &o.argSlot, -1)
	}
	args, ok, err := o.movingArgs(a)
	if !ok || err != nil {
		return err
	}
	if m.forward != nil {
		if err := o.aggHelper.initUserAgg(&a.state, m.forward); err != nil {
			return err
		}
		state, called, err := advanceUserAgg(m.forward, m.n > 0, append([]Datum{a.state.userState}, args...), o.ctx)
		if err != nil || !called {
			return err
		}
		if state.IsNull() {
			return &ExecError{Code: "22004", Message: "moving-aggregate transition function must not return null"}
		}
		a.state.userState, a.state.hasValue = o.aggHelper.retain(state), true
		m.n++
		return nil
	}
	m.n++
	if m.family == movingCount {
		a.state.count++
		return nil
	}
	v := args[0]
	switch v.Kind {
	case KindBool:
		if v.BoolValue() {
			m.trues++
		}
	case KindNumeric:
		switch s := int32(v.Scale); {
		case s > m.scale:
			m.scale, m.scaleRows = s, 1
		case s == m.scale:
			m.scaleRows++
		}
	default:
		if c := m.special(v); c != nil {
			*c++
		}
	}
	m.arg.row[0] = v
	return o.aggHelper.applyAgg(&a.state, &m.call, &m.arg, -1)
}

// removeRow is advance_windowaggregate_base. It is false if the state cannot give up
// the row and the aggregate must start again.
func (o *windowOp) removeRow(a *windowAggregate) (bool, error) {
	m := a.moving
	args, ok, err := o.movingArgs(a)
	if !ok || err != nil {
		return true, err
	}
	switch {
	case m.n == 0:
		return false, nil
	case m.n == 1:
		a.reset()
		return true, nil
	}
	if m.inverse != nil {
		if m.strict && a.state.userState.IsNull() {
			return false, nil
		}
		state, err := executeAggFunc(m.inverse, aggTransition, append([]Datum{a.state.userState}, args...), o.ctx)
		if err != nil || state.IsNull() {
			return false, err
		}
		a.state.userState = o.aggHelper.retain(state)
		m.n--
		return true, nil
	}
	st := &a.state
	switch m.family {
	case movingCount:
		st.count--
	case movingBool:
		if args[0].BoolValue() {
			m.trues--
		}
		if strings.EqualFold(m.call.Name, "bool_or") {
			st.boolResult = m.trues > 0
		} else {
			st.boolResult = m.trues == m.n-1
		}
	default:
		if ok, err := m.subtract(st, args[0]); !ok || err != nil {
			return false, err
		}
		st.count--
	}
	m.n--
	return true, nil
}

// movingArgs are the values that the current row of argSlot gives the aggregate, not ok
// if it gives none.
func (o *windowOp) movingArgs(a *windowAggregate) (args []Datum, ok bool, err error) {
	if a.call.Filter != nil {
		v, err := evalExprSlot(a.call.Filter, &o.argSlot, o.ctx)
		if err != nil || v.IsNull() || !v.BoolValue() {
			return nil, false, err
		}
	}
	if a.call.Arg == nil {
		return nil, true, nil
	}
	v, err := evalExprSlot(a.call.Arg, &o.argSlot, o.ctx)
	if err != nil {
		return nil, false, err
	}
	if a.moving.forward == nil {
		a.moving.one[0] = v
		return a.moving.one[:], !v.IsNull(), nil
	}
	if args, err = o.aggHelper.userAggArgs(&a.call, v, &o.argSlot); err != nil {
		return nil, false, err
	}
	return args, !a.moving.strict || !slices.ContainsFunc(args, Datum.IsNull), nil
}

// special is the counter of NaN, infinity or -infinity, nil if v is none of them.
func (m *movingAggregate) special(v Datum) *int64 {
	switch v.Kind {
	case KindInterval:
		switch {
		case v.IsIntervalNoEnd():
			return &m.posInf
		case v.IsIntervalNoBegin():
			return &m.negInf
		}
	case KindString:
		switch strings.ToLower(v.StringValue()) {
		case "nan":
			return &m.nan
		case "infinity":
			return &m.posInf
		case "-infinity":
			return &m.negInf
		}
	}
	return nil
}

// subtract takes v out of a sum or variance: do_numeric_discard, do_int128_discard and
// do_interval_discard. At least one more value is in the state.
func (m *movingAggregate) subtract(st *aggRuntime, v Datum) (bool, error) {
	if c := m.special(v); c != nil {
		*c--
		if m.family == movingVariance {
			if m.nan+m.posInf+m.negInf == 0 {
				st.floatSx, st.floatM2 = 0, 0
			}
			return true, nil
		}
		switch {
		case m.nan > 0 || m.posInf > 0 && m.negInf > 0:
			st.floatSpecial = floatSpecialNaN
		case m.posInf > 0:
			st.floatSpecial = floatSpecialPosInf
		case m.negInf > 0:
			st.floatSpecial = floatSpecialNegInf
		default:
			st.floatSpecial = floatSpecialNone
		}
		return true, nil
	}
	switch v.Kind {
	case KindInt:
	case KindInterval:
		d, err := addIntervalInterval(st.numericSum, v, true, m.call.Pos())
		if err == nil {
			st.numericSum = d
		}
		return true, err
	case KindNumeric:
		if s := int32(v.Scale); s == m.scale && s > 0 {
			if m.scaleRows == 1 {
				return false, nil // the next largest scale is not known
			}
			m.scaleRows--
		}
	default:
		return false, nil
	}
	if m.family == movingVariance {
		return m.subtractSquare(st, v), nil
	}
	if v.Kind == KindInt {
		if r, ok := subInt64Overflow(st.sum, v.Int); ok {
			st.sum = r
			return true, nil
		}
		if err := st.spillIntSum(&m.call); err != nil {
			return false, err
		}
		v = numericFromInt(v.Int)
	}
	s, err := numericSub(st.numericSum, v)
	if err != nil {
		return false, &ExecError{Code: "22003", Pos: m.call.Pos(), Message: err.Error()}
	}
	st.numericSum = s
	return true, nil
}

func (m *movingAggregate) subtractSquare(st *aggRuntime, v Datum) bool {
	switch {
	case v.Kind == KindInt && st.int128On:
		st.sx128.addInt64(-v.Int)
		st.sxx128.subUint64(uint64(v.Int * v.Int))
	case v.Kind == KindInt && st.intExact:
		x := big.NewInt(v.Int)
		st.intSx.Sub(st.intSx, x)
		st.intSxx.Sub(st.intSxx, x.Mul(x, x))
	case v.Kind == KindNumeric && st.numericExact:
		x, ok := new(big.Rat).SetString(numericText(v))
		if !ok {
			return false
		}
		st.numericSx.Sub(st.numericSx, x)
		st.numericSxx.Sub(st.numericSxx, x.Mul(x, x))
	default:
		return false
	}
	return true
}

// result is finalize_windowaggregate.
func (o *windowOp) result(a *windowAggregate) (Datum, error) {
	call := &a.call
	if a.moving != nil && a.moving.forward != nil {
		c := *call
		c.UserAgg = a.moving.forward
		call = &c
	}
	return o.aggHelper.finishAgg(&a.state, call)
}
