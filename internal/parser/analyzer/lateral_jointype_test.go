package analyzer

import "testing"

// TestLateralRefAcrossRightFullJoinRejected guards the port of upstream's
// check_lateral_ref_ok (parse_relation.c) for a table function on the right
// side of a RIGHT or FULL join. SQL:2008 keeps the left table in scope there
// but makes referencing it an error. goopg used to accept the reference and
// execute it: in the regress join case,
// `int4_tbl a RIGHT JOIN LATERAL generate_series(0, a.f1)` ran the series up
// to 2^31 and wedged the nightly regress suite (AI-20261212-002211-001).
func TestLateralRefAcrossRightFullJoinRejected(t *testing.T) {
	cat := analyzerCatalog(t)
	const detail = "The combining JOIN type must be INNER or LEFT for a LATERAL reference."
	rejected := []string{
		"SELECT g FROM pgbench_accounts a RIGHT JOIN LATERAL generate_series(0, a.aid) g ON true",
		"SELECT g FROM pgbench_accounts a FULL JOIN LATERAL generate_series(0, a.aid) g ON true",
		// Unqualified: colNameToVar finds the column in the lateral-only
		// item and raises the same error.
		"SELECT g FROM pgbench_accounts a RIGHT JOIN generate_series(0, aid) g ON true",
	}
	for _, sql := range rejected {
		err := Analyze(parseOne(t, sql), cat)
		ae, ok := err.(*AnalyzeError)
		if !ok {
			t.Errorf("Analyze(%q): err=%v (%T), want *AnalyzeError", sql, err, err)
			continue
		}
		if ae.Code != "42P10" {
			t.Errorf("Analyze(%q): code=%s want 42P10", sql, ae.Code)
		}
		if want := `invalid reference to FROM-clause entry for table "a"`; ae.Message != want {
			t.Errorf("Analyze(%q): msg %q want %q", sql, ae.Message, want)
		}
		if ae.Detail != detail {
			t.Errorf("Analyze(%q): detail %q want %q", sql, ae.Detail, detail)
		}
	}
	// INNER and LEFT joins may reference the left side; a RIGHT join whose
	// function references nothing on the left is fine.
	accepted := []string{
		"SELECT g FROM pgbench_accounts a LEFT JOIN LATERAL generate_series(0, a.aid) g ON true",
		"SELECT g FROM pgbench_accounts a JOIN LATERAL generate_series(0, a.aid) g ON true",
		"SELECT g FROM pgbench_accounts a RIGHT JOIN generate_series(0, 3) g ON true",
	}
	for _, sql := range accepted {
		if err := Analyze(parseOne(t, sql), cat); err != nil {
			t.Errorf("Analyze(%q): unexpected error %v", sql, err)
		}
	}
}
