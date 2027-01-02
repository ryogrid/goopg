package parser

// createTableFromElems builds the statement of `CREATE [FOREIGN] TABLE tbl
// (elems)`: the columns, table constraints and LIKE clauses, without the
// clauses that follow the element list.
func createTableFromElems(yylex yyLexer, tbl ObjectName, elems []*tableElem) *CreateTableStmt {
	ct := NewCreateTableStmt(0, tbl, nil, nil)
	ct.addElements(yylex, elems)
	return ct
}

// addElements puts the elements of a table's definition on the statement.
func (ct *CreateTableStmt) addElements(yylex yyLexer, elems []*tableElem) {
	primaryKeys := 0
	primaryKey := func(pos int) {
		if primaryKeys++; primaryKeys == 2 {
			ct.SecondPrimaryKeyPos = pos
		}
	}
	for _, e := range elems {
		if e.col != nil {
			c := e.col
			cd := NewColumnDefAt(c.namePos, c.typePos, c.name, NewColumnType(c.schema, c.typ, c.args, c.isArray))
			applyColConstraints(yylex, cd, c.constraints)
			ct.Columns = append(ct.Columns, *cd)
			ct.BodyOrder = append(ct.BodyOrder, c.name)
			// A column-level PRIMARY KEY is in PrimaryKey as well as on the
			// ColumnDef.
			for _, k := range cd.Constraints {
				if k.Key != nil && k.Key.IsPrimary {
					primaryKey(k.Pos)
					ct.PrimaryKey = append(ct.PrimaryKey, c.name)
				}
			}
			ct.Constraints = append(ct.Constraints, cd.Constraints...)
			continue
		}
		if e.ofCol != nil {
			for _, k := range e.ofCol.Constraints {
				if k.Key != nil && k.Key.IsPrimary {
					primaryKey(k.Pos)
					ct.PrimaryKey = append(ct.PrimaryKey, e.ofCol.Name)
				}
			}
			ct.Constraints = append(ct.Constraints, e.ofCol.Constraints...)
			continue
		}
		addKey := func(k TableConstraintDef) {
			ct.Constraints = append(ct.Constraints, TableConstraint{Pos: e.keyPos, Key: &k})
		}
		if e.keyPos > 0 && ct.KeyConstraintPos == 0 {
			ct.KeyConstraintPos = e.keyPos
		}
		if len(e.pk) > 0 {
			primaryKey(e.keyPos)
			ct.PrimaryKey, ct.PrimaryKeyInclude = append(ct.PrimaryKey, e.pk...), e.pkIncl
			if a := e.pkAttrs; a != nil {
				ct.PrimaryKeyDeferrable, ct.PrimaryKeyInitiallyDeferred = a.deferrable, a.initiallyDeferred
			}
			if e.namedPk == nil {
				addKey(TableConstraintDef{Columns: e.pk, IncludeColumns: e.pkIncl, IsPrimary: true,
					Deferrable: ct.PrimaryKeyDeferrable, InitiallyDeferred: ct.PrimaryKeyInitiallyDeferred, IndexTablespace: e.pkTS,
					WithoutOverlaps: e.pkPeriod})
			}
		}
		for _, u := range e.uq {
			// TableUniques has four parallel slices.
			def, initDef := false, false
			if a := e.uqAttrs; a != nil {
				def, initDef = a.deferrable, a.initiallyDeferred
			}
			ct.TableUniques = append(ct.TableUniques, u)
			ct.TableUniqueIncludes = append(ct.TableUniqueIncludes, e.uqIncl)
			ct.TableUniqueNullsNotDistinct = append(ct.TableUniqueNullsNotDistinct, e.uqNND)
			ct.TableUniqueDeferrable = append(ct.TableUniqueDeferrable, def)
			ct.TableUniqueInitiallyDeferred = append(ct.TableUniqueInitiallyDeferred, initDef)
			addKey(TableConstraintDef{Columns: u, IncludeColumns: e.uqIncl, NullsNotDistinct: e.uqNND, Deferrable: def, InitiallyDeferred: initDef, IndexTablespace: e.uqTS,
				WithoutOverlaps: e.uqPeriod})
		}
		if e.fkDef != nil {
			ct.TableForeignKeys = append(ct.TableForeignKeys, *e.fkDef)
			ct.Constraints = append(ct.Constraints, TableConstraint{Pos: e.keyPos, ForeignKey: e.fkDef})
		}
		if e.namedPk != nil {
			ct.NamedConstraints = append(ct.NamedConstraints, *e.namedPk)
			addKey(*e.namedPk)
		}
		if e.namedUq != nil {
			ct.NamedConstraints = append(ct.NamedConstraints, *e.namedUq)
			addKey(*e.namedUq)
		}
		if e.exclusion != nil {
			ct.TableExclusions = append(ct.TableExclusions, *e.exclusion)
			addKey(*e.exclusion)
		}
		if nn := e.notNull; nn != nil {
			ct.TableNotNullNames = append(ct.TableNotNullNames, nn.name)
			ct.TableNotNullCols = append(ct.TableNotNullCols, nn.col)
			ct.TableNotNullNoInherit = append(ct.TableNotNullNoInherit, nn.noInherit)
			// There is a ColumnDef without a type for it too, unless the list
			// defines the column or has no definitions.
			if ct.PartitionOf == nil && ct.OfType == nil && !elemsDefineColumn(elems, nn.col) {
				ncd := NewColumnDef(nn.col, NewColumnType("", "", nil, false))
				// NotNullExplicit is only for a NOT NULL on the column itself.
				ncd.NotNull = true
				ncd.NotNullNoInherit = nn.noInherit
				ncd.NotNullConstraintName = nn.name
				ct.Columns = append(ct.Columns, *ncd)
				ct.BodyOrder = append(ct.BodyOrder, nn.col)
			}
		}
		if e.like != nil {
			ct.LikeTables = append(ct.LikeTables, *e.like)
			// BodyOrder has a marker "@@LIKE:<dotted name>" at the place of
			// the element.
			mk := e.like.Name
			if e.like.Schema != "" {
				mk = e.like.Schema + "." + mk
			}
			ct.BodyOrder = append(ct.BodyOrder, "@@LIKE:"+mk+e.likeOpts)
		}
		if e.check != "" {
			ct.Constraints = append(ct.Constraints, TableConstraint{Check: &PartitionCheckConstraint{
				Name: e.checkName, Expr: e.check, NoInherit: e.checkNoInh, NotEnforced: e.checkNotEnf}})
			if e.checkName != "" {
				ct.TableNamedChecks = append(ct.TableNamedChecks, PartitionCheckConstraint{Name: e.checkName, Expr: e.check, NoInherit: e.checkNoInh, NotEnforced: e.checkNotEnf})
			} else {
				ct.TableChecks = append(ct.TableChecks, e.check)
				ct.TableCheckNoInherit = append(ct.TableCheckNoInherit, e.checkNoInh)
				ct.TableCheckNotEnforced = append(ct.TableCheckNotEnforced, e.checkNotEnf)
			}
			if e.checkNoInh {
				ct.TableHasNoInheritCheck = true
			}
		}
	}
}

