package parser

// colConstraint is one element of a column's constraint list (gram.y
// ColConstraint), or a clause that goopg's grammar has in the same list.
type colConstraint struct {
	kind       string        // "nn" | "pk" | "uq" | "def" | "check" | "fk" | ...
	pos        int           // of its first word, CONSTRAINT if it has a name
	name       string        // of CONSTRAINT name
	text       string        // check, gen: the expression; compression, storage: the name
	expr       Expr          // def
	collation  ObjectName    // collate
	fk         *fkInfo       // fk
	seq        *identityOpts // identity_*
	fdwOptions []FDWOptionChange
	tablespace string // pk, uq: USING INDEX TABLESPACE (M0150-0101)
	constrAttrs
}

// colConstraints is the constraint list of a column.
type colConstraints struct {
	list []*colConstraint
	// What transformConstraintAttrs remembers: the constraint that an
	// attribute belongs to, and which attributes it has.
	last                                        *colConstraint
	sawDeferrability, sawInitially, sawEnforced bool
	sawQual                                     bool // an element of ColQualList was read
}

// add appends an element, or gives an attribute to the constraint before it
// (parse_utilcmd.c transformConstraintAttrs).
func (cc *colConstraints) add(l yyLexer, k *colConstraint, pos int) {
	k.pos = pos
	refuse := func(message string) {
		raiseErr(l, &SyntaxError{Pos: pos, Message: message, Raw: true})
	}
	supports := func(kinds ...string) bool {
		for _, kind := range kinds {
			if cc.last != nil && cc.last.kind == kind {
				return true
			}
		}
		return false
	}
	switch k.kind {
	case "storage", "compression":
	case "fdwoptions":
		// gram.y columnDef has the options before ColQualList.
		for _, old := range cc.list {
			cc.sawQual = cc.sawQual || old.kind == "fdwoptions"
		}
		if cc.sawQual {
			refuse("syntax error at or near \"OPTIONS\"")
		}
	default:
		cc.sawQual = true
	}
	switch k.kind {
	case "attr_deferrable", "attr_not_deferrable":
		on := k.kind == "attr_deferrable"
		switch {
		case !supports("pk", "uq", "uq_nnd", "fk") && on:
			refuse("misplaced DEFERRABLE clause")
		case !supports("pk", "uq", "uq_nnd", "fk"):
			refuse("misplaced NOT DEFERRABLE clause")
		case cc.sawDeferrability:
			refuse("multiple DEFERRABLE/NOT DEFERRABLE clauses not allowed")
		case !on && cc.last.initiallyDeferred:
			refuse("constraint declared INITIALLY DEFERRED must be DEFERRABLE")
		default:
			cc.sawDeferrability, cc.last.deferrable = true, on
		}
	case "attr_initially_deferred", "attr_initially_immediate":
		deferred := k.kind == "attr_initially_deferred"
		switch {
		case !supports("pk", "uq", "uq_nnd", "fk") && deferred:
			refuse("misplaced INITIALLY DEFERRED clause")
		case !supports("pk", "uq", "uq_nnd", "fk"):
			refuse("misplaced INITIALLY IMMEDIATE clause")
		case cc.sawInitially:
			refuse("multiple INITIALLY IMMEDIATE/DEFERRED clauses not allowed")
		case deferred && cc.sawDeferrability && !cc.last.deferrable:
			refuse("constraint declared INITIALLY DEFERRED must be DEFERRABLE")
		default:
			cc.sawInitially, cc.last.initiallyDeferred = true, deferred
			cc.last.deferrable = cc.last.deferrable || deferred
		}
	case "attr_enforced", "attr_not_enforced":
		not := k.kind == "attr_not_enforced"
		switch {
		case !supports("check", "check_noinh", "fk") && not:
			refuse("misplaced NOT ENFORCED clause")
		case !supports("check", "check_noinh", "fk"):
			refuse("misplaced ENFORCED clause")
		case cc.sawEnforced:
			refuse("multiple ENFORCED/NOT ENFORCED clauses not allowed")
		default:
			cc.sawEnforced, cc.last.notEnforced = true, not
		}
	case "attr_not_valid":
		if supports("fk") {
			cc.last.notValid = true
		}
	default:
		cc.list = append(cc.list, k)
		switch k.kind {
		case "storage", "compression", "collate", "fdwoptions":
		default:
			cc.last, cc.sawDeferrability, cc.sawInitially, cc.sawEnforced = k, false, false, false
		}
	}
}

