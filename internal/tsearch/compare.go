package tsearch

import (
	"cmp"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"strings"
)

func (q *Query) words(out []string) []string {
	if q == nil {
		return out
	}
	if q.Op == opValue {
		return append(out, q.Word)
	}
	return q.Right.words(q.Left.words(out))
}

// size is VARSIZE of a tsquery, without what depends on the number of nodes only.
func (q *Query) size() int {
	n := 0
	for _, w := range q.words(nil) {
		n += len(w) + 1
	}
	return n
}

// legacyCRC is COMP_LEGACY_CRC32.
func legacyCRC(s string) int32 {
	crc := ^uint32(0)
	for i := 0; i < len(s); i++ {
		crc = crc32.IEEETable[byte(crc>>24)^s[i]] ^ crc<<8
	}
	return int32(^crc)
}

// Compare is CompareTSQ.
func (q *Query) Compare(r *Query) int {
	if c := cmp.Or(cmp.Compare(q.Nodes(), r.Nodes()), cmp.Compare(q.size(), r.size())); c != 0 || q == nil {
		return c
	}
	return q.compareNode(r)
}

// compareNode is QTNodeCompare.
func (q *Query) compareNode(r *Query) int {
	if (q.Op == opValue) != (r.Op == opValue) {
		if q.Op == opValue {
			return 1
		}
		return -1
	}
	if q.Op == opValue {
		return cmp.Or(cmp.Compare(legacyCRC(r.Word), legacyCRC(q.Word)), strings.Compare(q.Word, r.Word))
	}
	if q.Op != r.Op {
		return cmp.Compare(r.Op, q.Op)
	}
	// The right operand comes first in a tsquery.
	c := q.Right.compareNode(r.Right)
	if c == 0 && q.Op != OpNot {
		c = q.Left.compareNode(r.Left)
	}
	return cmp.Or(c, cmp.Compare(r.Distance, q.Distance))
}

// AppendKey appends bytes that sort as Compare does.
func (q *Query) AppendKey(buf []byte) []byte {
	buf = binary.BigEndian.AppendUint32(buf, uint32(q.Nodes()))
	buf = binary.BigEndian.AppendUint32(buf, uint32(q.size()))
	return q.appendNodeKey(buf)
}

func (q *Query) appendNodeKey(buf []byte) []byte {
	switch {
	case q == nil:
		return buf
	case q.Op == opValue:
		buf = binary.BigEndian.AppendUint32(append(buf, 255), ^(uint32(legacyCRC(q.Word)) ^ 1<<31))
		return append(append(buf, q.Word...), 0)
	}
	buf = q.Right.appendNodeKey(append(buf, 254-byte(q.Op)))
	if q.Op != OpNot {
		buf = q.Left.appendNodeKey(buf)
	}
	return binary.BigEndian.AppendUint16(buf, ^uint16(q.Distance))
}

// Contains is tsq_mcontains: every word of r is in q.
func (q *Query) Contains(r *Query) bool {
	words := q.words(nil)
	return !slices.ContainsFunc(r.words(nil), func(w string) bool { return !slices.Contains(words, w) })
}

// DefaultMatchSelectivity is DEFAULT_TS_MATCH_SEL.
const DefaultMatchSelectivity = 0.005

// Selectivity is tsquery_opr_selec for a column without statistics.
func (q *Query) Selectivity() float64 {
	if q == nil {
		return 0 // no rows match an empty query
	}
	s := 0.0
	switch q.Op {
	case opValue:
		if s = DefaultMatchSelectivity; q.Prefix {
			s *= 4
		}
	case OpNot:
		s = 1 - q.Right.Selectivity()
	case OpOr:
		a, b := q.Right.Selectivity(), q.Left.Selectivity()
		s = a + b - a*b
	default:
		s = q.Right.Selectivity() * q.Left.Selectivity()
	}
	return min(max(s, 0), 1)
}
