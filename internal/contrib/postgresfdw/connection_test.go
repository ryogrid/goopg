package postgresfdw

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
	"github.com/goopg/goopg/internal/utils/mmgr"
)

// The behaviour that needs a whole server is tested in
// internal/postmaster/postgres_fdw_conn_test.go.

// testSession is a client session of the superuser, without a server.
type testSession struct {
	*executor.Context
	t        *testing.T
	im       *catalog.InMemory
	session  *executor.BasicSession
	settings map[string]string
	warnings []string
}

func newTestSession(t *testing.T, info executor.SessionInfo) *testSession {
	t.Helper()
	s := &testSession{Context: executor.NewContext(), t: t, im: catalog.NewInMemory(), session: executor.NewAutocommitUndoSession(), settings: map[string]string{}}
	s.Ctx = context.Background()
	s.Catalog = s.im
	s.Session = s.session
	s.GetSetting = func(n string) (string, bool) { v, ok := s.settings[n]; return v, ok }
	warn := func(code, msg, _, _, where string) {
		s.warnings = append(s.warnings, strings.TrimSuffix(code+" "+msg+" / "+where, " / "))
	}
	s.SendNotice = func(_, code, msg, detail, hint, where string) { warn(code, msg, detail, hint, where) }
	s.XactCallbacks = &executor.XactCallbacks{Warning: warn}
	s.SessionModules = executor.NewSessionModules(info)
	t.Cleanup(s.SessionModules.Close)
	return s
}

func (s *testSession) addServer(name string, port int, options, mappingOptions []string) *optimizer.UserMapping {
	s.t.Helper()
	options = append([]string{"host=127.0.0.1", "port=" + strconv.Itoa(port), "dbname=postgres"}, options...)
	srv := s.im.RegisterForeignServer(name, "postgres_fdw", "", "", options)
	s.im.RegisterUserMapping(catalog.BootstrapSuperuserOID, name, append([]string{"user=postgres"}, mappingOptions...))
	um, err := optimizer.GetUserMapping(s.im, catalog.BootstrapSuperuserOID, srv.OID)
	if err != nil {
		s.t.Fatal(err)
	}
	return um
}

func (s *testSession) connect(um *optimizer.UserMapping) *RemoteConn {
	s.t.Helper()
	c, err := GetConnection(s.Context, um, false)
	if err != nil {
		s.t.Fatal(err)
	}
	return c
}

func startPG(t *testing.T) *pgcluster.Cluster {
	t.Helper()
	bin, err := filepath.Abs("../../../postgres/local_install/bin")
	if err != nil {
		t.Fatal(err)
	}
	pgcluster.Available(t, bin)
	pg, err := pgcluster.New("fdwconn", pgcluster.Options{BinDir: bin, User: "postgres", WalLevel: "replica",
		DataDir: filepath.Join(t.TempDir(), "pgdata"), ExtraConf: []string{"unix_socket_directories = ''"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Kill() })
	if err := pg.Start(); err != nil {
		t.Fatal(err)
	}
	return pg
}

func setTimeouts(t *testing.T, cleanup, retry time.Duration) {
	c, r := connectionCleanupTimeout, retryCancelTimeout
	connectionCleanupTimeout, retryCancelTimeout = cleanup, retry
	t.Cleanup(func() { connectionCleanupTimeout, retryCancelTimeout = c, r })
}

func stopBackend(t *testing.T, c *RemoteConn) {
	t.Helper()
	pid := c.BackendPID()
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGCONT) })
}

func waitSleeping(t *testing.T, pg *pgcluster.Cluster, c *RemoteConn) {
	t.Helper()
	sql := fmt.Sprintf("SELECT count(*) FROM pg_stat_activity WHERE wait_event = 'PgSleep' AND pid = %d", c.BackendPID())
	for end := time.Now().Add(10 * time.Second); pg.QueryScalar(t, sql) != "1"; {
		if time.Now().After(end) {
			t.Fatal("the query does not run")
		}
	}
}

