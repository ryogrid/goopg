package optimizer

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// namedStoreScope makes the transition tables of a trigger function entries of the
// scope of WITH names, below every WITH list of the statement. As the working table
// of a recursive query they are read where they are referred to.
func namedStoreScope(named []catalog.NamedStore) map[string]*plannedCTE {
	ctes := make(map[string]*plannedCTE, len(named))
	for _, s := range named {
		schema := make(Schema, len(s.Columns))
		for i, c := range s.Columns {
			schema[i] = SchemaColumn{Name: c.Name, Type: c.Type}
		}
		ctes[s.Name] = &plannedCTE{
			name:   s.Name,
			body:   &WorkTableScan{schema: schema, Table: &WorkTable{Name: s.Name}, rows: s.Rows, Store: s.Store},
			schema: schema,
			table:  &catalog.Table{Name: s.Name, Columns: s.Columns},
		}
	}
	return ctes
}

// refuseNamedTarget is the start of setTargetTable: a transition table hides a table
// of its name, also below a WITH query of that name.
func refuseNamedTarget(cat catalog.Catalog, schema, name string) error {
	st := planStateOf(cat)
	if st == nil || schema != "" {
		return nil
	}
	for _, s := range st.named {
		if s.Name == name {
			return &PlanError{Code: "0A000", Pos: -1, Message: fmt.Sprintf("relation \"%s\" cannot be the target of a modifying statement", name)}
		}
	}
	return nil
}

// refuseNamedTargets does it for a statement and the statements in its WITH lists.
func refuseNamedTargets(cat catalog.Catalog, stmt parser.Stmt) error {
	if st := planStateOf(cat); st == nil || len(st.named) == 0 {
		return nil
	}
	var with *parser.WithClause
	var target *parser.RangeVar
	switch s := stmt.(type) {
	case *parser.SelectStmt:
		with = s.With
	case *parser.InsertStmt:
		with, target = s.With, &s.Target
	case *parser.UpdateStmt:
		with, target = s.With, &s.Target
	case *parser.DeleteStmt:
		with, target = s.With, &s.Target
	case *parser.MergeStmt:
		with, target = s.With, &s.Target
	}
	if with != nil {
		for _, cte := range with.CTEs {
			if err := refuseNamedTargets(cat, cte.DMLBody); err != nil {
				return err
			}
		}
	}
	if target == nil {
		return nil
	}
	return refuseNamedTarget(cat, target.Schema, target.Name)
}
