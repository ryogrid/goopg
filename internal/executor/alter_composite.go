package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// alterAttributes is AlterTable for the attributes of a composite type: the checks of
// ATPrepCmd in the order of the statement, then the attributes that go, those with a new
// type and the new ones.
func (o *ddlOp) alterAttributes(cat *catalog.InMemory, s *parser.AlterTypeStmt) error {
	ct, err := o.compositeToAlter(cat, s)
	if err != nil {
		return err
	}
	for _, cmd := range s.AttrCmds {
		if cmd.Kind == "alter" {
			if err := o.checkNewAttributeType(ct, cmd); err != nil {
				return err
			}
		}
		if err := o.typedTablesOf(ct, cmd.Cascade, nil); err != nil {
			return err
		}
	}
	for _, kind := range []string{"drop", "alter", "add"} {
		for _, cmd := range s.AttrCmds {
			if cmd.Kind != kind {
				continue
			}
			if err := o.alterAttribute(cat, ct, cmd); err != nil {
				return err
			}
			err := o.typedTablesOf(ct, true, func(table string) string {
				name := pgQuoteIdent(cmd.Name)
				collate := ""
				if cmd.Collation != "" {
					collate = " COLLATE " + pgQuoteIdent(cmd.Collation)
					if cmd.CollationSchema != "" {
						collate = " COLLATE " + pgQuoteIdent(cmd.CollationSchema) + "." + pgQuoteIdent(cmd.Collation)
					}
				}
				switch kind {
				case "drop":
					return "ALTER TABLE " + table + " DROP COLUMN IF EXISTS " + name + " CASCADE"
				case "alter":
					return "ALTER TABLE " + table + " ALTER COLUMN " + name + " TYPE " + cmd.Type + collate
				}
				return "ALTER TABLE " + table + " ADD COLUMN " + name + " " + cmd.Type + collate
			})
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (o *ddlOp) compositeToAlter(cat *catalog.InMemory, s *parser.AlterTypeStmt) (*catalog.CompositeType, error) {
	if ct := cat.LookupCompositeType(s.Name, o.ctx.CurrentDatabaseOid); ct != nil && ct.Base == nil {
		return ct, nil
	}
	name := parser.ObjectName{Schema: s.Schema, Name: s.Name}
	if tbl, ok := o.lookupTableWithSearch(name); ok {
		return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a composite type", tbl.Name)}
	}
	return nil, &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", name)}
}

func attributeNumber(ct *catalog.CompositeType, name string) int {
	return slices.IndexFunc(ct.Attrs, func(f catalog.CompositeField) bool { return !f.Dropped && f.Name == name })
}

func noAttribute(ct *catalog.CompositeType, name string) error {
	return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", name, ct.Name)}
}

func attributeExists(ct *catalog.CompositeType, name string) error {
	return &ExecError{Code: "42701", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" already exists", name, ct.Name)}
}

// checkNewAttributeType is ATPrepAlterColumnType.
func (o *ddlOp) checkNewAttributeType(ct *catalog.CompositeType, cmd parser.AlterTypeAttrCmd) error {
	if attributeNumber(ct, cmd.Name) < 0 {
		return noAttribute(ct, cmd.Name)
	}
	if err := o.checkAttribute(ct, cmd); err != nil {
		return err
	}
	return newTypeContents(o.ctx).usedByColumns(ct.OID, "cannot alter type \""+ct.Name+"\" because column \"%s\" uses it")
}

// checkAttribute is what an attribute has to satisfy that is added or gets a new type.
func (o *ddlOp) checkAttribute(ct *catalog.CompositeType, cmd parser.AlterTypeAttrCmd) error {
	if err := attributeTypeName(o.ctx, cmd.Type, cmd.TypePos()); err != nil {
		return err
	}
	if err := o.checkTypeFor(ct.TempOwner != "", cmd.Type); err != nil {
		return err
	}
	if err := checkAttributeType(o.ctx, cmd.Name, compositeFieldColumnType(cmd.Type)); err != nil {
		return err
	}
	if err := checkAttributeCollation(o.ctx, cmd); err != nil {
		return err
	}
	field := catalog.CompositeField{Name: cmd.Name, ColType: cmd.Type}
	return newTypeContents(o.ctx).refuseMemberOfItself(compositeFieldTypeOID(o.ctx.Catalog, ct, field), ct.OID)
}

func (o *ddlOp) alterAttribute(cat *catalog.InMemory, ct *catalog.CompositeType, cmd parser.AlterTypeAttrCmd) error {
	followStats := o.keepTypeStatistics(ct.OID)
	at := attributeNumber(ct, cmd.Name)
	attrs := slices.Clone(ct.Attrs)
	switch cmd.Kind {
	case "drop":
		if at < 0 && cmd.IfExists {
			o.ctx.AddNotice(fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist, skipping", cmd.Name, ct.Name))
			return nil
		}
		if at < 0 {
			return noAttribute(ct, cmd.Name)
		}
		return o.dropCompositeAttribute(cat, ct, cmd.Name)
	case "alter":
		if at < 0 { // dropped by this statement
			return noAttribute(ct, cmd.Name)
		}
		attrs[at].ColType, attrs[at].Collation = cmd.Type, cmd.Collation
	default:
		if at >= 0 {
			return attributeExists(ct, cmd.Name)
		}
		if err := o.checkAttribute(ct, cmd); err != nil {
			return err
		}
		attrs = append(attrs, catalog.CompositeField{Name: cmd.Name, ColType: cmd.Type, Collation: cmd.Collation})
	}
	o.replaceCompositeFields(cat, ct, attrs)
	followStats()
	return nil
}

// dropCompositeAttribute is RemoveAttributeById for an attribute of a composite type: it
// keeps its number, and what is needed to skip it in the values that are stored.
func (o *ddlOp) dropCompositeAttribute(cat *catalog.InMemory, ct *catalog.CompositeType, name string) error {
	at := attributeNumber(ct, name)
	if at < 0 {
		return nil
	}
	followStats := o.keepTypeStatistics(ct.OID)
	row := buildUserPGAttributeRowForCompositeField(o.ctx.Catalog, ct, ct.Attrs[at], at+1)
	attrs := slices.Clone(ct.Attrs)
	attrs[at] = catalog.CompositeField{Name: droppedColumnName(int16(at + 1)), Dropped: true,
		Len: int16(row[3].Int), Align: row[8].StringValue()[0]}
	if _, ok := cat.GetComment(catalog.RelationRelationId, ct.RelOID, int32(at+1), commentDBOid(o.ctx)); ok {
		if err := setComment(o.ctx, catalog.RelationRelationId, ct.RelOID, int32(at+1), ""); err != nil {
			return err
		}
	}
	o.replaceCompositeFields(cat, ct, attrs)
	followStats()
	return nil
}

// renameAttribute is renameatt for an attribute of a composite type.
func (o *ddlOp) renameAttribute(cat *catalog.InMemory, s *parser.AlterTypeStmt) error {
	from, to := s.RenameAttrOld, s.RenameAttrNew
	statement := func(table string) string {
		return "ALTER TABLE " + table + " RENAME COLUMN " + pgQuoteIdent(from) + " TO " + pgQuoteIdent(to)
	}
	if tbl, ok := o.lookupTableWithSearch(parser.ObjectName{Schema: s.Schema, Name: s.Name}); ok {
		return o.alterTableBy(statement(quotedTableName(tbl)))
	}
	ct, err := o.compositeToAlter(cat, s)
	if err != nil {
		return err
	}
	if err := o.typedTablesOf(ct, s.RenameAttrCascade, statement); err != nil {
		return err
	}
	at := attributeNumber(ct, from)
	if at < 0 {
		return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" does not exist", from)}
	}
	if isSystemColumn(to) {
		return &ExecError{Code: "42701", Message: fmt.Sprintf("column name \"%s\" conflicts with a system column name", to)}
	}
	if attributeNumber(ct, to) >= 0 {
		return attributeExists(ct, to)
	}
	attrs := slices.Clone(ct.Attrs)
	attrs[at].Name = to
	o.replaceCompositeFields(cat, ct, attrs)
	return nil
}

// typedTablesOf is ATTypedTableRecursion: with cascade it runs the statement for each
// table that CREATE TABLE ... OF made of the type, else there must not be one. Without a
// statement it only checks.
func (o *ddlOp) typedTablesOf(ct *catalog.CompositeType, cascade bool, statement func(table string) string) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	tables := im.UserRelations(catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	tables = slices.DeleteFunc(tables, func(t *catalog.Table) bool { return t.OfTypeOID != ct.OID })
	if len(tables) > 0 && !cascade {
		return &ExecError{Code: "2BP01", Message: fmt.Sprintf("cannot alter type \"%s\" because it is the type of a typed table", ct.Name),
			Hint: "Use ALTER ... CASCADE to alter the typed tables too."}
	}
	if statement == nil {
		return nil
	}
	slices.SortFunc(tables, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	defer func(was bool) { o.ofTypedTable = was }(o.ofTypedTable)
	o.ofTypedTable = true
	for _, t := range tables {
		if err := o.alterTableBy(statement(quotedTableName(t))); err != nil {
			return err
		}
	}
	return nil
}

func quotedTableName(t *catalog.Table) string {
	return pgQuoteIdent(cmp.Or(t.Schema, "public")) + "." + pgQuoteIdent(t.Name)
}

func (o *ddlOp) alterTableBy(statement string) error {
	stmts, err := parser.Parse(statement)
	if err != nil {
		return err
	}
	return withoutPosition(o.execAlterTable(stmts[0].(*parser.AlterTableStmt)))
}

// compositeRelation is the composite type whose relation has the name.
func compositeRelation(ctx *Context, name parser.ObjectName) *catalog.CompositeType {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil
	}
	ct, _ := im.LookupCompositeTypeByOID(functionCatalog(ctx).TypeOID(catalog.Type{Name: name.String()}))
	if ct == nil || ct.Base != nil {
		return nil
	}
	return ct
}

// compositeFieldTypeOID is the type of an attribute as pg_attribute has it.
func compositeFieldTypeOID(cat catalog.Catalog, ct *catalog.CompositeType, f catalog.CompositeField) uint32 {
	return uint32(buildUserPGAttributeRowForCompositeField(cat, ct, f, 1)[2].Int)
}

// typeContents answers what the values of a type are made of.
type typeContents struct {
	c    *parsefunc.Catalog
	im   *catalog.InMemory
	db   uint32
	seen map[[2]uint32]bool
}

func newTypeContents(ctx *Context) *typeContents {
	im, _ := underlyingInMemory(ctx.Catalog)
	return &typeContents{c: functionCatalog(ctx), im: im, db: catalog.NamespaceDBOid(ctx.CurrentDatabaseOid), seen: map[[2]uint32]bool{}}
}

// contains reports whether a value of the type oid is one of the type part or has such
// values in it: elements, bounds, attributes, or those of a domain's base type.
func (t *typeContents) contains(oid, part uint32) bool {
	if oid == part {
		return true
	}
	if oid < catalog.FirstUserOID || t.im == nil {
		return false // no type of the system has one of a user
	}
	key := [2]uint32{oid, part}
	if has, ok := t.seen[key]; ok {
		return has
	}
	t.seen[key] = false // for a type that is in itself
	t.seen[key] = t.has(oid, part)
	return t.seen[key]
}

func (t *typeContents) has(oid, part uint32) bool {
	if ct, ok := t.im.LookupCompositeTypeByOID(oid); ok {
		return slices.ContainsFunc(ct.Visible(), func(f catalog.CompositeField) bool {
			return t.contains(compositeFieldTypeOID(t.im, ct, f), part)
		})
	}
	if tbl, isArray, ok := t.im.LookupTableByRowTypeOID(oid); ok {
		if isArray {
			return t.contains(tbl.RowTypeOID, part)
		}
		return slices.ContainsFunc(tbl.Columns, func(c catalog.Column) bool { return !c.Dropped && t.contains(t.columnType(tbl, c), part) })
	}
	if sub := t.c.RangeSubtype(oid); sub != 0 {
		if r, ok := t.im.LookupRangeTypeByMultirangeOID(oid); ok {
			sub = r.OID // whose values are those of the multirange
		}
		return t.contains(sub, part)
	}
	info := t.c.Type(oid)
	switch {
	case info == nil:
		return false
	case info.TypType == 'd':
		return t.contains(info.BaseType, part)
	}
	return info.Elem != 0 && t.contains(info.Elem, part)
}

func (t *typeContents) columnType(tbl *catalog.Table, c catalog.Column) uint32 {
	return uint32(buildUserPGAttributeRow(t.im, tbl, c)[2].Int)
}

// refuseMemberOfItself is the case of CheckAttributeType for the row type own.
func (t *typeContents) refuseMemberOfItself(typ, own uint32) error {
	if own == 0 || !t.contains(typ, own) {
		return nil
	}
	return &ExecError{Code: "42P16", Message: fmt.Sprintf("composite type %s cannot be made a member of itself", t.c.FormatTypeBE(own))}
}

// usedByColumns is find_composite_type_dependencies: the error, whose message gets the
// name of the column, if values of the type are stored anywhere.
func (t *typeContents) usedByColumns(typ uint32, message string) error {
	if t.im == nil || typ == 0 {
		return nil
	}
	refuse := func(rel, column string) error {
		return &ExecError{Code: "0A000", Message: fmt.Sprintf(message, rel+"."+column)}
	}
	tables := t.im.UserRelations(t.db)
	slices.SortFunc(tables, func(a, b *catalog.Table) int { return cmp.Compare(a.OID, b.OID) })
	for _, tbl := range tables {
		if !strings.Contains("rmp", catalog.TableRelkind(tbl)) {
			continue // no storage; one that has its row type is found by itself
		}
		for _, c := range tbl.Columns {
			if !c.Dropped && t.contains(t.columnType(tbl, c), typ) {
				return refuse(tbl.Name, c.Name)
			}
		}
		for _, idx := range t.im.IndexesOnTable(tbl, t.db) {
			if !slices.ContainsFunc(idx.ColExprs, func(e *parser.Expr) bool { return e != nil }) {
				continue
			}
			keys, _ := IndexKeyRelation(t.im, idx)
			for _, c := range keys.Columns {
				if c.Type.Name != "" && t.contains(t.columnType(keys, c), typ) {
					return refuse(idx.Name, c.Name)
				}
			}
		}
	}
	return nil
}

// droppedAttributeRow is the row that RemoveAttributeById leaves of an attribute.
func droppedAttributeRow(ct *catalog.CompositeType, f catalog.CompositeField, attnum int) Row {
	row := buildUserPGAttributeRowForCompositeField(nil, ct, catalog.CompositeField{Name: f.Name, ColType: "int4"}, attnum)
	storage := "p"
	if f.Len < 0 {
		storage = "x"
	}
	row[2], row[3] = NewIntDatum(0), NewIntDatum(int64(f.Len))
	row[7] = NewBoolDatum(f.Len == 1 || f.Len == 2 || f.Len == 4 || f.Len == 8 && f.Align == 'd')
	row[8], row[9] = NewStringDatum(string(f.Align)), NewStringDatum(storage)
	row[16] = NewBoolDatum(true)
	return row
}

// refuseUsedRowType is the check of ATRewriteTables for a change that needs new values in
// the rows of tbl: they would be needed in the columns with its row type, too.
func refuseUsedRowType(ctx *Context, tbl *catalog.Table) error {
	kind := "table"
	if tbl.ForeignServerName != "" {
		kind = "foreign table"
	}
	return newTypeContents(ctx).usedByColumns(tbl.RowTypeOID, "cannot alter "+kind+" \""+tbl.Name+"\" because column \"%s\" uses its row type")
}
