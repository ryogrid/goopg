package executor

import (
	"math/big"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

// arrayPositionInput is a 1-D array argument for array_position /
// array_positions: its elements and its lower bound.
type arrayPositionInput struct {
	elems []textArrayElem
	lower int64
}

// parseArrayPositionInput reads an array value in goopg's text form. An
// explicit "[lb:ub]=" prefix sets the lower bound; a second dimension in the
// prefix, or a nested '{', makes it multidimensional, which
// array_position_common refuses (0A000).
func parseArrayPositionInput(s string) (arrayPositionInput, error) {
	in := arrayPositionInput{lower: 1}
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		eq := strings.Index(s, "=")
		if eq < 0 {
			return in, nil
		}
		dims := s[:eq]
		if strings.Count(dims, "[") > 1 {
			return in, errMultiDimSearch()
		}
		if colon := strings.Index(dims, ":"); colon > 0 {
			if lb, err := strconv.ParseInt(strings.TrimSpace(dims[1:colon]), 10, 64); err == nil {
				in.lower = lb
			}
		}
		s = strings.TrimSpace(s[eq+1:])
	}
	if len(s) >= 2 && s[0] == '{' && strings.HasPrefix(strings.TrimLeft(s[1:], " "), "{") {
		return in, errMultiDimSearch()
	}
	in.elems = parseTextArrayElems(s)
	return in, nil
}

func errMultiDimSearch() error {
	return &ExecError{Code: "0A000", Message: "searching for elements in multidimensional arrays is not supported"}
}

// arrayElemMatches is array_position_common's comparison: the type's
// equality, with NULL matching NULL (IS NOT DISTINCT FROM). goopg's arrays
// are text, so numeric elements are compared by value (1.0 = 1) and others
// by their text.
func arrayElemMatches(e textArrayElem, target Datum) bool {
	isNullElem := !e.Quoted && strings.EqualFold(e.Text, "NULL")
	if target.IsNull() {
		return isNullElem
	}
	if isNullElem {
		return false
	}
	switch target.Kind {
	case KindInt, KindNumeric:
		a, ok1 := new(big.Rat).SetString(strings.TrimSpace(e.Text))
		b, ok2 := new(big.Rat).SetString(strings.TrimSpace(target.Format()))
		if ok1 && ok2 {
			return a.Cmp(b) == 0
		}
	}
	return e.Text == target.Format()
}

// evalArrayPosition is arrayfuncs.c array_position / array_position_start:
// the subscript of the first element equal to the second argument, searching
// from the optional start subscript; NULL when the array is NULL, empty, or
// has no match. M0095-0004i3.
func evalArrayPosition(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 && len(x.Args) != 3 {
		return Datum{}, &ExecError{Code: "42883", Message: "function array_position does not exist"}
	}
	args := make([]Datum, len(x.Args))
	for i, a := range x.Args {
		d, err := evalExprSlot(a, slot, ctx)
		if err != nil {
			return Datum{}, err
		}
		args[i] = d
	}
	if args[0].IsNull() {
		return NullDatum, nil
	}
	in, err := parseArrayPositionInput(args[0].StringValue())
	if err != nil {
		return Datum{}, err
	}
	start := in.lower
	if len(args) == 3 {
		if args[2].IsNull() {
			return Datum{}, &ExecError{Code: "22004", Message: "initial position must not be null"}
		}
		start, _ = datumInt64(args[2])
	}
	for i, e := range in.elems {
		pos := in.lower + int64(i)
		if pos < start {
			continue
		}
		if arrayElemMatches(e, args[1]) {
			return NewIntDatum(pos), nil
		}
	}
	return NullDatum, nil
}

// evalArrayPositions is arrayfuncs.c array_positions: an int4[] of every
// matching subscript, '{}' when none match, NULL for a NULL array.
func evalArrayPositions(x *optimizer.FuncCall, slot SlotView, ctx *Context) (Datum, error) {
	if len(x.Args) != 2 {
		return Datum{}, &ExecError{Code: "42883", Message: "function array_positions does not exist"}
	}
	arrD, err := evalExprSlot(x.Args[0], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	target, err := evalExprSlot(x.Args[1], slot, ctx)
	if err != nil {
		return Datum{}, err
	}
	if arrD.IsNull() {
		return NullDatum, nil
	}
	in, err := parseArrayPositionInput(arrD.StringValue())
	if err != nil {
		return Datum{}, err
	}
	out := []string{}
	for i, e := range in.elems {
		if arrayElemMatches(e, target) {
			out = append(out, strconv.FormatInt(in.lower+int64(i), 10))
		}
	}
	return NewStringDatum("{" + strings.Join(out, ",") + "}"), nil
}
