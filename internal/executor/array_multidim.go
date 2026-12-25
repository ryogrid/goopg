package executor

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/utils/adt/array"
)

// M0149-0001h1a78e — element fetch from a multidimensional array.
//
// goopg keeps an array value as its text form. The one-dimensional parser
// (parseTextArrayElemsDelim) splits only the top level, so `a[2][1]` over
// '{{1,2},{3,4}}' subscripted the text "{3" and returned a fragment of it.
// PG's SubscriptingRef carries every subscript of `a[i][j]` and
// array_get_element (arrayfuncs.c) reads the element at that position in an
// ndim-dimensional array: when the number of subscripts differs from the
// array's dimensionality, or any subscript falls outside its dimension's
// [lbound, lbound+dim-1] range, the result is NULL.

// mdArray is an array literal parsed with its shape: dims[k] elements along
// dimension k, the first numbered lbounds[k], elements in row-major order.
type mdArray struct {
	dims    []int
	lbounds []int
	elems   []textArrayElem
}

// parseMDArrayText is readArray for a value that is known to be an array; ok is
// false for any other text.
func parseMDArrayText(s string, delim byte) (mdArray, bool) {
	a, err := readArray(s, delim)
	return a, err == nil
}

const maxArraySize = 134217727 // MaxArraySize

// readArray is array_in up to the input of the elements. Element texts are without
// quotes and escapes, and isNull tells the NULL token from a text.
func readArray(orig string, delim byte) (mdArray, error) {
	p := arrayReader{s: orig, delim: delim}
	a, err := p.read()
	if err != nil {
		return mdArray{}, err
	}
	return a, nil
}

type arrayReader struct {
	s     string // the whole literal
	i     int
	delim byte
}

func (p *arrayReader) malformed(detail string) *ExecError {
	return &ExecError{Code: "22P02", Message: "malformed array literal: \"" + p.s + "\"", Detail: detail}
}

func tooManyDimensions() *ExecError {
	return &ExecError{Code: "54000", Message: fmt.Sprintf("number of array dimensions exceeds the maximum allowed (%d)", array.MaxDim)}
}

func arrayTooLarge() *ExecError {
	return &ExecError{Code: "54000", Message: fmt.Sprintf("array size exceeds the maximum allowed (%d)", maxArraySize)}
}

func (p *arrayReader) peek() byte { // 0 at the end
	if p.i < len(p.s) {
		return p.s[p.i]
	}
	return 0
}

func isScannerSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func (p *arrayReader) skipSpace() {
	for p.i < len(p.s) && isScannerSpace(p.s[p.i]) {
		p.i++
	}
}

func (p *arrayReader) read() (mdArray, *ExecError) {
	dims, lbounds, err := p.dimensions()
	if err != nil {
		return mdArray{}, err
	}
	if len(dims) == 0 {
		if p.peek() != '{' {
			return mdArray{}, p.malformed(`Array value must start with "{" or dimension information.`)
		}
	} else {
		if p.peek() != '=' {
			return mdArray{}, p.malformed(`Missing "=" after array dimensions.`)
		}
		p.i++
		p.skipSpace()
		if p.peek() != '{' {
			return mdArray{}, p.malformed(`Array contents must start with "{".`)
		}
	}
	a, err := p.contents(dims)
	if err != nil {
		return mdArray{}, err
	}
	if p.skipSpace(); p.i < len(p.s) {
		return mdArray{}, p.malformed("Junk after closing right brace.")
	}
	if len(a.elems) == 0 {
		return mdArray{}, nil
	}
	if a.lbounds = lbounds; lbounds == nil {
		a.lbounds = make([]int, len(a.dims))
		for k := range a.lbounds {
			a.lbounds[k] = 1
		}
	}
	return a, checkArrayBounds(a.dims, a.lbounds)
}

// checkArrayBounds is ArrayGetNItems and ArrayCheckBounds.
func checkArrayBounds(dims, lbounds []int) *ExecError {
	n := 1
	for k, d := range dims {
		if n *= d; d < 0 || n > maxArraySize {
			return arrayTooLarge()
		}
		if lbounds[k]+d > math.MaxInt32 {
			return &ExecError{Code: "54000", Message: fmt.Sprintf("array lower bound is too large: %d", lbounds[k])}
		}
	}
	return nil
}

// dimensions is ReadArrayDimensions.
func (p *arrayReader) dimensions() (dims, lbounds []int, err *ExecError) {
	for {
		p.skipSpace()
		if p.peek() != '[' {
			return dims, lbounds, nil
		}
		p.i++
		if len(dims) >= array.MaxDim {
			return nil, nil, tooManyDimensions()
		}
		ub, digits, err := p.dimensionInt()
		if err != nil {
			return nil, nil, err
		}
		if !digits {
			return nil, nil, p.malformed(`"[" must introduce explicitly-specified array dimensions.`)
		}
		lb := 1
		if p.peek() == ':' {
			p.i++
			lb = ub
			if ub, digits, err = p.dimensionInt(); err != nil {
				return nil, nil, err
			}
			if !digits {
				return nil, nil, p.malformed("Missing array dimension value.")
			}
		}
		if p.peek() != ']' {
			return nil, nil, p.malformed(`Missing "]" after array dimensions.`)
		}
		p.i++
		switch {
		case ub < lb:
			return nil, nil, &ExecError{Code: "2202E", Message: "upper bound cannot be less than lower bound"}
		case ub == math.MaxInt32:
			return nil, nil, &ExecError{Code: "54000", Message: fmt.Sprintf("array upper bound is too large: %d", ub)}
		case ub-lb+1 > math.MaxInt32:
			return nil, nil, arrayTooLarge()
		}
		dims, lbounds = append(dims, ub-lb+1), append(lbounds, lb)
	}
}