// applyColConstraints puts the constraints of a column definition on cd, whose
// name and type are set (parse_utilcmd.c transformColumnDefinition).
func applyColConstraints(l yyLexer, cd *ColumnDef, c *colConstraints) {
	serial := isSerialTypeName(cd.Type.Name)
	var nullable, sawNullable, sawDefault, sawIdentity, sawGenerated bool
	needNotNull := serial
	nullable = true
	conflict := func(pos int, what string) {
		if cd.Conflict == nil {
			cd.Conflict = &ColumnConflict{Pos: pos, What: what}
		}
	}
	const nullConflict = "conflicting NULL/NOT NULL declarations"
	var notNulls []colNotNullOccurrence
	for _, k := range c.list {
		switch k.kind {
		case "pk", "uq", "uq_nnd", "fk":
			if cd.KeyConstraintPos == 0 {
				cd.KeyConstraintPos = k.pos
			}
		}
		switch k.kind {
		case "null":
			if sawNullable && !nullable || needNotNull {
				conflict(k.pos, nullConflict)
			}
			nullable, sawNullable = true, true
		case "nn", "nn_noinh":
			if sawNullable && nullable {
				conflict(k.pos, nullConflict)
			}
			nullable, sawNullable, needNotNull = false, true, false
			notNulls = append(notNulls, colNotNullOccurrence{name: k.name, noInherit: k.kind == "nn_noinh", pos: k.pos})
		case "def":
			if sawDefault {
				conflict(k.pos, "multiple default values specified")
			}
			cd.DefaultExpr, sawDefault = k.expr, true
		case "gen", "gen_virtual":
			if sawGenerated {
				conflict(k.pos, "multiple generation clauses specified")
			}
			cd.GeneratedAlways, cd.GeneratedExpr, cd.GeneratedVirtual = true, k.text, k.kind == "gen_virtual"
			sawGenerated = true
		case "identity_always", "identity_default":
			if sawIdentity {
				conflict(k.pos, "multiple identity specifications")
			}
			cd.IdentityColumn, cd.IdentityAlways, sawIdentity = true, k.kind == "identity_always", true
			applyIdentityOpts(cd, k.seq)
			if !sawNullable {
				needNotNull = true
			} else if nullable {
				conflict(k.pos, nullConflict)
			}
		case "pk":
			if sawNullable && nullable {
				conflict(k.pos, nullConflict)
			}
			needNotNull = true
			if !cd.Primary {
				cd.Primary = true
				cd.PrimaryDeferrable, cd.PrimaryInitiallyDeferred = k.deferrable, k.initiallyDeferred
			}
		case "uq", "uq_nnd":
			if !cd.Unique {
				cd.Unique, cd.UniqueConstraintName, cd.UniqueNullsNotDistinct = true, k.name, k.kind == "uq_nnd"
				cd.UniqueDeferrable, cd.UniqueInitiallyDeferred = k.deferrable, k.initiallyDeferred
			}
		case "check", "check_noinh":
			if cd.CheckExpr == "" {
				cd.CheckExpr, cd.CheckConstraintName = k.text, k.name
				cd.CheckNoInherit, cd.CheckNotEnforced = k.kind == "check_noinh", k.notEnforced
			}
		case "fk":
			if cd.RefTable.Name == "" {
				cd.RefTable, cd.RefColumns, cd.FKMatchFull = k.fk.refTable, k.fk.refCols, k.fk.matchFull
				cd.OnDelete, cd.OnUpdate, cd.OnDeleteSetCols = k.fk.onDel, k.fk.onUp, k.fk.delSetCols
				cd.FKDeferrable, cd.FKInitiallyDeferred = k.deferrable, k.initiallyDeferred
				cd.FKNotValid, cd.FKNotEnforced = k.notValid, k.notEnforced
			}
		case "collate":
			cd.Collation, cd.CollationSchema, cd.collatePos = k.collation.Name, k.collation.Schema, k.pos
		case "storage":
			cd.Storage = k.text
		case "compression":
			cd.Compression = k.text
		case "fdwoptions":
			cd.FDWOptions = k.fdwOptions
		}
		if tc := k.tableConstraint(cd.Name); tc != nil {
			cd.Constraints = append(cd.Constraints, *tc)
		}
		switch {
		case sawDefault && sawIdentity:
			conflict(k.pos, "both default and identity specified")
		case sawDefault && sawGenerated:
			conflict(k.pos, "both default and generation expression specified")
		case sawIdentity && sawGenerated:
			conflict(k.pos, "both identity and generation expression specified")
		}
	}
	// The default of a serial column comes after the others.
	if serial && sawDefault {
		conflict(0, "multiple default values specified")
	}
	cd.NotNull = !nullable || cd.Primary
	cd.NotNullExplicit = len(notNulls) > 0
	if len(notNulls) == 0 {
		return
	}
	// After Primary and IdentityColumn, which refuse NO INHERIT.
	if err := resolveColumnNotNull(cd, notNulls); err != nil {
		if se, ok := err.(*SyntaxError); ok {
			raiseErr(l, se)
		}
	}
}

// tableConstraint is the constraint of the column as one of the table, or nil.
func (k *colConstraint) tableConstraint(column string) *TableConstraint {
	switch k.kind {
	case "check", "check_noinh":
		return &TableConstraint{Pos: k.pos, Check: &PartitionCheckConstraint{Name: k.name, Expr: k.text,
			NoInherit: k.kind == "check_noinh", NotEnforced: k.notEnforced}}
	case "pk", "uq", "uq_nnd":
		return &TableConstraint{Pos: k.pos, Key: &TableConstraintDef{Name: k.name, Columns: []string{column}, IsPrimary: k.kind == "pk",
			NullsNotDistinct: k.kind == "uq_nnd", Deferrable: k.deferrable, InitiallyDeferred: k.initiallyDeferred,
			IndexTablespace: k.tablespace}}
	case "fk":
		return &TableConstraint{Pos: k.pos, ForeignKey: &TableForeignKeyDef{Name: k.name, Columns: []string{column},
			RefTable: k.fk.refTable, RefColumns: k.fk.refCols, MatchFull: k.fk.matchFull,
			OnDelete: k.fk.onDel, OnUpdate: k.fk.onUp, OnDeleteSetCols: k.fk.delSetCols,
			Deferrable: k.deferrable, InitiallyDeferred: k.initiallyDeferred, NotValid: k.notValid, NotEnforced: k.notEnforced}}
	}
	return nil
}
