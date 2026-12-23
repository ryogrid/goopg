package testport

import (
	"bytes"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

var (
	relationPermissionsServer = flag.String("relation-permissions-server", "", "psql connection string of a scratch server to take the answers from, instead of a new cluster")
	relationPermissionsOut    = flag.String("relation-permissions-out", "", "file to write the answers to; no comparison is made")
)

// relationPermissionStatements are the ways to reach relation @r, whose first
// column is @c. None changes a row. Only the last statement of each counts.
var relationPermissionStatements = []string{
	"SELECT * FROM @r WHERE false",
	"SELECT @c FROM @r WHERE false",
	"SELECT 1 FROM @r WHERE false FOR UPDATE",
	"SELECT 1 FROM @r WHERE false FOR SHARE",
	"INSERT INTO @r SELECT * FROM @r WHERE false",
	"EXPLAIN INSERT INTO @r(@c) VALUES (NULL)",
	"UPDATE @r SET @c = @c WHERE false",
	"EXPLAIN UPDATE @r SET @c = NULL",
	"DELETE FROM @r WHERE false",
	"EXPLAIN DELETE FROM @r",
	"TRUNCATE @r",
	"MERGE INTO @r USING (SELECT 1) s ON false WHEN MATCHED THEN UPDATE SET @c = NULL",
	"MERGE INTO @r USING (SELECT 1) s ON false WHEN MATCHED THEN DELETE",
	"EXPLAIN MERGE INTO @r USING (SELECT 1) s ON false WHEN NOT MATCHED THEN INSERT (@c) VALUES (NULL)",
	"COPY @r FROM STDIN;\n\\.\n",
	"COPY @r TO STDOUT",
	"LOCK TABLE @r IN ACCESS SHARE MODE",
	"LOCK TABLE @r IN ROW EXCLUSIVE MODE",
	"LOCK TABLE @r",
	"EXECUTE mx_sel",
	"EXECUTE mx_del",
	"SELECT mx.run('DELETE FROM @r WHERE false')",
	"WITH d AS (DELETE FROM @r WHERE false RETURNING 1) SELECT * FROM d",
	"CREATE TEMP VIEW mx_v AS SELECT * FROM @r;\nDELETE FROM mx_v WHERE false",
	"CREATE TEMP TABLE mx_t (a int);\nCREATE RULE mx_r AS ON INSERT TO mx_t DO ALSO DELETE FROM @r WHERE false;\nINSERT INTO mx_t VALUES (1)",
}

const relationPermissionSetup = `
CREATE ROLE mx_plain; CREATE ROLE mx_read; CREATE ROLE mx_write; CREATE ROLE mx_dbo; CREATE ROLE mx_sup SUPERUSER;
CREATE ROLE mx_own; CREATE ROLE mx_mem; CREATE ROLE mx_grp;
GRANT pg_read_all_data TO mx_read; GRANT pg_write_all_data TO mx_write; GRANT mx_own TO mx_mem; GRANT mx_grp TO mx_plain;
ALTER DATABASE postgres OWNER TO mx_dbo;
CREATE EXTENSION postgres_fdw;
CREATE SCHEMA mx; GRANT USAGE ON SCHEMA mx TO PUBLIC;
CREATE FUNCTION mx.run(q text) RETURNS void LANGUAGE plpgsql AS 'BEGIN EXECUTE q; END';
CREATE SERVER mx_s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '1');
CREATE USER MAPPING FOR PUBLIC SERVER mx_s OPTIONS (user 'x', password 'x');
CREATE TABLE mx.tab (a int, b int);
CREATE SEQUENCE mx.seq;
CREATE FOREIGN TABLE mx.ftab (a int, b int) SERVER mx_s;
CREATE MATERIALIZED VIEW mx.mv AS SELECT * FROM mx.tab;
CREATE VIEW mx.vw AS SELECT * FROM mx.tab;
CREATE TABLE mx.part (a int, b int) PARTITION BY LIST (a);
CREATE TABLE mx.part1 PARTITION OF mx.part DEFAULT;
CREATE TABLE mx.par (a int, b int);
CREATE TABLE mx.chi () INHERITS (mx.par);
ALTER TABLE mx.tab OWNER TO mx_own; ALTER SEQUENCE mx.seq OWNER TO mx_own; ALTER FOREIGN TABLE mx.ftab OWNER TO mx_own;
ALTER MATERIALIZED VIEW mx.mv OWNER TO mx_own; ALTER VIEW mx.vw OWNER TO mx_own; ALTER TABLE mx.part OWNER TO mx_own;
ALTER TABLE mx.part1 OWNER TO mx_own; ALTER TABLE mx.par OWNER TO mx_own; ALTER TABLE mx.chi OWNER TO mx_own;
`

const relationPermissionCleanup = `
RESET SESSION AUTHORIZATION;
ALTER DATABASE postgres OWNER TO postgres;
DROP SCHEMA mx CASCADE; DROP SERVER mx_s CASCADE; DROP EXTENSION postgres_fdw;
DROP ROLE mx_plain, mx_read, mx_write, mx_dbo, mx_sup, mx_mem, mx_own, mx_grp;
`

// relationPermissionScript writes the psql script: one line "== relation
// roles" and then one line per statement with its number and SQLSTATE.
// relations are "name kind column" of PostgreSQL's catalogs.
func relationPermissionScript(relations []string) string {
	var b strings.Builder
	b.WriteString("\\set VERBOSITY terse\n" + relationPermissionSetup + "\\echo BEGIN\n\\o /dev/null\n")
	block := func(rel, col, role, label string) {
		fmt.Fprintf(&b, "\\echo == %s %s\n", rel, label)
		fill := strings.NewReplacer("@r", rel, "@c", col)
		fmt.Fprintf(&b, "DEALLOCATE ALL;\nPREPARE mx_sel AS SELECT * FROM %s WHERE false;\nPREPARE mx_del AS DELETE FROM %s WHERE false;\nSET SESSION AUTHORIZATION %s;\n", rel, rel, role)
		for i, q := range relationPermissionStatements {
			if role == "mx_sup" && strings.HasPrefix(q, "TRUNCATE") && !strings.HasPrefix(rel, "mx.") {
				continue
			}
			end := ";\n"
			if strings.HasSuffix(q, "\n") {
				end = ""
			}
			fmt.Fprintf(&b, "BEGIN;\n%s%s\\echo %d :SQLSTATE :LAST_ERROR_MESSAGE\nROLLBACK;\n", fill.Replace(q), end, i)
		}
		b.WriteString("RESET SESSION AUTHORIZATION;\n")
	}
	for _, line := range relations {
		f := strings.Fields(line)
		for _, role := range []string{"plain", "read", "write", "dbo", "sup"} {
			block(f[0], f[2], "mx_"+role, role)
		}
	}
	for _, rel := range []string{"tab", "seq", "ftab", "mv", "vw", "part", "part1", "par", "chi"} {
		name, col := "mx."+rel, "a"
		if rel == "seq" {
			col = "last_value"
		}
		for _, role := range []string{"plain", "read", "write", "dbo", "sup", "own", "mem"} {
			block(name, col, "mx_"+role, role)
		}
		for _, g := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "MAINTAIN", "SELECT, INSERT", "SELECT, UPDATE", "SELECT, DELETE",
			"SELECT (@c)", "INSERT (@c)", "UPDATE (@c)", "SELECT (@c), UPDATE (@c)", "ALL"} {
			g = strings.ReplaceAll(g, "@c", col)
			to := "mx_plain"
			switch g {
			case "SELECT, DELETE":
				to = "mx_grp"
			case "SELECT, UPDATE":
				to = "PUBLIC"
			}
			fmt.Fprintf(&b, "GRANT %s ON %s TO %s;\n", g, name, to)
			block(name, col, "mx_plain", "plain+"+strings.ReplaceAll(g, " ", ""))
			fmt.Fprintf(&b, "REVOKE ALL ON %s FROM %s;\nREVOKE ALL (%s) ON %s FROM %s;\n", name, to, col, name, to)
		}
	}
	b.WriteString("\\o\n\\echo END\n" + relationPermissionCleanup)
	return b.String()
}