// dimensionInt is ReadDimensionInt; digits is false if there is no number.
func (p *arrayReader) dimensionInt() (n int, digits bool, err *ExecError) {
	from := p.i
	if c := p.peek(); c == '-' || c == '+' {
		p.i++
	}
	first := p.i
	for c := p.peek(); c >= '0' && c <= '9'; c = p.peek() {
		p.i++
	}
	if p.i == first {
		p.i = from
		return 0, false, nil
	}
	v, perr := strconv.ParseInt(p.s[from:p.i], 10, 32)
	if perr != nil {
		return 0, false, &ExecError{Code: "54000", Message: "array bound is out of integer range"}
	}
	return int(v), true, nil
}

// contents is ReadArrayStr from the first brace on. dims are the dimensions the
// literal gives, or none.
func (p *arrayReader) contents(dims []int) (mdArray, *ExecError) {
	specified := len(dims) > 0
	ndim, frozen := len(dims), specified
	var dim, nelems [array.MaxDim]int
	for k := range dim {
		if dim[k] = -1; k < ndim {
			dim[k] = dims[k]
		}
	}
	wrongDimensions := func() (mdArray, *ExecError) {
		if specified {
			return mdArray{}, p.malformed("Specified array dimensions do not match array contents.")
		}
		return mdArray{}, p.malformed("Multidimensional arrays must have sub-arrays with matching dimensions.")
	}
	unexpected := func(c byte) (mdArray, *ExecError) {
		return mdArray{}, p.malformed(`Unexpected "` + string(c) + `" character.`)
	}
	var elems []textArrayElem
	level, expectDelim := 0, false
	for {
		p.skipSpace()
		c := p.peek()
		switch {
		case p.i >= len(p.s):
			return mdArray{}, p.malformed("Unexpected end of input.")
		case c == '{':
			p.i++
			if expectDelim {
				return unexpected('{')
			}
			if level >= array.MaxDim {
				return mdArray{}, tooManyDimensions()
			}
			nelems[level] = 0
			if level++; level > ndim {
				if frozen {
					return wrongDimensions()
				}
				ndim = level
			}
		case c == '}':
			p.i++
			if nelems[level-1] > 0 && !expectDelim {
				return unexpected('}')
			}
			level--
			if level > 0 {
				nelems[level-1]++
			}
			if dim[level] < 0 {
				dim[level] = nelems[level]
			} else if nelems[level] != dim[level] {
				return wrongDimensions()
			}
			expectDelim = true
			if level == 0 {
				return mdArray{dims: append([]int(nil), dim[:ndim]...), elems: elems}, nil
			}
		case c == p.delim, c == ',' && expectDelim && len(elems) > 0 && elems[len(elems)-1].Quoted:
			// goopg's own texts have a comma after a quoted element of any type.
			p.i++
			if !expectDelim {
				return unexpected(p.delim)
			}
			expectDelim = false
		default:
			e, err := p.element()
			if err != nil {
				return mdArray{}, err
			}
			if expectDelim {
				return mdArray{}, p.malformed("Unexpected array element.")
			}
			if len(elems) >= maxArraySize {
				return mdArray{}, arrayTooLarge()
			}
			elems = append(elems, e)
			if frozen = true; level != ndim {
				return wrongDimensions()
			}
			nelems[level-1]++
			expectDelim = true
		}
	}
}

