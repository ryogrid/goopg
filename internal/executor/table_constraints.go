package executor

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// The constraints of a new table: parse_utilcmd.c's transformation of them and
// heap.c's AddRelationNewConstraints.

// checkTableDefinition refuses contradictions between the clauses of a new
// table (transformCreateStmt).
func checkTableDefinition(s *parser.CreateTableStmt) error {
	refuse := func(pos int, code, format string, args ...any) error {
		return &ExecError{Code: code, Pos: pos, Message: fmt.Sprintf(format, args...)}
	}
	check := func(cols []parser.ColumnDef, kind string) error {
		for _, c := range cols {
			if kind == "typed tables" && c.GeneratedAlways {
				return refuse(0, "0A000", "generated columns are not supported on %s", kind)
			}
			if kind != "" && c.IdentityColumn {
				return refuse(0, "0A000", "identity columns are not supported on %s", kind)
			}
			if err := columnConflict(s.Name.Name, c); err != nil {
				return err
			}
			if s.PartitionBy != nil && c.NotNullNoInherit && c.Type.Name != "" {
				return refuse(0, "0A000", "not-null constraints on partitioned tables cannot be NO INHERIT")
			}
		}
		return nil
	}
	err := check(s.Columns, "")
	if err == nil {
		err = check(s.OfTypeColumnOptions, "typed tables")
	}
	if err == nil && s.PartitionOf != nil {
		err = check(s.PartitionOf.ColumnOptions, "partitions")
	}
	if err != nil {
		return err
	}
	if s.PartitionBy != nil && slices.Contains(s.TableNotNullNoInherit, true) {
		return refuse(0, "0A000", "not-null constraints on partitioned tables cannot be NO INHERIT")
	}
	if s.SecondPrimaryKeyPos > 0 {
		return refuse(s.SecondPrimaryKeyPos, "42P16", "multiple primary keys for table \"%s\" are not allowed", s.Name.Name)
	}
	return nil
}

func columnConflict(table string, c parser.ColumnDef) error {
	if c.Conflict == nil {
		return nil
	}
	return &ExecError{Code: "42601", Pos: c.Conflict.Pos,
		Message: fmt.Sprintf("%s for column \"%s\" of table \"%s\"", c.Conflict.What, c.Name, table)}
}

// distinctKeys gives the PRIMARY KEY, UNIQUE and EXCLUDE constraints of a new
// table or column in the order of their indexes: the primary key first, and
// equal ones only once (transformIndexConstraints).
func distinctKeys(constraints []parser.TableConstraint) []parser.TableConstraint {
	var keys []parser.TableConstraint
	for _, primary := range []bool{true, false} {
		for _, c := range constraints {
			if c.Key == nil || c.Key.IsPrimary != primary {
				continue
			}
			k := *c.Key
			same := slices.IndexFunc(keys, func(o parser.TableConstraint) bool {
				return !(o.Key.IsPrimary && k.IsPrimary) && sameKeyIndex(o.Key, &k)
			})
			if same < 0 {
				keys = append(keys, parser.TableConstraint{Pos: c.Pos, Key: &k})
			} else if keys[same].Key.Name == "" {
				keys[same].Key.Name = k.Name
			}
		}
	}
	return keys
}

// newTableKeys gives the keys of a new table, whose columns are cols.
func newTableKeys(s *parser.CreateTableStmt, cols []catalog.Column) ([]parser.TableConstraint, error) {
	for _, c := range s.Constraints {
		if c.Key != nil {
			if err := checkKeyColumns(c, cols); err != nil {
				return nil, err
			}
		}
	}
	return distinctKeys(s.Constraints), nil
}

func sameKeyIndex(a, b *parser.TableConstraintDef) bool {
	return !a.IsExclusion && !b.IsExclusion &&
		slices.Equal(a.Columns, b.Columns) && slices.Equal(a.IncludeColumns, b.IncludeColumns) &&
		a.NullsNotDistinct == b.NullsNotDistinct && a.Deferrable == b.Deferrable && a.InitiallyDeferred == b.InitiallyDeferred
}

