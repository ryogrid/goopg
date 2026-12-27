package executor

import (
	"cmp"
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
)

func init() { builtinSRFFuncs["pg_sequence_parameters"] = pgSequenceParameters }

// pgSequenceParameters is pg_sequence_parameters (sequence.c).
func pgSequenceParameters(ctx *Context, args []Datum) ([]Row, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || catalog.SequenceParamsFunc == nil {
		return nil, &ExecError{Code: "XX000", Message: "pg_sequence_parameters: catalog unavailable"}
	}
	if tbl, ok := verifyHeapamResolveTable(args[0], im, ctx.CurrentDatabaseOid); ok && tbl.IsSequence {
		if p, ok := catalog.SequenceParamsFunc(cmp.Or(tbl.Schema, "public")+"."+tbl.Name, catalog.NamespaceDBOid(tbl.DBOid)); ok {
			return []Row{{NewIntDatum(p.Start), NewIntDatum(p.Min), NewIntDatum(p.Max), NewIntDatum(p.Increment),
				NewBoolDatum(p.Cycle), NewIntDatum(p.Cache), NewIntDatum(int64(p.TypeOID))}}, nil
		}
	}
	return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for sequence %s", plainText(args[0]))}
}
