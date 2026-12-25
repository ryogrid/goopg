package array

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	// MaxDim is MAXDIM: the most dimensions an array can have.
	MaxDim = 6
	// MaxSize is MaxArraySize: MaxAllocSize / sizeof(Datum).
	MaxSize = 134217727
)

// Elem is an element of an array by its text.
type Elem struct {
	Text string
	Null bool
}

// Value is an array with its shape: Dims[i] elements along dimension i, the first with
// the subscript Lower[i], the elements in row-major order. An empty array has no
// dimensions.
type Value struct {
	Dims, Lower []int
	Elems       []Elem
}

// InputError is an error of array_in or of an assignment to an array.
type InputError struct{ Code, Message, Detail string }

func (e *InputError) Error() string { return e.Message }

func subscriptError(message string) *InputError { return &InputError{Code: "2202E", Message: message} }

func tooLarge() *InputError {
	return &InputError{Code: "54000", Message: fmt.Sprintf("array size exceeds the maximum allowed (%d)", MaxSize)}
}

func isSpace(c byte) bool {
	return c == ' ' || c >= '\t' && c <= '\r'
}

type reader struct {
	text  string
	at    int
	delim byte
}

func (r *reader) malformed(detail string) *InputError {
	return &InputError{Code: "22P02", Message: "malformed array literal: \"" + r.text + "\"", Detail: detail}
}

func (r *reader) peek() byte {
	if r.at < len(r.text) {
		return r.text[r.at]
	}
	return 0
}

func (r *reader) space() {
	for isSpace(r.peek()) {
		r.at++
	}
}

// Parse is array_in without the input functions of the elements, which have the
// delimiter delim.
func Parse(text string, delim byte) (Value, *InputError) {
	r := &reader{text: text, delim: delim}
	var v Value
	if err := r.dimensions(&v); err != nil {
		return Value{}, err
	}
	if len(v.Dims) == 0 {
		if r.peek() != '{' {
			return Value{}, r.malformed("Array value must start with \"{\" or dimension information.")
		}
	} else {
		if r.peek() != '=' {
			return Value{}, r.malformed("Missing \"=\" after array dimensions.")
		}
		r.at++
		r.space()
		if r.peek() != '{' {
			return Value{}, r.malformed("Array contents must start with \"{\".")
		}
	}
	if err := r.contents(&v); err != nil {
		return Value{}, err
	}
	r.space()
	if r.at < len(text) {
		return Value{}, r.malformed("Junk after closing right brace.")
	}
	if len(v.Elems) == 0 {
		return Value{}, nil
	}
	return v, nil
}

// dimensions is ReadArrayDimensions.
func (r *reader) dimensions(v *Value) *InputError {
	for {
		r.space()
		if r.peek() != '[' {
			return nil
		}
		r.at++
		if len(v.Dims) >= MaxDim {
			return tooManyDims()
		}
		lower := 1
		upper, digits, err := r.dimension()
		if err != nil {
			return err
		}
		if !digits {
			return r.malformed("\"[\" must introduce explicitly-specified array dimensions.")
		}
		if r.peek() == ':' {
			r.at++
			lower = upper
			if upper, digits, err = r.dimension(); err != nil {
				return err
			}
			if !digits {
				return r.malformed("Missing array dimension value.")
			}
		}
		if r.peek() != ']' {
			return r.malformed("Missing \"]\" after array dimensions.")
		}
		r.at++
		switch {
		case upper < lower:
			return subscriptError("upper bound cannot be less than lower bound")
		case upper == math.MaxInt32:
			return &InputError{Code: "54000", Message: fmt.Sprintf("array upper bound is too large: %d", upper)}
		case upper-lower+1 > math.MaxInt32:
			return tooLarge()
		}
		v.Dims, v.Lower = append(v.Dims, upper-lower+1), append(v.Lower, lower)
	}
}

func tooManyDims() *InputError {
	return &InputError{Code: "54000", Message: fmt.Sprintf("number of array dimensions exceeds the maximum allowed (%d)", MaxDim)}
}

// dimension is ReadDimensionInt.
func (r *reader) dimension() (n int, digits bool, err *InputError) {
	start := r.at
	if c := r.peek(); c == '-' || c == '+' {
		r.at++
	}
	first := r.at
	for r.peek() >= '0' && r.peek() <= '9' {
		r.at++
	}
	if r.at == first {
		r.at = start
		return 0, false, nil
	}
	i, perr := strconv.ParseInt(r.text[start:r.at], 10, 32)
	if perr != nil {
		return 0, false, &InputError{Code: "54000", Message: "array bound is out of integer range"}
	}
	return int(i), true, nil
}

