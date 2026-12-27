package tsearch

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

// The operators and functions of tsvector (utils/adt/tsvector_op.c).

func (v Vector) dataSize() int {
	n := 0
	for _, l := range v {
		if n += len(l.Word); len(l.Positions) > 0 {
			n = (n+1)&^1 + 2 + 2*len(l.Positions)
		}
	}
	return n
}

// Compare is tsvector_cmp: the order has no meaning but is the one of PostgreSQL.
func (v Vector) Compare(w Vector) int {
	if c := cmp.Or(cmp.Compare(4*len(v)+v.dataSize(), 4*len(w)+w.dataSize()), cmp.Compare(len(v), len(w))); c != 0 {
		return c
	}
	for i := range v {
		a, b := v[i], w[i]
		if (len(a.Positions) > 0) != (len(b.Positions) > 0) {
			return cmp.Compare(len(b.Positions), len(a.Positions))
		}
		if c := cmp.Or(strings.Compare(a.Word, b.Word), cmp.Compare(len(b.Positions), len(a.Positions))); c != 0 {
			return c
		}
		for j, p := range a.Positions {
			q := b.Positions[j]
			if c := cmp.Or(cmp.Compare(q.Pos(), p.Pos()), cmp.Compare(q.Weight(), p.Weight())); c != 0 {
				return c
			}
		}
	}
	return 0
}

// AppendKey appends bytes that sort as Compare does.
func (v Vector) AppendKey(buf []byte) []byte {
	buf = binary.BigEndian.AppendUint32(buf, uint32(4*len(v)+v.dataSize()))
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(v)))
	for _, l := range v {
		if len(l.Positions) > 0 {
			buf = append(buf, 0)
		} else {
			buf = append(buf, 1)
		}
		buf = append(append(buf, l.Word...), 0)
		buf = binary.BigEndian.AppendUint16(buf, ^uint16(len(l.Positions)))
		for _, p := range l.Positions {
			buf = append(binary.BigEndian.AppendUint16(buf, ^uint16(p.Pos())), ^byte(p.Weight()))
		}
	}
	return buf
}

// Strip removes the positions.
func (v Vector) Strip() Vector {
	out := make(Vector, len(v))
	for i, l := range v {
		out[i].Word = l.Word
	}
	return out
}

// parseWeight reads the letter of a weight.
func parseWeight(c byte) (int, bool) {
	w := strings.IndexByte("DCBA", c&^0x20)
	return w, w >= 0 && c >= 'A'
}

// SetWeight gives all positions a weight; words that are not in only keep theirs, unless
// it is nil.
func (v Vector) SetWeight(weight byte, only []string) (Vector, error) {
	w, ok := parseWeight(weight)
	if !ok {
		if only != nil {
			return nil, &Error{Code: "XX000", Message: fmt.Sprintf("unrecognized weight: %c", weight)}
		}
		return nil, &Error{Code: "XX000", Message: fmt.Sprintf("unrecognized weight: %d", int8(weight))}
	}
	out := slices.Clone(v)
	for i, l := range out {
		if only != nil && !slices.Contains(only, l.Word) {
			continue
		}
		at := slices.Clone(l.Positions)
		for j := range at {
			at[j] = at[j].withWeight(w)
		}
		out[i].Positions = at
	}
	return out, nil
}

// Delete removes words.
func (v Vector) Delete(words []string) Vector {
	return slices.DeleteFunc(slices.Clone(v), func(l Lexeme) bool { return slices.Contains(words, l.Word) })
}

// Filter keeps the positions with one of the weights and the words that have any.
func (v Vector) Filter(weights []byte) (Vector, error) {
	mask := 0
	for _, c := range weights {
		w, ok := parseWeight(c)
		if !ok {
			return nil, &Error{Code: "22023", Message: fmt.Sprintf("unrecognized weight: \"%c\"", c)}
		}
		mask |= 1 << w
	}
	var out Vector
	for _, l := range v {
		var at []Position
		for _, p := range l.Positions {
			if mask&(1<<p.Weight()) != 0 {
				at = append(at, p)
			}
		}
		if len(at) > 0 {
			out = append(out, Lexeme{l.Word, at})
		}
	}
	return out, nil
}

