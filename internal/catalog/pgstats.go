package catalog

import (
	"slices"
	"sort"
	"strconv"
	"strings"
)

// PGStatsRowsForDBOid builds the pg_stats view row set for the tables in the
// database namespace dbOid. pg_stats is upstream a SQL view (system_views.sql)
// that projects pg_statistic JOIN pg_class/pg_attribute/pg_namespace into a
// human-readable, per-column statistics row: one row for every analyzed,
// non-dropped column. goopg has no SQL evaluation over the pg_statistic heap in
// the virtual-catalog path, so this Go builder reproduces the same projection
// directly from the same in-memory ColumnStats that buildUserPGStatisticRow
// writes to the pg_statistic heap — the two are sibling consumers of
// Table.Stats.Columns and must agree (see
// docs/design/0122-0003-pg-stat-user-tables.md).
//
// goopg's ANALYZE collects the MCV list (upstream STATISTIC_KIND_MCV, slot 1),
// the equi-depth histogram (STATISTIC_KIND_HISTOGRAM, slot 2) and the physical
// correlation (STATISTIC_KIND_CORRELATION, slot 3). It does not collect
// most-common-elements (kind 4) or range-type stats (kinds 5/6), so those
// pg_stats columns are always NULL — byte-identical to a real PG 18.3 cluster
// whose ANALYZE happened to compute no such slots for the column.
//
// take2 P1-28: this comment used to say correlation was not collected either,
// and the view rendered a hard-coded NULL to match. That was stale — ANALYZE
// has computed correlation for some time, buildUserPGStatisticRow persists it
// in stakind3/stanumbers3, and cost_index CONSUMES it (a zero correlation
// prices every index scan at max_IO_cost). So the one statistic whose absence
// most distorts index costing was invisible to anyone diagnosing a plan
// through pg_stats. Only columns with a materialized Table.Stats entry
// appear (mirrors "a column ANALYZE never touched has no pg_statistic row").
//
// Simplifications (recorded in the deferral ledger): most_common_vals /
// histogram_bounds are rendered from the canonical Datum.Format() text of each
// value (goopg stores stats values as text, not the column's own type — same
// deviation as the pg_statistic heap's text[] stavalues); avg_width mirrors the
// pg_statistic builder's fixed placeholder; and no has_column_privilege / system
// relation filtering is applied (goopg connections are superuser, which sees
// every column, matching the default case).
func (c *InMemory) PGStatsRowsForDBOid(dbOid uint32) [][]string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	keys := make([]string, 0, len(c.ns(dbOid).tables))
	for k := range c.ns(dbOid).tables {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	relations := make([]*Table, 0, len(keys))
	for _, k := range keys {
		relations = append(relations, c.ns(dbOid).tables[k])
	}
	// The statistics of index expressions stand under the index's name.
	var indexes []*Table
	for _, idx := range c.ns(dbOid).indexes {
		if idx.KeyRelation != nil {
			t := *idx.KeyRelation
			t.Schema, t.Name = idx.Schema, idx.Name
			indexes = append(indexes, &t)
		}
	}
	slices.SortFunc(indexes, func(a, b *Table) int { return strings.Compare(a.Schema+"."+a.Name, b.Schema+"."+b.Name) })

	out := make([][]string, 0, len(keys))
	for _, t := range append(relations, indexes...) {
		if t == nil || t.Stats == nil || len(t.Stats.Columns)+len(t.Stats.InhColumns) == 0 {
			continue
		}
		schema := t.Schema
		if schema == "" {
			schema = "public"
		}
		for n, cs := range slices.Concat(t.Stats.Columns, t.Stats.InhColumns) {
			i, inherited := n, "f"
			if n >= len(t.Stats.Columns) {
				i, inherited = n-len(t.Stats.Columns), "t"
			}
			if i >= len(t.Columns) {
				continue
			}
			col := t.Columns[i]
			// SET STATISTICS 0 disables collection: examine_attribute returns
			// NULL upstream and buildUserPGStatisticRow's caller writes no
			// pg_statistic row, so pg_stats shows no row either.
			if col.StatTarget != nil && *col.StatTarget == 0 {
				continue
			}
			if !cs.Collected() {
				continue
			}

			nullFrac := strconv.FormatFloat(cs.NullFrac, 'g', -1, 32)
			// Same sign convention as the pg_statistic write path: PG's
			// pg_stats.n_distinct is negative when the value scales with the
			// relation's row count. Shared with that path and with the
			// planner's join estimator via ColumnStats.StaDistinct
			// (M0127-P5.6-a).
			nDistinct := strconv.FormatFloat(cs.StaDistinct(), 'g', -1, 32)

			mcVals := VirtualNull
			mcFreqs := VirtualNull
			if len(cs.MCV) > 0 {
				vals := make([]string, len(cs.MCV))
				freqs := make([]string, len(cs.MCV))
				for j, e := range cs.MCV {
					vals[j] = e.Value
					// float4 round-trip: format the freq as a real, matching
					// the pg_statistic heap's pgFloat4ArrayBytes(float32(...)).
					freqs[j] = strconv.FormatFloat(float64(float32(e.Frequency)), 'g', -1, 32)
				}
				mcVals = arrayTextLiteral(vals)
				mcFreqs = arrayTextLiteral(freqs)
			}
			histBounds := VirtualNull
			if len(cs.Histogram) > 0 {
				histBounds = arrayTextLiteral(cs.Histogram)
			}

			N := VirtualNull
			// pg_stats.avg_width is pg_statistic.stawidth, an integer: the
			// writer stores int(AvgWidth+0.5) (buildUserPGStatisticRow), and
			// the view shows that same value. Rendering the float showed
			// fractions PG never shows, and a pg_dump --statistics of goopg
			// then emitted '7.25'::integer, which the restore rejects
			// (M0146-0215).
			avgWidth := strconv.FormatInt(int64(cs.AvgWidth+0.5), 10)
			// Correlation is float4 in pg_statistic (stanumbers3[0]). It is
			// rendered NULL when zero, mirroring the writer, which omits the
			// slot rather than storing a zero — and mirroring PG, which does
			// not emit a slot it has nothing for. A genuinely-zero correlation
			// therefore reads as NULL either way, which is the same answer.
			correlation := N
			if cs.Correlation != 0 {
				correlation = strconv.FormatFloat(cs.Correlation, 'g', -1, 32)
			}
			out = append(out, []string{
				schema,    // 0:  schemaname
				t.Name,    // 1:  tablename
				col.Name,  // 2:  attname
				inherited, // 3:  inherited (stainherit)
				nullFrac,  // 4:  null_frac
				avgWidth,  // 5:  avg_width (M0128-P3.1)
				nDistinct, // 6:  n_distinct
				mcVals,    // 7:  most_common_vals
				mcFreqs,   // 8:  most_common_freqs
				histBounds, // 9: histogram_bounds
				correlation, // 10: correlation (stakind3)
				N,         // 11: most_common_elems (kind 4)
				N,         // 12: most_common_elem_freqs (kind 4)
				N,         // 13: elem_count_histogram (kind 5)
				N,         // 14: range_length_histogram (kind 6)
				N,         // 15: range_empty_frac (kind 6)
				N,         // 16: range_bounds_histogram (kind 6)
			})
		}
	}
	return out
}

// Collected reports whether ANALYZE has seen the column: one that a column list
// left out has all fields zero.
func (s *ColumnStats) Collected() bool {
	return s.NDistinct != 0 || s.NDistinctFrac != 0 || s.NullFrac != 0 || s.AvgWidth != 0 || len(s.MCV) > 0 || len(s.Histogram) > 0
}