// contents is ReadArrayStr.
func (r *reader) contents(v *Value) *InputError {
	given := len(v.Dims) > 0
	mismatch := func() *InputError {
		if given {
			return r.malformed("Specified array dimensions do not match array contents.")
		}
		return r.malformed("Multidimensional arrays must have sub-arrays with matching dimensions.")
	}
	frozen, afterItem := given, false
	var counts [MaxDim]int
	level := 0
	for {
		r.space()
		if r.at >= len(r.text) {
			return r.malformed("Unexpected end of input.")
		}
		switch c := r.peek(); {
		case c == '{':
			r.at++
			if afterItem {
				return r.malformed("Unexpected \"{\" character.")
			}
			if level >= MaxDim {
				return tooManyDims()
			}
			counts[level] = 0
			if level++; level > len(v.Dims) {
				if frozen {
					return mismatch()
				}
				v.Dims, v.Lower = append(v.Dims, -1), append(v.Lower, 1)
			}
		case c == '}':
			r.at++
			if counts[level-1] > 0 && !afterItem {
				return r.malformed("Unexpected \"}\" character.")
			}
			level--
			if level > 0 {
				counts[level-1]++
			}
			if v.Dims[level] < 0 {
				v.Dims[level] = counts[level]
			} else if v.Dims[level] != counts[level] {
				return mismatch()
			}
			if level == 0 {
				return nil
			}
			afterItem = true
		case c == r.delim:
			r.at++
			if !afterItem {
				return r.malformed("Unexpected \"" + string(c) + "\" character.")
			}
			afterItem = false
		default:
			e, err := r.element()
			if err != nil {
				return err
			}
			if afterItem {
				return r.malformed("Unexpected array element.")
			}
			v.Elems = append(v.Elems, e)
			frozen = true
			if level != len(v.Dims) {
				return mismatch()
			}
			counts[level-1]++
			afterItem = true
		}
	}
}

// element is ReadArrayToken for an element.
func (r *reader) element() (Elem, *InputError) {
	var b strings.Builder
	if r.peek() == '"' {
		for r.at++; r.at < len(r.text); r.at++ {
			switch c := r.text[r.at]; c {
			case '\\':
				if r.at++; r.at < len(r.text) {
					b.WriteByte(r.text[r.at])
				}
			case '"':
				r.at++
				r.space()
				if r.at >= len(r.text) {
					return Elem{}, r.malformed("Unexpected end of input.")
				}
				if c := r.peek(); c != r.delim && c != '}' && c != '{' {
					return Elem{}, r.malformed("Incorrectly quoted array element.")
				}
				return Elem{Text: b.String()}, nil
			default:
				b.WriteByte(c)
			}
		}
		return Elem{}, r.malformed("Unexpected end of input.")
	}
	size, escaped := 0, false // size leaves out white space at the end
	for ; r.at < len(r.text); r.at++ {
		switch c := r.text[r.at]; {
		case c == '{':
			return Elem{}, r.malformed("Unexpected \"{\" character.")
		case c == '"':
			return Elem{}, r.malformed("Incorrectly quoted array element.")
		case c == '\\':
			if r.at++; r.at < len(r.text) {
				b.WriteByte(r.text[r.at])
			}
			size, escaped = b.Len(), true
		case c == r.delim || c == '}':
			text := b.String()[:size]
			return Elem{Text: text, Null: !escaped && strings.EqualFold(text, "NULL")}, nil
		default:
			b.WriteByte(c)
			if !isSpace(c) {
				size = b.Len()
			}
		}
	}
	return Elem{}, r.malformed("Unexpected end of input.")
}

// Text is array_out.
func (v Value) Text(delim byte) string {
	return v.Render(delim, func(b *strings.Builder, i int) {
		if e := v.Elems[i]; e.Null {
			b.WriteString("NULL")
		} else {
			b.WriteString(QuoteTextElemDelim(e.Text, delim))
		}
	})
}