func TestCleanupLimits(t *testing.T) {
	pg := startPG(t)

	for _, parallel := range []string{"false", "true"} {
		run := func(name string, want []string, closed bool, prepare func(*testing.T, *testSession, *RemoteConn)) {
			t.Run(name+" parallel="+parallel, func(t *testing.T) {
				s := newTestSession(t, executor.SessionInfo{})
				um := s.addServer("s", pg.Port(), []string{"parallel_abort=" + parallel}, nil)
				s.XactCallbacks.Begin()
				c := s.connect(um)
				prepare(t, s, c)
				start := time.Now()
				s.XactCallbacks.Abort()
				if d := time.Since(start); d > 5*time.Second {
					t.Errorf("abort took %v", d)
				}
				if !slices.Equal(s.warnings, want) {
					t.Errorf("warnings = %q, want %q", s.warnings, want)
				}
				if got := existingCache(s.Context).entries[0].conn == nil; got != closed {
					t.Errorf("connection closed = %v, want %v", got, closed)
				}
			})
		}
		setTimeouts(t, 700*time.Millisecond, 100*time.Millisecond)
		run("abort command", []string{"01000 could not get query result due to timeout / remote SQL command: ABORT TRANSACTION"}, true,
			func(t *testing.T, _ *testSession, c *RemoteConn) { stopBackend(t, c) })
		run("cancel", []string{"01000 could not get result of cancel request due to timeout"}, true,
			func(t *testing.T, _ *testSession, c *RemoteConn) {
				if err := c.SendQuery("SELECT pg_sleep(60)"); err != nil {
					t.Fatal(err)
				}
				waitSleeping(t, pg, c)
				stopBackend(t, c)
			})
		// The remote ignores the first request; the repeated one ends the query.
		setTimeouts(t, 20*time.Second, 100*time.Millisecond)
		run("cancel again", nil, false,
			func(t *testing.T, _ *testSession, c *RemoteConn) {
				if err := c.SendQuery("DO $$ BEGIN PERFORM pg_sleep(60); EXCEPTION WHEN query_canceled THEN PERFORM pg_sleep(60); END $$"); err != nil {
					t.Fatal(err)
				}
				waitSleeping(t, pg, c)
			})
	}
}

type fakeRequest struct {
	conn *RemoteConn
	n    int
	err  error
}

func (r *fakeRequest) Process(*executor.Context) error {
	r.n++
	r.conn.PendingAreq = nil
	return r.err
}

func TestPendingRequest(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	um := s.addServer("s", pg.Port(), nil, nil)
	s.XactCallbacks.Begin()
	c := s.connect(um)
	req := &fakeRequest{conn: c}
	c.PendingAreq = req
	if s.connect(um) != c || req.n != 1 {
		t.Errorf("GetConnection processed the request %d times", req.n)
	}
	c.PendingAreq = req
	if res, err := c.ExecQuery(s.Context, "SELECT 1"); err != nil || res.Status != client.TuplesOK || req.n != 2 {
		t.Errorf("ExecQuery = %v, %v; %d", res, err, req.n)
	}
	req.err = fmt.Errorf("pending")
	c.PendingAreq = req
	if _, err := c.ExecQuery(s.Context, "SELECT 1"); err != req.err {
		t.Errorf("ExecQuery = %v, want the error of the request", err)
	}
	// An abort forgets the request.
	c.PendingAreq = req
	s.XactCallbacks.Abort()
	if c.PendingAreq != nil || req.n != 3 {
		t.Errorf("after the abort: %v, %d", c.PendingAreq, req.n)
	}
}

func TestNumbers(t *testing.T) {
	pg := startPG(t)
	s := newTestSession(t, executor.SessionInfo{})
	a, b := s.addServer("a", pg.Port(), nil, nil), s.addServer("b", pg.Port(), nil, nil)
	var got []uint32
	for range 2 {
		s.XactCallbacks.Begin()
		c, d := s.connect(a), s.connect(b)
		got = append(got, c.GetCursorNumber(), d.GetCursorNumber(), c.GetPrepStmtNumber(), d.GetPrepStmtNumber())
		if err := s.XactCallbacks.PreCommit(s.Context); err != nil {
			t.Fatal(err)
		}
		s.XactCallbacks.Commit()
	}
	if want := []uint32{1, 2, 1, 2, 1, 2, 3, 4}; !slices.Equal(got, want) {
		t.Errorf("numbers = %v, want %v", got, want)
	}
}

