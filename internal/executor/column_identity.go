package executor

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// changeColumn changes one column of tbl in a copy, which a ROLLBACK drops,
// and writes the catalog rows.
func (o *ddlOp) changeColumn(tbl *catalog.Table, at int, change func(*catalog.Column)) error {
	cols := tbl.Columns
	recordCatalogUndo(o.ctx, func() { tbl.Columns = cols })
	tbl.Columns = slices.Clone(cols)
	change(&tbl.Columns[at])
	return rewriteTableCatalogRows(o.ctx, tbl)
}

// alteredColumn is the lookup that the ATExec functions begin with.
func alteredColumn(tbl *catalog.Table, name string) (int, error) {
	if isSystemColumn(name) {
		return 0, &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot alter system column \"%s\"", name)}
	}
	for i := range tbl.Columns {
		if tbl.Columns[i].Name == name && !tbl.Columns[i].Dropped {
			return i, nil
		}
	}
	return 0, &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", name, tbl.Name)}
}

func (o *ddlOp) partitionsOf(tbl *catalog.Table) []*catalog.Table {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || tbl.PartitionMethod == "" {
		return nil
	}
	return im.PartitionChildren(tbl.OID, ctxSeqDBOid(o.ctx))
}

// checkIdentityTarget has the checks that ADD, SET and DROP of an identity
// begin with. verb is "add identity to a", "change identity" and so on.
func (o *ddlOp) checkIdentityTarget(tbl *catalog.Table, verb string, only bool) error {
	if only && tbl.PartitionMethod != "" {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot %s column of only the partitioned table", verb),
			Hint: "Do not specify the ONLY keyword."}
	}
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok && im.IsPartitionChild(tbl.OID) {
		return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot %s column of a partition", verb)}
	}
	return nil
}

// addIdentity is ATExecAddIdentity with the sequence that
// transformAlterTableStmt makes for it.
func (o *ddlOp) addIdentity(tbl *catalog.Table, act parser.AlterTableAction, only bool) error {
	at, err := alteredColumn(tbl, act.ColumnName)
	if err != nil && !isSystemColumn(act.ColumnName) {
		return err
	}
	// The sequence comes first in PostgreSQL.
	if err != nil || !isIdentityType(tbl.Columns[at].Type) && !catalog.IsSerialTypeName(tbl.Columns[at].Type.Name) {
		return errIdentityType()
	}
	if err := o.checkIdentityTarget(tbl, "add identity to a", only); err != nil {
		return err
	}
	c := &tbl.Columns[at]
	if !c.NotNull {
		return &ExecError{Code: "55000",
			Message: fmt.Sprintf("column \"%s\" of relation \"%s\" must be declared NOT NULL before identity can be added", c.Name, tbl.Name)}
	}
	for _, nn := range tbl.NotNullConstraints {
		if nn.NotValid && nn.ColName == c.Name {
			return &ExecError{Code: "55000",
				Message: fmt.Sprintf("incompatible NOT VALID constraint \"%s\" on relation \"%s\"", nn.Name, tbl.Name),
				Hint:    "You might need to validate it using ALTER TABLE ... VALIDATE CONSTRAINT."}
		}
	}
	if c.IdentityColumn {
		return &ExecError{Code: "55000",
			Message: fmt.Sprintf("column \"%s\" of relation \"%s\" is already an identity column", c.Name, tbl.Name)}
	}
	if c.DefaultExpr != nil || c.GeneratedExpr != "" || catalog.IsSerialTypeName(c.Type.Name) {
		return &ExecError{Code: "55000",
			Message: fmt.Sprintf("column \"%s\" of relation \"%s\" already has a default value", c.Name, tbl.Name)}
	}
	if err := o.markIdentity(tbl, act.ColumnName, true, act.Column.IdentityAlways); err != nil {
		return err
	}
	options := identityOptions(&act.Column)
	return o.createColumnSequence(o.columnSequenceName(tbl, tbl.Columns[at].Name, options), tbl, tbl.Columns[at], options)
}

func errIdentityType() error {
	return &ExecError{Code: "22023", Message: "identity column type must be smallint, integer, or bigint"}
}

