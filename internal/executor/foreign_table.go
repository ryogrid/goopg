package executor

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
)

// A foreign table has no local storage. The planner and the utility commands
// refuse what its wrapper cannot do; the checks here are the last line, at the
// point where a relation's heap would be read or written.

// requireForeignRoutine is optimizer.RequireForeignRoutine with the executor's
// error type.
func requireForeignRoutine(ctx *Context, tbl *catalog.Table) error {
	if tbl == nil || tbl.ForeignServerName == "" {
		return nil
	}
	return planErrorAsExec(optimizer.RequireForeignRoutine(ctxPlanCatalog(ctx), tbl))
}

func planErrorAsExec(err error) error {
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		return &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint, Pos: pe.Pos}
	}
	return err
}

// refuseForeignTarget is CheckValidResultRel for targets that are known only at
// run time; refused is one of optimizer's Foreign*Refused messages.
func refuseForeignTarget(ctx *Context, refused string, tbls ...*catalog.Table) error {
	for _, tbl := range tbls {
		if tbl == nil || tbl.ForeignServerName == "" {
			continue
		}
		if err := requireForeignRoutine(ctx, tbl); err != nil {
			return err
		}
		return &ExecError{Code: "0A000", Message: fmt.Sprintf(refused, tbl.Name)}
	}
	return nil
}

// refuseForeignHeap is called with every relation whose heap an operator is
// about to scan, change or insert into.
func refuseForeignHeap(ctx *Context, tbls ...*catalog.Table) error {
	for _, tbl := range tbls {
		if tbl == nil || tbl.ForeignServerName == "" {
			continue
		}
		if err := requireForeignRoutine(ctx, tbl); err != nil {
			return err
		}
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("foreign table \"%s\" has no local storage", tbl.Name)}
	}
	return nil
}

// relkindNotSupportedDetail is errdetail_relkind_not_supported (pg_class.c)
// for the relation kinds of the table registry.
func relkindNotSupportedDetail(tbl *catalog.Table) string {
	return map[string]string{
		"r": "This operation is not supported for tables.",
		"p": "This operation is not supported for partitioned tables.",
		"m": "This operation is not supported for materialized views.",
		"v": "This operation is not supported for views.",
		"S": "This operation is not supported for sequences.",
		"f": "This operation is not supported for foreign tables.",
	}[catalog.TableRelkind(tbl)]
}

// wrongRelkind is the 42809 of a command that does not take this kind of
// relation.
func wrongRelkind(tbl *catalog.Table, format string) error {
	return &ExecError{Code: "42809", Message: fmt.Sprintf(format, tbl.Name), Detail: relkindNotSupportedDetail(tbl)}
}

// relationTree is find_all_inheritors: tbl and every inheritance child and
// partition below it.
func relationTree(ctx *Context, tbl *catalog.Table) []*catalog.Table {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return []*catalog.Table{tbl}
	}
	tree := []*catalog.Table{tbl}
	seen := map[uint32]bool{tbl.OID: true}
	for i := 0; i < len(tree); i++ {
		for _, child := range collectInheritanceAndPartitionChildren(im, tree[i]) {
			if !seen[child.OID] {
				seen[child.OID] = true
				tree = append(tree, child)
			}
		}
	}
	return tree
}

// checkForeignTruncate is truncate_check_rel's foreign-table arm for tbl and,
// unless only, its descendants.
func checkForeignTruncate(ctx *Context, tbl *catalog.Table, only bool) error {
	tree := []*catalog.Table{tbl}
	if !only {
		tree = relationTree(ctx, tbl)
	}
	for _, t := range tree {
		if t.ForeignServerName == "" {
			continue
		}
		if err := requireForeignRoutine(ctx, t); err != nil {
			return err
		}
		if _, _, err := foreignTruncateRoutine(ctx, t); err != nil {
			return err
		}
	}
	return nil
}

func foreignTruncateRoutine(ctx *Context, tbl *catalog.Table) (FdwModifyRoutine, *catalog.ForeignServer, error) {
	srv, routine, err := optimizer.ForeignRoutineOf(ctxPlanCatalog(ctx), tbl)
	if err != nil {
		return nil, nil, planErrorAsExec(err)
	}
	r, ok := routine.(FdwModifyRoutine)
	if !ok {
		return nil, nil, &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot truncate foreign table \"%s\"", tbl.Name)}
	}
	return r, srv, nil
}

