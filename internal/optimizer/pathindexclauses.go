package optimizer

// M0127-P5.5-b — `IndexPath.indexclauses`: the quals pushed INTO an index probe,
// carried on the path in INDEX-COLUMN order.
//
// PG oracle: `IndexClause` and the `indexclauses` field of `IndexPath`
// (postgres/src/include/nodes/pathnodes.h:1815-1818, :1846, :1865-1875),
// `build_index_paths`' accumulation loop (indxpath.c:1029-1076),
// `create_indexscan_plan` (createplan.c:3006) with `fix_indexqual_references`
// (createplan.c:5121) and `is_redundant_with_indexclauses` (createplan.c:3075).
// Design: leftdeep-joins 03 §10, 04 §1.1.
//
// This completes the index carrier P5.5-a opened. That slice landed the two
// facts a chosen index path must name — WHICH index and in WHICH direction —
// and ledgered the third as the larger question: a parameterised index path is
// built from `bound []paramIndexClause` (the clauses
// `pickIndexCoveringLeadingPrefix` accepted) and then DISCARDS them once
// the cost and rows are computed. PG keeps them, and `createPlan` needs them
// for two separate jobs:
//
//   - `fix_indexqual_references` reads the list to build the scan's keys, in
//     order, one per index column. goopg's analogue is `IndexScan.Keys[i]`.
//   - `is_redundant_with_indexclauses` reads it to REMOVE those same clauses
//     from the node's filter quals. A clause pushed into the probe that is also
//     evaluated above it is not wrong, but a clause pushed into the probe whose
//     `restrictInfo` identity was lost cannot be removed at all — so the
//     carrier must hold the `*restrictInfo`, not just the probe value.
//
// **The order fidelity point is the whole reason this is not a two-line copy.**
// PG's `indexclauses` list is in index-column order: `build_index_paths`' outer
// loop runs over `indexcol`, inner loop over that column's matched clauses, so
// "the resulting list of clauses is ordered by index column number ... (This
// order is depended on by btree and possibly other places)" (indxpath.c:1042).
// goopg's `bound` is in the search's CANDIDATE order — whichever order the
// query's clause list happened to present them — and goopg's executor binds
// `Keys[i]` to `Index.Columns[i]` POSITIONALLY (plan.go:665). Carrying `bound`
// verbatim would therefore bind the wrong value to the wrong column on any
// composite index whose clauses arrived out of order: a wrong answer, not a
// slow plan.
//
// The order is held STRUCTURALLY rather than by a sort, and the difference
// matters. `indexPathClauses` below loops over `idx.Columns` and looks the
// clause up per column, which is PG's own loop shape; a sort would be a second
// statement of the same fact, one that a later edit could contradict (rule #2).
//
// Two narrowings against PG, both ledgered because each is a shape goopg's
// executor cannot represent rather than one the planner chose to skip:
//
//   - **One clause per column, never several.** PG's list is *nondecreasing* in
//     `indexcol`, not strictly increasing: `x > 1 AND x < 5` contributes two
//     `IndexClause`s at the same column, and a btree scan applies both as
//     boundary conditions. goopg's `paramIndexClause` collection is first-wins
//     per column (`addOneParameterizedIndexPath`) and `IndexScan.Keys` is an
//     equality probe with one expression per column, so the extra clause has
//     nowhere to go and stays a residual qual.
//   - **No gaps.** PG happily builds a probe binding columns 0 and 2 of a
//     three-column index and leaving column 1 unbound; goopg's
//     `IndexScan.Keys` binds `Keys[i]` to `Index.Columns[i]` POSITIONALLY, so
//     a gapped list is unrepresentable — a shortened list silently re-indexes
//     every position after the gap, which is exactly the mis-binding this file
//     exists to prevent.
//
// A gap is therefore TRUNCATED, not tolerated and not declined outright: the
// list stops at the first unbound column and the result is the leading prefix,
// which is representable and is what PG's `amoptionalkey` arm builds. Columns
// 0 and 2 of a three-column index yield a one-column probe on column 0, with
// the column-2 clause left to be enforced as an ordinary qual above the scan.
// Declining the whole index instead would be safe but would cost the prefix
// probe PG chooses for TPC-H Q8's `lineitem_part_supp_fkidx` (only `l_partkey`
// is bound there; `l_suppkey` is not). A list that binds NOTHING at column 0
// is still declined — a btree scan can only begin at its leading column.
//
// The UNPARAMETERISED ordered path (pathindexordered.go) carries an EMPTY list,
// and that is not an omission: "An empty list implies a full index scan"
// (pathnodes.h:1817) is precisely what that path is — a scan of the whole
// relation through the index for its ordering alone, with no qual pushed in.
//
// Live since M0127-P5.9 (2026-08-06): `GOOPG_PGSHAPED_DP` defaults ON and the
// list is populated on real paths (`indexPathClauses`, pathparamindex.go:338).
// `pathindexclauses_test.go` is still where its invariants are falsifiable.

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// indexPathClause is one entry of PG's `indexclauses` list (`IndexClause`,
// pathnodes.h:1865): the restriction that became an index qual, the index column
// it was matched to, and the value the probe binds there.
//
// PG's `indexquals` (the derived, commuted, executor-shaped quals) has no
// analogue here and needs none: goopg's index probe is always
// `indexcol = <outer expression>` with the column on the left by construction —
// `indexableJoinClausesFor` accepts a clause only when one whole operand IS a
// bare `*ColumnRef` of the indexed rel — so the derivation PG performs
// (`match_clause_to_indexcol`'s commutation, lossy operators, RowCompare
// expansion) collapses to picking the other operand. `lossy` is likewise absent:
// a lossy index qual is one the index only approximates, which no B-tree
// equality is.
type indexPathClause struct {
	// exprKey is the key, over the columns of the table, if it is an expression and
	// ri its clause.
	exprKey Expr
	// ri is `IndexClause.rinfo`: the ORIGINAL clause, kept by identity so
	// `createPlan` can tell that a clause it is about to place as a filter is
	// already being applied by the probe (`is_redundant_with_indexclauses`).
	// PG's version of that test also matches a clause derived from the same
	// equivalence class rather than the same node; goopg's `restrictInfo.ecID`
	// is what the P5.5 arm will use for that half.
	ri *restrictInfo
	// indexCol is `IndexClause.indexcol` (pathnodes.h:1873): ZERO-based, PG's
	// convention here and not the 1-based `AttrNumber` used elsewhere in PG.
	// It is recorded rather than left implicit in the slice position because
	// PG's list may skip and repeat columns; goopg's cannot today (see the
	// header), and an explicit column number is what makes that agreement
	// checkable instead of assumed.
	indexCol int
	// key is the value the probe binds at `indexCol` — the clause's OUTER
	// operand, supplied by the parameterising relations. This is what becomes
	// `IndexScan.Keys[indexCol]`.
	key Expr
	// local is the leaf-local restriction conjunct this clause was taken from
	// (unparameterised restriction paths only, pathindexrestrict.go); nil for
	// a join-clause index qual. createIndexScanPlan drops it from the leaf's
	// reinstated Filter, since the probe already applies it — PG's
	// create_indexscan_plan leaves such quals out of qpqual
	// (is_redundant_with_indexclauses, createplan.c:3068-3088).
	local Expr
	// op is the clause's operator in canonical `indexcol op key` form. The
	// zero value is equality — every join-clause and equality-prefix clause.
	// OpGt/OpGe mark a LOWER and OpLt/OpLe an UPPER range bound on the
	// index's leading column (M0145-0029 slice 2, pathindexrestrict.go);
	// createIndexScanPlan lowers those onto IndexScan.LowKey/HighKey.
	op parser.OpCode
	// counted is that of the BinaryOp: another order than that of the statistics.
	counted bool
	// saop is the element list of a ScalarArrayOp index qual (`indexcol IN
	// (…)` / `= ANY (…)`, M0145-0029 slice 4) — one btree descent per
	// element, lowered onto IndexScan.SAOPKeys. `key` is nil and `op` is
	// equality when set.
	saop []Expr
	// saopOp is the array's operator: OpUnknown for `= ANY`, or an
	// inequality (`col < ANY (…)`, M0148-0001c3a4 (a)).
	saopOp parser.OpCode
	// saopColQuals are further constant quals on the array's own column,
	// merged into the array (M0148-0001c3a4 (i)); each carries its conjunct
	// in local so createPlan drops it from the Filter.
	saopColQuals []saopColQual
	// nullTest marks a `indexcol IS [NOT] NULL` index qual (M0148-0001c3a,
	// restrictionLeadingNullTest): `key` is nil, `op` equality, `local` the
	// NullTest conjunct. createRangeIndexScanPlan lowers it onto
	// IndexScan.LeadingNullTest.
	nullTest IndexNullTest
	// trailingQuals marks the plain comparisons on index column 1 behind a
	// leading range or NullTest (M0148-0001c3a5 (a)): PG 18 makes every
	// qual on a later index column an index qual — `((a > 0) AND (b = 5))`.
	// The first comparison sits in op/key/local, the rest in saopColQuals;
	// saop stays empty. Lowered onto TrailingSAOP with no Elems.
	trailingQuals bool
	// redundantBound marks a range bound the clause list's tighter bound of
	// the same direction implies (restrictionRangeOnColumnLocal): an index
	// clause PG prints, not a probe bound (ExtraIndexBound).
	redundantBound bool
	// rowCompare marks the leading-column bound derived from a row
	// comparison `(c0, c1, …) op (v0, v1, …)` over the index's leading
	// columns (match_rowcompare_to_indexcol, M0148-0001c3a12): op / key are
	// the lossy bound on c0, local the comparison, which the scan checks
	// exactly per entry (IndexScan.RowCompare).
	rowCompare bool
	// memberFirst is for a clause that filteredMemberPath checks: how it is
	// written.
	memberFirst bool
}