// markIdentity sets attidentity in a table and its partitions. Children by
// INHERITS do not inherit it.
func (o *ddlOp) markIdentity(tbl *catalog.Table, column string, identity, always bool) error {
	at, err := alteredColumn(tbl, column)
	if err != nil {
		return err
	}
	if err := o.changeColumn(tbl, at, func(c *catalog.Column) {
		c.IdentityColumn, c.IdentityAlways = identity, identity && always
	}); err != nil {
		return err
	}
	for _, p := range o.partitionsOf(tbl) {
		if err := o.markIdentity(p, column, identity, always); err != nil {
			return err
		}
	}
	return nil
}

// dropPartitionIdentity takes the identity columns from a partition that is
// detached; the sequence is that of the parent.
func (o *ddlOp) dropPartitionIdentity(part *catalog.Table) error {
	for _, c := range part.Columns {
		if c.Dropped || !c.IdentityColumn {
			continue
		}
		if err := o.markIdentity(part, c.Name, false, false); err != nil {
			return err
		}
	}
	return nil
}

func notIdentityColumn(tbl *catalog.Table, column string) error {
	return &ExecError{Code: "55000", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" is not an identity column", column, tbl.Name)}
}

// setIdentity is ATExecSetIdentity and the ALTER SEQUENCE of the options.
func (o *ddlOp) setIdentity(tbl *catalog.Table, act parser.AlterTableAction, only bool) error {
	if err := o.checkIdentityTarget(tbl, "change identity", only); err != nil {
		return err
	}
	if act.Identity.Conflict {
		return &ExecError{Code: "42601", Message: "conflicting or redundant options"}
	}
	at, err := alteredColumn(tbl, act.ColumnName)
	if err != nil {
		return err
	}
	if !tbl.Columns[at].IdentityColumn {
		return notIdentityColumn(tbl, act.ColumnName)
	}
	dbOid := ctxSeqDBOid(o.ctx)
	name := columnSequence(o.ctx.Catalog, tbl, tbl.Columns[at].Name, dbOid)
	rel := sequenceRelation(o.ctx.Catalog, name, dbOid)
	if rel == nil {
		return &ExecError{Code: "XX000", Message: "no owned sequence found"}
	}
	if act.Identity.Generated != "" {
		always := act.Identity.Generated == "always"
		if err := o.markIdentity(tbl, act.ColumnName, true, always); err != nil {
			return err
		}
		saveSequences(o.ctx, false, dbOid, name)
		kind := byte(1)
		if always {
			kind = 2
		}
		SetSequenceColumnMarker(name, "", kind, dbOid)
	}
	if *act.Identity.Sequence == (parser.AlterSequenceStmt{}) {
		return nil
	}
	options := *act.Identity.Sequence
	options.Name = parser.ObjectName{Schema: cmp.Or(rel.Schema, "public"), Name: rel.Name}
	return o.execAlterSequence(&options)
}

// dropIdentity is ATExecDropIdentity.
func (o *ddlOp) dropIdentity(tbl *catalog.Table, act parser.AlterTableAction, only bool) error {
	if err := o.checkIdentityTarget(tbl, "drop identity from a", only); err != nil {
		return err
	}
	at, err := alteredColumn(tbl, act.ColumnName)
	if err != nil {
		return err
	}
	if !tbl.Columns[at].IdentityColumn {
		if !act.IfExists {
			return notIdentityColumn(tbl, act.ColumnName)
		}
		o.ctx.AddNotice(fmt.Sprintf("column \"%s\" of relation \"%s\" is not an identity column, skipping", act.ColumnName, tbl.Name))
		return nil
	}
	dbOid := ctxSeqDBOid(o.ctx)
	name := columnSequence(o.ctx.Catalog, tbl, tbl.Columns[at].Name, dbOid)
	if err := o.markIdentity(tbl, act.ColumnName, false, false); err != nil {
		return err
	}
	if rel := sequenceRelation(o.ctx.Catalog, name, dbOid); rel != nil {
		return o.dropSequence(rel, dbOid)
	}
	return nil
}

// dropSequence removes a sequence that nothing depends on.
func (o *ddlOp) dropSequence(rel *catalog.Table, dbOid uint32) error {
	name := sequenceName(rel)
	saveSequences(o.ctx, false, dbOid, name)
	DropSequence(name, dbOid)
	if o.ctx.WAL != nil {
		dropSequenceCatalogHeapRow(o.ctx, localSeqName(name), dbOid)
	}
	dropSequenceRelation(o.ctx, rel.ExplicitName(), dbOid)
	return nil
}