// checkKeyColumns is transformIndexConstraint's check of the columns. Those of
// an exclusion constraint may be expressions, which the index looks at.
func checkKeyColumns(c parser.TableConstraint, cols []catalog.Column) error {
	k := c.Key
	if k.IsExclusion {
		return nil
	}
	kind := "unique"
	if k.IsPrimary {
		kind = "primary key"
	}
	for i, name := range k.Columns {
		if !hasColumnNamed(cols, name) && !isSystemColumn(name) {
			return &ExecError{Code: "42703", Pos: c.Pos, Message: fmt.Sprintf("column \"%s\" named in key does not exist", name)}
		}
		if slices.Contains(k.Columns[:i], name) {
			return &ExecError{Code: "42701", Pos: c.Pos, Message: fmt.Sprintf("column \"%s\" appears twice in %s constraint", name, kind)}
		}
	}
	for _, name := range k.IncludeColumns {
		if !hasColumnNamed(cols, name) && !isSystemColumn(name) {
			return &ExecError{Code: "42703", Pos: c.Pos, Message: fmt.Sprintf("column \"%s\" named in key does not exist", name)}
		}
	}
	return nil
}

func hasColumnNamed(cols []catalog.Column, name string) bool {
	return slices.ContainsFunc(cols, func(c catalog.Column) bool { return c.Name == name })
}

// primaryKeyColumns gives the columns of the primary key in keys.
func primaryKeyColumns(keys []parser.TableConstraint) []string {
	if len(keys) > 0 && keys[0].Key.IsPrimary {
		return keys[0].Key.Columns
	}
	return nil
}

// createKeyIndex makes the index of a key of a new table.
func (o *ddlOp) createKeyIndex(s *parser.CreateTableStmt, tbl *catalog.Table, k parser.TableConstraintDef) error {
	if k.Name == "" {
		switch {
		case k.IsPrimary:
			k.Name = o.autoIndexNameWithIncludes(tbl, nil, nil, "pkey")
		case k.IsExclusion:
			k.Name = o.autoIndexNameWithIncludes(tbl, k.Columns, k.IncludeColumns, "excl")
		default:
			k.Name = o.autoIndexNameWithIncludes(tbl, k.Columns, k.IncludeColumns, "key")
		}
	}
	if o.fkConstraintNameInUse(tbl, k.Name) && !o.indexExists(tbl, k.Name) {
		return constraintExists(tbl, k.Name)
	}
	name := parser.ObjectName{Schema: s.Name.Schema, Name: k.Name}
	btreeExclusion := k.IsExclusion && k.ExclusionOp == "=" && strings.EqualFold(k.Method, "btree")
	if k.IsExclusion && !btreeExclusion {
		return o.createExclusionIndexStub(s.Pos(), name, tbl, k)
	}
	// Set before the index is written to the catalog and the WAL.
	props := &btreeIndexProps{IsConstraint: true}
	if btreeExclusion {
		var err error
		if props, err = o.exclusionProps(tbl, k.ExclusionWhere); err != nil {
			return err
		}
	}
	props.IncludeColumns, props.Deferrable, props.InitiallyDeferred = k.IncludeColumns, k.Deferrable, k.InitiallyDeferred
	if err := o.createBTreeIndex(s.Pos(), name, tbl, k.Columns, nil, !k.IsExclusion, k.IsPrimary, k.NullsNotDistinct, nil, nil, props); err != nil {
		return err
	}
	if idx, ok := o.ctx.Catalog.LookupIndex(name, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); ok && btreeExclusion {
		idx.Predicate = k.ExclusionWhere
	}
	return nil
}

