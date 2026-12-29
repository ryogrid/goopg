package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/analyzer"
)

// checkTriggerAllowed holds CreateTriggerFiringOn's rules for the kinds of
// relations and the forms of triggers.
func checkTriggerAllowed(tbl *catalog.Table, s *parser.CreateTriggerStmt) error {
	var (
		insteadOf   = catalog.TriggerTiming(s.Timing) == catalog.TriggerInsteadOf
		truncate    = slices.Contains(s.Events, "truncate")
		transitions = len(s.Transitions) > 0
		view        = tbl.View != nil && !tbl.IsMatView
		foreign     = tbl.ForeignServerName != ""
	)
	wrongKind := func(kind, detail string) error {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is a %s", tbl.Name, kind), Detail: detail}
	}
	unsupported := func(message string) error { return &ExecError{Code: "0A000", Message: message} }
	if s.Replace && s.IsConstraint {
		return &ExecError{Code: "0A000", Pos: s.Pos(), Message: "CREATE OR REPLACE CONSTRAINT TRIGGER is not supported"}
	}
	switch {
	case view:
		if !insteadOf && s.ForEachRow {
			return wrongKind("view", "Views cannot have row-level BEFORE or AFTER triggers.")
		}
		if truncate {
			return wrongKind("view", "Views cannot have TRUNCATE triggers.")
		}
	case foreign:
		if insteadOf {
			return wrongKind("foreign table", "Foreign tables cannot have INSTEAD OF triggers.")
		}
		if s.IsConstraint {
			return wrongKind("foreign table", "Foreign tables cannot have constraint triggers.")
		}
	case tbl.IsMatView || tbl.IsSequence:
		return &ExecError{Code: "42809", Message: fmt.Sprintf("relation \"%s\" cannot have triggers", tbl.Name), Detail: relkindNotSupportedDetail(tbl)}
	default:
		if insteadOf {
			return wrongKind("table", "Tables cannot have INSTEAD OF triggers.")
		}
		if tbl.PartitionMethod != "" && s.ForEachRow && transitions {
			return &ExecError{Code: "0A000", Message: fmt.Sprintf("\"%s\" is a partitioned table", tbl.Name),
				Detail: "ROW triggers with transition tables are not supported on partitioned tables."}
		}
	}
	if s.ForEachRow && truncate {
		return unsupported("TRUNCATE FOR EACH ROW triggers are not supported")
	}
	if insteadOf {
		switch {
		case !s.ForEachRow:
			return unsupported("INSTEAD OF triggers must be FOR EACH ROW")
		case s.WhenExpr != nil:
			return unsupported("INSTEAD OF triggers cannot have WHEN conditions")
		case len(s.UpdateColumns) > 0:
			return unsupported("INSTEAD OF triggers cannot have column lists")
		}
	}
	var seen, events []string
	for _, e := range []string{"insert", "update", "delete"} {
		if slices.Contains(s.Events, e) {
			events = append(events, e)
		}
	}
	for _, t := range s.Transitions {
		invalid := func(message string) error { return &ExecError{Code: "42P17", Message: message} }
		if t.Side == "row" {
			return &ExecError{Code: "0A000", Message: "ROW variable naming in the REFERENCING clause is not supported",
				Hint: "Use OLD TABLE or NEW TABLE for naming transition tables."}
		}
		if foreign {
			return wrongKind("foreign table", "Triggers on foreign tables cannot have transition tables.")
		}
		if view {
			return wrongKind("view", "Triggers on views cannot have transition tables.")
		}
		if s.ForEachRow && tbl.PartitionParentOID != 0 {
			return unsupported("ROW triggers with transition tables are not supported on partitions")
		}
		if s.ForEachRow && len(tbl.InheritsParentOIDs) > 0 {
			return unsupported("ROW triggers with transition tables are not supported on inheritance children")
		}
		switch side, only := strings.ToUpper(t.Side), map[string]string{"old": "a DELETE", "new": "an INSERT"}[t.Side]; {
		case catalog.TriggerTiming(s.Timing) != catalog.TriggerAfter:
			return invalid("transition table name can only be specified for an AFTER trigger")
		case truncate:
			return unsupported("TRUNCATE triggers with transition tables are not supported")
		case len(events) != 1:
			return unsupported("transition tables cannot be specified for triggers with more than one event")
		case len(s.UpdateColumns) > 0:
			return unsupported("transition tables cannot be specified for triggers with column lists")
		case events[0] == map[string]string{"old": "insert", "new": "delete"}[t.Side]:
			return invalid(fmt.Sprintf("%s TABLE can only be specified for %s or UPDATE trigger", side, only))
		case slices.Contains(seen, t.Side):
			return invalid(side + " TABLE cannot be specified multiple times")
		}
		seen = append(seen, t.Side)
	}
	if len(seen) == 2 && s.OldTransitionTable == s.NewTransitionTable {
		return &ExecError{Code: "42P17", Message: "OLD TABLE name and NEW TABLE name cannot be the same"}
	}
	return nil
}