func notGeneratedColumn(tbl *catalog.Table, column string) error {
	return &ExecError{Code: "55000", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" is not a generated column", column, tbl.Name)}
}

func virtualColumnDetail(tbl *catalog.Table, column string) string {
	return fmt.Sprintf("Column \"%s\" of relation \"%s\" is a virtual generated column.", column, tbl.Name)
}

// setExpression is ATExecSetExpression for a table and its children.
func (o *ddlOp) setExpression(tbl *catalog.Table, act parser.AlterTableAction, only bool) error {
	targets := []*catalog.Table{tbl}
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok && !only {
		targets = append(targets, allDescendants(im, tbl, 0)...)
	}
	for _, t := range targets {
		at, err := alteredColumn(t, act.ColumnName)
		if err != nil {
			return err
		}
		c := &t.Columns[at]
		if c.GeneratedExpr == "" {
			return notGeneratedColumn(t, c.Name)
		}
		if c.GeneratedVirtual {
			what := ""
			if len(t.NamedChecks) > 0 {
				what = "with check constraints"
			} else if o.isPublished(t) {
				what = "that are part of a publication"
			}
			if what != "" {
				return &ExecError{Code: "0A000", Detail: virtualColumnDetail(t, c.Name),
					Message: "ALTER TABLE / SET EXPRESSION is not supported for virtual generated columns in tables " + what}
			}
		}
		changed := *c
		changed.GeneratedExpr = act.Column.GeneratedExpr
		generated, err := bindGenerated(o.ctx, changed, t.Name, t.Columns)
		if err != nil {
			return err
		}
		if err := o.alterColumnType(t, &columnTypeChange{column: c.Name, generated: generated}); err != nil {
			return withoutPosition(err)
		}
	}
	return nil
}

// dropExpression is ATPrepDropExpression and ATExecDropExpression: the column
// keeps its values.
func (o *ddlOp) dropExpression(tbl *catalog.Table, act parser.AlterTableAction, only bool) error {
	if only && o.hasInheritanceChildren(tbl) {
		return &ExecError{Code: "0A000", Message: "ALTER TABLE / DROP EXPRESSION must be applied to child tables too"}
	}
	if _, err := alteredColumn(tbl, act.ColumnName); err != nil {
		return err
	}
	if o.colStillInherited(tbl, act.ColumnName) {
		return &ExecError{Code: "42P16", Message: "cannot drop generation expression from inherited column"}
	}
	targets := []*catalog.Table{tbl}
	if im, ok := underlyingInMemory(o.ctx.Catalog); ok {
		targets = append(targets, allDescendants(im, tbl, 0)...)
	}
	for _, t := range targets {
		at, err := alteredColumn(t, act.ColumnName)
		if err != nil {
			return err
		}
		c := &t.Columns[at]
		if c.GeneratedVirtual && c.GeneratedExpr != "" {
			return &ExecError{Code: "0A000", Message: "ALTER TABLE / DROP EXPRESSION is not supported for virtual generated columns",
				Detail: virtualColumnDetail(t, c.Name)}
		}
		if c.GeneratedExpr == "" {
			if !act.IfExists {
				return notGeneratedColumn(t, c.Name)
			}
			o.ctx.AddNotice(fmt.Sprintf("column \"%s\" of relation \"%s\" is not a generated column, skipping", c.Name, t.Name))
			continue
		}
		if err := o.changeColumn(t, at, func(c *catalog.Column) {
			c.GeneratedExpr, c.GeneratedAlways, c.GeneratedVirtual, c.StoredExpr = "", false, false, ""
		}); err != nil {
			return err
		}
	}
	return nil
}

// isPublished reports whether a publication names the table itself.
func (o *ddlOp) isPublished(tbl *catalog.Table) bool {
	if o.ctx.PubSub == nil {
		return false
	}
	name := qualifiedTableName(tbl.ExplicitName())
	return slices.ContainsFunc(o.ctx.PubSub.Publications(), func(p *catalog.Publication) bool {
		return catalog.NamespaceDBOid(p.DBOid) == ctxSeqDBOid(o.ctx) && slices.Contains(p.Tables, name)
	})
}
