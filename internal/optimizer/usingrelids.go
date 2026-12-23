package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// usingRelids is what the clause of a JOIN with USING or a NATURAL JOIN means for
// make_outerjoininfo: the relations it reads, and those it is strict for. ok is
// false if a relation's column names are not known.
type usingRelids struct {
	clause, strict RelSet
	ok             bool
}

// sjiColumn is a column name as one side of a join shows it.
type sjiColumn struct {
	rels RelSet
	// merged: COALESCE(l, r) of a FULL join, for which `=` is not strict.
	merged bool
}

// usingRelids is nil for a join with ON. at is the position of the join in item,
// whose first relation is firstRel.
func (sc *sjiScope) usingRelids(item parser.FromExpr, at, firstRel int) *usingRelids {
	j := item.Joins[at]
	if sc == nil || !j.Natural && len(j.Using) == 0 {
		return nil
	}
	out := &usingRelids{}
	left, next, ok := sc.joinColumns(item, at, firstRel)
	if !ok {
		return out
	}
	right, _, ok := sc.rightColumns(j, next)
	if !ok {
		return out
	}
	for _, name := range sharedColumns(j, left, right) {
		for _, side := range []map[string][]sjiColumn{left, right} {
			cols := side[name]
			if len(cols) != 1 {
				return out
			}
			out.clause |= cols[0].rels
			if !cols[0].merged {
				out.strict |= cols[0].rels
			}
		}
	}
	out.ok = true
	return out
}

// sharedColumns are the names that j merges.
func sharedColumns(j parser.JoinExpr, left, right map[string][]sjiColumn) []string {
	var out []string
	if !j.Natural {
		for _, c := range j.Using {
			out = append(out, strings.ToLower(c))
		}
		return out
	}
	for name := range left {
		if len(right[name]) > 0 {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// joinColumns are the columns that the first n joins of item show, and the number
// of the relation after them.
func (sc *sjiScope) joinColumns(item parser.FromExpr, n, firstRel int) (map[string][]sjiColumn, int, bool) {
	cols, ok := sc.leafColumns(firstRel)
	next := firstRel + 1
	for _, j := range item.Joins[:n] {
		if !ok {
			return nil, 0, false
		}
		if j.Type == parser.JoinSemi || j.Type == parser.JoinAnti {
			continue
		}
		var right map[string][]sjiColumn
		if right, next, ok = sc.rightColumns(j, next); !ok {
			return nil, 0, false
		}
		merged := map[string][]sjiColumn{}
		if j.Natural || len(j.Using) > 0 {
			for _, name := range sharedColumns(j, cols, right) {
				l, r := cols[name], right[name]
				if len(l) != 1 || len(r) != 1 {
					return nil, 0, false
				}
				switch j.Type {
				case parser.JoinFull:
					merged[name] = []sjiColumn{{rels: l[0].rels | r[0].rels, merged: true}}
				case parser.JoinRight:
					merged[name] = r
				default:
					merged[name] = l
				}
			}
		}
		for name, r := range right {
			cols[name] = append(slices.Clip(cols[name]), r...)
		}
		for name, c := range merged {
			cols[name] = c
		}
	}
	return cols, next, ok
}

func (sc *sjiScope) rightColumns(j parser.JoinExpr, next int) (map[string][]sjiColumn, int, bool) {
	if inner, ok := j.Right.GroupedJoin(); ok {
		return sc.joinColumns(inner, len(inner.Joins), next)
	}
	cols, ok := sc.leafColumns(next)
	return cols, next + 1, ok
}

func (sc *sjiScope) leafColumns(rel int) (map[string][]sjiColumn, bool) {
	i := slices.IndexFunc(sc.leaves, func(lf sjiLeaf) bool { return lf.leafIdx == rel })
	if i < 0 || rel >= maxSearchRels || sc.leaves[i].table == nil && !sc.leaves[i].colsKnown {
		return nil, false
	}
	lf := sc.leaves[i]
	names := lf.cols
	if !lf.colsKnown {
		for _, c := range lf.table.Columns {
			names = append(names, strings.ToLower(c.Name))
		}
	}
	out := map[string][]sjiColumn{}
	for _, name := range names {
		out[name] = append(out[name], sjiColumn{rels: RelSet(1) << uint(rel)})
	}
	return out, true
}

// groupedFromItems is from with the tables of a join in parentheses without an
// alias in its place: they are relations of the same scope.
func groupedFromItems(from []parser.RangeVar) []parser.RangeVar {
	var out []parser.RangeVar
	for _, rv := range from {
		if _, ok := rv.GroupedJoin(); ok {
			out = append(out, groupedFromItems(rv.Subquery.From)...)
		} else {
			out = append(out, rv)
		}
	}
	return out
}