// indexExists says whether the schema of tbl has the index: that error comes
// before the one about a constraint's name.
func (o *ddlOp) indexExists(tbl *catalog.Table, name string) bool {
	_, ok := o.ctx.Catalog.LookupIndex(parser.ObjectName{Schema: tbl.Schema, Name: name}, catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	return ok
}

// autoForeignKeyName is the name of a FOREIGN KEY constraint without one
// (ChooseConstraintName with ChooseForeignKeyConstraintNameAddition).
func (o *ddlOp) autoForeignKeyName(tbl *catalog.Table, columns []string) string {
	base := tbl.Name + "_" + strings.Join(columns, "_") + "_fkey"
	name := base
	for i := 1; o.fkConstraintNameInUse(tbl, name); i++ {
		name = base + strconv.Itoa(i)
	}
	return name
}

// addTableForeignKeys registers the FOREIGN KEY constraints of a new table.
func (o *ddlOp) addTableForeignKeys(s *parser.CreateTableStmt, tbl *catalog.Table) error {
	for _, c := range s.Constraints {
		def := c.ForeignKey
		if def == nil {
			continue
		}
		for _, column := range def.Columns {
			if !fkColumnExists(tbl, column) {
				return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" referenced in foreign key constraint does not exist", column)}
			}
		}
		name := def.Name
		if name == "" {
			name = o.autoForeignKeyName(tbl, def.Columns)
		} else if o.fkConstraintNameInUse(tbl, name) {
			return constraintExists(tbl, name)
		}
		fk := catalog.ForeignKey{
			Name:              name,
			OID:               o.allocConstraintOID(name),
			Columns:           slices.Clone(def.Columns),
			RefTable:          def.RefTable.Name,
			RefOID:            referencedOID(o.ctx, def.RefTable),
			RefColumns:        slices.Clone(def.RefColumns),
			OnDelete:          def.OnDelete,
			OnUpdate:          def.OnUpdate,
			OnDeleteSetCols:   slices.Clone(def.OnDeleteSetCols),
			Deferrable:        def.Deferrable,
			InitiallyDeferred: def.InitiallyDeferred,
			MatchFull:         def.MatchFull,
			// Valid without a scan, as there are no rows
			// (transformFKConstraints).
			NotValid:    def.NotEnforced,
			NotEnforced: def.NotEnforced,
		}
		if len(def.Columns) == 1 {
			if col, ok := o.ctx.Catalog.LookupColumn(tbl, def.Columns[0]); ok {
				if err := checkFKColumnTypeCompatibility(o.ctx, tbl, fk, col.Type.Name, s.Pos()); err != nil {
					return err
				}
			}
		}
		if err := checkReferencedIndex(o.ctx, fk); err != nil {
			return err
		}
		if err := checkFkeyPermissions(o.ctx, fk); err != nil {
			return err
		}
		tbl.ForeignKeys = append(tbl.ForeignKeys, fk)
	}
	return nil
}

func constraintExists(tbl *catalog.Table, name string) error {
	return &ExecError{Code: "42710", Message: fmt.Sprintf("constraint \"%s\" for relation \"%s\" already exists", name, tbl.Name)}
}

// addTableChecks gives a new table the CHECK constraints of its parents and
// then its own (MergeAttributes, AddRelationNewConstraints).
func (o *ddlOp) addTableChecks(s *parser.CreateTableStmt, tbl *catalog.Table, parents []*catalog.Table) error {
	for _, parent := range parents {
		for _, nc := range parent.NamedChecks {
			if nc.Name == "" || nc.NoInherit {
				continue
			}
			old := namedCheck(tbl, nc.Name)
			switch {
			case old == nil:
				// An empty table fulfils it, whether or not the parent does.
				tbl.AddCheckInherited(nc.Name, nc.Expr, o.allocConstraintOID(nc.Name), nc.NotEnforced, nc.NotEnforced)
			case !sameCheckExpr(old.Expr, nc.Expr):
				return &ExecError{Code: "42710",
					Message: fmt.Sprintf("check constraint name \"%s\" appears multiple times but with different expressions", nc.Name)}
			default:
				old.InhCount++
				if !nc.NotEnforced {
					old.NotEnforced, old.NotValid = false, false
				}
			}
		}
	}
	var names []string
	for _, c := range s.Constraints {
		if c.Check == nil {
			continue
		}
		name := c.Check.Name
		if name == "" {
			name = o.autoCheckName(tbl, c.Check.Expr)
		} else if slices.Contains(names, name) {
			return &ExecError{Code: "42710", Message: fmt.Sprintf("check constraint \"%s\" already exists", name)}
		} else if o.fkConstraintNameInUse(tbl, name) {
			if err := o.mergeCheck(tbl, *c.Check); err != nil {
				return err
			}
			names = append(names, name)
			continue
		}
		names = append(names, name)
		if c.Check.NoInherit && s.PartitionBy != nil {
			return &ExecError{Code: "42P16", Message: fmt.Sprintf("cannot add NO INHERIT constraint to partitioned table \"%s\"", tbl.Name)}
		}
		tbl.AddCheckFull(name, c.Check.Expr, o.allocConstraintOID(name), false, c.Check.NoInherit, c.Check.NotEnforced)
	}
	return nil
}

