package executor

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// columnFromDef makes the catalog column of a column definition, for CREATE
// TABLE and ADD COLUMN (BuildDescForRelation).
func (o *ddlOp) columnFromDef(table string, temp bool, c parser.ColumnDef) (catalog.Column, error) {
	if err := checkColumnType(o.ctx, c.Type); err != nil {
		return catalog.Column{}, err
	}
	if err := checkAttributeType(o.ctx, c.Name, c.Type); err != nil {
		return catalog.Column{}, err
	}
	// USAGE on every column type (M0148-0001j3).
	if err := o.checkTypeFor(temp, c.Type.Name); err != nil {
		return catalog.Column{}, err
	}
	typ, declared, err := resolveDomainColumnType(o.ctx, catalog.Type{Name: c.Type.Name, Args: c.Type.Args, IsArray: c.Type.IsArray}, c.Type.Schema, c.Type.Pos())
	if err != nil {
		return catalog.Column{}, err
	}
	if err := columnConflict(table, c); err != nil {
		return catalog.Column{}, err
	}
	if c.IdentityColumn && !isIdentityType(typ) {
		return catalog.Column{}, &ExecError{Code: "22023", Message: "identity column type must be smallint, integer, or bigint"}
	}
	col := catalog.Column{
		Name:              c.Name,
		Type:              catalog.Type{Name: typ.Name, Args: append([]int64(nil), typ.Args...), IsArray: typ.IsArray, RowTypeOID: typ.RowTypeOID},
		DeclaredTypeName:  declared,
		NotNull:           c.NotNull || c.IdentityColumn || catalog.IsSerialTypeName(c.Type.Name),
		GeneratedExpr:     c.GeneratedExpr,
		GeneratedAlways:   c.GeneratedAlways,
		GeneratedVirtual:  c.GeneratedVirtual,
		DefaultExpr:       typedDefault(typ, c.DefaultExpr),
		IdentityColumn:    c.IdentityColumn,
		IdentityAlways:    c.IdentityAlways,
		Compression:       c.Compression,
		Collation:         c.Collation,
		FDWOptions:        newOptions(c.FDWOptions),
		Storage:           c.Storage,
	}
	if c.IdentityColumn {
		col.IdentityOptions = identityOptions(&c)
	}
	// GetAttributeStorage, GetAttributeCompression and transformColumnType.
	if err := validateColumnStorage(o.ctx.Catalog, col); err != nil {
		return col, err
	}
	if err := validateColumnCompression(o.ctx.Catalog, col); err != nil {
		return col, err
	}
	if err := checkColumnCollation(o.ctx, c.CollationRef(), c.Type, c.CollationPos()); err != nil {
		return col, err
	}
	return col, nil
}

func isIdentityType(t catalog.Type) bool {
	switch t.Name {
	case "int2", "smallint", "int4", "integer", "int", "int8", "bigint":
		return !t.IsArray
	}
	return false
}