// Render writes the bounds and braces around the elements that elem writes.
func (v Value) Render(delim byte, elem func(*strings.Builder, int)) string {
	if len(v.Dims) == 0 {
		return "{}"
	}
	var b strings.Builder
	writeBounds(&b, v.Dims, v.Lower)
	next := 0
	var level func(int)
	level = func(d int) {
		b.WriteByte('{')
		for i := 0; i < v.Dims[d]; i++ {
			if i > 0 {
				b.WriteByte(delim)
			}
			if d+1 < len(v.Dims) {
				level(d + 1)
			} else {
				elem(&b, next)
				next++
			}
		}
		b.WriteByte('}')
	}
	level(0)
	return b.String()
}

// Bounds is what array_out writes before the braces, "" if all lower bounds are 1.
func (v Value) Bounds() string {
	var b strings.Builder
	writeBounds(&b, v.Dims, v.Lower)
	return b.String()
}

func writeBounds(b *strings.Builder, dims, lower []int) {
	plain := true
	for _, l := range lower {
		plain = plain && l == 1
	}
	if plain {
		return
	}
	for i, l := range lower {
		fmt.Fprintf(b, "[%d:%d]", l, l+dims[i]-1)
	}
	b.WriteByte('=')
}

// itemCount is ArrayGetNItems.
func itemCount(dims []int) (int, *InputError) {
	n := 1
	for _, d := range dims {
		if d <= 0 {
			return 0, nil
		}
		if n *= d; n > MaxSize {
			return 0, tooLarge()
		}
	}
	return n, nil
}

// checkBounds is ArrayCheckBounds.
func checkBounds(dims, lower []int) *InputError {
	for i := range dims {
		if lower[i]+dims[i] > math.MaxInt32 {
			return &InputError{Code: "54000", Message: fmt.Sprintf("array lower bound is too large: %d", lower[i])}
		}
	}
	return nil
}

// extend returns v, which has one dimension, with NULLs added so that it has the
// subscripts lower to upper.
func (v Value) extend(lower, upper int) (Value, *InputError) {
	first, last := min(v.Lower[0], lower), max(v.Lower[0]+v.Dims[0]-1, upper)
	out := Value{Dims: []int{last - first + 1}, Lower: []int{first}}
	n, err := itemCount(out.Dims)
	if err == nil {
		err = checkBounds(out.Dims, out.Lower)
	}
	if err != nil {
		return Value{}, err
	}
	out.Elems = make([]Elem, n)
	at := v.Lower[0] - first
	copy(out.Elems[at:], v.Elems)
	for i := range out.Elems {
		if i < at || i >= at+len(v.Elems) {
			out.Elems[i].Null = true
		}
	}
	return out, nil
}

// Element is array_get_element: the element at the subscripts, ok if there is one.
func (v Value) Element(at []int) (e Elem, ok bool) {
	if len(at) != len(v.Dims) || len(at) == 0 {
		return Elem{}, false
	}
	offset := 0
	for i, s := range at {
		if s < v.Lower[i] || s >= v.Lower[i]+v.Dims[i] {
			return Elem{}, false
		}
		offset = offset*v.Dims[i] + s - v.Lower[i]
	}
	return v.Elems[offset], true
}

// SetElement is array_set_element: v with e at the subscripts at.
func (v Value) SetElement(at []int, e Elem) (Value, *InputError) {
	if len(v.Dims) == 0 {
		out := Value{Lower: at, Elems: []Elem{e}}
		for range at {
			out.Dims = append(out.Dims, 1)
		}
		return out, checkBounds(out.Dims, at)
	}
	if len(at) != len(v.Dims) {
		return Value{}, subscriptError("wrong number of array subscripts")
	}
	if len(at) == 1 {
		out, err := v.extend(at[0], at[0])
		if err == nil {
			out.Elems[at[0]-out.Lower[0]] = e
		}
		return out, err
	}
	offset := 0
	for i, s := range at {
		if s < v.Lower[i] || s >= v.Lower[i]+v.Dims[i] {
			return Value{}, subscriptError("array subscript out of range")
		}
		offset = offset*v.Dims[i] + s - v.Lower[i]
	}
	v.Elems = append([]Elem(nil), v.Elems...)
	v.Elems[offset] = e
	return v, nil
}