// missingRowColumnHint is the hint for a column that tbl lacks, read of the row
// `old` or `new` of a trigger or a rule.
func missingRowColumnHint(tbl *catalog.Table, row, column string) string {
	_, hint := analyzer.MissingColumn(row, column, []analyzer.RangeEntry{{Name: "old", Columns: tbl.Columns}, {Name: "new", Columns: tbl.Columns}})
	return hint
}

// checkTriggerWhen refuses a WHEN that reads a row which an event of the trigger
// does not have. PostgreSQL would crash on it.
func checkTriggerWhen(ctx *Context, tbl *catalog.Table, s *parser.CreateTriggerStmt) (err error) {
	before := catalog.TriggerTiming(s.Timing) == catalog.TriggerBefore
	refuse := func(pos int, code, message, detail string) {
		if err == nil {
			err = &ExecError{Code: code, Pos: pos, Message: message, Detail: detail}
		}
	}
	check := func(pos int, row, column string) {
		at := columnNumber(tbl, column)
		if row != "old" && row != "new" {
			refuse(pos, "42P01", fmt.Sprintf("missing FROM-clause entry for table \"%s\"", row), "")
		} else if at < 0 && column != "*" && !isSystemColumn(column) {
			if err == nil {
				err = &ExecError{Code: "42703", Pos: pos, Message: fmt.Sprintf("column %s.%s does not exist", row, column),
					Hint: missingRowColumnHint(tbl, row, column)}
			}
		}
		generated := slices.ContainsFunc(tbl.Columns, func(c catalog.Column) bool { return c.GeneratedExpr != "" })
		switch {
		case !s.ForEachRow:
			refuse(pos, "42P17", "statement trigger's WHEN condition cannot reference column values", "")
		case row == "old" && slices.Contains(s.Events, "insert"):
			refuse(pos, "42P17", "INSERT trigger's WHEN condition cannot reference OLD values", "")
		case row == "old":
		case slices.Contains(s.Events, "delete"):
			refuse(pos, "42P17", "DELETE trigger's WHEN condition cannot reference NEW values", "")
		case !before:
		case isSystemColumn(column):
			refuse(pos, "0A000", "BEFORE trigger's WHEN condition cannot reference NEW system columns", "")
		case column == "*" && generated:
			refuse(pos, "42P17", "BEFORE trigger's WHEN condition cannot reference NEW generated columns",
				"A whole-row reference is used and the table contains generated columns.")
		case at >= 0 && tbl.Columns[at].GeneratedExpr != "":
			refuse(pos, "42P17", "BEFORE trigger's WHEN condition cannot reference NEW generated columns",
				fmt.Sprintf("Column \"%s\" is a generated column.", column))
		}
	}
	rewriteParserExpr(s.WhenExpr, func(x parser.Expr) (parser.Expr, bool) {
		switch r := x.(type) {
		case *parser.ColumnRef:
			switch name := r.Column; {
			case r.Table != "":
				check(r.Pos(), r.Table, r.Column)
			case name == "old" || name == "new":
				check(r.Pos(), name, "*")
			case columnNumber(tbl, r.Column) >= 0 || isSystemColumn(r.Column):
				refuse(r.Pos(), "42702", fmt.Sprintf("column reference \"%s\" is ambiguous", r.Column), "")
			case err == nil:
				err = &ExecError{Code: "42703", Pos: r.Pos(), Message: fmt.Sprintf("column \"%s\" does not exist", r.Column),
					Hint: missingRowColumnHint(tbl, "", r.Column)}
			}
		case *parser.StarExpr:
			check(r.Pos(), r.Table, "*")
		case *parser.FuncCall:
			switch name := strings.ToLower(r.Name.Name); {
			case r.Over != nil:
				refuse(r.Pos(), "42P20", "window functions are not allowed in trigger WHEN conditions", "")
			case isBuiltinSRF(name):
				refuse(r.Pos(), "0A000", "set-returning functions are not allowed in trigger WHEN conditions", "")
			case isKnownAggregate(name) || isUserDefinedAggregate(name, ctx):
				refuse(r.Pos(), "42803", "aggregate functions are not allowed in trigger WHEN conditions", "")
			}
		case *parser.SubqueryExpr, *parser.ExistsExpr, *parser.ArraySubqueryExpr:
			refuse(x.Pos(), "0A000", "cannot use subquery in trigger WHEN condition", "")
		case *parser.InExpr:
			if r.Subquery != nil {
				refuse(x.Pos(), "0A000", "cannot use subquery in trigger WHEN condition", "")
			}
		}
		return nil, false
	})
	im, _ := underlyingInMemory(ctx.Catalog)
	if r, ok := s.WhenExpr.(*parser.ColumnRef); ok && err == nil && im != nil {
		if at := columnNumber(tbl, r.Column); at >= 0 {
			if typ := columnTypeOID(im, tbl, tbl.Columns[at].Type); typ != catalog.OIDBool && typ < catalog.FirstUserOID { // else maybe a domain
				refuse(r.Pos(), "42804", fmt.Sprintf("argument of WHEN must be type boolean, not type %s", formatTypeOID(int64(typ), -1)), "")
			}
		}
	}
	return err
}