// execAlterTableAddColumn is ATPrepAddColumn and ATExecAddColumn. It returns
// the constraints of the column definition as actions of their own, to be run
// when all columns are there (transformAlterTableStmt).
func (o *ddlOp) execAlterTableAddColumn(stmt *parser.AlterTableStmt, tbl *catalog.Table, act parser.AlterTableAction) ([]parser.AlterTableAction, error) {
	def := act.Column
	if len(def.FDWOptions) > 0 && tbl.ForeignServerName == "" {
		return nil, notForeignTable(tbl.Name)
	}
	// The order of these checks is PG's; none has an error position.
	if tbl.OfTypeOID != 0 && !o.ofTypedTable {
		return nil, &ExecError{Code: "42809", Message: "cannot add column to typed table"}
	}
	im, inMemory := o.ctx.Catalog.(*catalog.InMemory)
	// IsPartitionChild knows attached partitions, too; PartitionParentOID is 0
	// for them.
	if inMemory && im.IsPartitionChild(tbl.OID) {
		return nil, &ExecError{Code: "42809", Message: "cannot add column to a partition"}
	}
	if isSystemColumn(def.Name) {
		return nil, &ExecError{Code: "42701",
			Message: fmt.Sprintf("column name %q conflicts with a system column name", def.Name)}
	}
	if act.IfExists {
		if _, exists := o.ctx.Catalog.LookupColumn(tbl, def.Name); exists {
			o.ctx.AddNotice(fmt.Sprintf("column %q of relation %q already exists, skipping", def.Name, tbl.Name))
			return nil, nil
		}
	}
	children := o.hasInheritanceChildren(tbl)
	if stmt.Only && children {
		return nil, &ExecError{Code: "42P16", Message: "column must be added to child tables too"}
	}
	// ATPrepAddColumn's transform has made the sequence by now in PG, but it
	// refuses this before any row is touched.
	if def.IdentityColumn && children && len(tbl.PartitionKey) == 0 && tbl.PartitionMethod == "" {
		return nil, &ExecError{Code: "42P16", Message: "cannot recursively add identity column to table that has child tables"}
	}
	if tbl.ForeignServerName != "" {
		switch {
		case def.Primary:
			return nil, foreignTableConstraint("primary key", def.KeyConstraintPos)
		case def.Unique:
			return nil, foreignTableConstraint("unique", def.KeyConstraintPos)
		case def.RefTable.Name != "":
			return nil, foreignTableConstraint("foreign key", def.KeyConstraintPos)
		}
	}
	for _, c := range def.Constraints {
		if c.Check != nil {
			if err := validateCheckExprColumns(c.Check.Expr, tbl.Name, append(slices.Clone(tbl.Columns), catalog.Column{Name: def.Name})); err != nil {
				return nil, err
			}
		}
	}
	// AddRelationNewConstraints; before the column exists.
	if def.NotNullConstraintName != "" && o.fkConstraintNameInUse(tbl, def.NotNullConstraintName) {
		return nil, &ExecError{Code: "42710",
			Message: fmt.Sprintf("constraint %q for relation %q already exists", def.NotNullConstraintName, tbl.Name)}
	}
	if _, exists := o.ctx.Catalog.LookupColumn(tbl, def.Name); exists {
		return nil, &ExecError{Code: "42701",
			Message: fmt.Sprintf("column %q of relation %q already exists", def.Name, tbl.Name)}
	}

	col, err := o.columnFromDef(tbl.Name, tbl.Temp, def)
	if err != nil {
		return nil, err
	}
	if types := newTypeContents(o.ctx); types.im != nil {
		if err := types.refuseMemberOfItself(types.columnType(tbl, col), tbl.RowTypeOID); err != nil {
			return nil, err
		}
	}
	if err := validateDefaultExpr(col.DefaultExpr, 0, o.ctx); err != nil {
		return nil, withoutPosition(err)
	}
	if err := checkDefaultStorable(col.DefaultExpr); err != nil {
		return nil, err
	}
	if col.DefaultExpr, err = bindDefault(o.ctx, col.DefaultExpr, col); err != nil {
		return nil, withoutPosition(err)
	}
	if col.GeneratedExpr, err = bindGenerated(o.ctx, col, tbl.Name, append(slices.Clone(tbl.Columns), col)); err != nil {
		return nil, err
	}
	col.FDWOptions = nil
	if len(def.FDWOptions) > 0 {
		if col.FDWOptions, err = o.alterForeignOptions(tbl, fdwOptionsCatalogAttribute, nil, def.FDWOptions); err != nil {
			return nil, err
		}
	}
	add := &addedColumn{col: col, notNullNoInherit: def.NotNullNoInherit, notNullName: def.NotNullConstraintName}
	if add.notNullName == "" {
		add.notNullName = tbl.Name + "_" + def.Name + "_not_null"
	}
	if col.IdentityColumn || catalog.IsSerialTypeName(col.Type.Name) {
		add.sequence = o.columnSequenceName(tbl, col.Name, col.IdentityOptions)
	}
	if err := o.resolveAddedDefault(add); err != nil {
		return nil, err
	}
	if err := o.addColumnRecursive(tbl, add, true); err != nil {
		return nil, err
	}
	if o.ctx.TxnMgr != nil {
		o.ctx.TxnMgr.SetRelcacheInvalPending()
	}
	return columnConstraintActions(act), nil
}

