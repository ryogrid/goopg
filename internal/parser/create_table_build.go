package parser

// createTableFromElems builds the statement of `CREATE [FOREIGN] TABLE tbl
// (elems)`: the columns, table constraints and LIKE clauses, without the
// clauses that follow the element list.
func createTableFromElems(yylex yyLexer, tbl ObjectName, elems []*tableElem) *CreateTableStmt {
	var cols []ColumnDef
	var pk []string
	var uqs [][]string
	var uqIncludes [][]string
	var uqNullsNotDistinct, uqDeferrable, uqInitiallyDeferred []bool
	var named []TableConstraintDef
	var exclusions []TableConstraintDef
	var likes []ObjectName
	var bodyOrder []string
	var namedChecks []PartitionCheckConstraint
	var fks []TableForeignKeyDef
	var pkIncl []string
	var pkDeferrable, pkInitiallyDeferred bool
	var checks []string
	var checkNoInherit, checkNotEnforced []bool
	var nnNames, nnCols []string
	hasNoInheritCheck := false
	var nnNoInherit []bool
	for _, e := range elems {
		switch {
		case e.col != nil:
			c := e.col
			cd := NewColumnDefAt(c.namePos, c.typePos, c.name, NewColumnType(c.schema, c.typ, c.args, c.isArray))
			applyColConstraints(yylex, cd, c.constraints)
			cols = append(cols, *cd)
			bodyOrder = append(bodyOrder, c.name)
			if c.constraints.primary {
				// Legacy records a column-level PRIMARY KEY in the
				// statement's PrimaryKey list as well as on the
				// ColumnDef; downstream DDL reads the list.
				pk = append(pk, c.name)
			}
		default:
			pk = append(pk, e.pk...)
			if len(e.pk) > 0 {
				pkIncl = e.pkIncl
				if a := e.pkAttrs; a != nil {
					pkDeferrable, pkInitiallyDeferred = a.deferrable, a.initiallyDeferred
				}
			}
			for _, u := range e.uq {
				// TableUniques has four PARALLEL slices; legacy
				// appends to all five per anonymous UNIQUE
				// (internal/parser/ddl.go:3958-4016), and canonDump
				// distinguishes ∅ from [false].
				uqs = append(uqs, u)
				uqIncludes = append(uqIncludes, e.uqIncl)
				uqNullsNotDistinct = append(uqNullsNotDistinct, e.uqNND)
				def, initDef := false, false
				if a := e.uqAttrs; a != nil {
					def, initDef = a.deferrable, a.initiallyDeferred
				}
				uqDeferrable = append(uqDeferrable, def)
				uqInitiallyDeferred = append(uqInitiallyDeferred, initDef)
			}
			if e.fkDef != nil {
				fks = append(fks, *e.fkDef)
			}
			if e.namedPk != nil {
				named = append(named, *e.namedPk)
			}
			if e.namedUq != nil {
				named = append(named, *e.namedUq)
			}
			if e.exclusion != nil {
				exclusions = append(exclusions, *e.exclusion)
			}
			if e.notNull != nil {
				nnNames = append(nnNames, e.notNull.name)
				nnCols = append(nnCols, e.notNull.col)
				nnNoInherit = append(nnNoInherit, e.notNull.noInherit)
				// Legacy ALSO emits a ColumnDef with an EMPTY type
				// for the standalone item — but ONLY when the
				// column has no definition of its own in the same
				// list, where the NOT NULL is just an attribute of
				// an existing column instead.
				if !elemsDefineColumn(elems, e.notNull.col) {
					ncd := NewColumnDef(e.notNull.col, NewColumnType("", "", nil, false))
					// NotNullExplicit stays FALSE: legacy sets it only
					// for a NOT NULL written on the column itself.
					ncd.NotNull = true
					ncd.NotNullNoInherit = e.notNull.noInherit
					ncd.NotNullConstraintName = e.notNull.name
					cols = append(cols, *ncd)
					bodyOrder = append(bodyOrder, e.notNull.col)
				}
			}
			if e.like != nil {
				likes = append(likes, *e.like)
				// Legacy interleaves a "@@LIKE:<dotted name>"
				// marker into BodyOrder at the element's position,
				// so BodyOrder has to be built in the loop rather
				// than from the column list afterwards.
				mk := e.like.Name
				if e.like.Schema != "" {
					mk = e.like.Schema + "." + mk
				}
				bodyOrder = append(bodyOrder, "@@LIKE:"+mk+e.likeOpts)
			}
			if e.check != "" {
				if e.checkName != "" {
					// CONSTRAINT c CHECK (...) -> TableNamedChecks,
					// and legacy does NOT touch the anonymous
					// parallel slices for it (ddl.go:4191-4238).
					namedChecks = append(namedChecks, PartitionCheckConstraint{Name: e.checkName, Expr: e.check, NoInherit: e.checkNoInh, NotEnforced: e.checkNotEnf})
				} else {
					checks = append(checks, e.check)
					checkNoInherit = append(checkNoInherit, e.checkNoInh)
					checkNotEnforced = append(checkNotEnforced, e.checkNotEnf)
				}
				if e.checkNoInh {
					hasNoInheritCheck = true
				}
			}
		}
	}
	ct := NewCreateTableStmt(0, tbl, cols, pk)
	ct.BodyOrder = bodyOrder
	for _, e := range elems {
		if e.keyPos > 0 {
			ct.KeyConstraintPos = e.keyPos
			break
		}
	}
	ct.TableUniques = uqs
	ct.TableUniqueIncludes = uqIncludes
	ct.TableUniqueNullsNotDistinct = uqNullsNotDistinct
	ct.TableUniqueDeferrable = uqDeferrable
	ct.TableUniqueInitiallyDeferred = uqInitiallyDeferred
	ct.NamedConstraints = named
	ct.TableExclusions = exclusions
	ct.LikeTables = likes
	ct.TableNamedChecks = namedChecks
	ct.TableForeignKeys = fks
	ct.PrimaryKeyInclude = pkIncl
	ct.PrimaryKeyDeferrable = pkDeferrable
	ct.PrimaryKeyInitiallyDeferred = pkInitiallyDeferred
	ct.TableNotNullNames = nnNames
	ct.TableNotNullCols = nnCols
	ct.TableNotNullNoInherit = nnNoInherit
	ct.TableChecks = checks
	ct.TableHasNoInheritCheck = hasNoInheritCheck
	ct.TableCheckNoInherit = checkNoInherit
	ct.TableCheckNotEnforced = checkNotEnforced
	return ct
}