// SetSlice is array_set_slice: v with the elements of from in the slice from lower to
// upper; a nil bound was left out.
func (v Value) SetSlice(lower, upper []*int, from Value) (Value, *InputError) {
	if len(v.Dims) == 0 {
		out := Value{}
		for i := range lower {
			if lower[i] == nil || upper[i] == nil {
				return Value{}, &InputError{Code: "2202E", Message: "array slice subscript must provide both boundaries",
					Detail: "When assigning to a slice of an empty array value, slice boundaries must be fully specified."}
			}
			d := *upper[i] - *lower[i] + 1
			if d > math.MaxInt32 || d < math.MinInt32 {
				return Value{}, tooLarge()
			}
			out.Dims, out.Lower = append(out.Dims, d), append(out.Lower, *lower[i])
		}
		n, err := itemCount(out.Dims)
		if err != nil {
			return Value{}, err
		}
		if len(from.Elems) < n {
			return Value{}, subscriptError("source array too small")
		}
		if n == 0 {
			return Value{}, nil
		}
		out.Elems = from.Elems[:n]
		return out, checkBounds(out.Dims, out.Lower)
	}
	if len(v.Dims) < len(lower) {
		return Value{}, subscriptError("wrong number of array subscripts")
	}
	first, span := make([]int, len(v.Dims)), make([]int, len(v.Dims))
	for i := range v.Dims {
		lo, up := v.Lower[i], v.Lower[i]+v.Dims[i]-1
		if i < len(lower) && lower[i] != nil {
			lo = *lower[i]
		}
		if i < len(upper) && upper[i] != nil {
			up = *upper[i]
		}
		if lo > up {
			return Value{}, subscriptError("upper bound cannot be less than lower bound")
		}
		if len(v.Dims) > 1 && (lo < v.Lower[i] || up >= v.Lower[i]+v.Dims[i]) {
			return Value{}, subscriptError("array subscript out of range")
		}
		first[i], span[i] = lo, up-lo+1
	}
	out := v
	if len(v.Dims) == 1 {
		var err *InputError
		if out, err = v.extend(first[0], first[0]+span[0]-1); err != nil {
			return Value{}, err
		}
	} else {
		out.Elems = append([]Elem(nil), v.Elems...)
	}
	n, err := itemCount(span)
	if err != nil {
		return Value{}, err
	}
	if n > len(from.Elems) {
		return Value{}, subscriptError("source array too small")
	}
	for i := 0; i < n; i++ {
		offset, scale, rest := 0, 1, i
		for d := len(span) - 1; d >= 0; d-- {
			offset += (first[d] - out.Lower[d] + rest%span[d]) * scale
			rest /= span[d]
			scale *= out.Dims[d]
		}
		out.Elems[offset] = from.Elems[i]
	}
	return out, nil
}

// Slice is array_get_slice: the elements of the slice from lower to upper, whose bounds
// can be nil, as an array whose subscripts start with 1.
func (v Value) Slice(lower, upper []*int) Value {
	if len(v.Dims) < len(lower) {
		return Value{}
	}
	first, out := make([]int, len(v.Dims)), Value{}
	n := 1
	for i := range v.Dims {
		lo, up := v.Lower[i], v.Lower[i]+v.Dims[i]-1
		if i < len(lower) && lower[i] != nil {
			lo = max(lo, *lower[i])
		}
		if i < len(upper) && upper[i] != nil {
			up = min(up, *upper[i])
		}
		if lo > up {
			return Value{}
		}
		first[i] = lo - v.Lower[i]
		out.Dims, out.Lower = append(out.Dims, up-lo+1), append(out.Lower, 1)
		n *= up - lo + 1
	}
	if len(v.Dims) == 0 {
		return Value{}
	}
	out.Elems = make([]Elem, n)
	for i := range out.Elems {
		offset, scale, rest := 0, 1, i
		for d := len(v.Dims) - 1; d >= 0; d-- {
			offset += (first[d] + rest%out.Dims[d]) * scale
			rest /= out.Dims[d]
			scale *= v.Dims[d]
		}
		out.Elems[i] = v.Elems[offset]
	}
	return out
}

// Items is an array of the items of v with the given numbers, which has an item for each
// subscript of the first dimension. The first subscript is lower.
func (v Value) Items(numbers []int, lower int) Value {
	size := len(v.Elems) / v.Dims[0]
	out := Value{Dims: slices.Clone(v.Dims), Lower: slices.Clone(v.Lower), Elems: make([]Elem, 0, len(numbers)*size)}
	out.Dims[0], out.Lower[0] = len(numbers), lower
	for _, n := range numbers {
		out.Elems = append(out.Elems, v.Elems[n*size:(n+1)*size]...)
	}
	return out
}

func incompatible(detail string) *InputError {
	return &InputError{Code: "2202E", Message: "cannot concatenate incompatible arrays", Detail: detail}
}