// Concat is ||: the positions of w follow those of v.
func (v Vector) Concat(w Vector) (Vector, error) {
	last := 0
	for _, l := range v {
		for _, p := range l.Positions {
			last = max(last, p.Pos())
		}
	}
	add := func(at, from []Position) []Position {
		at = slices.Clip(at)
		for _, p := range from {
			if n := len(at); n >= maxPositions || n > 0 && at[n-1].Pos() == maxPos-1 {
				break
			}
			at = append(at, Position(min(p.Pos()+last, maxPos-1)).withWeight(p.Weight()))
		}
		return at
	}
	var out Vector
	for len(v) > 0 || len(w) > 0 {
		c := 0
		switch {
		case len(w) == 0:
			c = -1
		case len(v) == 0:
			c = 1
		default:
			c = strings.Compare(v[0].Word, w[0].Word)
		}
		switch {
		case c < 0:
			out, v = append(out, v[0]), v[1:]
		case c > 0:
			out, w = append(out, Lexeme{w[0].Word, add(nil, w[0].Positions)}), w[1:]
		default:
			out = append(out, Lexeme{v[0].Word, add(v[0].Positions, w[0].Positions)})
			v, w = v[1:], w[1:]
		}
	}
	return out, out.checkSize()
}

// VectorOf is array_to_tsvector.
func VectorOf(words []string) (Vector, error) {
	in := make([]Lexeme, len(words))
	for i, w := range words {
		if w == "" {
			return nil, &Error{Code: "2200F", Message: "lexeme array may not contain empty strings"}
		}
		in[i].Word = w
	}
	return newVector(in), nil
}

// Send is tsvectorsend.
func (v Vector) Send() []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(v)))
	for _, l := range v {
		b = append(append(b, l.Word...), 0)
		b = binary.BigEndian.AppendUint16(b, uint16(len(l.Positions)))
		for _, p := range l.Positions {
			b = binary.BigEndian.AppendUint16(b, uint16(p))
		}
	}
	return b
}

// ReceiveVector is tsvectorrecv.
func ReceiveVector(b []byte) (Vector, error) {
	short := &Error{Code: "08P01", Message: "insufficient data left in message"}
	bad := func(m string) error { return &Error{Code: "XX000", Message: m} }
	if len(b) < 4 {
		return nil, short
	}
	n := int32(binary.BigEndian.Uint32(b))
	if b = b[4:]; n < 0 || n > 0x3fffffff/4 {
		return nil, bad("invalid size of tsvector")
	}
	var v Vector
	for size := 0; n > 0; n-- {
		end := slices.Index(b, 0)
		if end < 0 {
			return nil, &Error{Code: "08P01", Message: "invalid string in message"}
		}
		l := Lexeme{Word: string(b[:end])}
		if b = b[end+1:]; len(b) < 2 {
			return nil, short
		}
		count := int(binary.BigEndian.Uint16(b))
		b = b[2:]
		switch {
		case end > maxWordLen:
			return nil, bad("invalid tsvector: lexeme too long")
		case size > maxVectorLen:
			return nil, bad("invalid tsvector: maximum total lexeme length exceeded")
		case count > maxPositions:
			return nil, bad("unexpected number of tsvector positions")
		case len(b) < 2*count:
			return nil, short
		}
		size += end
		if count > 0 {
			size = (size+1)&^1 + 2 + 2*count
		}
		for ; count > 0; count-- {
			p := Position(binary.BigEndian.Uint16(b))
			b = b[2:]
			if at := l.Positions; len(at) > 0 && p.Pos() <= at[len(at)-1].Pos() {
				return nil, bad("position information is misordered")
			}
			l.Positions = append(l.Positions, p)
		}
		v = append(v, l)
	}
	if len(b) > 0 {
		return nil, &Error{Code: "22P03", Message: "incorrect binary data format"}
	}
	slices.SortStableFunc(v, func(a, b Lexeme) int { return strings.Compare(a.Word, b.Word) })
	return v, nil
}