// indexPathClauses is `build_index_paths`' `index_clauses` accumulation
// (indxpath.c:1029-1076) for goopg's one-equality-per-column probe: the clauses
// of `bound` re-presented in index-column order, or nil when the index is not
// fully bound.
//
// The loop is over the INDEX's columns, not over the clauses, and that is the
// entire mechanism by which the result is ordered — same as PG.
//
// `bound` is scanned by column NAME rather than consulted through a map because
// `addOneParameterizedIndexPath` builds `bound` and its `innerToOuter` map in
// one pass under one first-wins test: the clause this scan finds for column X is
// necessarily the clause whose `outerKey` is `innerToOuter[X]`, which is the
// value `pickIndexCoveringLeadingPrefix` accepted the index on. The two
// derivations of "the probe value at column X" therefore agree by construction
// rather than by coincidence (rule #2: sibling paths change together).
//
// local, if any, gives the equality of the relation's own conditions on a column that
// no clause of `bound` has. nil is also returned if no clause of `bound` takes part.
func indexPathClauses(idx *catalog.Index, bound []paramIndexClause, local func(pos int) *indexPathClause) []indexPathClause {
	if idx == nil || len(idx.Columns) == 0 || len(bound) == 0 {
		return nil
	}
	out := make([]indexPathClause, 0, len(idx.Columns))
	joins := 0
	for pos, col := range idx.Columns {
		c, ok := boundClauseForColumn(bound, col)
		if !ok {
			if local != nil {
				if own := local(pos); own != nil {
					out = append(out, *own)
					continue
				}
			}
			// The first unbound column ENDS the list rather than voiding
			// it: everything accumulated so far is a gapless leading
			// prefix, which is exactly what PG's `amoptionalkey` probe
			// binds (indxpath.c:1029-1076, "only the first index column
			// is required to have a qual"). Stopping here is also what
			// keeps the header's "No gaps" true — a column AFTER this one
			// can never be admitted, so no later clause can silently
			// re-index into the gap.
			break
		}
		out = append(out, indexPathClause{ri: c.ri, indexCol: pos, key: c.outerKey})
		joins++
	}
	if joins == 0 {
		// Nothing bound the LEADING column. A btree can only start a scan
		// from column 0, so a list beginning at column 1 names no probe.
		return nil
	}
	return out
}

// boundClauseForColumn finds the bound clause that probes `col`. `bound` holds
// at most one clause per column (first-wins), so the first match is the only
// match and a linear scan over a list of at most `len(idx.Columns)` entries is
// the whole lookup.
func boundClauseForColumn(bound []paramIndexClause, col string) (paramIndexClause, bool) {
	for _, c := range bound {
		if c.innerCol == col {
			return c, true
		}
	}
	return paramIndexClause{}, false
}