// mergeCheck gives the inherited constraint of the name what the definition of
// the table says about it (MergeWithExistingConstraint).
func (o *ddlOp) mergeCheck(tbl *catalog.Table, c parser.PartitionCheckConstraint) error {
	old := namedCheck(tbl, c.Name)
	if old == nil || !sameCheckExpr(old.Expr, c.Expr) {
		return constraintExists(tbl, c.Name)
	}
	conflict := ""
	switch {
	case old.InhCount > 0 && c.NoInherit:
		conflict = "inherited"
	case c.NotEnforced && !old.NotEnforced:
		conflict = "NOT ENFORCED"
	}
	if conflict != "" {
		return &ExecError{Code: "42P17",
			Message: fmt.Sprintf("constraint \"%s\" conflicts with %s constraint on relation \"%s\"", c.Name, conflict, tbl.Name)}
	}
	o.ctx.AddNotice(fmt.Sprintf("merging constraint \"%s\" with inherited definition", c.Name))
	if tbl.PartitionParentOID == 0 {
		old.IsLocal = true
	}
	if !c.NotEnforced {
		old.NotEnforced, old.NotValid = false, false
	}
	return nil
}

func namedCheck(tbl *catalog.Table, name string) *catalog.NamedCheckConstraint {
	for i := range tbl.NamedChecks {
		if tbl.NamedChecks[i].Name == name {
			return &tbl.NamedChecks[i]
		}
	}
	return nil
}

// sameCheckExpr compares two expressions as trees, for which their spelling
// does not matter.
func sameCheckExpr(a, b string) bool {
	if a == b {
		return true
	}
	x, err := parser.ParseExpr(a)
	if err != nil {
		return false
	}
	y, err := parser.ParseExpr(b)
	return err == nil && defaultExprToSQL(x) == defaultExprToSQL(y)
}

// applyPartitionOptions puts the column options of CREATE TABLE ... PARTITION
// OF on the columns that come from the parent (MergeAttributes). NOT NULL has a
// function of its own.
func (o *ddlOp) applyPartitionOptions(s *parser.CreateTableStmt, cols []catalog.Column) error {
	for _, def := range s.PartitionOf.ColumnOptions {
		i := slices.IndexFunc(cols, func(c catalog.Column) bool { return c.Name == def.Name })
		if i < 0 {
			return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" does not exist", def.Name)}
		}
		col := &cols[i]
		if err := mergeGenerated(*col, catalog.Column{Name: def.Name, DefaultExpr: def.DefaultExpr,
			GeneratedAlways: def.GeneratedAlways, GeneratedVirtual: def.GeneratedVirtual}); err != nil {
			return err
		}
		if def.GeneratedAlways {
			col.GeneratedExpr = def.GeneratedExpr
		}
		if def.DefaultExpr != nil {
			if err := validateDefaultExpr(def.DefaultExpr, s.Pos(), o.ctx); err != nil {
				return err
			}
			if err := checkDefaultStorable(def.DefaultExpr); err != nil {
				return err
			}
			col.DefaultExpr = def.DefaultExpr
		}
	}
	return nil
}