// truncateForeign is the part of ExecuteTruncateGuts that has each server empty
// its tables. Unlike there it comes before the local tables, which an error could
// not always bring back.
func truncateForeign(ctx *Context, entries []*truncateTableEntry, cascade, restartSeqs bool) error {
	type group struct {
		routine FdwModifyRoutine
		srv     *catalog.ForeignServer
		tables  []*catalog.Table
	}
	var groups []*group
	seen := map[uint32]bool{}
	for _, e := range entries {
		tree := []*catalog.Table{e.tbl}
		if !e.only {
			tree = relationTree(ctx, e.tbl)
		}
		for _, t := range tree {
			if t.ForeignServerName == "" || seen[t.OID] {
				continue
			}
			seen[t.OID] = true
			routine, srv, err := foreignTruncateRoutine(ctx, t)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(groups, func(g *group) bool { return g.srv.OID == srv.OID })
			if i < 0 {
				i, groups = len(groups), append(groups, &group{routine: routine, srv: srv})
			}
			groups[i].tables = append(groups[i].tables, t)
		}
	}
	for _, g := range groups {
		if err := g.routine.ExecForeignTruncate(ctx, g.srv, g.tables, cascade, restartSeqs); err != nil {
			return err
		}
	}
	return nil
}

// foreignPartitionIndexError refuses a foreign partition of a partitioned
// table that has a unique index (DefineRelation, AttachPartitionEnsureIndexes).
func (o *ddlOp) foreignPartitionIndexError(parent *catalog.Table, attached string) error {
	for _, idx := range o.ctx.Catalog.IndexesOnTable(parent, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if !idx.Unique && !idx.Primary {
			continue
		}
		if attached != "" {
			return &ExecError{Code: "42809",
				Message: fmt.Sprintf("cannot attach foreign table \"%s\" as partition of partitioned table \"%s\"", attached, parent.Name),
				Detail:  fmt.Sprintf("Partitioned table \"%s\" contains unique indexes.", parent.Name)}
		}
		return &ExecError{Code: "42809",
			Message: fmt.Sprintf("cannot create foreign partition of partitioned table \"%s\"", parent.Name),
			Detail:  fmt.Sprintf("Table \"%s\" contains indexes that are unique.", parent.Name)}
	}
	return nil
}

// uniqueOnForeignPartition refuses an index of ALTER TABLE ... ADD PRIMARY KEY
// or UNIQUE that would need one on a foreign partition (DefineIndex). The error
// names the direct parent of the first one found.
func (o *ddlOp) uniqueOnForeignPartition(tbl *catalog.Table) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || tbl.PartitionMethod == "" {
		return nil
	}
	for _, part := range im.PartitionChildren(tbl.OID, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)) {
		if part.ForeignServerName != "" {
			return uniqueWithForeignPartitions(tbl)
		}
		if err := o.uniqueOnForeignPartition(part); err != nil {
			return err
		}
	}
	return nil
}

func uniqueWithForeignPartitions(tbl *catalog.Table) error {
	return &ExecError{Code: "42809",
		Message: fmt.Sprintf("cannot create unique index on partitioned table \"%s\"", tbl.Name),
		Detail:  fmt.Sprintf("Table \"%s\" contains partitions that are foreign tables.", tbl.Name)}
}

// checkAttachedRelation holds ATExecAttachPartition's checks of persistence
// and of the columns, which must be the parent's.
func checkAttachedRelation(cat catalog.Catalog, parent, child *catalog.Table) error {
	if parent.Temp != child.Temp {
		msg := "cannot attach a permanent relation as partition of temporary relation \"%s\""
		if child.Temp {
			msg = "cannot attach a temporary relation as partition of permanent relation \"%s\""
		}
		return &ExecError{Code: "42809", Message: fmt.Sprintf(msg, parent.Name)}
	}
	for _, c := range child.Columns {
		if !c.Dropped && !slices.ContainsFunc(parent.Columns, func(p catalog.Column) bool { return !p.Dropped && p.Name == c.Name }) {
			return &ExecError{Code: "42804",
				Message: fmt.Sprintf("table \"%s\" contains column \"%s\" not found in parent \"%s\"", child.Name, c.Name, parent.Name),
				Detail:  "The new partition may contain only the columns present in parent."}
		}
	}
	return checkMergedColumns(cat, parent, child)
}

