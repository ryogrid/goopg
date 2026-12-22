package postgresfdw

import (
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/contrib/postgresfdw/rexpr"
)

// System columns (sysattr.h).
const (
	ctidAttNo     = -1
	tableOidAttNo = -6
)

// RelKind says which of RelInfo's fields apply.
type RelKind uint8

const (
	BaseRel RelKind = iota
	JoinRel
	UpperRel
)

// JoinType is nodes.h's, reduced to the types postgres_fdw pushes down.
type JoinType uint8

const (
	JoinInner JoinType = iota
	JoinLeft
	JoinRight
	JoinFull
	JoinSemi
)

// AttrSet is a set of attribute numbers: 0 is the whole row, negative numbers
// are system columns.
type AttrSet map[int]bool

// RelInfo describes a foreign relation to the deparser. It holds what
// PgFdwRelationInfo and RelOptInfo hold there, as plain data.
type RelInfo struct {
	Kind   RelKind
	Server *ServerInfo

	// Base relations.
	RTIndex   int
	Table     *catalog.Table
	AttrsUsed AttrSet // columns to fetch

	// RemoteConds are the conditions sent to the server; for an upper relation
	// the HAVING conditions. LocalConds are evaluated here.
	RemoteConds []rexpr.Node
	LocalConds  []rexpr.Node
	// Target is reltarget->exprs: what the relation has to produce.
	Target []rexpr.Node

	// Joins. JoinClauses holds only the ON conditions of an outer join, or the
	// conditions of an inner or semi join that stay with it.
	Outer, Inner      *RelInfo
	JoinType          JoinType
	JoinClauses       []rexpr.Node
	MakeOuterSubquery bool
	MakeInnerSubquery bool
	LowerSubqueryRels []int // range-table indexes inside sub-queries
	RelationIndex     int   // N of the sub-query alias sN

	// Upper relations; the scanned relation is Outer.
	GroupedTlist []rexpr.TargetEntry
	GroupClause  []rexpr.SortGroupClause

	// LIMIT and OFFSET of the query, used when a limit is sent; nil when
	// absent.
	LimitCount, LimitOffset rexpr.Node

	// Locking. ResultRels lists the targets of an UPDATE or DELETE, RowMarks
	// the strength of the FOR UPDATE/SHARE marks.
	ResultRels []int
	RowMarks   map[int]LockStrength
}

// LockStrength is lockoptions.h's LockClauseStrength.
type LockStrength uint8

const (
	LockNone LockStrength = iota
	LockForKeyShare
	LockForShare
	LockForNoKeyUpdate
	LockForUpdate
)

// Relids returns the range-table indexes of the base relations, ascending.
func (r *RelInfo) Relids() []int {
	if r == nil {
		return nil
	}
	if r.Kind == BaseRel {
		return []int{r.RTIndex}
	}
	ids := append(r.Outer.Relids(), r.Inner.Relids()...)
	slices.Sort(ids)
	return ids
}

func (r *RelInfo) member(rtindex int) bool { return slices.Contains(r.Relids(), rtindex) }

// scanRel is the relation in the FROM clause.
func (r *RelInfo) scanRel() *RelInfo {
	if r.Kind == UpperRel {
		return r.Outer
	}
	return r
}

// base finds a base relation by range-table index.
func (r *RelInfo) base(rtindex int) *RelInfo {
	if r == nil || r.Kind == BaseRel && r.RTIndex != rtindex {
		return nil
	}
	if r.Kind == BaseRel {
		return r
	}
	if b := r.Outer.base(rtindex); b != nil {
		return b
	}
	return r.Inner.base(rtindex)
}

// PullVarattnos adds the attributes of relation rtindex that n refers to
// (pull_varattnos).
func PullVarattnos(attrs AttrSet, n rexpr.Node, rtindex int) {
	rexpr.Walk(n, func(c rexpr.Node) bool {
		if v, ok := c.(*rexpr.Var); ok && v.RTIndex == rtindex {
			attrs[v.AttNo] = true
		}
		return true
	})
}

// BuildTlistToDeparse is build_tlist_to_deparse: the output columns of a join
// or upper relation's remote query.
func BuildTlistToDeparse(rel *RelInfo) []rexpr.TargetEntry {
	if rel.Kind == UpperRel {
		return rel.GroupedTlist
	}
	var out []rexpr.TargetEntry
	for _, n := range slices.Concat(rel.Target, rel.LocalConds) {
		rexpr.Walk(n, func(c rexpr.Node) bool {
			v, ok := c.(*rexpr.Var)
			if ok && !slices.ContainsFunc(out, func(t rexpr.TargetEntry) bool { return rexpr.Equal(t.Expr, v) }) {
				out = append(out, rexpr.TargetEntry{Expr: v})
			}
			return true
		})
	}
	return out
}
