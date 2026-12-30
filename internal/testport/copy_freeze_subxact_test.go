package testport

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CopyFreezeNeedsNewTable: COPY ... (FREEZE) takes only a table
// created or truncated in the current subtransaction (CopyFrom checks
// rd_createSubid / rd_newRelfilelocatorSubid against
// GetCurrentSubTransactionId, SQLSTATE 55000). RELEASE hands the table to the
// parent; an aborted subtransaction forgets its TRUNCATE, even one that
// replaced an outer level's new file, but not a creation by an outer level
// (AtEOSubXact_cleanup). ROLLBACK TO starts a new subtransaction under the
// savepoint, so only RELEASE gets back to the outer level. M0150-0038 found
// every table accepted. The outcomes are PostgreSQL 18.3's.
func TestPort_CopyFreezeNeedsNewTable(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "freeze")
	n.Start()

	n.SafePSQL("postgres", "CREATE TABLE g (a int); INSERT INTO g VALUES (0)")
	n.SafePSQL("postgres", `BEGIN;
CREATE TABLE f1 (a int);
COPY f1 FROM stdin (FREEZE);
1
\.
SAVEPOINT s;
CREATE TABLE f2 (a int);
COPY f2 FROM stdin (FREEZE);
2
\.
RELEASE s;
COPY f2 FROM stdin (FREEZE);
3
\.
SAVEPOINT s4;
TRUNCATE f1;
ROLLBACK TO s4;
RELEASE s4;
COPY f1 FROM stdin (FREEZE);
4
\.
TRUNCATE g;
COPY g FROM stdin (FREEZE);
5
\.
SAVEPOINT s5;
TRUNCATE g;
RELEASE s5;
COPY g FROM stdin (FREEZE);
6
\.
COMMIT;`)
	if got := n.SafePSQL("postgres", "SELECT (SELECT string_agg(a::text, ',' ORDER BY a) FROM f1) || ' ' || (SELECT string_agg(a::text, ',' ORDER BY a) FROM f2) || ' ' || (SELECT string_agg(a::text, ',' ORDER BY a) FROM g)"); got != "1,4 2,3 6" {
		t.Errorf("rows after the accepted COPY FREEZEs: %s, want 1,4 2,3 6", got)
	}

	const refused = "cannot perform COPY FREEZE because the table was not created or truncated in the current subtransaction"
	for name, script := range map[string]string{
		"existing table":          "COPY g FROM stdin (FREEZE);\n7\n\\.\n",
		"created a statement ago": "CREATE TABLE h (a int);\nCOPY h FROM stdin (FREEZE);\n7\n\\.\n",
		"created by the parent":   "BEGIN;\nCREATE TABLE h2 (a int);\nSAVEPOINT s;\nCOPY h2 FROM stdin (FREEZE);\n7\n\\.\n",
		"after rollback to":       "BEGIN;\nCREATE TABLE h3 (a int);\nSAVEPOINT a;\nROLLBACK TO a;\nCOPY h3 FROM stdin (FREEZE);\n7\n\\.\n",
		"inner truncate undone":   "BEGIN;\nTRUNCATE g;\nSAVEPOINT a;\nTRUNCATE g;\nROLLBACK TO a;\nRELEASE a;\nCOPY g FROM stdin (FREEZE);\n7\n\\.\n",
		"truncate after commit":   "BEGIN;\nTRUNCATE g;\nCOMMIT;\nCOPY g FROM stdin (FREEZE);\n7\n\\.\n",
	} {
		_, stderr, exit := n.PSQLExit("postgres", script)
		if exit != 3 || !strings.Contains(stderr, refused) {
			t.Errorf("%s: exit %d, stderr %q; want the 55000 error", name, exit, stderr)
		}
	}
	if got := n.SafePSQL("postgres", "SELECT count(*) FROM g WHERE a = 7"); got != "0" {
		t.Errorf("a refused COPY FREEZE stored %s rows", got)
	}
}