// columnConstraintActions turns the constraints in the definition of an added
// column into ALTER TABLE actions, in the order their passes have in
// ATRewriteCatalogs: indexes, CHECK, FOREIGN KEY.
func columnConstraintActions(act parser.AlterTableAction) []parser.AlterTableAction {
	var keys, checks, foreignKeys []parser.AlterTableAction
	for _, k := range distinctKeys(act.Column.Constraints) {
		keys = append(keys, *constraintAction(k, act.Pos()))
	}
	for _, c := range act.Column.Constraints {
		if c.Check != nil {
			checks = append(checks, *constraintAction(c, act.Pos()))
		} else if c.ForeignKey != nil {
			foreignKeys = append(foreignKeys, *constraintAction(c, act.Pos()))
		}
	}
	return slices.Concat(keys, checks, foreignKeys)
}

// addedColumn is one ADD COLUMN on its way through the inheritance tree.
type addedColumn struct {
	col              catalog.Column
	notNullName      string
	notNullNoInherit bool
	sequence         parser.ObjectName // of a serial or identity column
	def              optimizer.Expr // the default, of the domain if the column has none
	once             bool           // def has one value for all rows
	value            Datum          // that value
}

// resolveAddedDefault finds what the existing rows get in the column. A
// default that is not volatile is evaluated once, whether or not there are
// rows, as ATExecAddColumn does.
func (o *ddlOp) resolveAddedDefault(add *addedColumn) error {
	if add.sequence.Name != "" || add.col.GeneratedExpr != "" {
		return nil
	}
	e := add.col.DefaultExpr
	if e == nil && add.col.DeclaredTypeName != "" {
		if im, ok := o.ctx.Catalog.(*catalog.InMemory); ok {
			if d, ok := im.LookupDomain(add.col.DeclaredTypeName, o.ctx.CurrentDatabaseOid); ok {
				e = d.Default
			}
		}
	}
	add.once, add.value = true, NullDatum
	if e == nil {
		return nil
	}
	var err error
	if add.def, err = optimizer.ResolveColumnDefault(e, storedPlanCatalog(o.ctx)); err != nil {
		return withoutPosition(err)
	}
	if add.def, err = optimizer.CastAssigned(o.ctx.Catalog, add.def, add.col.Type); err != nil {
		return withoutPosition(err)
	}
	if add.once = defaultHasOneValue(o.ctx, e); add.once {
		add.value, err = add.evalDefault(o.ctx)
	}
	return err
}

// hasValues reports whether PostgreSQL computes the column for the rows that exist, which
// it does also if there are none.
func (a *addedColumn) hasValues() bool {
	if a.sequence.Name != "" || a.col.GeneratedExpr != "" && !a.col.GeneratedVirtual {
		return true
	}
	_, null := a.def.(*optimizer.NullConst)
	return a.def != nil && !null
}

func (a *addedColumn) evalDefault(ctx *Context) (Datum, error) {
	v, err := evalExprSlot(a.def, nil, ctx)
	if err != nil {
		return NullDatum, err
	}
	return a.coerce(ctx, v)
}

// coerce makes v a value of the column as an INSERT would.
func (a *addedColumn) coerce(ctx *Context, v Datum) (Datum, error) {
	row := Row{v.MaterializeArena()}
	err := coerceRowForConstraintChecks([]catalog.Column{a.col}, row, func(int) bool { return true }, ctx, 0)
	return row[0], err
}

// defaultHasOneValue reports whether every evaluation of the expression in
// this statement gives the same. In doubt it says no, which costs a rewrite of
// the table and nothing else.
func defaultHasOneValue(ctx *Context, e parser.Expr) bool {
	all := func(es ...parser.Expr) bool {
		for _, x := range es {
			if x != nil && !defaultHasOneValue(ctx, x) {
				return false
			}
		}
		return true
	}
	switch x := e.(type) {
	case *parser.NullConst, *parser.BooleanConst, *parser.IntegerConst, *parser.NumericConst, *parser.StringConst:
		return true
	case *parser.FuncCall:
		if rs := routineRegistry(ctx); rs != nil {
			for _, r := range rs.LookupByName(x.Name) {
				if r.Volatile != "i" && r.Volatile != "s" || len(r.ArgDefaults) > 0 { // an argument's default may be volatile
					return false
				}
			}
		}
		return x.Operator == nil && !strings.EqualFold(x.Name.Name, "nextval") && !defaultExprVolatile(ctx, x) && all(x.Args...)
	case *parser.CastExpr:
		return all(x.Operand)
	case *parser.BinaryOp:
		return all(x.Left, x.Right)
	case *parser.UnaryOp:
		return all(x.Operand)
	}
	return false
}

