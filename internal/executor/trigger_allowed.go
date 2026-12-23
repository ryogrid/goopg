package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// checkTriggerAllowed holds CreateTriggerFiringOn's rules for the kinds of
// relations and the forms of triggers.
func checkTriggerAllowed(tbl *catalog.Table, s *parser.CreateTriggerStmt) error {
	var (
		insteadOf   = catalog.TriggerTiming(s.Timing) == catalog.TriggerInsteadOf
		truncate    = slices.Contains(s.Events, "truncate")
		transitions = s.OldTransitionTable != "" || s.NewTransitionTable != ""
		view        = tbl.View != nil && !tbl.IsMatView
		foreign     = tbl.ForeignServerName != ""
	)
	wrongKind := func(kind, detail string) error {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("\"%s\" is a %s", tbl.Name, kind), Detail: detail}
	}
	unsupported := func(message string) error { return &ExecError{Code: "0A000", Message: message} }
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
	if transitions {
		if foreign {
			return wrongKind("foreign table", "Triggers on foreign tables cannot have transition tables.")
		}
		if view {
			return wrongKind("view", "Triggers on views cannot have transition tables.")
		}
	}
	return nil
}
