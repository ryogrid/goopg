package executor

import (
	"strconv"
	"strings"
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

// parseMDArrayText parses an array literal of any dimensionality, with an
// optional `[lo:hi][lo:hi]=` bounds decoration (array_out writes one when a
// lower bound is not 1). ok is false for text that is not a well-formed,
// rectangular array literal.
func parseMDArrayText(s string, delim byte) (mdArray, bool) {
	s = strings.TrimSpace(s)
	var decl [][2]int
	if strings.HasPrefix(s, "[") {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return mdArray{}, false
		}
		spec := s[:eq]
		s = strings.TrimSpace(s[eq+1:])
		for len(spec) > 0 {
			if spec[0] != '[' {
				return mdArray{}, false
			}
			end := strings.IndexByte(spec, ']')
			if end < 0 {
				return mdArray{}, false
			}
			lo, hi, found := strings.Cut(spec[1:end], ":")
			if !found {
				return mdArray{}, false
			}
			l, err1 := strconv.Atoi(strings.TrimSpace(lo))
			h, err2 := strconv.Atoi(strings.TrimSpace(hi))
			if err1 != nil || err2 != nil {
				return mdArray{}, false
			}
			decl = append(decl, [2]int{l, h})
			spec = spec[end+1:]
		}
	}
	if !strings.HasPrefix(s, "{") {
		return mdArray{}, false
	}
	p := mdParser{s: s, delim: delim}
	var dims []int
	if !p.parseLevel(0, &dims) || strings.TrimSpace(p.s[p.i:]) != "" {
		return mdArray{}, false
	}
	if len(p.elems) == 0 {
		return mdArray{}, true // '{}': zero dimensions
	}
	lbounds := make([]int, len(dims))
	for k := range lbounds {
		lbounds[k] = 1
	}
	if decl != nil {
		if len(decl) != len(dims) {
			return mdArray{}, false
		}
		for k, d := range decl {
			if d[1]-d[0]+1 != dims[k] {
				return mdArray{}, false
			}
			lbounds[k] = d[0]
		}
	}
	return mdArray{dims: dims, lbounds: lbounds, elems: p.elems}, true
}

type mdParser struct {
	s     string
	i     int
	delim byte
	elems []textArrayElem
	// leafDepth is 1 + the depth of the element levels, 0 until one is seen.
	leafDepth int
}

func (p *mdParser) skipSpace() {
	for p.i < len(p.s) && (p.s[p.i] == ' ' || p.s[p.i] == '\t' || p.s[p.i] == '\n' || p.s[p.i] == '\r') {
		p.i++
	}
}

// parseLevel reads one brace-enclosed level at depth, recording (or
// checking, for a later sibling) the element count of that dimension.
func (p *mdParser) parseLevel(depth int, dims *[]int) bool {
	p.skipSpace()
	if p.i >= len(p.s) || p.s[p.i] != '{' {
		return false
	}
	p.i++
	count := 0
	nested := -1 // unknown until the first item: does this level hold sub-arrays?
	p.skipSpace()
	if p.i < len(p.s) && p.s[p.i] == '}' {
		p.i++
		return depth == 0 && len(*dims) == 0
	}
	for {
		p.skipSpace()
		if p.i >= len(p.s) {
			return false
		}
		isSub := p.s[p.i] == '{'
		if nested == -1 {
			if isSub {
				nested = 1
			} else {
				nested = 0
			}
		} else if (nested == 1) != isSub {
			return false
		}
		if isSub {
			if !p.parseLevel(depth+1, dims) {
				return false
			}
		} else if !p.parseElem() {
			return false
		}
		count++
		p.skipSpace()
		if p.i >= len(p.s) {
			return false
		}
		if p.s[p.i] == '}' {
			p.i++
			break
		}
		if p.s[p.i] != p.delim && p.s[p.i] != ',' {
			return false
		}
		p.i++
	}
	for len(*dims) <= depth {
		*dims = append(*dims, -1)
	}
	if (*dims)[depth] == -1 {
		(*dims)[depth] = count
	} else if (*dims)[depth] != count {
		return false // not rectangular
	}
	if nested == 0 {
		// Every element level must sit at the same depth (array_in's
		// "multidimensional arrays must have sub-arrays with matching
		// dimensions").
		if p.leafDepth == 0 {
			p.leafDepth = depth + 1
		} else if p.leafDepth != depth+1 {
			return false
		}
	}
	return true
}

func (p *mdParser) parseElem() bool {
	if p.s[p.i] == '"' {
		p.i++
		var sb strings.Builder
		for {
			if p.i >= len(p.s) {
				return false
			}
			c := p.s[p.i]
			if c == '"' {
				p.i++
				break
			}
			if c == '\\' && p.i+1 < len(p.s) {
				sb.WriteByte(p.s[p.i+1])
				p.i += 2
				continue
			}
			sb.WriteByte(c)
			p.i++
		}
		p.elems = append(p.elems, textArrayElem{Text: sb.String(), Quoted: true})
		return true
	}
	start := p.i
	for p.i < len(p.s) && p.s[p.i] != p.delim && p.s[p.i] != ',' && p.s[p.i] != '}' && p.s[p.i] != '{' {
		p.i++
	}
	text := strings.TrimRight(p.s[start:p.i], " \t\r\n")
	if text == "" {
		return false
	}
	p.elems = append(p.elems, textArrayElem{Text: text})
	return true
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
		return strings.Contains(s, "]={") || strings.Contains(s, "]= {")
	}
	if !strings.HasPrefix(s, "{") {
		return false
	}
	return strings.HasPrefix(strings.TrimLeft(s[1:], " \t\r\n"), "{")
}
