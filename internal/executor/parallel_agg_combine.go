package executor

// parallel_agg_combine.go — P5 of docs/design/parallel-query/, chapter 06.
//
// Combining two partial aggregate states into one. This is what a Finalize
// node does with the per-group states its workers produced.
//
// goopg needs no serialisation to get here. PG's aggserialfn/aggdeserialfn
// exist solely because an `internal`-typed transition state cannot cross a
// process boundary: the worker flattens it to bytea and the leader rebuilds
// it. Workers here hand the aggRuntime across a channel directly, which
// removes an entire feature surface — and with it a classic round-trip
// mismatch bug class.
//
// What it costs instead: aggRuntime is a fat struct with pointer fields
// (big.Int, big.Rat, maps, slices), so combining is a DEEP MERGE with an
// explicit rule per field, not a struct add. Anything without a correct rule
// must be refused by the planner rather than approximated here.

import (
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// normalizeAggName matches how applyAgg and finishAgg dispatch on the name
// (strings.ToLower(call.Name)), so the whitelist and the combine rules cannot
// disagree with the transition function about what an aggregate is called.
func normalizeAggName(n string) string { return strings.ToLower(strings.TrimSpace(n)) }

// aggregateIsDecomposable reports whether an aggregate call can be split into
// partial + finalize.
//
// The rule itself lives in the planner (planner.AggregateIsDecomposable),
// because the planner is what must refuse to build a split and the executor is
// what must refuse to combine one. Two copies of a whitelist would eventually
// disagree, and the direction of that disagreement is a silent wrong answer:
// the planner splitting something combineAggRuntime has no rule for.
func aggregateIsDecomposable(call optimizer.AggregateCall) bool {
	return optimizer.AggregateIsDecomposable(call)
}

// combineAggRuntime merges src into dst for the named aggregate.
//
// dst is the accumulating state; src is a worker's partial. Both must come
// from the same aggregate call. Returns an error for a name this file has no
// rule for — which should be unreachable, because the planner consults
// aggregateIsDecomposable first, but an unreachable wrong answer is worse than
// an unreachable error.
func combineAggRuntime(call optimizer.AggregateCall, dst, src *aggRuntime, ctx *Context) error {
	if call.UserAgg != nil {
		return combineUserAggState(call.UserAgg, dst, src, ctx)
	}
	name, arg := call.Name, call.Arg
	switch normalizeAggName(name) {
	case "count":
		dst.count += src.count

	case "sum", "avg":
		// avg needs no special handling: sum and avg share one transition arm
		// accumulating (sum, count), and diverge only in finishAgg. The
		// composite transition state PG has to synthesise for a parallel avg
		// already exists here.
		if err := combineNumericSum(dst, src); err != nil {
			return err
		}
		dst.count += src.count
		dst.floatSpecial = combineFloatSpecial(dst.floatSpecial, src.floatSpecial)
		if dst.floatSpecial == floatSpecialNaN && dst.numericSum.Kind == KindInterval {
			return intervalOutOfRange(0)
		}
		if src.hasValue {
			dst.hasValue = true
		}

	case "min":
		if err := combineExtremum(ctx, dst, src, true, arg); err != nil {
			return err
		}
	case "max":
		if err := combineExtremum(ctx, dst, src, false, arg); err != nil {
			return err
		}

	case "bool_and", "every":
		if src.hasValue {
			if dst.hasValue {
				dst.boolResult = dst.boolResult && src.boolResult
			} else {
				dst.boolResult, dst.hasValue = src.boolResult, true
			}
		}
	case "bool_or":
		if src.hasValue {
			if dst.hasValue {
				dst.boolResult = dst.boolResult || src.boolResult
			} else {
				dst.boolResult, dst.hasValue = src.boolResult, true
			}
		}

	case "bit_and":
		if src.hasValue {
			if dst.hasValue {
				dst.intResult &= src.intResult
			} else {
				dst.intResult, dst.hasValue = src.intResult, true
			}
		}
	case "bit_or":
		if src.hasValue {
			if dst.hasValue {
				dst.intResult |= src.intResult
			} else {
				dst.intResult, dst.hasValue = src.intResult, true
			}
		}
	case "bit_xor":
		if src.hasValue {
			if dst.hasValue {
				dst.intResult ^= src.intResult
			} else {
				dst.intResult, dst.hasValue = src.intResult, true
			}
		}

	case "any_value":
		if !dst.hasValue && src.hasValue {
			dst.value, dst.hasValue = src.value, true
		}

	case "var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev":
		combineVariance(dst, src)

	case "regr_count", "regr_avgx", "regr_avgy", "regr_sxx", "regr_syy", "regr_sxy",
		"covar_pop", "covar_samp", "regr_r2", "regr_slope", "regr_intercept", "corr":
		// goopg stores UNCENTERED raw sums here (regrSumXX += x*x), unlike
		// PG's centered Youngs-Cramer regression state — so plain addition
		// really is the correct combine, with no correction term. Worth
		// stating because it is the opposite of the variance case two arms up.
		dst.regrN += src.regrN
		dst.regrSumX += src.regrSumX
		dst.regrSumY += src.regrSumY
		dst.regrSumXX += src.regrSumXX
		dst.regrSumXY += src.regrSumXY
		dst.regrSumYY += src.regrSumYY

	case "string_agg":
		// string_agg_combine (varlena.c): an empty side takes the other's
		// state; otherwise the second state is appended WITH its leading
		// delimiter (the first piece's), which the state still carries.
		if !src.hasValue {
			break
		}
		if !dst.hasValue {
			dst.strAccum = append([]byte(nil), src.strAccum...)
			dst.strFirstDelim = src.strFirstDelim
			dst.boolResult = src.boolResult
			dst.hasValue = true
			break
		}
		dst.strAccum = append(dst.strAccum, src.strFirstDelim...)
		dst.strAccum = append(dst.strAccum, src.strAccum...)
		dst.boolResult = dst.boolResult || src.boolResult

	case "array_agg":
		// array_agg_combine / array_agg_array_combine (array_userfuncs.c):
		// the second state's elements follow the first's; for array inputs
		// the dimensions must agree.
		if !src.hasValue {
			break
		}
		if !dst.hasValue {
			dst.arrayElems = append([]string(nil), src.arrayElems...)
			dst.arrayElemNull = append([]bool(nil), src.arrayElemNull...)
			dst.arrayOfArrays = src.arrayOfArrays
			dst.arrayShape = append([]int(nil), src.arrayShape...)
			dst.hasValue = true
			break
		}
		if dst.arrayOfArrays || src.arrayOfArrays {
			if !sameArrayShape(dst.arrayShape, src.arrayShape) {
				return &ExecError{Code: "2202E", Message: "cannot accumulate arrays of different dimensionality"}
			}
		}
		dst.arrayElems = append(dst.arrayElems, src.arrayElems...)
		dst.arrayElemNull = append(dst.arrayElemNull, src.arrayElemNull...)

	default:
		return fmt.Errorf("internal error: no combine rule for aggregate %q; "+
			"aggregateIsDecomposable should have refused the parallel split", name)
	}
	return nil
}

// combineNumericSum adds src's running sum into dst, honouring the int and
// numeric lanes the transition function picks between.
func combineNumericSum(dst, src *aggRuntime) error {
	// interval_combine (timestamp.c): the finite sums add; the infinity
	// counts travel in floatSpecial, which the caller combines.
	// M0149-0001h1a79.
	if src.numericSum.Kind == KindInterval {
		if dst.numericSum.Kind != KindInterval {
			dst.numericSum = src.numericSum
			return nil
		}
		s, err := addIntervalInterval(dst.numericSum, src.numericSum, false, 0)
		if err != nil {
			return err
		}
		dst.numericSum = s
		return nil
	}
	dst.sum += src.sum
	if src.numericSum.Kind == KindNumeric {
		if dst.numericSum.Kind != KindNumeric {
			dst.numericSum = src.numericSum
			return nil
		}
		s, err := numericAdd(dst.numericSum, src.numericSum)
		if err != nil {
			return &ExecError{Code: "22003", Message: err.Error()}
		}
		dst.numericSum = s
	}
	return nil
}

// combineFloatSpecial reproduces the NaN/Inf precedence the transition
// function applies, exactly.
//
// Getting this wrong produces a result that differs from serial execution ONLY
// on data containing infinities — which no ordinary test would notice.
func combineFloatSpecial(a, b floatSpecialKind) floatSpecialKind {
	if a == floatSpecialNaN || b == floatSpecialNaN {
		return floatSpecialNaN
	}
	if a == floatSpecialNone {
		return b
	}
	if b == floatSpecialNone {
		return a
	}
	if a != b {
		// +Inf combined with -Inf is NaN, per IEEE addition.
		return floatSpecialNaN
	}
	return a
}

// combineExtremum merges min/max state.
func combineExtremum(ctx *Context, dst, src *aggRuntime, wantMin bool, arg optimizer.Expr) error {
	if !src.hasValue {
		return nil
	}
	if !dst.hasValue {
		dst.value, dst.hasValue = src.value, true
		return nil
	}
	cmp, err := compareValues(ctx, src.value, dst.value, 0, arg)
	if err != nil {
		return err
	}
	if (wantMin && cmp < 0) || (!wantMin && cmp > 0) || cmp == 0 && !identicalDatum(src.value, dst.value) {
		dst.value = src.value
	}
	return nil
}

// combineVariance merges the three representations the variance family keeps.
//
// The float lane is the trap in this whole file. `floatSx` is the running SUM
// of values (Sigma-x), NOT the mean — read the field comment, not the
// algorithm's name. So Sx adds plainly and only Sxx needs a correction term.
// An earlier draft of the design prescribed a Chan-Golub-LeVeque combine over
// MEANS, which for this state representation silently produces wrong var_* and
// stddev_* results.
//
// The rule below is PG's float8_combine
// (postgres/src/backend/utils/adt/float.c), including its N == 0 special cases
// — which must be handled BEFORE the general formula, since it divides by both
// N1 and N2, and a worker producing an empty partial for a group is routine.
func combineVariance(dst, src *aggRuntime) {
	// NaN convention: the variance lane signals NaN/Inf by setting floatM2 to
	// NaN (a goopg-specific convention, distinct from floatSpecial, which
	// covers sum/avg). NaN in either input yields NaN.
	dstNaN := math.IsNaN(dst.floatM2)
	srcNaN := math.IsNaN(src.floatM2)

	// Exact lanes: plain sums, and nil means "this worker saw nothing".
	// intSums folds each side's 128-bit lane (int2 / int4 input) into its
	// big.Int sums; the combined state keeps the big.Int lane only.
	if srcSx, srcSxx := src.intSums(); srcSx != nil {
		dstSx, dstSxx := dst.intSums()
		if dstSx == nil {
			dstSx, dstSxx = new(big.Int), new(big.Int)
			dst.intExact = true
		}
		dst.intSx = new(big.Int).Add(dstSx, srcSx)
		if dstSxx == nil {
			dstSxx = new(big.Int)
		}
		if srcSxx != nil {
			dstSxx = new(big.Int).Add(dstSxx, srcSxx)
		}
		dst.intSxx = dstSxx
		dst.int128On, dst.sx128, dst.sxx128 = false, int128{}, int128{}
	}
	if src.numericSx != nil {
		if dst.numericSx == nil {
			dst.numericSx, dst.numericSxx = new(big.Rat), new(big.Rat)
			dst.numericExact = true
		}
		dst.numericSx.Add(dst.numericSx, src.numericSx)
		dst.numericScale = max(dst.numericScale, src.numericScale)
		if src.numericSxx != nil {
			if dst.numericSxx == nil {
				dst.numericSxx = new(big.Rat)
			}
			dst.numericSxx.Add(dst.numericSxx, src.numericSxx)
		}
	}

	n1, n2 := dst.count, src.count
	switch {
	case n2 == 0:
		// Nothing to merge; dst keeps its state.
	case n1 == 0:
		dst.count = n2
		dst.floatSx = src.floatSx
		dst.floatM2 = src.floatM2
	default:
		n := n1 + n2
		sx := dst.floatSx + src.floatSx
		// Sxx = Sxx1 + Sxx2 + N1*N2*(Sx1/N1 - Sx2/N2)^2 / N
		d := dst.floatSx/float64(n1) - src.floatSx/float64(n2)
		sxx := dst.floatM2 + src.floatM2 + float64(n1)*float64(n2)*d*d/float64(n)
		dst.count = n
		dst.floatSx = sx
		dst.floatM2 = sxx
	}

	if dstNaN || srcNaN {
		dst.floatM2 = math.NaN()
	}
	if src.hasValue {
		dst.hasValue = true
	}
}

// combineUserAggState is the combine phase of a user-defined aggregate
// (CREATE AGGREGATE … COMBINEFUNC): the finalize side runs the COMBINEFUNC as
// its transition function, as nodeAgg.c does under DO_AGGSPLIT_COMBINE
// (build_pertrans_for_aggref substitutes aggcombinefn for aggtransfn and
// keeps agginitval as the initial state).
//
//   - The combine state starts from INITCOND (NULL when there is none).
//   - A worker that aggregated no rows still contributes its initial state:
//     a partial plain Agg always emits one.
//   - A strict COMBINEFUNC follows the strict-transition rules
//     (execExprInterp.c EEOP_AGG_PLAIN_TRANS_INIT_STRICT_*): a NULL partial
//     is skipped; with no state yet (NULL INITCOND) the first partial is
//     copied in without a call; once the state is NULL it stays NULL.
func combineUserAggState(ua *catalog.UserAggregate, dst, src *aggRuntime, ctx *Context) error {
	if ua.CombineFunc == "" {
		return fmt.Errorf("combine: aggregate %s has no combine function", ua.Name)
	}
	if !dst.userStateSet {
		dst.userState = userAggInitState(ua)
		dst.userStateSet = true
		dst.userNoTrans = dst.userState.IsNull()
	}
	in := userAggInitState(ua)
	if src.userStateSet {
		in = src.userState.MaterializeArena()
	}
	if src.hasValue {
		dst.hasValue = true
	}
	if ua.CombineFuncStrict {
		if in.IsNull() {
			return nil
		}
		if dst.userNoTrans {
			dst.userState, dst.userNoTrans = in, false
			return nil
		}
		if dst.userState.IsNull() {
			return nil
		}
	}
	out, err := executeAggFunc(ua, aggCombine, []Datum{dst.userState, in}, ctx)
	if sfuncRaised(err) {
		return err
	}
	if err == nil {
		dst.userState = out
	}
	dst.userNoTrans = false
	return nil
}