// element is the part of ReadArrayToken that reads an element.
func (p *arrayReader) element() (textArrayElem, *ExecError) {
	var b []byte // the text, once it is not a part of the literal
	if p.s[p.i] == '"' {
		p.i++
		from := p.i
		for ; p.i < len(p.s) && p.s[p.i] != '"'; p.i++ {
			if p.s[p.i] != '\\' {
				if b != nil {
					b = append(b, p.s[p.i])
				}
				continue
			}
			if b == nil {
				b = append(make([]byte, 0, p.i-from+16), p.s[from:p.i]...)
			}
			if p.i++; p.i < len(p.s) {
				b = append(b, p.s[p.i])
			}
		}
		text := string(b)
		if b == nil && p.i <= len(p.s) {
			text = p.s[from:p.i]
		}
		p.i++
		p.skipSpace()
		switch c := p.peek(); {
		case p.i >= len(p.s):
			return textArrayElem{}, p.malformed("Unexpected end of input.")
		case c != p.delim && c != ',' && c != '}' && c != '{':
			return textArrayElem{}, p.malformed("Incorrectly quoted array element.")
		}
		return textArrayElem{Text: text, Quoted: true}, nil
	}
	from, end := p.i, p.i // end is behind the last byte that is not a space
	for ; p.i < len(p.s); p.i++ {
		c := p.s[p.i]
		switch {
		case c == p.delim || c == '}':
			if b != nil {
				return textArrayElem{Text: string(b[:end]), Quoted: true}, nil
			}
			return textArrayElem{Text: p.s[from:end]}, nil
		case c == '{':
			return textArrayElem{}, p.malformed(`Unexpected "{" character.`)
		case c == '"':
			return textArrayElem{}, p.malformed("Incorrectly quoted array element.")
		case c == '\\':
			if b == nil {
				b = append(make([]byte, 0, p.i-from+16), p.s[from:p.i]...)
			}
			if p.i++; p.i < len(p.s) {
				b = append(b, p.s[p.i])
			}
			end = len(b)
		case b != nil:
			if b = append(b, c); !isScannerSpace(c) {
				end = len(b)
			}
		case !isScannerSpace(c):
			end = p.i + 1
		}
	}
	return textArrayElem{}, p.malformed("Unexpected end of input.")
}

// isNull says that the element is the NULL token.
func (e textArrayElem) isNull() bool {
	return !e.Quoted && len(e.Text) == 4 && strings.EqualFold(e.Text, "NULL")
}

// mapElems writes the array with the text f gives for each element that is not
// NULL. A NULL from f is false.
func (a mdArray) mapElems(delim byte, f func(e textArrayElem) (string, bool, error)) (string, error) {
	out, err := array.AppendShaped(nil, a.dims, a.lbounds, delim, func(dst []byte, i int) ([]byte, error) {
		if a.elems[i].isNull() {
			return append(dst, "NULL"...), nil
		}
		text, ok, err := f(a.elems[i])
		if err != nil {
			return dst, err
		}
		if !ok {
			return append(dst, "NULL"...), nil
		}
		return append(dst, array.QuoteTextElemDelim(text, delim)...), nil
	})
	return string(out), err
}

// slice is array_get_slice: the elements between the bounds of the first
// len(lower) dimensions, all of the others. A nil bound is that of the array.
func (a mdArray) slice(lower, upper []*int64) mdArray {
	if len(a.dims) < len(lower) || len(a.dims) == 0 {
		return mdArray{}
	}
	from, out := make([]int, len(a.dims)), mdArray{}
	for k, d := range a.dims {
		lo, hi := int64(a.lbounds[k]), int64(a.lbounds[k]+d-1)
		if k < len(lower) {
			if lower[k] != nil {
				lo = max(lo, *lower[k])
			}
			if upper[k] != nil {
				hi = min(hi, *upper[k])
			}
		}
		if lo > hi {
			return mdArray{}
		}
		from[k] = int(lo) - a.lbounds[k]
		out.dims, out.lbounds = append(out.dims, int(hi-lo+1)), append(out.lbounds, 1)
	}
	var walk func(k, off int)
	walk = func(k, off int) {
		if k == len(a.dims) {
			out.elems = append(out.elems, a.elems[off])
			return
		}
		for i := range out.dims[k] {
			walk(k+1, off*a.dims[k]+from[k]+i)
		}
	}
	walk(0, 0)
	return out
}

// text writes the array as it is.
func (a mdArray) text(delim byte) string {
	s, _ := a.mapElems(delim, func(e textArrayElem) (string, bool, error) { return e.Text, true, nil })
	return s
}

// element is array_get_element: the element at subs (one subscript per
// dimension), or ok=false when the subscript count differs from the array's
// dimensionality or a subscript is out of its dimension's range — PG's NULL.
func (a mdArray) element(subs []int64) (textArrayElem, bool) {
	if len(subs) != len(a.dims) || len(a.dims) == 0 {
		return textArrayElem{}, false
	}
	off := 0
	for k, s := range subs {
		i := s - int64(a.lbounds[k])
		if i < 0 || i >= int64(a.dims[k]) {
			return textArrayElem{}, false
		}
		off = off*a.dims[k] + int(i)
	}
	return a.elems[off], true
}

// arrayTextIsMultiDim reports an array literal that needs parseMDArrayText:
// a bounds decoration (`[0:1]={...}`) or a nested first element.
func arrayTextIsMultiDim(s string) bool {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") {
		return isArrayInput(s)
	}
	if !strings.HasPrefix(s, "{") {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(s[1:], " \t\r\n"), "{")
}

// isArrayInput says that a text starts as an array does, with a brace or with bounds.
func isArrayInput(s string) bool {
	s = strings.TrimLeft(s, " \t\r\n\v\f")
	if strings.HasPrefix(s, "[") {
		eq := strings.IndexByte(s, '=')
		return eq > 0 && strings.HasSuffix(strings.TrimRight(s[:eq], " "), "]") && strings.HasPrefix(strings.TrimLeft(s[eq+1:], " \t\r\n"), "{")
	}
	return strings.HasPrefix(s, "{")
}
