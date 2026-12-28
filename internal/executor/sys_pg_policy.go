package executor

import (
	"encoding/binary"
	"strings"

	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// Row-level security policies as pg_policy heap rows (CreatePolicy,
// policy.c). They lived in memory only, so a restart lost them. CREATE POLICY
// writes the row; every other change to the table goes through
// deleteCatalogRowsForOID and syncTableToCatalogHeap, which drop and rewrite
// it with the table's other rows. M0149-0122.

const pgPolicyRelOID = 3256

// PGPolicyColumnsPG18 mirrors FormData_pg_policy. Exported for the reload.
func PGPolicyColumnsPG18() []catalog.Column {
	return []catalog.Column{
		{Name: "oid", Type: catalog.Type{Name: "oid"}},
		{Name: "polname", Type: catalog.Type{Name: "name"}},
		{Name: "polrelid", Type: catalog.Type{Name: "oid"}},
		{Name: "polcmd", Type: catalog.Type{Name: "char"}},
		{Name: "polpermissive", Type: catalog.Type{Name: "bool"}},
		{Name: "polroles", Type: catalog.Type{Name: "oid", IsArray: true}},
		{Name: "polqual", Type: catalog.Type{Name: "pg_node_tree"}},
		{Name: "polwithcheck", Type: catalog.Type{Name: "pg_node_tree"}},
	}
}

// writePolicyRow writes one policy of tbl.
func writePolicyRow(ctx *Context, tbl *catalog.Table, pol *catalog.PolicyInfo) error {
	rel, ok := relationInfoForTable(ctx.Catalog, tbl)
	if !ok {
		rel = nil
	}
	qual := func(e parser.Expr, src string) Datum {
		if e == nil {
			return NullDatum
		}
		return nodeTreeDatum(nodes.EncodeTableQual(e, src, rel))
	}
	roles := make([]string, len(pol.Roles))
	for i, r := range pol.Roles {
		roles[i] = oidText(r)
	}
	row := Row{
		NewIntDatum(int64(pol.OID)),
		NewStringDatum(pol.Name),
		NewIntDatum(int64(tbl.OID)),
		NewStringDatum(string(pol.Command)),
		NewBoolDatum(pol.Permissive),
		NewStringDatum("{" + strings.Join(roles, ",") + "}"),
		qual(pol.Using, pol.UsingSQL),
		qual(pol.WithCheck, pol.WithCheckSQL),
	}
	_, err := writeHeapRowCanonical(ctx, pgPolicyRel(tableCatalogHeapDBOid(ctx)), PGPolicyColumnsPG18(), row)
	return err
}

// nodeTreeDatum is a pg_node_tree value, compressed in line when it is long
// (toast_tuple_try_compression). A value that is still too large for a page is
// refused on insert; PG would move it to the TOAST table.
func nodeTreeDatum(s string) Datum {
	if nodes.IsOutOfLine(s) {
		return NewBytesDatum([]byte(s))
	}
	if len(s) > toastTupleTarget {
		if c := pglz.Compress([]byte(s)); c != nil {
			if blob := pglz.BuildCompressedVarlena(c, len(s)); len(blob) < len(s) {
				return NewBytesDatum(blob)
			}
		}
	}
	return NewStringDatum(s)
}

func pgPolicyRel(dbOid uint32) storage.RelFileNode {
	return storage.RelFileNode{DBOid: dbOid, RelOid: pgPolicyRelOID, Fork: storage.MainFork}
}

// stampPolicyRowsOfTable deletes the rows of every policy on relOID
// (polrelid, after the oid and the 64-byte polname).
func stampPolicyRowsOfTable(ctx *Context, dbOid, relOID uint32, xmax storage.TransactionID) {
	stampCatalogRows(ctx, pgPolicyRel(dbOid), xmax, func(data []byte) bool {
		return len(data) >= 72 && binary.LittleEndian.Uint32(data[68:72]) == relOID
	})
}

// stampPolicyRow deletes the row of the policy polOID (DROP POLICY).
func stampPolicyRow(ctx *Context, polOID uint32) error {
	if !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	if err := ctx.MaterializeWriterXID(); err != nil {
		return err
	}
	stampCatalogRows(ctx, pgPolicyRel(tableCatalogHeapDBOid(ctx)), ctx.Tx.XID, func(data []byte) bool {
		return len(data) >= 4 && binary.LittleEndian.Uint32(data[0:4]) == polOID
	})
	return nil
}
