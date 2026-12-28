package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
)

// refuseRules raises an error for a statement on tbl that a rule would change: rules
// are stored but not applied, and without them the rows would go to the wrong place.
// Which rules count is matchLocks. MERGE is refused by PostgreSQL as well.
func refuseRules(tbl *catalog.Table, cat catalog.Catalog, cmds viewCmds) error {
	if len(tbl.Rules) == 0 {
		return nil
	}
	not := byte('R')
	if sp := searchPathOf(cat); sp != nil && sp.Settings != nil {
		if role, _ := sp.Settings("session_replication_role"); strings.EqualFold(role, "replica") {
			not = 'O'
		}
	}
	for _, r := range tbl.Rules {
		if e := r.EvEnabled(); e == 'D' || e == not {
			continue
		}
		if cmds&viewCmdMerge != 0 {
			return &PlanError{Code: "0A000", Message: fmt.Sprintf("cannot execute MERGE on relation \"%s\"", tbl.Name),
				Detail: "MERGE is not supported for relations with rules."}
		}
		if r.Action == "" && !r.Instead {
			continue // DO ALSO NOTHING
		}
		for _, a := range viewActions {
			if cmds&a.cmd != 0 && a.trig == r.Event {
				return &PlanError{Code: "0A000", Message: "rules for " + r.Event + " are not supported yet",
					Detail: fmt.Sprintf("Rule \"%s\" on relation \"%s\" would change the statement.", r.Name, tbl.Name),
					Hint:   "ALTER TABLE ... DISABLE RULE runs the statement without the rule."}
			}
		}
	}
	return nil
}

// RefuseActionRules is refuseRules for the query of a foreign key action, which changes
// tbl; event is "update" or "delete".
func RefuseActionRules(tbl *catalog.Table, cat catalog.Catalog, event string) error {
	cmd := viewCmdDelete
	if event == "update" {
		cmd = viewCmdUpdate
	}
	return refuseRules(tbl, cat, cmd)
}

func errOnConflictRules() error {
	return &PlanError{Code: "0A000", Message: "INSERT with ON CONFLICT clause cannot be used with table that has INSERT or UPDATE rules"}
}
