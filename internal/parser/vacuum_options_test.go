package parser

import "testing"

// The value of an option counts (defGetBoolean): VACUUM (FULL false) is no FULL.
func TestVacuumOptionValues(t *testing.T) {
	flags := func(v *VacuumStmt) map[string]bool {
		return map[string]bool{"verbose": v.Verbose, "analyze": v.Analyze, "full": v.Full, "freeze": v.Freeze,
			"disable_page_skipping": v.DisablePageSkipping, "skip_locked": v.SkipLocked,
			"skip_database_stats": v.SkipDatabaseStats, "only_database_stats": v.OnlyDatabaseStats}
	}
	for name := range flags(&VacuumStmt{}) {
		for value, want := range map[string]bool{"": true, "true": true, "on": true, "1": true, "false": false, "off": false, "0": false} {
			sql := "VACUUM (" + name + " " + value + ") t"
			stmts, err := Parse(sql)
			if err != nil {
				t.Errorf("%s: %v", sql, err)
				continue
			}
			for n, got := range flags(stmts[0].(*VacuumStmt)) {
				if got != (want && n == name) {
					t.Errorf("%s: %s is %v", sql, n, got)
				}
			}
		}
	}
}