// Concat is array_cat.
func Concat(a, b Value) (Value, *InputError) {
	n, m := len(a.Dims), len(b.Dims)
	if n == 0 && m > 0 {
		return b, nil
	}
	if m == 0 {
		return a, nil
	}
	outer, inner, added, detail := a, b, 1, "Arrays with differing dimensions are not compatible for concatenation."
	switch {
	case n == m:
		added, detail = b.Dims[0], "Arrays with differing element dimensions are not compatible for concatenation."
		inner.Dims, inner.Lower = b.Dims[1:], b.Lower[1:]
	case n == m-1:
		outer, inner = b, a
	case n != m+1:
		return Value{}, incompatible(fmt.Sprintf("Arrays of %d and %d dimensions are not compatible for concatenation.", n, m))
	}
	for i := range inner.Dims {
		if inner.Dims[i] != outer.Dims[i+1] || inner.Lower[i] != outer.Lower[i+1] {
			return Value{}, incompatible(detail)
		}
	}
	out := Value{Dims: append([]int(nil), outer.Dims...), Lower: outer.Lower}
	out.Dims[0] += added
	if _, err := itemCount(out.Dims); err != nil {
		return Value{}, err
	}
	out.Elems = append(append(make([]Elem, 0, len(a.Elems)+len(b.Elems)), a.Elems...), b.Elems...)
	return out, checkBounds(out.Dims, out.Lower)
}

// Add is array_append, or array_prepend, of one element.
func (v Value) Add(e Elem, before bool) (Value, *InputError) {
	if len(v.Dims) > 1 {
		return Value{}, &InputError{Code: "22000", Message: "argument must be empty or one-dimensional array"}
	}
	if len(v.Dims) == 0 {
		return Value{Dims: []int{1}, Lower: []int{1}, Elems: []Elem{e}}, nil
	}
	at := v.Lower[0] + v.Dims[0]
	if before {
		at = v.Lower[0] - 1
	}
	if at > math.MaxInt32 || at < math.MinInt32 {
		return Value{}, &InputError{Code: "22003", Message: "integer out of range"}
	}
	out, err := v.SetElement([]int{at}, e)
	if err == nil {
		out.Lower = v.Lower
	}
	return out, err
}

// Nest is ExecEvalArrayExpr for elements that are arrays themselves.
func Nest(subs []Value) (Value, *InputError) {
	var out Value
	empty := false
	for _, s := range subs {
		if len(s.Dims) == 0 {
			empty = true
			continue
		}
		if out.Dims == nil {
			if len(s.Dims) >= MaxDim {
				return Value{}, &InputError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", len(s.Dims)+1, MaxDim)}
			}
			out.Dims, out.Lower = append([]int{0}, s.Dims...), append([]int{1}, s.Lower...)
		}
		same := len(s.Dims) == len(out.Dims)-1
		for i := 0; same && i < len(s.Dims); i++ {
			same = s.Dims[i] == out.Dims[i+1] && s.Lower[i] == out.Lower[i+1]
		}
		if !same {
			empty = true
			break
		}
		out.Dims[0]++
		out.Elems = append(out.Elems, s.Elems...)
	}
	if empty && out.Dims != nil {
		return Value{}, subscriptError("multidimensional arrays must have array expressions with matching dimensions")
	}
	if _, err := itemCount(out.Dims); err != nil {
		return Value{}, err
	}
	return out, nil
}

// Fill is array_fill with the dimensions dims and the lower bounds lower.
func Fill(e Elem, dims, lower []int) (Value, *InputError) {
	if len(dims) > MaxDim {
		return Value{}, &InputError{Code: "54000", Message: fmt.Sprintf("number of array dimensions (%d) exceeds the maximum allowed (%d)", len(dims), MaxDim)}
	}
	for _, d := range dims {
		if d < 0 {
			return Value{}, tooLarge()
		}
	}
	n, err := itemCount(dims)
	if err == nil {
		err = checkBounds(dims, lower)
	}
	if err != nil || n == 0 || len(dims) == 0 {
		return Value{}, err
	}
	out := Value{Dims: dims, Lower: lower, Elems: make([]Elem, n)}
	for i := range out.Elems {
		out.Elems[i] = e
	}
	return out, nil
}

// DimText is array_dims.
func (v Value) DimText() string {
	var b strings.Builder
	for i, l := range v.Lower {
		fmt.Fprintf(&b, "[%d:%d]", l, l+v.Dims[i]-1)
	}
	return b.String()
}