// mergeGenerated refuses what a child cannot say about a column of its parent:
// it is generated if and only if the parent's is.
func mergeGenerated(inh, def catalog.Column) error {
	refuse := func(format string) *ExecError {
		return &ExecError{Code: "42611", Message: fmt.Sprintf(format, def.Name)}
	}
	if inh.GeneratedExpr == "" {
		if def.GeneratedAlways {
			err := refuse("child column \"%s\" specifies generation expression")
			err.Hint = "A child table column cannot be generated unless its parent column is."
			return err
		}
		return nil
	}
	switch {
	case def.DefaultExpr != nil || catalog.IsSerialTypeName(def.Type.Name):
		return refuse("column \"%s\" inherits from generated column but specifies default")
	case def.IdentityColumn:
		return refuse("column \"%s\" inherits from generated column but specifies identity")
	case def.GeneratedAlways && def.GeneratedVirtual != inh.GeneratedVirtual:
		kind := map[bool]string{true: "VIRTUAL", false: "STORED"}
		err := refuse("column \"%s\" inherits from generated column of different kind")
		err.Detail = fmt.Sprintf("Parent column is %s, child column is %s.", kind[inh.GeneratedVirtual], kind[def.GeneratedVirtual])
		return err
	}
	return nil
}

// mergeChildColumn puts the definition of a column in CREATE TABLE ... INHERITS
// on the inherited one (MergeChildAttribute).
func (o *ddlOp) mergeChildColumn(inh *catalog.Column, def catalog.Column) error {
	if conflict := columnTypeConflict(o.ctx, *inh, def); conflict != nil {
		conflict.Message = fmt.Sprintf(conflict.Message, "", def.Name)
		return conflict
	}
	if err := mergeGenerated(*inh, def); err != nil {
		return err
	}
	if inh.Compression == "" {
		inh.Compression = def.Compression
	} else if def.Compression != "" && !strings.EqualFold(inh.Compression, def.Compression) {
		return &ExecError{Code: "42804", Message: fmt.Sprintf("column \"%s\" has a compression method conflict", def.Name),
			Detail: fmt.Sprintf("%s versus %s", inh.Compression, def.Compression)}
	}
	if inh.Storage == "" {
		inh.Storage = def.Storage
	}
	inh.NotNull = inh.NotNull || def.NotNull
	inh.IdentityColumn, inh.IdentityAlways, inh.IdentityCycle = def.IdentityColumn, def.IdentityAlways, def.IdentityCycle
	inh.IdentityStart, inh.IdentityIncrement, inh.IdentityCache = def.IdentityStart, def.IdentityIncrement, def.IdentityCache
	inh.IdentityMin, inh.IdentityMax = def.IdentityMin, def.IdentityMax
	switch {
	case def.GeneratedAlways:
		inh.GeneratedExpr = def.GeneratedExpr
	case def.DefaultExpr != nil:
		inh.DefaultExpr, inh.StoredExpr = def.DefaultExpr, def.StoredExpr
	case catalog.IsSerialTypeName(def.Type.Name):
		inh.Type, inh.DefaultExpr, inh.StoredExpr = def.Type, nil, def.StoredExpr
	}
	return nil
}

// columnTypeConflict compares the types and collations of two definitions of a
// column. The message has places for the word before the column and its name.
func columnTypeConflict(ctx *Context, a, b catalog.Column) *ExecError {
	attrs := func(c catalog.Column) (typ, typmod, collation int64) {
		if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
			row := buildUserPGAttributeRow(im, &catalog.Table{DBOid: ctx.CurrentDatabaseOid}, c)
			at := func(name string) int64 {
				return row[slices.IndexFunc(pgAttributeColumnsPG18(), func(c catalog.Column) bool { return c.Name == name })].Int
			}
			return at("atttypid"), at("atttypmod"), at("attcollation")
		}
		return 0, 0, 0
	}
	type1, mod1, coll1 := attrs(a)
	type2, mod2, coll2 := attrs(b)
	if type1 != type2 || mod1 != mod2 {
		return &ExecError{Code: "42804", Message: "%scolumn \"%s\" has a type conflict",
			Detail: formatTypeWithTypmod(ctx, uint32(type1), mod1) + " versus " + formatTypeWithTypmod(ctx, uint32(type2), mod2)}
	}
	if coll1 != coll2 {
		name := func(c catalog.Column) string {
			if c.Collation == "" {
				return "default"
			}
			return c.Collation
		}
		return &ExecError{Code: "42P21", Message: "%scolumn \"%s\" has a collation conflict",
			Detail: fmt.Sprintf("\"%s\" versus \"%s\"", name(a), name(b))}
	}
	return nil
}