func collationNameOf(c catalog.Column) string {
	if c.Collation == "" {
		return "default"
	}
	return c.Collation
}

// addColumnRecursive adds the column to tbl and its children. A child that has
// a column of the name keeps it.
func (o *ddlOp) addColumnRecursive(tbl *catalog.Table, add *addedColumn, isRoot bool) error {
	ctx := o.ctx
	im, _ := ctx.Catalog.(*catalog.InMemory)
	col := add.col
	if !isRoot {
		col.Inherited, col.FDWOptions = true, nil
		if old, exists := ctx.Catalog.LookupColumn(tbl, col.Name); exists {
			differs := attributeDiffers(ctx.Catalog, tbl, col, tbl, *old)
			if differs("atttypid") || differs("atttypmod") {
				return &ExecError{Code: "42804", Message: fmt.Sprintf("child table \"%s\" has different type for column \"%s\"", tbl.Name, col.Name)}
			}
			if differs("attcollation") {
				return &ExecError{Code: "42P21", Message: fmt.Sprintf("child table \"%s\" has different collation for column \"%s\"", tbl.Name, col.Name),
					Detail: fmt.Sprintf("\"%s\" versus \"%s\"", collationNameOf(col), collationNameOf(*old))}
			}
			ctx.AddNotice(fmt.Sprintf("merging definition of column %q for child %q", col.Name, tbl.Name))
			return o.resyncNotNullCatalogHeap(tbl) // attinhcount
		}
	}
	o.recordAddColumnUndo(tbl)
	if _, err := ctx.Catalog.AddColumn(tbl, col, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); err != nil {
		return &ExecError{Code: "XX000", Message: err.Error()}
	}
	if im != nil {
		if err := followColumnInViews(ctx, im, tbl.OID, columnChange{kind: 'a', columns: tbl.Columns[:len(tbl.Columns)-1]}); err != nil {
			return err
		}
	}
	if isRoot && add.sequence.Name != "" {
		// Its pg_depend row names the column, which must exist.
		if err := o.createColumnSequence(add.sequence, tbl, col, col.IdentityOptions); err != nil {
			return err
		}
	}
	if add.hasValues() {
		if err := refuseUsedRowType(ctx, tbl); err != nil {
			return err
		}
	}
	if err := o.fillAddedColumn(tbl, add); err != nil {
		return err
	}
	if col.NotNull && im != nil {
		if isRoot {
			tbl.AddNotNull(add.notNullName, col.Name, im.AllocOID(), add.notNullNoInherit, false, true, 0)
		} else if !add.notNullNoInherit {
			// The child inherits the constraint with the column, name included.
			tbl.AddNotNull(add.notNullName, col.Name, im.AllocOID(), false, false, false, 1)
		}
	}
	if catalogHeapSyncAvailable(ctx) {
		if err := ctx.MaterializeWriterXID(); err != nil {
			return err
		}
		for _, dbOid := range tableCatalogDBOids(ctx) {
			deleteCatalogRowsForOID(ctx, dbOid, tbl.OID, ctx.Tx.XID)
		}
		if err := syncTableToCatalogHeap(ctx, tbl); err != nil {
			return fmt.Errorf("DDL catalog sync: %w", err)
		}
	}
	return o.addColumnToChildren(tbl, add)
}

func (o *ddlOp) addColumnToChildren(tbl *catalog.Table, add *addedColumn) error {
	im, ok := o.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	dbOid := catalog.NamespaceDBOid(tbl.DBOid)
	seen := map[uint32]bool{}
	for _, child := range append(im.PartitionChildren(tbl.OID, dbOid), im.InheritanceChildren(tbl.OID, dbOid)...) {
		if child == nil || seen[child.OID] {
			continue
		}
		seen[child.OID] = true
		if err := o.addColumnRecursive(child, add, false); err != nil {
			return err
		}
	}
	return nil
}