// applyTypedElements puts the element list of a typed table on the statement.
func (ct *CreateTableStmt) applyTypedElements(yylex yyLexer, elems []*tableElem) {
	for _, e := range elems {
		if e.ofCol != nil {
			ct.OfTypeColumnOptions = append(ct.OfTypeColumnOptions, *e.ofCol)
		}
	}
	ct.addElements(yylex, elems)
}

// applyPartitionElements is applyTypedElements for a partition.
func (ct *CreateTableStmt) applyPartitionElements(yylex yyLexer, elems []*tableElem) {
	for _, e := range elems {
		if e.ofCol != nil {
			ct.PartitionOf.ColumnOptions = append(ct.PartitionOf.ColumnOptions, *e.ofCol)
		}
	}
	ct.addElements(yylex, elems)
}

// columnOptions is an entry of the element list of a typed table or a
// partition, which has gram.y's ColQualList and not the clauses before it.
func columnOptions(yylex yyLexer, name string, pos int, c *colConstraints) *tableElem {
	cd := NewColumnDefAt(pos, pos, name, NewColumnType("", "", nil, false))
	e := &tableElem{ofCol: cd}
	for _, k := range c.list {
		switch k.kind {
		case "storage", "compression", "fdwoptions":
			word := map[string]string{"storage": "STORAGE", "compression": "COMPRESSION", "fdwoptions": "OPTIONS"}[k.kind]
			raiseErr(yylex, &SyntaxError{Pos: k.pos, Raw: true, Message: "syntax error at or near \"" + sourceWord(yylex, k.pos, word) + "\""})
			return e
		}
	}
	applyColConstraints(yylex, cd, c)
	return e
}

// refuseNamed reports a clause that no `CONSTRAINT name` can precede (gram.y
// ColConstraint). pos is its first word.
func refuseNamed(yylex yyLexer, c *colConstraint, pos int) {
	word, ok := map[string]string{"collate": "COLLATE", "storage": "STORAGE", "compression": "COMPRESSION", "fdwoptions": "OPTIONS",
		"attr_deferrable": "DEFERRABLE", "attr_initially_deferred": "INITIALLY", "attr_initially_immediate": "INITIALLY",
		"attr_enforced": "ENFORCED"}[c.kind]
	if ok || c.name != "" {
		if c.name != "" {
			word = "CONSTRAINT"
		}
		raiseErr(yylex, &SyntaxError{Pos: pos, Raw: true, Message: "syntax error at or near \"" + sourceWord(yylex, pos, word) + "\""})
	}
}

// sourceWord is the word at pos as it was written.
func sourceWord(yylex yyLexer, pos int, word string) string {
	if ls, ok := yylex.(*lexerState); ok && pos >= 0 && pos+len(word) <= len(ls.src) {
		return ls.src[pos : pos+len(word)]
	}
	return word
}
