package executor

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
)

// publicationMembers notes the tables and schemas that the publications of the
// database name. PostgreSQL has their OIDs, goopg their names: the function it
// returns is to be called once tables or schemas have been renamed, moved or
// dropped, and gives the publications the new names.
func publicationMembers(ctx *Context) (follow func() error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || ctx.PubSub == nil {
		return func() error { return nil }
	}
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	pubs := ctx.PubSub.PublicationsForDBOid(db)
	tables, schemas := map[string]uint32{}, map[string]uint32{}
	for _, pub := range pubs {
		for _, q := range pub.Tables {
			tables[q] = publicationTableOID(im, ctx, q)
		}
		for _, s := range pub.Schemas {
			schemas[s] = im.SchemaOID(s, db)
		}
	}
	return func() error {
		newTables, newSchemas, gone := map[string]string{}, map[string]string{}, map[uint32]bool{}
		for q, oid := range tables {
			name := ""
			if t, ok := im.LookupTableByOID(oid, db); ok {
				name = t.QualifiedName()
			} else {
				gone[oid] = true
			}
			if name != q {
				newTables[q] = name
			}
		}
		for s, oid := range schemas {
			if name := im.SchemaNameForOID(oid, db); name != s {
				newSchemas[s] = name
				gone[oid] = gone[oid] || name == ""
			}
		}
		if len(newTables) == 0 && len(newSchemas) == 0 {
			return nil
		}
		for _, pub := range pubs {
			table := func(q string) bool { _, ok := newTables[q]; return ok }
			schema := func(s string) bool { _, ok := newSchemas[s]; return ok }
			if !slices.ContainsFunc(pub.Tables, table) && !slices.ContainsFunc(pub.Schemas, schema) {
				continue
			}
			if err := ctx.PubSub.RenamePublicationMembers(pub.Name, newTables, newSchemas, db); err != nil {
				return &ExecError{Code: "XX000", Message: err.Error()}
			}
		}
		if len(gone) == 0 || !catalogHeapSyncAvailable(ctx) {
			return nil
		}
		if err := ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		// prrelid and pnnspid are at offset 8.
		of := func(data []byte) bool { return len(data) >= 12 && gone[binary.LittleEndian.Uint32(data[8:12])] }
		stampCatalogRows(ctx, pgPublicationRelRel(ctx), ctx.Tx.XID, of)
		stampCatalogRows(ctx, pgPublicationNamespaceRel(ctx), ctx.Tx.XID, of)
		mirrorPublicationCatalogFiles(ctx)
		return nil
	}
}

// publicationsOfTable calls f for the publications that name tbl, with its name there.
func publicationsOfTable(ctx *Context, tbl *catalog.Table, f func(pub *catalog.Publication, member string) error) error {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok || ctx.PubSub == nil {
		return nil
	}
	for _, pub := range ctx.PubSub.PublicationsForDBOid(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
		for _, q := range pub.Tables {
			if publicationTableOID(im, ctx, q) == tbl.OID {
				if err := f(pub, q); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func publicationMemberDesc(ctx *Context, tbl *catalog.Table, pub *catalog.Publication) string {
	return fmt.Sprintf("publication of %s in publication %s", relationDependencyDesc(shownTable(ctx, tbl)), pub.Name)
}

// renameInPublications follows the new name of a column into the row filters and column lists.
func renameInPublications(ctx *Context, tbl *catalog.Table, old, newName string) error {
	db := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	return publicationsOfTable(ctx, tbl, func(pub *catalog.Publication, q string) error {
		if cols, ok := pub.Columns[q]; ok && slices.Contains(cols, old) {
			if err := ctx.PubSub.SetPublicationColumnLists(pub.Name, map[string][]string{q: renameInList(cols, old, newName)}, db); err != nil {
				return &ExecError{Code: "XX000", Message: err.Error()}
			}
		}
		filter := renameInText(pub.RowFilters[q], old, newName)
		if filter == pub.RowFilters[q] {
			return nil
		}
		if err := ctx.PubSub.SetPublicationRowFilters(pub.Name, map[string]string{q: filter}, db); err != nil {
			return &ExecError{Code: "XX000", Message: err.Error()}
		}
		changed, ok := ctx.PubSub.LookupPublication(pub.Name, db)
		if !ok {
			return nil
		}
		deletePublicationMemberRows(ctx, pub.OID, []string{q})
		return writePublicationMemberRowsFor(ctx, changed, []string{q})
	})
}

// columnPublications are the memberships of tbl whose row filter or column
// list names the column.
func (d *foreignDDL) columnPublications(tbl *catalog.Table, column string) (users []*dropObject) {
	_ = publicationsOfTable(d.ctx, tbl, func(pub *catalog.Publication, q string) error {
		if !slices.Contains(pub.Columns[q], column) && (pub.RowFilters[q] == "" || !sqlExprUsesColumn(pub.RowFilters[q], column)) {
			return nil
		}
		users = append(users, &dropObject{class: pgPublicationRelRelOID, oid: pub.TableRowOIDs[q], table: tbl,
			desc: publicationMemberDesc(d.ctx, tbl, pub),
			drop: func() error {
				deletePublicationMemberRows(d.ctx, pub.OID, []string{q})
				if err := d.ctx.PubSub.RenamePublicationMembers(pub.Name, map[string]string{q: ""}, nil, d.dbOid); err != nil {
					return &ExecError{Code: "XX000", Message: err.Error()}
				}
				return nil
			}})
		return nil
	})
	return users
}