// A connection asked for where nothing would end its transaction, or in another
// goroutine than the session's, is refused.
func TestGetConnectionNeedsASession(t *testing.T) {
	s := newTestSession(t, executor.SessionInfo{SCRAMKeys: auth.NewSCRAMKeys([]byte("c"), []byte("s"))})
	um := s.addServer("s", 1, nil, nil)
	s.XactCallbacks.Begin()
	s.XactCallbacks.Commit()
	if _, err := GetConnection(s.Context, um, false); err == nil || !strings.Contains(err.Error(), "outside a transaction") {
		t.Errorf("after the transaction: %v", err)
	}
	s.XactCallbacks.Begin()
	arena := mmgr.Acquire(nil, mmgr.KindStmt)
	defer arena.Release()
	w := executor.NewWorkerContext(s.Context, arena, context.Background())
	if w.SessionModules != nil || w.XactCallbacks != nil {
		t.Error("a parallel worker has the modules of the session")
	}
	if _, err := GetConnection(w, um, false); err == nil || !strings.Contains(err.Error(), "client session") {
		t.Errorf("in a worker: %v", err)
	}
	if rows, err := GetConnections(w, nil); rows != nil || err != nil {
		t.Errorf("GetConnections in a worker = %v, %v", rows, err)
	}
}

func TestAppNameEscapes(t *testing.T) {
	s := newTestSession(t, executor.SessionInfo{LoginUser: "joe", Database: "db", PID: 0x2a, Start: time.Unix(0x65f0, 0)})
	s.settings["application_name"] = "psql"
	s.settings["cluster_name"] = "main"
	for in, want := range map[string]string{
		"x": "x", "%a-%C": "psql-main", "%c": "65f0.2a", "%d/%u/%p": "db/joe/42", "%%a": "%a", "%z%": "", "a%5db": "adb",
	} {
		if got := processAppName(s.Context, in); got != want {
			t.Errorf("%q = %q, want %q", in, got, want)
		}
	}

	// The variable wins over the option, unless nothing is left of it.
	cc := &connCache{im: s.im}
	name := func(server []optimizer.ForeignOption) string {
		params, err := cc.connectionParams(s.Context, server, &optimizer.UserMapping{})
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, p := range params {
			if p.Key == "application_name" && p.Value != "" {
				got = p.Value
			}
		}
		return got
	}
	server := []optimizer.ForeignOption{{Name: "application_name", Value: "srv %u"}}
	if got := name(server); got != "srv joe" {
		t.Errorf("option: %q", got)
	}
	s.settings["postgres_fdw.application_name"] = "guc %d"
	if got := name(server); got != "guc db" {
		t.Errorf("variable: %q", got)
	}
	s.settings["postgres_fdw.application_name"] = "%z"
	if got := name(server); got != "srv joe" {
		t.Errorf("empty variable: %q", got)
	}
}