// mergeParentDefault adds the default that another parent has for the column,
// and says whether it contradicts the one before.
func mergeParentDefault(inh *catalog.Column, other catalog.Column) (conflict bool) {
	switch {
	case inh.GeneratedExpr != "" || other.GeneratedExpr != "":
		return !sameCheckExpr(inh.GeneratedExpr, other.GeneratedExpr)
	case other.DefaultExpr == nil:
		return false
	case inh.DefaultExpr == nil:
		inh.DefaultExpr, inh.StoredExpr = other.DefaultExpr, other.StoredExpr
		return false
	}
	return defaultExprToSQL(inh.DefaultExpr) != defaultExprToSQL(other.DefaultExpr)
}

// checkParentDefaults refuses contradictory defaults of the parents for which
// the table has none of its own.
func checkParentDefaults(s *parser.CreateTableStmt, cols []catalog.Column, conflicts map[string]bool) error {
	for _, col := range cols {
		if !conflicts[col.Name] || slices.ContainsFunc(s.Columns, func(c parser.ColumnDef) bool {
			return c.Name == col.Name && (c.DefaultExpr != nil || c.GeneratedAlways || catalog.IsSerialTypeName(c.Type.Name))
		}) {
			continue
		}
		what, one := "default values", "default"
		if col.GeneratedExpr != "" {
			what, one = "generation expressions", "generation expression"
		}
		return &ExecError{Code: "42611", Message: fmt.Sprintf("column \"%s\" inherits conflicting %s", col.Name, what),
			Hint: fmt.Sprintf("To resolve the conflict, specify a %s explicitly.", one)}
	}
	return nil
}

// addPartitionNotNulls gives a new partition its not-null constraints
// (AddRelationNotNullConstraints).
func (o *ddlOp) addPartitionNotNulls(s *parser.CreateTableStmt, tbl, parent *catalog.Table, primaryKey []string) error {
	entries := map[string][]nnEntry{}
	for _, def := range s.PartitionOf.ColumnOptions {
		if def.NotNullExplicit {
			entries[def.Name] = append(entries[def.Name], nnEntry{def.NotNullConstraintName, def.NotNullNoInherit})
		}
	}
	for i, name := range s.TableNotNullCols {
		if !hasColumnNamed(tbl.Columns, name) {
			if isSystemColumn(name) {
				return &ExecError{Code: "0A000", Message: fmt.Sprintf("cannot add not-null constraint on system column \"%s\"", name)}
			}
			return &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" of relation \"%s\" does not exist", name, tbl.Name)}
		}
		entries[name] = append(entries[name], nnEntry{s.TableNotNullNames[i], s.TableNotNullNoInherit[i]})
	}
	inherited := map[string]*catalog.NamedNotNullConstraint{}
	for i := range parent.NotNullConstraints {
		if nc := &parent.NotNullConstraints[i]; !nc.NoInherit {
			inherited[nc.ColName] = nc
		}
	}
	for _, name := range primaryKey {
		if len(entries[name]) == 0 && inherited[name] == nil {
			entries[name] = append(entries[name], nnEntry{})
		}
	}
	var given []string
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		list := entries[col.Name]
		if len(list) == 0 {
			continue
		}
		name, noInherit, conflict := mergeNotNullEntries(col.Name, list)
		if conflict != nil {
			return conflict
		}
		inhCount := 0
		if inherited[col.Name] != nil {
			if noInherit {
				return &ExecError{Code: "42804",
					Message: fmt.Sprintf("cannot define not-null constraint with NO INHERIT on column \"%s\"", col.Name),
					Detail:  "The column has an inherited not-null constraint."}
			}
			inhCount = 1
		}
		if name == "" {
			name = o.autoNotNullName(tbl, col.Name)
		} else if slices.Contains(given, name) || o.fkConstraintNameInUse(tbl, name) {
			return constraintExists(tbl, name)
		} else {
			given = append(given, name)
		}
		col.NotNull = true
		tbl.AddNotNull(name, col.Name, o.allocConstraintOID(name), noInherit, false, true, inhCount)
	}
	for i := range tbl.Columns {
		col := &tbl.Columns[i]
		nc := inherited[col.Name]
		if nc == nil || len(entries[col.Name]) > 0 {
			continue
		}
		name := nc.Name
		if o.fkConstraintNameInUse(tbl, name) {
			name = o.autoNotNullName(tbl, col.Name)
		}
		// Valid whatever the parent's is: the partition is empty.
		col.NotNull = true
		tbl.AddNotNull(name, col.Name, o.allocConstraintOID(name), false, false, false, 1)
	}
	return nil
}