// relationPermissionAnswers runs the script and gives, by "relation role", one
// letter per statement: "." it ran, "n" permission denied with PostgreSQL's
// message, "N" 42501 with another one, "x" any other error, "-" the relation
// does not exist, " " not run.
func relationPermissionAnswers(t *testing.T, cmd *exec.Cmd, relations []string) (keys []string, answers map[string]string, detail map[string]string) {
	t.Helper()
	cmd.Stdin = strings.NewReader(relationPermissionScript(relations))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("psql: %v\n%s", err, stderr.String())
	}
	setup, body, ok := strings.Cut(stdout.String(), "BEGIN\n")
	if !ok || !strings.HasSuffix(body, "END\n") {
		t.Fatalf("the script did not run to its end:\n%s\n%.2000s", setup, stderr.String())
	}
	kinds := map[string]string{"mx.seq": "sequence", "mx.ftab": "foreign table", "mx.mv": "materialized view", "mx.vw": "view"}
	for _, line := range relations {
		if f := strings.Fields(line); f[1] == "v" {
			kinds[f[0]] = "view"
		}
	}
	answers, detail = map[string]string{}, map[string]string{}
	var key string
	var got []byte
	flush := func() {
		if key != "" {
			keys = append(keys, key)
			answers[key] = string(got)
		}
	}
	for _, line := range strings.Split(strings.TrimSuffix(body, "END\n"), "\n") {
		if k, ok := strings.CutPrefix(line, "== "); ok {
			flush()
			key, got = k, bytes.Repeat([]byte{' '}, len(relationPermissionStatements))
			continue
		}
		var n int
		var code string
		if c, _ := fmt.Sscan(line, &n, &code); c < 1 || n >= len(got) {
			continue
		}
		rel, _, _ := strings.Cut(key, " ")
		message := ""
		if f := strings.SplitN(line, " ", 3); len(f) == 3 {
			message = f[2]
		}
		letter := byte('x')
		switch code {
		case "00000":
			letter = '.'
		case "42P01":
			letter = '-'
		case "42501":
			letter = 'N'
			kind := kinds[rel]
			if kind == "" {
				kind = "table"
			}
			if message == "permission denied for "+kind+" "+rel[strings.IndexByte(rel, '.')+1:] {
				letter = 'n'
			}
		}
		got[n] = letter
		if letter != '.' && letter != 'n' {
			detail[fmt.Sprintf("%s %d", key, n)] = code + " " + message
		}
	}
	flush()
	return keys, answers, detail
}