// fillAddedColumn gives the rows of tbl the value of the column that has just
// been added as the last one. One value for all is stored with the column
// (attmissingval); otherwise the table is rewritten.
func (o *ddlOp) fillAddedColumn(tbl *catalog.Table, add *addedColumn) error {
	ctx := o.ctx
	if ctx.Pool == nil || tbl.ForeignServerName != "" || tbl.PartitionMethod != "" {
		return nil
	}
	at := len(tbl.Columns) - 1
	if add.once {
		if err := add.check(ctx, tbl, add.value); err != nil {
			any, serr := o.tableHasRows(tbl)
			if serr != nil {
				return serr
			}
			if any {
				return err
			}
		}
		if add.value.IsNull() {
			return nil
		}
		if missing, ok := storableMissingValue(ctx, tbl.Columns[at].Type, add.value); ok {
			tbl.Columns[at].MissingValue = missing
			return nil
		}
	}
	value, err := o.addedColumnValue(tbl, add)
	if err != nil {
		return withoutPosition(err)
	}
	if any, err := o.tableHasRows(tbl); err != nil || !any {
		return err
	}
	return o.rewriteWithColumn(tbl, add, value)
}

// check applies NOT NULL and the constraints of a domain to a value.
func (a *addedColumn) check(ctx *Context, tbl *catalog.Table, v Datum) error {
	if err := checkDomainConstraintsForRow(ctx, []catalog.Column{a.col}, Row{v}); err != nil {
		return err
	}
	if a.col.NotNull && v.IsNull() {
		return &ExecError{Code: "23502", Message: fmt.Sprintf("column %q of relation %q contains null values", a.col.Name, tbl.Name)}
	}
	return nil
}

// addedColumnValue returns what computes the column for one row, which holds
// NULL for it.
func (o *ddlOp) addedColumnValue(tbl *catalog.Table, add *addedColumn) (func(Row) (Datum, error), error) {
	ctx := o.ctx
	switch {
	case add.sequence.Name != "":
		name := []Datum{NewStringDatum(add.sequence.String())}
		return func(Row) (Datum, error) { return evalNextval(name, ctx) }, nil
	case add.col.GeneratedExpr != "":
		e, err := generatedExprAST(add.col.GeneratedExpr)
		if err != nil {
			return nil, err
		}
		gen, err := optimizer.ResolveExprOver(e, storedPlanCatalog(o.ctx), "", []*catalog.Table{tbl}, []string{""})
		if err != nil {
			return nil, err
		}
		return func(row Row) (Datum, error) {
			v, err := evalExpr(gen, row, ctx)
			if err != nil {
				return NullDatum, err
			}
			return add.coerce(ctx, v)
		}, nil
	case add.once:
		return func(Row) (Datum, error) { return add.value, nil }, nil
	}
	return func(Row) (Datum, error) { return add.evalDefault(ctx) }, nil
}

// rewriteWithColumn is ATRewriteTable for a new last column.
func (o *ddlOp) rewriteWithColumn(tbl *catalog.Table, add *addedColumn, value func(Row) (Datum, error)) error {
	ctx := o.ctx
	at := len(tbl.Columns) - 1
	oldCols := tbl.Columns[:at:at]
	newCols := slices.Clone(tbl.Columns)
	for i := range newCols {
		newCols[i].MissingValue = nil // every row has every column now
	}
	w, err := beginTableRewrite(ctx, tbl)
	if err != nil {
		return err
	}
	rows := int64(0)
	err = func() error {
		defer w.noLogical()()
		if err := w.copyToast(); err != nil {
			return err
		}
		return scanForRewrite(ctx, w.oldRel, oldCols, func(row Row) error {
			row = append(row, NullDatum)
			in := row
			if add.col.GeneratedExpr != "" && needsDetoast(row) {
				var err error
				if in, err = DetoastRow(ctx, w.oldRel, newCols, slices.Clone(row)); err != nil {
					return err
				}
			}
			v, err := value(in)
			if err != nil {
				return err
			}
			if err := add.check(ctx, tbl, v); err != nil {
				return err
			}
			row[at] = v
			rows++
			return writeHeapRow(ctx, w.newRel, newCols, row)
		})
	}()
	if err != nil {
		w.abandon()
		return err
	}
	if err := w.swap(); err != nil {
		return err
	}
	tbl.Columns = newCols
	return o.rebuildAfterRewrite(tbl, rows, true)
}

var errRowFound = errors.New("row found")

func (o *ddlOp) tableHasRows(tbl *catalog.Table) (bool, error) {
	err := scanForRewrite(o.ctx, o.ctx.Catalog.RelFileNode(tbl), nil, func(Row) error { return errRowFound })
	if errors.Is(err, errRowFound) {
		return true, nil
	}
	return false, err
}