func (o *ddlOp) autoNotNullName(tbl *catalog.Table, column string) string {
	base := tbl.Name + "_" + column + "_not_null"
	name := base
	for i := 1; o.fkConstraintNameInUse(tbl, name); i++ {
		name = base + strconv.Itoa(i)
	}
	return name
}

// addPartitionKeys runs what transformCreateStmt puts behind the CREATE TABLE
// of a partition: its own indexes, then its foreign keys.
func (o *ddlOp) addPartitionKeys(s *parser.CreateTableStmt, tbl *catalog.Table, keys []parser.TableConstraint) error {
	var actions []parser.AlterTableAction
	for _, k := range keys {
		actions = append(actions, *constraintAction(k, 0))
	}
	for _, c := range s.Constraints {
		if c.ForeignKey != nil {
			a := constraintAction(c, 0)
			a.NotValid = false // the partition has no rows
			actions = append(actions, *a)
		}
	}
	if len(actions) == 0 {
		return nil
	}
	return o.execAlterTable(&parser.AlterTableStmt{Name: parser.ObjectName{Schema: tbl.Schema, Name: tbl.Name}, Actions: actions})
}

// constraintAction is the ALTER TABLE ADD of a constraint.
func constraintAction(c parser.TableConstraint, pos int) *parser.AlterTableAction {
	switch {
	case c.Check != nil:
		a := parser.NewATActionAt(parser.AlterTableAddCheck, pos)
		a.ConstraintName, a.CheckExpr = c.Check.Name, c.Check.Expr
		a.NoInherit, a.CheckNotEnforced = c.Check.NoInherit, c.Check.NotEnforced
		return a
	case c.Key != nil:
		k := c.Key
		a := parser.NewATActionAt(parser.AlterTableAddUnique, pos)
		if k.IsPrimary {
			a.Kind = parser.AlterTableAddPrimaryKey
		} else if k.IsExclusion {
			a.Kind = parser.AlterTableAddExclude
			a.ExclusionMethod, a.ExclusionOp, a.ExclusionWhere = k.Method, k.ExclusionOp, k.ExclusionWhere
		}
		a.ConstraintName, a.Columns, a.IncludeColumns = k.Name, slices.Clone(k.Columns), slices.Clone(k.IncludeColumns)
		a.NullsNotDistinct, a.Deferrable, a.InitiallyDeferred = k.NullsNotDistinct, k.Deferrable, k.InitiallyDeferred
		return a
	}
	f := c.ForeignKey
	a := parser.NewATActionAt(parser.AlterTableAddForeignKey, pos)
	a.ConstraintName, a.Columns, a.RefTable, a.RefColumns = f.Name, slices.Clone(f.Columns), f.RefTable, f.RefColumns
	a.OnDelete, a.OnUpdate, a.OnDeleteSetCols, a.MatchFull = f.OnDelete, f.OnUpdate, f.OnDeleteSetCols, f.MatchFull
	a.Deferrable, a.InitiallyDeferred, a.NotValid, a.FKNotEnforced = f.Deferrable, f.InitiallyDeferred, f.NotValid, f.NotEnforced
	return a
}
