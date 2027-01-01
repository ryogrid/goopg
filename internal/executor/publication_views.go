package executor

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// publicationViewRows is the row-set of pg_publication_rel,
// pg_publication_namespace or pg_publication_tables in the connection's
// database; ok is false for any other relation. The three used to list the
// publications of every database, and to resolve their tables in the default
// one, so in a created database a member had no prrelid and pg_dump left it
// out. M0149-0115.
func publicationViewRows(ctx *Context, name string) ([][]string, bool) {
	if ctx == nil || ctx.PubSub == nil || !strings.HasPrefix(name, "pg_publication") {
		return nil, false
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil, false
	}
	return PublicationViewRows(im, ctx.PubSub, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), name)
}

// subscriptionRelViewRows is pg_subscription_rel for the connection's
// database. The catalog is per database in PG (only pg_subscription is
// shared), so a connection sees the rows of its own database's
// subscriptions only. M0150-0036.
func subscriptionRelViewRows(ctx *Context) [][]string {
	if ctx == nil || ctx.PubSub == nil {
		return nil
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	ours := map[uint32]bool{}
	for _, sub := range ctx.PubSub.Subscriptions() {
		if catalog.NamespaceDBOid(sub.DBOid) == db {
			ours[sub.OID] = true
		}
	}
	var out [][]string
	for _, sr := range ctx.PubSub.AllSubscriptionRels() {
		if !ours[sr.SubID] {
			continue
		}
		lsn := ""
		if sr.LSN != 0 {
			lsn = fmt.Sprintf("%X/%X", uint32(sr.LSN>>32), uint32(sr.LSN))
		}
		out = append(out, []string{fmt.Sprintf("%d", sr.SubID), fmt.Sprintf("%d", sr.RelOID), sr.State, lsn})
	}
	return out
}

// PublicationViewRows is publicationViewRows without a connection, for the
// views' own VirtualRows.
func PublicationViewRows(im *catalog.InMemory, ps *catalog.PubSub, dbOid uint32, name string) ([][]string, bool) {
	ctx := &Context{Catalog: im, PubSub: ps, CurrentDatabaseOid: dbOid}
	pubs := ps.PublicationsForDBOid(dbOid)
	var out [][]string
	switch name {
	case "pg_publication_rel":
		for _, pub := range pubs {
			for _, qname := range pub.Tables {
				tbl := publicationTable(im, ctx, qname)
				if tbl == nil {
					continue
				}
				// prqual and prattrs are NULL when absent: psql's \dRp+ prints
				// an empty string as an empty filter or column list.
				prqual, prattrs := catalog.VirtualNull, catalog.VirtualNull
				if q := pub.RowFilters[qname]; q != "" {
					prqual = q
				}
				if cols, ok := pub.Columns[qname]; ok {
					prattrs = attnumsText(publicationColumnAttnums(tbl, cols))
				}
				out = append(out, []string{oidText(pub.TableRowOIDs[qname]), oidText(pub.OID), oidText(tbl.OID), prqual, prattrs})
			}
		}
	case "pg_publication_namespace":
		for _, pub := range pubs {
			for _, sch := range pub.Schemas {
				if nsp := im.SchemaOID(sch, dbOid); nsp != 0 {
					out = append(out, []string{oidText(pub.SchemaRowOIDs[sch]), oidText(pub.OID), oidText(nsp)})
				}
			}
		}
	case "pg_publication_tables":
		// system_views.sql: one pg_get_publication_tables call per publication.
		for _, pub := range pubs {
			for _, r := range publishedRelations(ctx, []*catalog.Publication{pub}) {
				attnames, rowfilter := catalog.VirtualNull, catalog.VirtualNull
				published := map[int16]bool{}
				for _, n := range publicationPublishedAttnums(pub, r.table) {
					published[n] = true
				}
				var names []string
				for _, c := range r.table.Columns {
					if published[int16(c.Ordinal+1)] && !c.Dropped {
						names = append(names, quoteArrayTextElem(c.Name))
					}
				}
				if len(names) > 0 {
					attnames = "{" + strings.Join(names, ",") + "}"
				}
				if q, ok := catalog.PublicationRowFilter(pub, r.table.Schema, r.table.Name); ok {
					rowfilter = q
				}
				schema := r.table.Schema
				if schema == "" {
					schema = "public"
				}
				out = append(out, []string{pub.Name, schema, r.table.Name, attnames, rowfilter})
			}
		}
	default:
		return nil, false
	}
	return out, true
}

func oidText(oid uint32) string { return strconv.FormatUint(uint64(oid), 10) }

// attnumsText is int2vector's text form (int2vectorout).
func attnumsText(nums []int16) string {
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(int(n))
	}
	return strings.Join(parts, " ")
}