// storableMissingValue returns v as Column.MissingValue has it after reading it
// from pg_attribute.attmissingval, if goopg can store it there.
func storableMissingValue(ctx *Context, t catalog.Type, v Datum) (any, bool) {
	blob, err := pgSingletonArrayBytes(ctx, 0, t, v)
	if err != nil {
		return nil, false
	}
	return MissingValueFromCatalog(blob[4:], t)
}

// newColumnSequenceName is ChooseRelationName for the sequence of a serial or
// identity column.
func (o *ddlOp) newColumnSequenceName(tbl *catalog.Table, column string) string {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	base := tbl.Name + "_" + column + "_seq"
	for i := 0; ; i++ {
		name := base
		if i > 0 {
			name += strconv.Itoa(i)
		}
		if _, taken := o.ctx.Catalog.LookupTable(catalog.ExplicitName(tbl.Schema, name), dbOid); !taken {
			return name
		}
	}
}

// columnSequenceName is the name of the sequence that a new serial or identity
// column gets: that of SEQUENCE NAME, if given. It always has a schema.
func (o *ddlOp) columnSequenceName(tbl *catalog.Table, column string, options *parser.AlterSequenceStmt) parser.ObjectName {
	name := parser.ObjectName{Schema: tbl.Schema}
	if options != nil && options.Name.Name != "" {
		if name = options.Name; name.Schema == "" {
			name.Schema = tbl.Schema
		}
	} else {
		name.Name = o.newColumnSequenceName(tbl, column)
	}
	name.Schema = o.explicitSchema(name.Schema)
	return name
}

// createColumnSequence makes the sequence of a serial or identity column
// (generateSerialExtraStmts). A sequence relation of its own lets pg_dump find
// it.
func (o *ddlOp) createColumnSequence(name parser.ObjectName, tbl *catalog.Table, c catalog.Column, options *parser.AlterSequenceStmt) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	if options == nil {
		options = &parser.AlterSequenceStmt{}
	}
	stmt := *options
	stmt.DataType = columnSequenceType(c.Type.Name)
	p, err := newSeqParams(&stmt)
	if err != nil {
		return err
	}
	// The sequence has the persistence of its table.
	unlogged := tbl.Unlogged
	if stmt.SetLogged != "" {
		if tbl.Temp {
			return &ExecError{Code: "42P16", Message: "cannot set logged status of a temporary sequence"}
		}
		unlogged = stmt.SetLogged == "unlogged"
	}
	if _, taken := o.ctx.Catalog.LookupTable(name, dbOid); taken {
		return &ExecError{Code: "42P07", Message: fmt.Sprintf("relation \"%s\" already exists", name.Name)}
	}
	serial := ""
	if catalog.IsSerialTypeName(c.Type.Name) {
		serial = c.Type.Name
	}
	stored := name
	if stored.Schema == "public" {
		stored.Schema = ""
	}
	seq := localSeqName(stored.String())
	saveSequences(o.ctx, false, dbOid, seq)
	registerSequence(seq, p, dbOid)
	SetSequenceOwner(seq, tbl.OID, c.Name, dbOid)
	if tbl.Temp {
		SetSequenceTemporary(seq, true, dbOid)
	}
	if err := o.createSeqCatalogTable(name, seq, tbl.Temp, unlogged, tbl.Owner); err != nil {
		return err
	}
	// pg_attribute has int4 for a serial column: which column the sequence
	// belongs to, and how, is stored with the sequence.
	var identity byte
	if c.IdentityColumn {
		identity = 1
		if c.IdentityAlways {
			identity = 2
		}
	}
	SetSequenceColumnMarker(seq, serial, identity, dbOid)
	WALLogSequenceState(o.ctx, seq)
	return nil
}

// withoutPosition is for expressions PG checks after transformAlterTableStmt,
// when it no longer has the statement text.
func withoutPosition(err error) error {
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		return &ExecError{Code: pe.Code, Message: pe.Message, Hint: pe.Hint, Detail: pe.Detail, Context: pe.Context}
	}
	if ee, ok := err.(*ExecError); ok && ee.Pos != 0 {
		out := *ee
		out.Pos = 0
		return &out
	}
	return err
}