// Every branch of the two password checks. The messages are compared with those
// of PostgreSQL in TestPostgresFdwSequences.
func TestPasswordRules(t *testing.T) {
	im := catalog.NewInMemory()
	im.RegisterRole("joe")
	joe, ok := im.RoleOID("joe")
	if !ok || im.IsSuperuser(joe) {
		t.Fatal("joe must be an ordinary role")
	}
	const super = catalog.BootstrapSuperuserOID
	keys := auth.NewSCRAMKeys([]byte("client"), []byte("server"))
	pw := client.KV{Key: "password", Value: "x"}
	scram := []client.KV{{Key: "scram_client_key", Value: "x"}, {Key: "scram_server_key", Value: "y"}, {Key: "require_auth", Value: "scram-sha-256"}}
	for _, tc := range []struct {
		name       string
		user       uint32
		required   string // password_required
		params     []client.KV
		keys       *auth.SCRAMKeys
		used       bool // the server asked for a password
		pre, after bool // allowed by the check before and after connecting
	}{
		{"superuser", super, "", nil, nil, false, true, true},
		{"nothing", joe, "", nil, nil, false, false, false},
		{"password from elsewhere", joe, "", nil, nil, true, false, false},
		{"empty password", joe, "", []client.KV{{Key: "password"}}, nil, true, false, false},
		{"password not used", joe, "", []client.KV{pw}, nil, false, true, false},
		{"password used", joe, "", []client.KV{pw}, nil, true, true, true},
		{"not required", joe, "false", nil, nil, false, true, true},
		{"required", joe, "true", nil, nil, false, false, false},
		{"pass-through", joe, "", scram, keys, false, true, true},
		{"pass-through without keys of the login", joe, "", scram, nil, false, false, false},
		{"pass-through with another method", joe, "", append(slices.Clone(scram), client.KV{Key: "require_auth", Value: "none"}), keys, false, false, false},
		{"pass-through without client key", joe, "", scram[1:], keys, false, false, false},
		{"pass-through without server key", joe, "", []client.KV{scram[0], scram[2]}, keys, false, false, false},
		{"pass-through with the key overridden", joe, "", append(slices.Clone(scram), client.KV{Key: "scram_client_key"}), keys, false, false, false},
	} {
		um := &optimizer.UserMapping{UserOID: tc.user}
		if tc.required != "" {
			um.Options = []optimizer.ForeignOption{{Name: "password_required", Value: tc.required}}
		}
		cc := &connCache{im: im, info: executor.SessionInfo{SCRAMKeys: tc.keys}}
		pre, after := cc.checkConnParams(tc.params, um), cc.securityCheck(tc.params, um, tc.used)
		if (pre == nil) != tc.pre || (after == nil) != tc.after {
			t.Errorf("%s: before %v, after %v", tc.name, pre, after)
		}
		for _, err := range []error{pre, after} {
			if ee, ok := err.(*executor.ExecError); err != nil && (!ok || ee.Code != "2F003") {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	}
}

func TestSCRAMPassthroughOption(t *testing.T) {
	opt := func(v string) []optimizer.ForeignOption {
		if v == "" {
			return nil
		}
		return []optimizer.ForeignOption{{Name: "require_auth", Value: "none"}, {Name: "use_scram_passthrough", Value: v}}
	}
	keys := auth.NewSCRAMKeys([]byte("client"), []byte("server"))
	for _, tc := range []struct {
		server, mapping string
		keys            *auth.SCRAMKeys
		want            bool
	}{
		{"", "", keys, false}, {"true", "", keys, true}, {"", "true", keys, true},
		{"false", "true", keys, false}, {"true", "false", keys, true}, {"true", "true", nil, false},
	} {
		s := newTestSession(t, executor.SessionInfo{})
		cc := &connCache{im: s.im, info: executor.SessionInfo{SCRAMKeys: tc.keys}}
		params, err := cc.connectionParams(s.Context, opt(tc.server), &optimizer.UserMapping{Options: opt(tc.mapping)})
		if err != nil {
			t.Fatal(err)
		}
		if got := cc.hasRequiredSCRAMOptions(params); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
		// What a careless log call would print.
		if text := fmt.Sprintf("%v %+v %#v %s", params, params, params, params); strings.Contains(text, "Y2xpZW50") || strings.Contains(text, "c2VydmVy") {
			t.Errorf("the keys can be read in %s", text)
		}
	}
	if s := newTestSession(t, executor.SessionInfo{}); true {
		cc := &connCache{im: s.im, info: executor.SessionInfo{SCRAMKeys: keys}}
		if _, err := cc.connectionParams(s.Context, opt("maybe"), &optimizer.UserMapping{}); err == nil {
			t.Error("use_scram_passthrough 'maybe' is accepted")
		}
	}
}

func TestMain(m *testing.M) {
	// Nothing of the environment may reach the connections of the tests.
	for _, v := range os.Environ() {
		if strings.HasPrefix(v, "PG") {
			name, _, _ := strings.Cut(v, "=")
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