// applyColConstraints puts the qualifiers of a column definition on cd, for
// CREATE TABLE and ALTER TABLE ... ADD COLUMN.
func applyColConstraints(yylex yyLexer, cd *ColumnDef, c *colConstraints) {
	cd.NotNull = c.notNull || c.primary
	cd.NotNullExplicit = c.notNull
	cd.Primary = c.primary
	cd.Unique = c.unique
	cd.UniqueNullsNotDistinct = c.nullsNotDistinct
	cd.GeneratedAlways = c.genAlways
	cd.GeneratedExpr = c.genExpr
	cd.GeneratedVirtual = c.genVirtual
	cd.IdentityColumn = c.identity
	cd.IdentityAlways = c.identityAlways
	applyIdentityOpts(cd, c.identitySeq)
	copyColConstraints(cd, c.collation, c.compression, c.nnName, c.uqName, c.checkName, c.nnNoInherit, c.checkNoInherit, c.checkNotEnforced, c.storage)
	cd.FDWOptions, cd.KeyConstraintPos = c.fdwOptions, c.keyPos
	applyNotNullOccurrences(yylex, cd, c.nnOccur)
	// DEFERRABLE goes to the constraint the column declared.
	if c.unique {
		cd.UniqueDeferrable, cd.UniqueInitiallyDeferred = c.deferrable, c.initiallyDeferred
	}
	if c.primary {
		cd.PrimaryDeferrable, cd.PrimaryInitiallyDeferred = c.deferrable, c.initiallyDeferred
	}
	cd.DefaultExpr = c.defExpr
	cd.CheckExpr = c.checkText
	if c.fk != nil {
		cd.FKDeferrable, cd.FKInitiallyDeferred = c.deferrable, c.initiallyDeferred
		cd.RefTable = c.fk.refTable
		cd.RefColumns = c.fk.refCols
		cd.OnDelete = c.fk.onDel
		cd.OnUpdate = c.fk.onUp
		cd.OnDeleteSetCols = c.fk.delSetCols
		cd.FKMatchFull = c.fk.matchFull
		cd.FKNotValid, cd.FKNotEnforced = c.fkNotValid, c.fkNotEnforced
	}
}