// checkMergedColumns holds MergeAttributesIntoExisting's checks of the columns
// of a table that becomes a child or a partition of parent.
func checkMergedColumns(cat catalog.Catalog, parent, child *catalog.Table) error {
	for _, p := range parent.Columns {
		if p.Dropped {
			continue
		}
		i := slices.IndexFunc(child.Columns, func(c catalog.Column) bool { return !c.Dropped && c.Name == p.Name })
		if i < 0 {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("child table is missing column \"%s\"", p.Name)}
		}
		want, got := buildUserPGAttributeRow(cat, parent, p), buildUserPGAttributeRow(cat, child, child.Columns[i])
		differs := func(attr string) bool {
			at := slices.IndexFunc(pgAttributeColumnsPG18(), func(c catalog.Column) bool { return c.Name == attr })
			return want[at].Int != got[at].Int
		}
		if differs("atttypid") || differs("atttypmod") {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("child table \"%s\" has different type for column \"%s\"", child.Name, p.Name)}
		}
		if differs("attcollation") {
			return &ExecError{Code: "42P21", Message: fmt.Sprintf("child table \"%s\" has different collation for column \"%s\"", child.Name, p.Name)}
		}
		c := &child.Columns[i]
		named := func(t *catalog.Table) bool {
			return slices.ContainsFunc(t.NotNullConstraints, func(n catalog.NamedNotNullConstraint) bool {
				return strings.EqualFold(n.ColName, p.Name) && !(t == parent && n.NoInherit)
			})
		}
		if named(parent) && !c.NotNull && !named(child) {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("column \"%s\" in child table \"%s\" must be marked NOT NULL", p.Name, child.Name)}
		}
		if p.GeneratedAlways && !c.GeneratedAlways {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("column \"%s\" in child table must be a generated column", p.Name)}
		}
		if c.GeneratedAlways && !p.GeneratedAlways {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("column \"%s\" in child table must not be a generated column", p.Name)}
		}
		if p.GeneratedAlways && p.GeneratedVirtual != c.GeneratedVirtual {
			kind := func(virtual bool) string {
				if virtual {
					return "VIRTUAL"
				}
				return "STORED"
			}
			return &ExecError{Code: "42804", Message: fmt.Sprintf("column \"%s\" inherits from generated column of different kind", p.Name),
				Detail: fmt.Sprintf("Parent column is %s, child column is %s.", kind(p.GeneratedVirtual), kind(c.GeneratedVirtual))}
		}
	}
	return nil
}

// foreignAllowedAlterAction says which ALTER TABLE subcommands list
// ATT_FOREIGN_TABLE in ATPrepCmd.
func foreignAllowedAlterAction(kind parser.AlterTableActionKind) bool {
	switch kind {
	case parser.AlterTableSetCompression,
		parser.AlterTableSetReloptions,
		parser.AlterTableResetReloptions,
		parser.AlterTableAttachPartition,
		parser.AlterTableDetachPartition,
		parser.AlterTableReplicaIdentity,
		parser.AlterTableClusterOn,
		parser.AlterTableSetWithoutCluster,
		parser.AlterTableEnableRowSecurity,
		parser.AlterTableDisableRowSecurity,
		parser.AlterTableForceRowSecurity,
		parser.AlterTableNoForceRowSecurity,
		parser.AlterTableEnableDisableRule,
		parser.AlterTableAlterConstraint,
		parser.AlterTableSetTablespace,
		parser.AlterTableSetAccessMethod,
		parser.AlterTableAddOf,
		parser.AlterTableDropOf:
		return false
	}
	return true
}

// foreignTableConstraint refuses the index-backed and referential constraints
// (transformTableConstraint's cxt->isforeign checks).
func foreignTableConstraint(kind string, pos int) error {
	return &ExecError{Code: "0A000", Pos: pos, Message: kind + " constraints are not supported on foreign tables"}
}

