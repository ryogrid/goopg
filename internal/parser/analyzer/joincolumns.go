package analyzer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// JoinColumn is an output column of a join: column Col of the item's Rel'th
// relation.
type JoinColumn struct {
	Rel, Col int
	Name     string
}

// JoinColumns lists the output columns of a join, which are what * means, in
// the order of transformFromClauseItem (parse_clause.c): the merged ones, the
// rest of the left side, the rest of the right side. using names the merged
// ones.
func JoinColumns(j parser.JoinExpr, left, right []JoinColumn) (cols []JoinColumn, using []string, err error) {
	using = j.Using
	if j.Natural {
		using = nil
		for _, l := range left {
			if n, _ := findJoinColumn(right, l.Name); n > 0 {
				using = append(using, l.Name)
			}
		}
	}
	for i, name := range using {
		if n, _ := findJoinColumn(cols, name); n > 0 {
			return nil, nil, joinColumnError("42701", "column name %q appears more than once in USING clause", using[i])
		}
		l, err := usingColumn(left, name, "left")
		if err != nil {
			return nil, nil, err
		}
		r, err := usingColumn(right, name, "right")
		if err != nil {
			return nil, nil, err
		}
		if j.WrittenType() == parser.JoinRight { // buildMergedJoinVar
			l = r
		}
		cols = append(cols, l)
	}
	merged := len(cols)
	for _, side := range [][]JoinColumn{left, right} {
		for _, c := range side {
			if n, _ := findJoinColumn(cols[:merged], c.Name); n == 0 {
				cols = append(cols, c)
			}
		}
	}
	return cols, using, nil
}

func findJoinColumn(cols []JoinColumn, name string) (n int, found JoinColumn) {
	for _, c := range cols {
		if strings.EqualFold(c.Name, name) {
			n++
			found = c
		}
	}
	return n, found
}

func usingColumn(cols []JoinColumn, name, side string) (JoinColumn, error) {
	n, c := findJoinColumn(cols, name)
	switch {
	case n == 0:
		return c, joinColumnError("42703", "column %q specified in USING clause does not exist in "+side+" table", name)
	case n > 1:
		return c, joinColumnError("42702", "common column name %q appears more than once in "+side+" table", name)
	}
	return c, nil
}

// joinColumnError has no position, like PostgreSQL's.
func joinColumnError(code, format, name string) error {
	return &AnalyzeError{Code: code, Message: fmt.Sprintf(format, name)}
}

// joinedRels is what the joins of one FROM item make of its relations. It hangs
// on the first of them; nil means all columns in the order of the relations.
type joinedRels struct {
	n    int
	cols []JoinColumn
}

func joinColumnsOf(rels []scopeRel) []JoinColumn {
	if len(rels) > 0 && rels[0].joined != nil {
		return rels[0].joined.cols
	}
	var cols []JoinColumn
	for i, r := range rels {
		for k, c := range r.table.Columns {
			cols = append(cols, JoinColumn{Rel: i, Col: k, Name: c.Name})
		}
	}
	return cols
}

// ShiftJoinColumns are cols as seen from by relations further left.
func ShiftJoinColumns(cols []JoinColumn, by int) []JoinColumn {
	out := make([]JoinColumn, len(cols))
	for i, c := range cols {
		c.Rel += by
		out[i] = c
	}
	return out
}

// joinRels appends the right side of j to rels, whose item starts at first.
func joinRels(j parser.JoinExpr, rels []scopeRel, first int, right []scopeRel) ([]scopeRel, error) {
	left := rels[first:]
	for _, side := range [][]scopeRel{left, right} {
		for _, r := range side {
			if r.table.IsDMLCTE { // its columns are not known here
				right[0].usingHidden = append(right[0].usingHidden, j.Using...)
				return append(rels, right...), nil
			}
		}
	}
	plain := !j.Natural && len(j.Using) == 0
	if plain && left[0].joined == nil && right[0].joined == nil {
		return append(rels, right...), nil
	}
	cols, using, err := JoinColumns(j, joinColumnsOf(left), ShiftJoinColumns(joinColumnsOf(right), len(left)))
	if err != nil {
		return nil, err
	}
	for i := range right {
		right[i].usingHidden = append(append([]string(nil), right[i].usingHidden...), using...)
	}
	right[0].joined = nil
	left[0].joined = &joinedRels{n: len(left) + len(right), cols: cols}
	return append(rels, right...), nil
}
