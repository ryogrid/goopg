package executor

import (
	"slices"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The functions of rangetypes.c and multirangetypes.c, called by their OID. A value of
// both kinds of type is its canonical text, and its spans here: the ranges of a
// multirange, which are in order and do not touch, or the one range if it is not empty.
type spans []rangeValue

// rangeCalc computes with the spans of one range type.
type rangeCalc struct {
	ctx  *Context
	name string
	info builtinRangeType
}

// rangeCalcOf finds the range type in the arguments or the result of x.
func rangeCalcOf(ctx *Context, x *optimizer.FuncCall) (*rangeCalc, error) {
	names := make([]string, 0, len(x.Args)+1)
	for _, a := range x.Args {
		names = append(names, elemType(optimizer.ExprType(a)).Name)
	}
	names = append(names, optimizer.ExprType(x).Name)
	for _, n := range names {
		if c := newRangeCalc(ctx, n); c != nil {
			return c, nil
		}
	}
	for _, n := range names {
		base, err := domainInputType(ctx, n)
		if err != nil {
			return nil, err
		}
		if c := newRangeCalc(ctx, base); c != nil {
			return c, nil
		}
	}
	return nil, &ExecError{Code: "XX000", Message: "could not determine the range type of function " + x.Name}
}

// newRangeCalc is nil if name is neither a range type nor a multirange type.
func newRangeCalc(ctx *Context, name string) *rangeCalc {
	if name == "" || name == "text" {
		return nil
	}
	info, ok := lookupRangeTypeForIO(name, ctx)
	if !ok {
		if name, ok = multirangeElement(ctx, name); !ok {
			return nil
		}
		if info, ok = lookupRangeTypeForIO(name, ctx); !ok {
			return nil
		}
	}
	return &rangeCalc{ctx: ctx, name: name, info: info}
}

func (c *rangeCalc) rangeOf(d Datum) (rangeValue, error) {
	return c.info.deserialize(c.name, d, 0, c.ctx)
}

// spansOf reads a range or a multirange.
func (c *rangeCalc) spansOf(d Datum) (spans, error) {
	if stored, ok, err := storedRanges(d); ok || err != nil {
		return slices.DeleteFunc(stored, func(r rangeValue) bool { return r.empty }), err
	}
	texts := []string{d.StringValue()}
	if strings.HasPrefix(texts[0], "{") {
		var err error
		if texts, err = splitMultirange(texts[0], 0); err != nil {
			return nil, err
		}
	}
	out := make(spans, 0, len(texts))
	for _, t := range texts {
		r, err := c.rangeOf(NewStringDatum(t))
		if err != nil {
			return nil, err
		}
		if !r.empty {
			out = append(out, r)
		}
	}
	return out, nil
}

// span is make_range.
func (c *rangeCalc) span(lower, upper rangeBound) (rangeValue, error) {
	lower.lower, upper.lower = true, false
	flags, lower, upper, err := c.info.make(lower, upper, false, 0)
	return c.info.value(c.name, flags, lower.val, upper.val), err
}

// hull is the smallest range with both.
func (c *rangeCalc) hull(a, b rangeValue) (rangeValue, error) {
	lower, upper := a.lower, a.upper
	if cmp, err := rangeCmpBounds(b.lower, lower, 0); err != nil {
		return a, err
	} else if cmp <= 0 { // of equal bounds PostgreSQL takes the second one
		lower = b.lower
	}
	if cmp, err := rangeCmpBounds(b.upper, upper, 0); err != nil {
		return a, err
	} else if cmp >= 0 {
		upper = b.upper
	}
	return c.span(lower, upper)
}

func (c *rangeCalc) multirange(s spans) Datum {
	var b strings.Builder
	b.WriteByte('{')
	for i, r := range s {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(rangeText(r, 0, c.ctx))
	}
	b.WriteByte('}')
	return NewStringDatum(b.String())
}

// normalize is multirange_canonicalize.
func (c *rangeCalc) normalize(in spans) (spans, error) {
	var failed error
	in = slices.DeleteFunc(slices.Clone(in), func(r rangeValue) bool { return r.empty })
	slices.SortStableFunc(in, func(a, b rangeValue) int {
		cmp, err := rangeCmp(a, b, 0)
		if err != nil {
			failed = err
		}
		return cmp
	})
	if failed != nil {
		return nil, failed
	}
	out := in[:0]
	for _, r := range in {
		if len(out) == 0 {
			out = append(out, r)
			continue
		}
		last := &out[len(out)-1]
		apart, err := rangeCmpBounds(last.upper, r.lower, 0)
		if err != nil {
			return nil, err
		}
		if apart < 0 {
			touch, err := boundsAdjacent(r, last.upper, r.lower, 0, c.ctx)
			if err != nil {
				return nil, err
			}
			if !touch {
				out = append(out, r)
				continue
			}
		}
		if *last, err = c.hull(*last, r); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// splitMultirange is the scanner of multirange_in: the texts of the ranges.
func splitMultirange(input string, pos int) ([]string, error) {
	malformed := func(detail string) error {
		return &ExecError{Code: "22P02", Pos: pos, Message: "malformed multirange literal: \"" + input + "\"", Detail: detail}
	}
	i := 0
	for i < len(input) && isRangeSpace(input[i]) {
		i++
	}
	if i == len(input) || input[i] != '{' {
		return nil, malformed("Missing left brace.")
	}
	const (
		beforeRange = iota
		inRange
		inRangeEscaped
		inQuotes
		inQuotesEscaped
		afterRange
		finished
	)
	var out []string
	state, start, seen := beforeRange, 0, false
	for i++; state != finished; i++ {
		if i >= len(input) {
			return nil, malformed("Unexpected end of input.")
		}
		ch := input[i]
		if isRangeSpace(ch) {
			continue
		}
		switch state {
		case beforeRange:
			switch {
			case ch == '[' || ch == '(':
				start, state = i, inRange
			case ch == '}' && !seen:
				state = finished
			case len(input)-i >= len(rangeEmptyLiteral) && strings.EqualFold(input[i:i+len(rangeEmptyLiteral)], rangeEmptyLiteral):
				i += len(rangeEmptyLiteral) - 1
				seen, state = true, afterRange
			default:
				return nil, malformed("Expected range start.")
			}
		case inRange:
			switch ch {
			case ']', ')':
				out = append(out, input[start:i+1])
				seen, state = true, afterRange
			case '"':
				state = inQuotes
			case '\\':
				state = inRangeEscaped
			}
		case inRangeEscaped:
			state = inRange
		case inQuotes:
			switch {
			case ch == '"' && i+1 < len(input) && input[i+1] == '"':
				i++
			case ch == '"':
				state = inRange
			case ch == '\\':
				state = inQuotesEscaped
			}
		case inQuotesEscaped:
			state = inQuotes
		case afterRange:
			switch ch {
			case ',':
				state = beforeRange
			case '}':
				state = finished
			default:
				return nil, malformed("Expected comma or end of multirange.")
			}
		}
	}
	for i < len(input) && isRangeSpace(input[i]) {
		i++
	}
	if i < len(input) {
		return nil, malformed("Junk after closing right brace.")
	}
	return out, nil
}

// multirangeIn is multirange_in: the canonical text.
func multirangeIn(ctx *Context, typeName, input string, pos int) (string, error) {
	c := newRangeCalc(ctx, typeName)
	if c == nil {
		return "", &ExecError{Code: "XX000", Pos: pos, Message: "type " + typeName + " is not a multirange type"}
	}
	texts, err := splitMultirange(input, pos)
	if err != nil {
		return "", err
	}
	in := make(spans, len(texts))
	for i, t := range texts {
		if t, err = rangeIn(c.name, t, pos, ctx); err != nil {
			return "", err
		}
		if in[i], err = c.rangeOf(NewStringDatum(t)); err != nil {
			return "", err
		}
	}
	if in, err = c.normalize(in); err != nil {
		return "", err
	}
	return c.multirange(in).StringValue(), nil
}

func spansCmp(a, b spans) (int, error) {
	for i := range a {
		if i == len(b) {
			return 1, nil
		}
		if cmp, err := rangeCmp(a[i], b[i], 0); err != nil || cmp != 0 {
			return cmp, err
		}
	}
	return len(a) - len(b), nil
}

func spansOverlap(_ *rangeCalc, a, b spans) (bool, error) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		if ok, err := rangeOverlaps(a[i], b[j], 0); ok || err != nil {
			return ok, err
		}
		cmp, err := rangeCmpBounds(a[i].upper, b[j].upper, 0)
		if err != nil {
			return false, err
		}
		if cmp < 0 {
			i++
		} else {
			j++
		}
	}
	return false, nil
}

// spansContain: a span of b lies in one of a, since those of a do not touch.
func spansContain(_ *rangeCalc, a, b spans) (bool, error) {
	i := 0
	for _, r := range b {
		for ; ; i++ {
			if i == len(a) {
				return false, nil
			}
			if cmp, err := rangeCmpBounds(a[i].upper, r.lower, 0); err != nil {
				return false, err
			} else if cmp >= 0 {
				break
			}
		}
		if ok, err := rangeContains(a[i], r, 0); !ok || err != nil {
			return false, err
		}
	}
	return true, nil
}

func spansAdjacent(c *rangeCalc, a, b spans) (bool, error) {
	if len(a) == 0 || len(b) == 0 {
		return false, nil
	}
	if ok, err := boundsAdjacent(a[0], a[len(a)-1].upper, b[0].lower, 0, c.ctx); ok || err != nil {
		return ok, err
	}
	return boundsAdjacent(a[0], b[len(b)-1].upper, a[0].lower, 0, c.ctx)
}

// spansBounds compares a bound of a with one of b; an empty value has none.
func spansBounds(bounds func(a, b spans) (rangeBound, rangeBound), test func(int) bool) func(*rangeCalc, spans, spans) (bool, error) {
	return func(_ *rangeCalc, a, b spans) (bool, error) {
		if len(a) == 0 || len(b) == 0 {
			return false, nil
		}
		l, r := bounds(a, b)
		cmp, err := rangeCmpBounds(l, r, 0)
		return err == nil && test(cmp), err
	}
}

func (c *rangeCalc) intersect(a, b spans) (out spans, err error) {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		ok, err := rangeOverlaps(a[i], b[j], 0)
		if err != nil {
			return nil, err
		}
		if ok {
			d, err := rangeIntersect(a[i], b[j], 0, c.ctx)
			if err != nil {
				return nil, err
			}
			r, err := c.rangeOf(d)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		cmp, err := rangeCmpBounds(a[i].upper, b[j].upper, 0)
		if err != nil {
			return nil, err
		}
		if cmp < 0 {
			i++
		} else {
			j++
		}
	}
	return out, nil
}

func (c *rangeCalc) minus(a, b spans) (out spans, err error) {
	add := func(lower, upper rangeBound) error {
		r, err := c.span(lower, upper)
		if err == nil && !r.empty {
			out = append(out, r)
		}
		return err
	}
	for _, r := range a {
		rest := true
		for _, s := range b {
			if ok, err := rangeOverlaps(r, s, 0); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
			if cmp, err := rangeCmpBounds(r.lower, s.lower, 0); err != nil {
				return nil, err
			} else if cmp < 0 {
				before := s.lower
				before.inclusive = !before.inclusive
				if err := add(r.lower, before); err != nil {
					return nil, err
				}
			}
			if cmp, err := rangeCmpBounds(r.upper, s.upper, 0); err != nil {
				return nil, err
			} else if rest = cmp > 0; !rest {
				break
			}
			r.lower = s.upper
			r.lower.inclusive, r.lower.lower = !s.upper.inclusive, true
		}
		if rest {
			if err := add(r.lower, r.upper); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// rangeProc is a function of a range type whose arguments are not NULL.
func rangeProc(f func(c *rangeCalc, args []Datum) (Datum, error)) builtinProc {
	return builtinProc{typed: func(ctx *Context, x *optimizer.FuncCall, args []Datum) (Datum, error) {
		c, err := rangeCalcOf(ctx, x)
		if err != nil {
			return NullDatum, err
		}
		return f(c, args)
	}}
}

func spansProc(f func(c *rangeCalc, a, b spans) (Datum, error)) builtinProc {
	return rangeProc(func(c *rangeCalc, args []Datum) (Datum, error) {
		a, err := c.spansOf(args[0])
		if err != nil {
			return NullDatum, err
		}
		var b spans
		if len(args) > 1 {
			if b, err = c.spansOf(args[1]); err != nil {
				return NullDatum, err
			}
		}
		return f(c, a, b)
	})
}

func spansTest(f func(c *rangeCalc, a, b spans) (bool, error)) builtinProc {
	return spansProc(func(c *rangeCalc, a, b spans) (Datum, error) {
		ok, err := f(c, a, b)
		if err != nil {
			return NullDatum, err
		}
		return NewBoolDatum(ok), nil
	})
}

func spansOrder(test func(int) bool) builtinProc {
	return spansTest(func(_ *rangeCalc, a, b spans) (bool, error) {
		cmp, err := spansCmp(a, b)
		return err == nil && test(cmp), err
	})
}

// spansBound is a function of the first lower or the last upper bound. That of an empty
// value has neither.
func spansBound(lower bool, f func(b *rangeBound) Datum) builtinProc {
	return spansProc(func(_ *rangeCalc, a, _ spans) (Datum, error) {
		switch {
		case len(a) == 0:
			return f(nil), nil
		case lower:
			return f(&a[0].lower), nil
		}
		return f(&a[len(a)-1].upper), nil
	})
}

// outerBound is lower or upper.
func (c *rangeCalc) outerBound(d Datum, lower bool) (Datum, error) {
	s, err := c.spansOf(d)
	switch {
	case err != nil || len(s) == 0:
		return NullDatum, err
	case lower:
		return boundValue(&s[0].lower), nil
	}
	return boundValue(&s[len(s)-1].upper), nil
}

func boundValue(b *rangeBound) Datum {
	if b == nil || b.infinite {
		return NullDatum
	}
	return b.val
}

func multirangeProc(f func(c *rangeCalc, a, b spans) (spans, error)) builtinProc {
	return spansProc(func(c *rangeCalc, a, b spans) (Datum, error) {
		out, err := f(c, a, b)
		if err != nil {
			return NullDatum, err
		}
		return c.multirange(out), nil
	})
}

// twoRanges is a function of two ranges with a range.
func twoRanges(f func(a, b rangeValue, pos int, ctx *Context) (Datum, error)) builtinProc {
	return rangeProc(func(c *rangeCalc, args []Datum) (Datum, error) {
		a, err := c.rangeOf(args[0])
		if err != nil {
			return NullDatum, err
		}
		b, err := c.rangeOf(args[1])
		if err != nil {
			return NullDatum, err
		}
		return f(a, b, 0, c.ctx)
	})
}

// containsElem tests the element elem of the arguments against the other one.
func containsElem(elem int) builtinProc {
	return rangeProc(func(c *rangeCalc, args []Datum) (Datum, error) {
		s, err := c.spansOf(args[1-elem])
		if err != nil {
			return NullDatum, err
		}
		e, err := rangeElement(c.info, args[elem], 0, c.ctx)
		if err != nil {
			return NullDatum, err
		}
		for _, r := range s {
			if ok, err := rangeContainsElem(r, e, 0); ok || err != nil {
				return NewBoolDatum(ok), err
			}
		}
		return NewBoolDatum(false), nil
	})
}

// rangeHash is hash_range or hash_multirange, and their extended forms.
func rangeHash(extended bool) builtinProc {
	return rangeProc(func(c *rangeCalc, args []Datum) (Datum, error) {
		seed := uint64(0)
		if extended {
			seed = uint64(args[1].Int)
		}
		text := args[0].StringValue()
		h, err := uint64(0), error(nil)
		if strings.HasPrefix(text, "{") {
			h, err = c.hashMultirange(text, seed, extended)
		} else {
			h, err = c.hashRange(text, seed, extended)
		}
		if err != nil {
			return NullDatum, err
		}
		if !extended {
			return NewIntDatum(int64(int32(h))), nil
		}
		return NewIntDatum(int64(h)), nil
	})
}

func (c *rangeCalc) hashRange(text string, seed uint64, extended bool) (uint64, error) {
	flags, bounds, err := rangeHashes(c.ctx, c.name, text, seed)
	if err != nil {
		return 0, err
	}
	h := hashUint32Extended(flags, seed) ^ bounds[0]
	if extended {
		return rotateHashHalves(h) ^ bounds[1], nil
	}
	low := uint32(h) // with the seed 0 this half is the value of the plain functions
	return uint64((low<<1 | low>>31) ^ uint32(bounds[1])), nil
}

func (c *rangeCalc) hashMultirange(text string, seed uint64, extended bool) (uint64, error) {
	texts, err := splitMultirange(text, 0)
	if err != nil {
		return 0, err
	}
	result := uint64(1)
	for _, t := range texts {
		h, err := c.hashRange(t, seed, extended)
		if err != nil {
			return 0, err
		}
		result = result*31 + h
	}
	return result, nil
}

// subdiff is the distance of two bounds, as float8.
func subdiff(f func(a, b Datum) float64) builtinProc {
	return builtinProc{fn: func(args []Datum) (Datum, error) {
		return floatTextDatum(PGFloatOut(f(args[0], args[1]), 64)), nil
	}}
}

func isTrue(b *rangeBound, f func(*rangeBound) bool) Datum { return NewBoolDatum(b != nil && f(b)) }

// rangeProcs are the functions of ranges and multiranges but for the constructors of ranges.
var rangeProcs = func() map[uint32]builtinProc {
	m := map[uint32]builtinProc{}
	set := func(p builtinProc, oids ...uint32) {
		for _, oid := range oids {
			m[oid] = p
		}
	}
	inclusive := func(b *rangeBound) Datum {
		return isTrue(b, func(b *rangeBound) bool { return b.inclusive && !b.infinite })
	}
	infinite := func(b *rangeBound) Datum { return isTrue(b, func(b *rangeBound) bool { return b.infinite }) }
	set(spansBound(true, boundValue), 3848, 4235)
	set(spansBound(false, boundValue), 3849, 4236)
	set(spansTest(func(_ *rangeCalc, a, _ spans) (bool, error) { return len(a) == 0, nil }), 3850, 4237)
	set(spansBound(true, inclusive), 3851, 4238)
	set(spansBound(false, inclusive), 3852, 4239)
	set(spansBound(true, infinite), 3853, 4240)
	set(spansBound(false, infinite), 3854, 4241)

	set(spansOrder(func(c int) bool { return c == 0 }), 3855, 4244)
	set(spansOrder(func(c int) bool { return c != 0 }), 3856, 4245)
	set(spansOrder(func(c int) bool { return c < 0 }), 3871, 4274)
	set(spansOrder(func(c int) bool { return c <= 0 }), 3872, 4275)
	set(spansOrder(func(c int) bool { return c >= 0 }), 3873, 4276)
	set(spansOrder(func(c int) bool { return c > 0 }), 3874, 4277)
	set(spansProc(func(_ *rangeCalc, a, b spans) (Datum, error) {
		cmp, err := spansCmp(a, b)
		return NewIntDatum(int64(max(-1, min(1, cmp)))), err
	}), 3870, 4273)

	set(spansTest(spansOverlap), 3857, 4246, 4247, 4248)
	set(containsElem(1), 3858, 4249)
	set(containsElem(0), 3860, 4252)
	set(spansTest(spansContain), 3859, 4250, 4251, 4541)
	set(spansTest(func(c *rangeCalc, a, b spans) (bool, error) { return spansContain(c, b, a) }), 3861, 4253, 4254, 4542)
	set(spansTest(spansAdjacent), 3862, 4255, 4256, 4257)
	set(spansTest(spansBounds(func(a, b spans) (rangeBound, rangeBound) { return a[len(a)-1].upper, b[0].lower },
		func(c int) bool { return c < 0 })), 3863, 4258, 4259, 4260)
	set(spansTest(spansBounds(func(a, b spans) (rangeBound, rangeBound) { return a[0].lower, b[len(b)-1].upper },
		func(c int) bool { return c > 0 })), 3864, 4261, 4262, 4263)
	set(spansTest(spansBounds(func(a, b spans) (rangeBound, rangeBound) { return a[len(a)-1].upper, b[len(b)-1].upper },
		func(c int) bool { return c <= 0 })), 3865, 4264, 4265, 4266)
	set(spansTest(spansBounds(func(a, b spans) (rangeBound, rangeBound) { return a[0].lower, b[0].lower },
		func(c int) bool { return c >= 0 })), 3866, 4267, 4268, 4269)

	set(twoRanges(rangeUnion), 3867)
	set(twoRanges(rangeIntersect), 3868)
	set(twoRanges(rangeMinus), 3869)
	set(multirangeProc(func(c *rangeCalc, a, b spans) (spans, error) { return c.normalize(append(a, b...)) }), 4270)
	set(multirangeProc((*rangeCalc).minus), 4271)
	set(multirangeProc((*rangeCalc).intersect), 4272)
	merge := func(c *rangeCalc, a, b spans) (Datum, error) { // the smallest range with all
		a = append(a, b...)
		if len(a) == 0 {
			return emptyRangeDatum(), nil
		}
		out, err := a[0], error(nil)
		for _, r := range a[1:] {
			if out, err = c.hull(out, r); err != nil {
				return NullDatum, err
			}
		}
		return NewStringDatum(rangeText(out, 0, c.ctx)), nil
	}
	set(spansProc(merge), 4057, 4228)

	set(rangeHash(false), 3902, 4278)
	set(rangeHash(true), 3417, 4279)
	set(subdiff(func(a, b Datum) float64 { return float64(a.Int) - float64(b.Int) }), 3922, 3923)
	set(builtinProc{fn: func(args []Datum) (Datum, error) { // numrange_subdiff
		d, err := evalBinary(parser.OpSub, args[0], args[1], 0, nil)
		if err != nil {
			return NullDatum, err
		}
		return evalCast(d, "float8", 0, nil)
	}}, 3924)
	days := func(d Datum) float64 { return float64(d.TimeValue().Unix() / 86400) }
	set(subdiff(func(a, b Datum) float64 { return days(a) - days(b) }), 3925)
	set(subdiff(func(a, b Datum) float64 {
		return float64(a.TimeValue().Sub(b.TimeValue())/time.Microsecond) / 1e6
	}), 3929, 3930)
	set(builtinProc{fn: func(args []Datum) (Datum, error) { return args[0], nil }}, 3914, 3915, 3928) // canonical already

	for oid := uint32(4280); oid <= 4297; oid += 3 {
		set(builtinProc{fn: func([]Datum) (Datum, error) { return NewStringDatum("{}"), nil }}, oid)
		set(multirangeProc(func(_ *rangeCalc, a, _ spans) (spans, error) { return a, nil }), oid+1)
		set(rangeProc(multirangeOfArray), oid+2)
	}
	set(multirangeProc(func(_ *rangeCalc, a, _ spans) (spans, error) { return a, nil }), 4298)
	return m
}()

// multirangeOfArray is multirange_constructor2.
func multirangeOfArray(c *rangeCalc, args []Datum) (Datum, error) {
	v, err := arrayValueOf(args[0].StringValue(), array.ElemDelim(c.name))
	if err != nil {
		return NullDatum, err
	}
	if len(v.Dims) > 1 {
		return NullDatum, &ExecError{Code: "21000", Message: "multiranges cannot be constructed from multidimensional arrays"}
	}
	in := make(spans, len(v.Elems))
	for i, e := range v.Elems {
		if e.Null {
			return NullDatum, &ExecError{Code: "22004", Message: "multirange values cannot contain null members"}
		}
		if in[i], err = c.rangeOf(NewStringDatum(e.Text)); err != nil {
			return NullDatum, err
		}
	}
	if in, err = c.normalize(in); err != nil {
		return NullDatum, err
	}
	return c.multirange(in), nil
}

// intersectRanges is the transition function of range_intersect_agg.
func intersectRanges(c *rangeCalc, a, b Datum) (Datum, error) {
	x, err := c.spansOf(a)
	if err != nil {
		return NullDatum, err
	}
	y, err := c.spansOf(b)
	if err != nil {
		return NullDatum, err
	}
	s, err := c.intersect(x, y)
	switch {
	case err != nil:
		return NullDatum, err
	case strings.HasPrefix(a.StringValue(), "{"):
		return c.multirange(s), nil
	case len(s) == 0:
		return emptyRangeDatum(), nil
	}
	return NewStringDatum(rangeText(s[0], 0, c.ctx)), nil
}