// heapBlocks is the number of pages an ALTER TABLE has to scan or rewrite:
// none for a foreign table (ATRewriteTables skips relations without storage).
func (o *ddlOp) heapBlocks(tbl *catalog.Table) (storage.BlockNumber, error) {
	if tbl.ForeignServerName != "" {
		return 0, nil
	}
	return o.ctx.Pool.NBlocks(o.ctx.Catalog.RelFileNode(tbl))
}

// referencedOID is the OID of the table that a foreign key names, or 0 if there is
// none.
func referencedOID(ctx *Context, ref parser.ObjectName) uint32 {
	if tbl, ok := lookupTableOnSearchPath(ctx, ref, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); ok {
		return tbl.OID
	}
	return 0
}

// checkForeignReferenced refuses a FOREIGN KEY that references a foreign table
// or a partitioned table with a foreign partition (addFkConstraint).
func checkForeignReferenced(ctx *Context, ref parser.ObjectName) error {
	tbl, ok := lookupTableOnSearchPath(ctx, ref, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok {
		return nil // the caller reports the missing relation
	}
	refs := []*catalog.Table{tbl}
	if tbl.PartitionMethod != "" {
		refs = relationTree(ctx, tbl)
	}
	for _, t := range refs {
		if t.ForeignServerName != "" {
			return &ExecError{Code: "42809", Message: fmt.Sprintf("referenced relation \"%s\" is not a table", t.Name)}
		}
	}
	return nil
}

// checkReferencedPersistence is the check of ATAddForeignKeyConstraint on the
// persistence of the two tables.
func checkReferencedPersistence(temp, unlogged bool, ref *catalog.Table) error {
	msg := ""
	switch {
	case temp:
		if !ref.Temp {
			msg = "constraints on temporary tables may reference only temporary tables"
		}
	case unlogged:
		if ref.Temp {
			msg = "constraints on unlogged tables may reference only permanent or unlogged tables"
		}
	case ref.Temp || ref.Unlogged:
		msg = "constraints on permanent tables may reference only permanent tables"
	}
	if msg == "" {
		return nil
	}
	return &ExecError{Code: "42P16", Message: msg}
}

// checkCreateReferences is checkReferencedPersistence for a table to be made.
func (o *ddlOp) checkCreateReferences(s *parser.CreateTableStmt) error {
	refs := []parser.ObjectName{}
	for _, c := range s.Columns {
		if c.RefTable.Name != "" {
			refs = append(refs, c.RefTable)
		}
	}
	for _, fk := range s.TableForeignKeys {
		refs = append(refs, fk.RefTable)
	}
	for _, ref := range refs {
		if s.Temporary && ref.Name == s.Name.Name && (ref.Schema == "" || o.isOwnTempSchema(ref.Schema)) {
			continue // the table itself
		}
		if tbl, ok := lookupTableOnSearchPath(o.ctx, ref, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); ok {
			if err := checkReferencedPersistence(s.Temporary, s.Unlogged, tbl); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkForeignTableConstraints refuses in CREATE FOREIGN TABLE the constraints
// a foreign table cannot have.
func checkForeignTableConstraints(s *parser.CreateTableStmt) error {
	for _, c := range s.Columns {
		switch {
		case c.Primary:
			return foreignTableConstraint("primary key", c.KeyConstraintPos)
		case c.Unique:
			return foreignTableConstraint("unique", c.KeyConstraintPos)
		case c.RefTable.Name != "":
			return foreignTableConstraint("foreign key", c.KeyConstraintPos)
		}
	}
	switch poc := s.PartitionOf; {
	case poc != nil && len(poc.UniqueColumns) > 0:
		return foreignTableConstraint("unique", 0)
	case len(s.PrimaryKey) > 0:
		return foreignTableConstraint("primary key", s.KeyConstraintPos)
	case len(s.TableUniques) > 0:
		return foreignTableConstraint("unique", s.KeyConstraintPos)
	case len(s.TableExclusions) > 0:
		return foreignTableConstraint("exclusion", s.KeyConstraintPos)
	case len(s.TableForeignKeys) > 0:
		return foreignTableConstraint("foreign key", s.KeyConstraintPos)
	}
	for _, nc := range s.NamedConstraints {
		switch {
		case nc.IsPrimary:
			return foreignTableConstraint("primary key", s.KeyConstraintPos)
		case nc.IsExclusion:
			return foreignTableConstraint("exclusion", s.KeyConstraintPos)
		default:
			return foreignTableConstraint("unique", s.KeyConstraintPos)
		}
	}
	return nil
}

// checkNoForeignOptions refuses column OPTIONS in a CREATE TABLE that is not
// CREATE FOREIGN TABLE (transformColumnDefinition).
func checkNoForeignOptions(s *parser.CreateTableStmt) error {
	for _, c := range s.Columns {
		if len(c.FDWOptions) > 0 {
			return notForeignTable(s.Name.Name)
		}
	}
	return nil
}

func notForeignTable(name string) error {
	return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a foreign table", name)}
}

// checkForeignTableDef holds the checks of CreateForeignTable and of the
// column options. goopg does them before the relation exists.
func (o *ddlOp) checkForeignTableDef(s *parser.CreateTableStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	srv, err := d.server(s.ForeignServer)
	if err != nil {
		return err
	}
	fdw, err := serverWrapper(d.im, srv)
	if err != nil {
		return err
	}
	for _, c := range s.Columns {
		if err := d.checkColumnType(c.Type); err != nil {
			return err
		}
		if len(c.FDWOptions) > 0 {
			if _, err := transformGenericOptions(o.ctx, fdwOptionsCatalogAttribute, nil, c.FDWOptions, fdw.ValidatorOID); err != nil {
				return err
			}
		}
	}
	if err := d.checkServerUsage(d.role, srv); err != nil {
		return err
	}
	_, err = transformGenericOptions(o.ctx, fdwOptionsCatalogForeignTbl, nil, s.ForeignOptions, fdw.ValidatorOID)
	return err
}

// checkColumnType is the error of typenameTypeId for a type that does not
// exist. CREATE TABLE lets such names pass; the types that IMPORT FOREIGN SCHEMA
// finds on another server have to be checked.
func (d *foreignDDL) checkColumnType(t parser.ColumnType) error {
	builtin := t.Schema == "" || t.Schema == "pg_catalog"
	if t.Name == "" || builtin && isBuiltinTypeName(t.Name) || t.Schema != "pg_catalog" && isKnownUserType(d.im, t.Name) {
		return nil
	}
	switch strings.ToLower(t.Name) {
	case "serial", "serial2", "serial4", "serial8", "bigserial", "smallserial":
		if t.Schema == "" {
			return nil // transformColumnDefinition replaces it by an integer type
		}
	}
	name := parser.ObjectName{Schema: t.Schema, Name: t.Name}
	if _, ok := ctxPlanCatalog(d.ctx).LookupTable(name); ok {
		return nil // its row type
	}
	return &ExecError{Code: "42704", Pos: t.Pos(), Message: fmt.Sprintf("type \"%s\" does not exist", name.String())}
}

// alterForeignOptions is transformGenericOptions for the options of a foreign
// table or one of its columns.
func (o *ddlOp) alterForeignOptions(tbl *catalog.Table, catalogOID uint32, old []string, changes []parser.FDWOptionChange) ([]string, error) {
	d, err := o.foreignDDL()
	if err != nil {
		return nil, err
	}
	srv, err := d.server(tbl.ForeignServerName)
	if err != nil {
		return nil, err
	}
	fdw, err := serverWrapper(d.im, srv)
	if err != nil {
		return nil, err
	}
	return transformGenericOptions(o.ctx, catalogOID, old, changes, fdw.ValidatorOID)
}

// checkMaintainsTable is the relkind check of RangeVarCallbackMaintainsTable.
func checkMaintainsTable(ctx *Context, tbl *catalog.Table) error {
	switch catalog.TableRelkind(tbl) {
	case "r", "m", "p":
		if !maintenancePermitted(ctx, tbl) {
			kind := "table"
			if tbl.IsMatView {
				kind = "materialized view"
			}
			return permissionDeniedFor(kind, tbl.Name)
		}
		return nil
	}
	return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is not a table or materialized view", tbl.Name)}
}