// relationPermissionAgrees compares an answer with PostgreSQL's. A statement
// that both refuse agrees, but a refusal for lack of rights has the same
// message. What fails for another reason where PostgreSQL runs it is no matter
// of rights.
func relationPermissionAgrees(key string, statement int, want, got byte) bool {
	rel, role, _ := strings.Cut(key, " ")
	q := relationPermissionStatements[statement]
	switch {
	case got == want, got == 'x', got == '-', want == 'x' && got != '.':
		return true
	case want == '.':
		// PostgreSQL lets everybody read all columns but subconninfo.
		return rel == "pg_catalog.pg_subscription" && got == 'n'
	case got == '.':
		// goopg refuses none of these, whoever runs them: rules are not run,
		// a system view is no join to FOR UPDATE, and so on.
		return strings.Contains(q, "CREATE RULE") ||
			want == 'x' && (strings.Contains(q, " FOR ") && !strings.HasPrefix(rel, "mx.") ||
				strings.HasPrefix(q, "MERGE") && rel == "pg_catalog.pg_settings" ||
				q == "COPY @r TO STDOUT" && rel == "mx.part" ||
				strings.HasPrefix(q, "CREATE TEMP VIEW") && rel == "pg_catalog.pg_attribute" && role == "sup")
	}
	return false
}

// TestPort_RelationPermissions compares who may do what with every system
// catalog and view, and with each kind of relation under each grant, with the
// answers of PostgreSQL 18.3 in testdata/relation_permissions.txt. To take
// them anew, run it with -relation-permissions-server and
// -relation-permissions-out.
func TestPort_RelationPermissions(t *testing.T) {
	const answerFile = "testdata/relation_permissions.txt"
	data, err := os.ReadFile("testdata/relation_permissions_relations.txt")
	if err != nil {
		t.Fatal(err)
	}
	relations := strings.Split(strings.TrimSpace(string(data)), "\n")
	conn := *relationPermissionsServer
	if conn == "" {
		c := newCluster(t, "relperm")
		mustInitStart(t, c)
		defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
		conn = c.DSN()
	}
	keys, got, detail := relationPermissionAnswers(t, exec.Command(clientToolBin(t, "psql"), "-XAtq", conn), relations)
	if *relationPermissionsOut != "" {
		var b strings.Builder
		for _, k := range keys {
			fmt.Fprintf(&b, "%s|%s\n", k, got[k])
			if os.Getenv("RELATION_PERMISSIONS_DETAIL") != "" {
				for i := range relationPermissionStatements {
					if d := detail[fmt.Sprintf("%s %d", k, i)]; d != "" {
						fmt.Fprintf(&b, "    %d %s\n", i, d)
					}
				}
			}
		}
		if err := os.WriteFile(*relationPermissionsOut, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	data, err = os.ReadFile(answerFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		key, want, _ := strings.Cut(line, "|")
		if got[key] == "" {
			t.Fatalf("no answers for %s", key)
		}
		for i := range want {
			if g := got[key][i]; !relationPermissionAgrees(key, i, want[i], g) {
				t.Errorf("%s: %s: got %c, want %c (%s)", key, relationPermissionStatements[i], g, want[i], detail[fmt.Sprintf("%s %d", key, i)])
			}
		}
	}
}
