package postmaster

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/contrib/postgresfdw"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/misc"
)

// The connections of postgres_fdw, tested through a goopg server in this process
// against a real PostgreSQL as the remote. The same local statements are run on
// PostgreSQL with the original postgres_fdw to write the expected results:
//
//	GOOPG_PGFDW_ORACLE=$(scripts/pgfdw-oracle.sh bindir) go test ./internal/postmaster -run TestPostgresFdwSequences
//
// There are no foreign scans here yet, so functions stand for them. On goopg
// they are Go functions, on PostgreSQL PL/pgSQL functions with a foreign scan.

const fdwSequencesFile = "testdata/postgres_fdw_sequences.txt"

func startRemote(t *testing.T, bin string) *pgcluster.Cluster {
	t.Helper()
	c, err := pgcluster.New("fdwremote", pgcluster.Options{BinDir: bin, User: "postgres", WalLevel: "replica",
		DataDir:   filepath.Join(t.TempDir(), "pgdata"),
		ExtraConf: []string{"log_statement = 'all'", "log_line_prefix = '%a|'", "autovacuum = off", "max_prepared_transactions = 5", "unix_socket_directories = ''"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill() })
	hba := filepath.Join(c.DataDir(), "pg_hba.conf")
	rules, err := os.ReadFile(hba)
	if err == nil {
		err = os.WriteFile(hba, append([]byte("host all scram_user all scram-sha-256\n"), rules...), 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	return c
}

func localInstallBin(t *testing.T) string {
	t.Helper()
	bin, err := filepath.Abs("../../postgres/local_install/bin")
	if err != nil {
		t.Fatal(err)
	}
	pgcluster.Available(t, bin)
	return bin
}

// fdwLocal is a session on the local side.
type fdwLocal struct {
	t       *testing.T
	conn    *client.Conn
	port    string
	notices []string
}

func connectLocal(t *testing.T, addr string, extra ...client.KV) *fdwLocal {
	t.Helper()
	host, port, _ := strings.Cut(addr, ":")
	params := append([]client.KV{{Key: "host", Value: host}, {Key: "port", Value: port}, {Key: "user", Value: "postgres"}, {Key: "dbname", Value: "postgres"}}, extra...)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := client.Connect(ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	l := &fdwLocal{t: t, conn: conn, port: port}
	conn.SetNoticeHandler(func(f *client.Fields) {
		if f.SeverityNonLocalized == "WARNING" {
			l.notices = append(l.notices, fieldsText(f))
		}
	})
	return l
}

var remoteCommandRE = regexp.MustCompile(`(?m)^remote SQL command: ((?:START|SAVEPOINT|RELEASE|ROLLBACK|ABORT|COMMIT|DEALLOCATE ALL|SET).*)$`)

func fieldsText(f *client.Fields) string {
	s := f.SeverityNonLocalized + " " + f.SQLState + " " + f.Message
	if f.Detail != "" {
		s += "\n    DETAIL " + f.Detail
	}
	if f.Hint != "" {
		s += "\n    HINT " + f.Hint
	}
	// The other remote commands are not those of a foreign scan.
	if m := remoteCommandRE.FindStringSubmatch(f.Context); m != nil {
		s += "\n    CONTEXT remote SQL command: " + m[1]
	}
	return s
}

// run returns the reply: first row, warnings and error.
func (l *fdwLocal) run(sql string) string {
	l.t.Helper()
	l.notices = nil
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := l.conn.Exec(ctx, sql)
	if err != nil {
		l.t.Fatalf("%s: %v", sql, err)
	}
	out := slices.Clone(l.notices)
	switch {
	case res == nil:
		l.t.Fatalf("%s: no result: %s", sql, l.conn.ErrorMessage())
	case res.Err != nil:
		out = append(out, fieldsText(res.Err))
	case res.Status == client.FatalError:
		l.t.Fatalf("%s: %s", sql, res.ErrMsg)
	case res.NumRows() > 0:
		out = append(out, "= "+string(res.Value(0, 0)))
	}
	return strings.Join(out, "\n  ")
}

func (l *fdwLocal) must(sqls ...string) {
	l.t.Helper()
	for _, sql := range sqls {
		if out := l.run(sql); strings.HasPrefix(out, "ERROR") || strings.Contains(out, "\n  ERROR") {
			l.t.Fatalf("%s: %s", sql, out)
		}
	}
}

func (l *fdwLocal) want(sql, want string) {
	l.t.Helper()
	if got := l.run(sql); got != want {
		l.t.Errorf("%s\n got %s\nwant %s", sql, got, want)
	}
}

// startFdwServer starts goopg with the functions that stand for foreign scans.
func startFdwServer(t *testing.T, setup func(*Server)) (addr string, cat *catalog.InMemory) {
	t.Helper()
	conn := func(ctx *executor.Context, args []executor.Datum, prep bool) (*postgresfdw.RemoteConn, error) {
		im, _ := executor.UnderlyingInMemory(ctx.Catalog)
		srv, ok := im.LookupForeignServer(args[0].StringValue(), catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
		if !ok {
			return nil, fmt.Errorf("no server %s", args[0].StringValue())
		}
		return postgresfdw.GetConnectionFor(ctx, srv.OID, executor.CurrentRoleOID(ctx), prep)
	}
	query := func(sql string) func(*executor.Context, []executor.Datum) (executor.Datum, error) {
		return func(ctx *executor.Context, args []executor.Datum) (executor.Datum, error) {
			c, err := conn(ctx, args, false)
			if err != nil {
				return executor.NullDatum, err
			}
			// The extended protocol, as for DECLARE CURSOR.
			var res *client.Result
			if err := c.ProcessPending(ctx); err != nil {
				return executor.NullDatum, err
			}
			if c.SendQueryParams(sql, nil, nil) == nil {
				if res, err = c.LastResult(ctx); err != nil {
					return executor.NullDatum, err
				}
			}
			if res == nil || res.Status != client.TuplesOK {
				return executor.NullDatum, c.ReportError(res, sql)
			}
			return executor.NewStringDatum(string(res.Value(0, 0))), nil
		}
	}
	rowsText := func(rows []executor.Row, err error) (executor.Datum, error) {
		var lines []string
		for _, r := range rows {
			var cells []string
			for _, d := range r[:min(len(r), 5)] { // not the PID
				switch {
				case d.IsNull():
					cells = append(cells, "NULL")
				case d.Kind == executor.KindBool:
					cells = append(cells, fmt.Sprint(d.BoolValue())[:1])
				default:
					cells = append(cells, d.StringValue())
				}
			}
			lines = append(lines, strings.Join(cells, "|"))
		}
		slices.Sort(lines)
		return executor.NewStringDatum(strings.Join(lines, " ")), err
	}
	executor.SetCFunctionsForTest(map[string]func(*executor.Context, []executor.Datum) (executor.Datum, error){
		"q": query("SELECT 1"), "e": query("SELECT 1/0"), "sl": query("SELECT 1 FROM pg_sleep(60)"),
		"app": query("SELECT current_setting('application_name')"),
		"w": func(ctx *executor.Context, args []executor.Datum) (executor.Datum, error) {
			c, err := conn(ctx, args, false)
			if err != nil {
				return executor.NullDatum, err
			}
			return executor.NewStringDatum("1"), c.DoSQLCommand(ctx, "INSERT INTO public.w VALUES (1)")
		},
		"i": func(ctx *executor.Context, args []executor.Datum) (executor.Datum, error) {
			c, err := conn(ctx, args, true)
			if err != nil {
				return executor.NullDatum, err
			}
			name := fmt.Sprintf("pgsql_fdw_prep_%d", c.GetPrepStmtNumber())
			for _, send := range []func() error{
				func() error { return c.SendPrepare(name, "INSERT INTO public.d VALUES (1)", nil) },
				func() error { return c.SendQueryPrepared(name, nil) },
				func() error { return c.SendQuery("DEALLOCATE " + name) },
			} {
				_ = send()
				res, err := c.LastResult(ctx)
				if err != nil {
					return executor.NullDatum, err
				}
				if res == nil || res.Status != client.CommandOK {
					return executor.NullDatum, c.ReportError(res, "INSERT")
				}
			}
			return executor.NewStringDatum("1"), nil
		},
		"conns": func(ctx *executor.Context, _ []executor.Datum) (executor.Datum, error) {
			return rowsText(postgresfdw.GetConnections12(ctx, []executor.Datum{executor.NewBoolDatum(true)}))
		},
		"conns1": func(ctx *executor.Context, _ []executor.Datum) (executor.Datum, error) {
			return rowsText(postgresfdw.GetConnections(ctx, nil))
		},
		"disc": postgresfdw.Disconnect, "discall": postgresfdw.DisconnectAll,
	})
	addr, c, stop := startCopyExecServerWith(t, func(s *Server) {
		s.cfg.Registry = misc.BuildDefaultRegistry()
		s.cfg.Activity = activity.NewActivityRegistry(20)
		if setup != nil {
			setup(s)
		}
	})
	t.Cleanup(func() { stop(); executor.SetCFunctionsForTest(nil) })
	l := connectLocal(t, addr)
	for _, f := range []string{"q(text)", "e(text)", "sl(text)", "app(text)", "i(text)", "w(text)", "conns()", "conns1()"} {
		l.must("CREATE FUNCTION " + f + " RETURNS text LANGUAGE c AS 'fdw_test', 'x'")
	}
	l.must("CREATE FUNCTION disc(text) RETURNS bool LANGUAGE c AS 'fdw_test', 'x'",
		"CREATE FUNCTION discall() RETURNS bool LANGUAGE c AS 'fdw_test', 'x'")
	createPostgresFdw(l)
	l.conn.Close()
	return addr, c.(*catalog.InMemory)
}

func createPostgresFdw(l *fdwLocal) {
	l.t.Helper()
	l.must("CREATE EXTENSION postgres_fdw")
}

// startFdwOracle prepares a cluster with the original postgres_fdw.
func startFdwOracle(t *testing.T, bin string) (addr string) {
	t.Helper()
	c := startRemote(t, bin)
	c.Exec(t, `CREATE EXTENSION postgres_fdw;
CREATE FUNCTION scan(rel text, srv text) RETURNS text LANGUAGE plpgsql AS $$ DECLARE r text; BEGIN EXECUTE format('SELECT max(a) FROM %I', rel || '_' || srv) INTO r; RETURN r; END $$;
CREATE FUNCTION q(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN RETURN scan('q', $1); END $$;
CREATE FUNCTION e(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN RETURN scan('e', $1); END $$;
CREATE FUNCTION sl(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN RETURN scan('sl', $1); END $$;
CREATE FUNCTION i(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN EXECUTE format('INSERT INTO %I VALUES (1)', 'd_' || $1); RETURN '1'; END $$;
CREATE FUNCTION w(text) RETURNS text LANGUAGE plpgsql AS $$ BEGIN EXECUTE format('INSERT INTO %I VALUES (1)', 'w_' || $1); RETURN '1'; END $$;
CREATE FUNCTION conns() RETURNS text LANGUAGE sql AS $$ SELECT coalesce(string_agg(x, ' ' ORDER BY x COLLATE "C"), '') FROM (SELECT concat_ws('|', coalesce(server_name, 'NULL'), coalesce(user_name, 'NULL'), valid, used_in_xact, closed) x FROM postgres_fdw_get_connections(true)) $$;
CREATE FUNCTION disc(text) RETURNS bool LANGUAGE sql AS 'SELECT postgres_fdw_disconnect($1)';
CREATE FUNCTION discall() RETURNS bool LANGUAGE sql AS 'SELECT postgres_fdw_disconnect_all()';`)
	return "127.0.0.1:" + strconv.Itoa(c.Port())
}

func createServer(l *fdwLocal, remotePort int, name, options string, oracle bool) {
	l.t.Helper()
	l.must(fmt.Sprintf("CREATE SERVER %s FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '%d', dbname 'postgres', application_name 'seq_%s'%s)", name, remotePort, name, options),
		"CREATE USER MAPPING FOR CURRENT_USER SERVER "+name+" OPTIONS (user 'postgres')")
	if oracle {
		l.must(fmt.Sprintf("CREATE FOREIGN TABLE q_%[1]s (a int) SERVER %[1]s OPTIONS (table_name 'q');"+
			"CREATE FOREIGN TABLE e_%[1]s (a int) SERVER %[1]s OPTIONS (table_name 'e');"+
			"CREATE FOREIGN TABLE sl_%[1]s (a int) SERVER %[1]s OPTIONS (table_name 'sl');"+
			"CREATE FOREIGN TABLE d_%[1]s (a int) SERVER %[1]s OPTIONS (table_name 'd');"+
			"CREATE FOREIGN TABLE w_%[1]s (a int) SERVER %[1]s OPTIONS (table_name 'w');"+
			"GRANT ALL ON q_%[1]s TO PUBLIC", name))
	}
}

// remoteLog collects the transaction control statements a remote has logged.
type remoteLog struct {
	path string
	pos  int
}

var remoteStatementRE = regexp.MustCompile(`^seq_(\w+)\|LOG:  statement: ((?:START|SAVEPOINT|RELEASE|ROLLBACK|ABORT|COMMIT|DEALLOCATE ALL|SET).*)$`)

func (r *remoteLog) take(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(r.path)
	if err != nil {
		t.Fatal(err)
	}
	b = b[:strings.LastIndexByte(string(b), '\n')+1]
	var out []string
	for _, line := range strings.Split(string(b[r.pos:]), "\n") {
		if m := remoteStatementRE.FindStringSubmatch(line); m != nil {
			out = append(out, "  "+m[1]+": "+m[2])
		}
	}
	r.pos = len(b)
	// The order between servers is not determined with parallel commit.
	slices.SortStableFunc(out, func(a, b string) int {
		a, _, _ = strings.Cut(a, ":")
		b, _, _ = strings.Cut(b, ":")
		return strings.Compare(a, b)
	})
	return out
}

func remotePG(c *pgcluster.Cluster, sql string) string {
	out, _ := c.PSQLCombined("-Atc", sql)
	return strings.TrimSpace(out)
}

func waitRemote(t *testing.T, c *pgcluster.Cluster, sql, want string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		got := remotePG(c, sql)
		if got == want {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%s = %q, want %q; the backends: %s", sql, got, want,
				remotePG(c, "SELECT string_agg(concat_ws(' ', pid, application_name, state, wait_event, state_change - now(), query), '; ') FROM pg_stat_activity WHERE backend_type = 'client backend'"))
		}
	}
}

// Steps that are not SQL: "\kill SERVER" terminates the remote backend,
// "\truncate" empties the remote table that i() inserts into, and
// "\cancel SQL" cancels the statement while it waits for the remote.
// "\cancel! SQL" is the same where the remote command goes on, and ends it.
// "\gone SERVER SQL" waits after the statement until the remote backend is gone,
// and with it what it still had to log.
var fdwSequences = []struct {
	name  string
	steps []string
}{
	{"commit and rollback", []string{
		"SELECT q('s1')", "SELECT q('s1')", "SELECT conns()",
		"BEGIN", "SELECT q('s1')", "SELECT conns()", "COMMIT",
		"BEGIN ISOLATION LEVEL SERIALIZABLE", "SELECT q('s1')", "ROLLBACK",
		"BEGIN", "SELECT 1", "COMMIT",
	}},
	{"savepoints", []string{
		"BEGIN", "SAVEPOINT a", "SAVEPOINT b", "SELECT q('s1')", "SAVEPOINT c", "SELECT q('s1')",
		"ROLLBACK TO b", "SELECT q('s1')", "RELEASE a", "SELECT q('s1')", "SAVEPOINT d", "SAVEPOINT e", "SELECT q('s1')", "COMMIT",
		"BEGIN", "SELECT q('s1')", "SAVEPOINT a", "SAVEPOINT b", "SAVEPOINT c", "SELECT q('s1')", "ROLLBACK TO a", "ROLLBACK",
		"BEGIN", "SAVEPOINT a", "ROLLBACK TO a", "SELECT q('s1')", "ROLLBACK",
	}},
	{"errors", []string{
		"SELECT e('s1')",
		"BEGIN", "SELECT q('s1')", "SAVEPOINT a", "SELECT e('s1')", "SELECT 1", "ROLLBACK TO a", "SELECT q('s1')", "COMMIT",
		"BEGIN", "SAVEPOINT a", "SAVEPOINT b", "SELECT q('s1')", "SELECT 1/0", "ROLLBACK TO a", "SELECT q('s1')", "SELECT 1/0", "ROLLBACK",
		"BEGIN", "SAVEPOINT a", "SELECT q('s1')", "SELECT 1/0", "COMMIT",
		"SELECT conns()",
	}},
	{"plpgsql", []string{
		"DO $$ BEGIN PERFORM q('s1'); BEGIN PERFORM e('s1'); EXCEPTION WHEN division_by_zero THEN PERFORM q('s1'); END; PERFORM q('s1'); END $$",
		"DO $$ BEGIN BEGIN BEGIN PERFORM q('s1'); EXCEPTION WHEN OTHERS THEN NULL; END; PERFORM 1/0; EXCEPTION WHEN OTHERS THEN NULL; END; END $$",
	}},
	{"prepared statements", []string{
		"SELECT i('s1')",
		"BEGIN", "SAVEPOINT a", "SELECT i('s1')", "SELECT 1/0", "ROLLBACK TO a", "SELECT q('s1')", "COMMIT",
		`\truncate`, "BEGIN", "SELECT i('p1')", "SAVEPOINT a", "SELECT q('p1')", "SELECT 1/0", "ROLLBACK TO a", "COMMIT",
		"BEGIN", "SELECT i('s1')", "ROLLBACK", "BEGIN", "SELECT i('p1')", "ROLLBACK",
		"BEGIN", "SELECT q('s1')", "ROLLBACK",
	}},
	{"pre-commit failure", []string{
		"BEGIN", "SELECT i('s1')", "SELECT i('s1')", "COMMIT", "SELECT conns()",
		"SELECT i('s1') || i('s1')", "SELECT q('s1')",
		"BEGIN", "SELECT i('p1')", "SELECT i('p1')", "SELECT q('p2')", `\gone p2 COMMIT`, "SELECT conns()",
		"SELECT q('p1')",
	}},
	{"parallel", []string{
		"BEGIN", "SELECT q('p1') || q('p2')", "SAVEPOINT a", "SELECT q('p1') || q('p2')", "RELEASE a",
		"SAVEPOINT b", "SELECT q('p1') || q('p2')", "ROLLBACK TO b", "COMMIT",
		"BEGIN", "SELECT q('p1') || q('p2')", "SAVEPOINT b", "SELECT q('p1') || q('p2')", "ROLLBACK",
		"SELECT conns()",
	}},
	{"cancel", []string{
		`\cancel SELECT sl('s1')`, "SELECT conns()",
		"BEGIN", "SELECT q('s1')", "SAVEPOINT a", `\cancel SELECT sl('s1')`, "ROLLBACK TO a", "SELECT q('s1')", "COMMIT",
		`\cancel SELECT q('p2') || sl('p1')`, "SELECT conns()",
		// While the remote runs a deferred trigger. The COMMIT itself is not cancelled there.
		"BEGIN", "SELECT w('s1')", `\cancel! COMMIT`, "SELECT conns()", `\cancel! SELECT w('s1')`, "SELECT conns()",
		"BEGIN", "SELECT w('p1')", `\cancel! COMMIT`, "SELECT conns()",
	}},
	{"terminated remote backend", []string{
		"SELECT q('s1')", `\kill s1`, "SELECT conns()", "SELECT q('s1')", "SELECT conns()",
		"BEGIN", "SELECT q('s1')", `\kill s1`, "SELECT q('s1')", "ROLLBACK", "SELECT conns()",
		"BEGIN", "SELECT q('s1')", "SAVEPOINT a", `\kill s1`, "SELECT q('s1')", "ROLLBACK TO a", "SELECT q('s1')", "ROLLBACK",
		"BEGIN", "SELECT q('s1')", `\kill s1`, "COMMIT", "SELECT conns()",
		"BEGIN", "SELECT q('p1')", `\kill p1`, "COMMIT",
	}},
	{"prepare transaction", []string{
		"BEGIN", "SELECT q('s1')", "PREPARE TRANSACTION 'x'", "SELECT conns()",
	}},
	{"invalidation", []string{
		"SELECT q('s1')", "ALTER SERVER s1 OPTIONS (ADD fetch_size '10')", "SELECT conns()", "SELECT q('s1')", "SELECT conns()",
		"BEGIN", "SELECT q('s1')", "ALTER SERVER s1 OPTIONS (SET fetch_size '11')", "SELECT conns()", "SELECT q('s1')", "COMMIT", "SELECT conns()",
		"SELECT q('s1')", "BEGIN", "ALTER USER MAPPING FOR postgres SERVER s1 OPTIONS (ADD password 'x')", "ROLLBACK", "SELECT conns()",
		"BEGIN", "SELECT q('s1')", "SAVEPOINT a", "ALTER USER MAPPING FOR postgres SERVER s1 OPTIONS (ADD password 'x')", "ROLLBACK TO a", "SELECT conns()", "COMMIT", "SELECT conns()",
		"SELECT q('s1')", "GRANT USAGE ON FOREIGN SERVER s1 TO alice", "SELECT conns()",
		"SELECT q('s1')", "ALTER FOREIGN DATA WRAPPER postgres_fdw RENAME TO other_fdw", "SELECT conns()",
		"SELECT q('s1')", "ALTER SERVER p1 OPTIONS (ADD fetch_size '10')", "SELECT conns()",
		"BEGIN", "SELECT q('gone')", "DROP USER MAPPING FOR postgres SERVER gone", "SELECT conns()", "DROP SERVER gone CASCADE", "SELECT conns()",
		"SELECT discall()", "COMMIT", "SELECT conns()",
	}},
	{"keep_connections off", []string{
		"SELECT q('k')", "SELECT conns()", "BEGIN", "SELECT q('k')", "SELECT conns()", "SAVEPOINT a", "SELECT q('k')", "RELEASE a", "COMMIT", "SELECT conns()",
	}},
	{"disconnect", []string{
		"SELECT discall()", "SELECT discall()", "SELECT disc('nosuch')", "SELECT disc('s1')",
		"SELECT q('s1') || q('p1')", "SELECT disc('s1')", "SELECT conns()", "SELECT disc('s1')",
		"BEGIN", "SELECT q('s1')", "SELECT disc('s1')", "SELECT disc('p1')", "SELECT discall()", "COMMIT", "SELECT disc('s1')",
	}},
	{"password rules", []string{
		"CREATE USER MAPPING FOR alice SERVER s1 OPTIONS (user 'postgres')",
		"SET ROLE alice", "SELECT q('s1')", "RESET ROLE", "SELECT conns()",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (ADD password '')", "SET ROLE alice", "SELECT q('s1')", "RESET ROLE",
		// Given, but the server does not ask for it.
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (SET password 'secret')", "SET ROLE alice", "SELECT q('s1')", "SELECT conns()", "RESET ROLE",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (SET user 'scram_user')", "SET ROLE alice", "SELECT q('s1')", "SELECT conns()", "RESET ROLE",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (SET password 'wrong')", "SET ROLE alice", "SELECT q('s1')", "RESET ROLE",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (DROP password, SET user 'postgres', ADD password_required 'true')", "SET ROLE alice", "SELECT q('s1')",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (SET password_required 'false')",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (ADD sslcert 'x')", "ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (ADD sslkey 'x')", "RESET ROLE",
		"ALTER USER MAPPING FOR alice SERVER s1 OPTIONS (SET password_required 'false')", "SET ROLE alice", "SELECT q('s1')", "SELECT conns()", "RESET ROLE",
		// The options of the server do not matter, and PUBLIC's mapping is judged by the user.
		"DROP USER MAPPING FOR alice SERVER s1", "CREATE USER MAPPING FOR PUBLIC SERVER s1 OPTIONS (user 'postgres')", "SET ROLE alice", "SELECT q('s1')", "RESET ROLE",
		"DROP USER MAPPING FOR PUBLIC SERVER s1", "SET ROLE alice", "SELECT q('s1')", "RESET ROLE", "SELECT discall()",
		// Pass-through needs a login with SCRAM.
		"CREATE USER MAPPING FOR alice SERVER s1 OPTIONS (user 'scram_user', use_scram_passthrough 'true')", "SET ROLE alice", "SELECT q('s1')", "RESET ROLE",
		"SELECT discall()",
	}},
	{"options", optionSteps()},
	{"connection failure", []string{
		"SELECT q('nodb')", "BEGIN", "SAVEPOINT a", "SELECT q('nodb')", "ROLLBACK TO a", "SELECT q('s1')", "COMMIT",
	}},
}

func optionSteps() (steps []string) {
	add := func(format string, values ...string) {
		for _, v := range values {
			steps = append(steps, "BEGIN", fmt.Sprintf(format, v), "ROLLBACK")
		}
	}
	add("ALTER SERVER k OPTIONS (ADD %s 'x')", "fetch_sise", "zzzzzzzzzzzz", "user", "password", "replication", "scram_client_key",
		"client_encoding", "fallback_application_name", "oauth_issuer", "password_required", "table_name", "use_scram_passthrough", "gssdelegation", "sslcert", "service")
	add("ALTER USER MAPPING FOR postgres SERVER k OPTIONS (ADD %s 'x')", "host", "passwort", "use_scram_passthrough", "sslkey", "sslpassword", "password_required", "gssdelegation", "passfile")
	add("ALTER FOREIGN DATA WRAPPER other_fdw OPTIONS (ADD %s 'x')", "host")
	add("CREATE FOREIGN TABLE ft (a int OPTIONS (%s)) SERVER k", "column_name 'x'", "table_name 'x'")
	add("CREATE FOREIGN TABLE ft (a int) SERVER k OPTIONS (%s)", "schema_name 'x', table_name 'y', truncatable 'off'", "updatable 'x'", "batch_size '0'", "analyze_sampling 'auto'", "parallel_commit 'true'")
	add("ALTER SERVER k OPTIONS (ADD async_capable '%s')", "TRUE", "oFF", "1", "yes", "", "t")
	for _, o := range []string{"use_remote_estimate", "updatable", "truncatable", "parallel_commit", "parallel_abort"} {
		add("ALTER SERVER k OPTIONS (ADD "+o+" '%s')", "maybe")
	}
	numbers := []string{"", " ", "x", "0", "-1", "1", " 5 ", "+7", "1.4", "0.5", "1.5", "1e3", ".9e1", "0x10", "0x", "010", "08", "5 kB", "1.5.2", "1e", "2147483647", "2147483648", "99999999999999999999", "NaN", "inf", "-inf", "infinit", "1e-400", "1e400", "0x1p3", "0e5"}
	add("ALTER SERVER k OPTIONS (ADD fetch_size '%s')", numbers...)
	add("ALTER SERVER k OPTIONS (ADD fdw_startup_cost '%s')", numbers...)
	add("ALTER SERVER k OPTIONS (ADD fdw_tuple_cost '%s')", "-0.1", "0.1")
	add("ALTER SERVER k OPTIONS (ADD extensions '%s')", "", "nosuch", "a b", "nosuch, other", "a,")
	add("ALTER SERVER k OPTIONS (ADD analyze_sampling '%s')", "off", "auto", "random", "system", "bernoulli", "Auto", "")
	return steps
}

func runFdwSequences(t *testing.T, addr string, remote *pgcluster.Cluster, oracle bool) string {
	l := connectLocal(t, addr)
	if oracle {
		l.must("CREATE ROLE alice")
	}
	// In this order: connections are committed in the order of their hash table, which
	// comes from the OIDs of the user mappings, and p1 has to fail before p2 is done.
	const parallel = ", parallel_commit 'true', parallel_abort 'true'"
	for _, s := range [][2]string{{"s1"}, {"gone"}, {"k", ", keep_connections 'off'"}, {"p1", parallel}, {"p2", parallel}} {
		createServer(l, remote.Port(), s[0], s[1], oracle)
	}
	createServer(l, remote.Port(), "nodb", "", oracle)
	l.must("ALTER SERVER nodb OPTIONS (SET dbname 'nosuch')")
	log := &remoteLog{path: filepath.Join(filepath.Dir(remote.DataDir()), "pg.log")}
	port := strconv.Itoa(remote.Port())

	var out strings.Builder
	for _, seq := range fdwSequences {
		fmt.Fprintf(&out, "# %s\n", seq.name)
		remote.Exec(t, "TRUNCATE d")
		for _, step := range seq.steps {
			fmt.Fprintln(&out, step)
			reply := ""
			switch cmd, arg, _ := strings.Cut(step, " "); cmd {
			case `\kill`:
				got := remotePG(remote, "SELECT pid FROM pg_stat_activity WHERE CASE WHEN application_name = 'seq_"+arg+"' THEN pg_terminate_backend(pid) END")
				pid, err := strconv.Atoi(got)
				if err != nil {
					t.Fatalf("%s: backends %q", step, got)
				}
				// Its row in pg_stat_activity goes before its socket is closed.
				for end := time.Now().Add(20 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(end) {
						t.Fatalf("%s: process %d stays", step, pid)
					}
				}
				// While its cgroup is short of memory, Linux sends the FIN of a socket whose
				// last data is not acknowledged only with the retransmission
				// (tcp_send_fin), 200 ms later; `closed` is false until then.
				time.Sleep(500 * time.Millisecond)
			case `\truncate`:
				remote.Exec(t, "TRUNCATE d")
			case `\gone`:
				srv, sql, _ := strings.Cut(arg, " ")
				reply = l.run(sql)
				waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'seq_"+srv+"'", "0")
			case `\cancel`, `\cancel!`:
				done := make(chan struct{})
				go func() {
					defer close(done)
					waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'seq%' AND wait_event = 'PgSleep'", "1")
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := l.conn.Cancel(ctx); err != nil {
						t.Error(err)
					}
				}()
				reply = l.run(arg)
				<-done
				sleeping := "SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'PgSleep'"
				if cmd == `\cancel!` {
					if n := remotePG(remote, strings.Replace(sleeping, "count(*)", "count(pg_terminate_backend(pid))", 1)); n != "1" {
						t.Errorf("%s: %s remote backends still run", step, n)
					}
				}
				waitRemote(t, remote, sleeping, "0")
			default:
				reply = l.run(step)
			}
			if reply != "" {
				fmt.Fprintln(&out, "  "+strings.ReplaceAll(reply, port, "PORT"))
			}
			for _, s := range log.take(t) {
				fmt.Fprintln(&out, s)
			}
		}
	}
	// The end of the session closes the connections, and rolls back.
	l.must("BEGIN", "SELECT q('s1')", "SELECT q('p1')")
	log.take(t)
	l.conn.Close()
	waitRemote(t, remote, "SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'seq%'", "0")
	fmt.Fprintf(&out, "# session exit\n%s\n", strings.Join(log.take(t), "\n"))
	return out.String()
}

func TestPostgresFdwSequences(t *testing.T) {
	oracle := os.Getenv("GOOPG_PGFDW_ORACLE")
	bin := localInstallBin(t)
	remote := startRemote(t, bin)
	remote.Exec(t, `CREATE ROLE scram_user LOGIN PASSWORD 'secret'; CREATE TABLE q AS SELECT 1 AS a; GRANT SELECT ON q TO PUBLIC; CREATE VIEW e AS SELECT 1/(a-1) AS a FROM q; CREATE VIEW sl AS SELECT 1 AS a FROM pg_sleep(60); CREATE TABLE d (a int UNIQUE DEFERRABLE INITIALLY DEFERRED);
CREATE TABLE w (a int); CREATE FUNCTION public.wait() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(60); RETURN NULL; END $$;
CREATE CONSTRAINT TRIGGER w AFTER INSERT ON w DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.wait()`)
	if oracle != "" {
		got := runFdwSequences(t, startFdwOracle(t, oracle), remote, true)
		if err := os.WriteFile(fdwSequencesFile, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	addr, _ := startFdwServer(t, nil)
	got := runFdwSequences(t, addr, remote, false)
	want, err := os.ReadFile(fdwSequencesFile)
	if err != nil {
		t.Fatal(err)
	}
	g, w := strings.Split(got, "\n"), strings.Split(string(want), "\n")
	bad := 0
	section := ""
	for i := range max(len(g), len(w)) {
		a, b := "(end)", "(end)"
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if strings.HasPrefix(b, "#") {
			section = b
		}
		if a != b {
			t.Errorf("%s, line %d\n got %s\nwant %s", section, i+1, a, b)
			if bad++; bad == 5 {
				break
			}
		}
	}
	if dst := os.Getenv("GOOPG_PGFDW_GOT"); dst != "" {
		_ = os.WriteFile(dst, []byte(got), 0o644)
	}
}
