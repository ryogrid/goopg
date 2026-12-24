// pg_catalog.pg_aggregate SQL-query surface. The 161 BKI aggregate rows are
// written to a real heap file at initdb (bootstrapPgAggregateTuples, see
// pg_aggregate_bootstrap.go) purely for byte-level PG18 standby replication
// fidelity — but, unlike pg_type/pg_attribute, that heap is never wired to
// goopg's own SQL engine as a scannable relation (mirrors the earlier
// pg_index gap: pg_index is ALSO heap-written for standby fidelity, but
// SQL-facing queries are served by a Virtual table computed from the live
// index registry — catalog.go's `Schema: "pg_catalog", Name: "pg_index",
// Virtual: true`). Before this, `SELECT * FROM pg_aggregate` failed with
// "relation does not exist" for every session, built-in aggregates included,
// which silently made pg_dump's dumpAgg (`FROM pg_aggregate a, pg_proc p`)
// impossible for ANY aggregate. DU-002 slice 405.
package initdb

import (
	"fmt"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// pgAggregateBKIRows renders the constant BKI half of pg_aggregate once and
// caches it. review/260831 IN-4: this used to run per query — 161 rows x 22
// columns of Sprintf plus an OID->name lookup each.
var pgAggregateBKIRows = sync.OnceValue(func() [][]string {
	bki := pgAggregateInitialEntries()
	rows := make([][]string, 0, len(bki))
	for _, e := range bki {
		rows = append(rows, []string{
			fmt.Sprintf("%d", e.AggFnOID),
			string(e.AggKind),
			fmt.Sprintf("%d", e.AggNumDirectArgs),
			fmt.Sprint(e.AggTransFn),
			fmt.Sprint(e.AggFinalFn),
			fmt.Sprint(e.AggCombineFn),
			fmt.Sprint(e.AggSerialFn),
			fmt.Sprint(e.AggDeserialFn),
			fmt.Sprint(e.AggMTransFn),
			fmt.Sprint(e.AggMInvTransFn),
			fmt.Sprint(e.AggMFinalFn),
			boolToTF(e.AggFinalExtra),
			boolToTF(e.AggMFinalExtra),
			string(e.AggFinalModify),
			string(e.AggMFinalModify),
			fmt.Sprintf("%d", e.AggSortOp),
			fmt.Sprintf("%d", e.AggTransType),
			fmt.Sprintf("%d", e.AggTransSpace),
			fmt.Sprintf("%d", e.AggMTransType),
			fmt.Sprintf("%d", e.AggMTransSpace),
			nullableAggText(e.AggInitVal),
			nullableAggText(e.AggMInitVal),
		})
	}
	return rows
})

// registerPgAggregateView installs `pg_catalog.pg_aggregate` as a Virtual
// table combining the 161 built-in (BKI) aggregate rows with every
// CREATE AGGREGATE registered in the live catalog.
func registerPgAggregateView(cat *catalog.InMemory) error {
	tbl := &catalog.Table{
		Schema:  "pg_catalog",
		Name:    "pg_aggregate",
		Columns: pgAggregateColDefs(),
		OID:     catalog.AggregateRelationId,
		Virtual: true,
	}
	tbl.SetRowsFor(cat, func(cat *catalog.InMemory, dbOid uint32) [][]string {
		// review/260831 IN-4: the 161 BKI rows are constant — they used to be
		// rebuilt (and re-formatted into strings) on EVERY query against pg_aggregate. They are built once here
		// and the live CREATE AGGREGATE rows appended per call.
		bkiRows := pgAggregateBKIRows()
		rows := make([][]string, 0, len(bkiRows)+16)
		rows = append(rows, bkiRows...)
		for _, agg := range cat.ListUserAggregates(dbOid) {
			text := func(s *string) string {
				if s == nil {
					return catalog.VirtualNull
				}
				return *s
			}
			rows = append(rows, []string{
				fmt.Sprintf("%d", agg.OID),
				agg.KindChar(),
				fmt.Sprint(agg.NumDirectArgs),
				fmt.Sprint(agg.SFuncOID),
				fmt.Sprint(agg.FinalFuncOID),
				fmt.Sprint(agg.CombineFuncOID),
				fmt.Sprint(agg.SerialFuncOID),
				fmt.Sprint(agg.DeserialFuncOID),
				fmt.Sprint(agg.MSFuncOID),
				fmt.Sprint(agg.MInvFuncOID),
				fmt.Sprint(agg.MFinalFuncOID),
				boolToTF(agg.FinalFuncExtra),
				boolToTF(agg.MFinalFuncExtra),
				executor.AggFinalModifyChar(agg.FinalFuncModify),
				executor.AggFinalModifyChar(agg.MFinalFuncModify),
				fmt.Sprint(agg.SortOp),
				fmt.Sprint(executor.RoutineTypeOID(cat, agg.SType)),
				fmt.Sprint(agg.SSpace),
				fmt.Sprint(executor.AggregateTypeOID(cat, agg.MSType)),
				fmt.Sprint(agg.MSSpace),
				text(agg.InitCond),
				text(agg.MInitCond),
			})
		}
		return rows
	})

	return cat.RegisterVirtualTable(tbl)
}

// nullableAggText maps an empty agginitval/aggminitval to the catalog.VirtualNull
// sentinel. Unlike most other nullable columns in this package's VirtualRows
// (proconfig, probin, ...), a bare "" is NOT a safe stand-in for NULL here:
// agginitval is declared type "text", the exact case catalog.VirtualNull's doc
// comment calls out as needing the sentinel, since an aggregate could
// legitimately declare an empty-string INITCOND. Confirmed empirically: a bare
// "" rendered `MINITCOND = ''` in a real pg_dump instead of omitting the
// clause. DU-002 slice 405.
func nullableAggText(s string) string {
	if s == "" {
		return catalog.VirtualNull
	}
	return s
}

// boolToTF renders a Go bool as PG's "t"/"f" boolean text representation.
func boolToTF(b bool) string {
	if b {
		return "t"
	}
	return "f"
}
