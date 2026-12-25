package postmaster

import "testing"

// TestPostgresFdwSubPlans runs subplans over foreign tables for several outer rows and
// compares what the remote server receives: a scan is not ended between two of them.
func TestPostgresFdwSubPlans(t *testing.T) {
	runFdwScriptTest(t, "testdata/postgres_fdw_subplans", differs(map[string][]string{
		"PostgreSQL sorts for the set operation, goopg hashes": {
			`SELECT a.id FROM a WHERE NOT EXISTS (SELECT id FROM b WHERE w > 1 INTERSECT SELECT id FROM c WHERE c.v > a.v) ORDER BY 1`,
			`SELECT a.id, (SELECT string_agg(x.id::text, ',' ORDER BY x.id) FROM (SELECT id FROM b WHERE w > 8 UNION SELECT id FROM c WHERE c.v > a.v AND c.id > 25) x) FROM a ORDER BY 1`,
		},
		"goopg keeps the results for values of the parameters": {
			`SELECT a.id, (SELECT count(*) FROM b WHERE b.k = a.k) FROM a ORDER BY 1`,
			`SELECT a.id, (SELECT count(*) FROM b, (SELECT id FROM other OFFSET 0) o WHERE b.k = a.k AND o.id > a.v) FROM a ORDER BY 1`,
		},
		"a scan with the same value again keeps its rows": {
			`SELECT a.id, (SELECT count(*) + a.id FROM b WHERE b.k = a.k AND random() >= 0) FROM a ORDER BY 1`,
		},
	}), nil)
}
