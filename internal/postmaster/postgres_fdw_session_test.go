package postmaster

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/utils/activity"
)

// What TestPostgresFdwSequences cannot compare with PostgreSQL step by step.

// extended runs sql with the extended protocol.
func (l *fdwLocal) extended(sql string) string {
	l.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := l.conn.SendQueryParams(sql, nil, nil); err != nil {
		l.t.Fatal(err)
	}
	res, err := l.conn.GetResultLast(ctx)
	switch {
	case err != nil:
		l.t.Fatalf("%s: %v", sql, err)
	case res.Err != nil:
		return fieldsText(res.Err)
	case res.Status == client.FatalError:
		return strings.TrimSpace(res.ErrMsg)
	case res.NumRows() > 0:
		return "= " + string(res.Value(0, 0))
	}
	return ""
}

func TestPostgresFdwSession(t *testing.T) {
	remote := startRemote(t, localInstallBin(t))
	remote.Exec(t, "CREATE ROLE scram_user LOGIN PASSWORD 'secret'")
	var server *Server
	addr, _ := startFdwServer(t, func(s *Server) { server = s })
	admin := connectLocal(t, addr)
	createServer(admin, remote.Port(), "s1", "", false)
	log := &remoteLog{path: filepath.Join(filepath.Dir(remote.DataDir()), "pg.log")}
	backends := "SELECT count(*) FROM pg_stat_activity WHERE application_name = 'seq_s1'"
	sleeping := backends + " AND wait_event = 'PgSleep'"

	t.Run("each session has its own connection", func(t *testing.T) {
		a, b := connectLocal(t, addr), connectLocal(t, addr)
		a.want("SELECT conns1()", "= ")
		a.want("SELECT q('s1')", "= 1")
		b.want("SELECT conns()", "= ")
		b.want("SELECT q('s1')", "= 1")
		if n := remotePG(remote, backends); n != "2" {
			t.Errorf("%s remote backends", n)
		}
		a.want("SELECT conns1()", "= s1|t")

		// The change of another session closes the connection at the next
		// statement, whatever that is, or after the transaction in use.
		b.must("BEGIN", "SELECT q('s1')")
		admin.must("ALTER SERVER s1 OPTIONS (ADD fetch_size '7')")
		a.must("SELECT 1")
		waitRemote(t, remote, backends, "1")
		b.want("SELECT conns1()", "= s1|f")
		b.must("COMMIT")
		waitRemote(t, remote, backends, "0")

		a.want("SELECT q('s1')", "= 1")
		if out := a.extended("SELECT conns1()"); out != "= s1|t" {
			t.Error(out)
		}
		admin.must("BEGIN", "ALTER SERVER s1 OPTIONS (SET fetch_size '8')")
		a.extended("SELECT 1")
		waitRemote(t, remote, backends, "0")
		admin.must("ROLLBACK")
	})

	t.Run("extended protocol", func(t *testing.T) {
		l := connectLocal(t, addr)
		log.take(t)
		for _, s := range []struct{ sql, want string }{
			{"SELECT q('s1')", "= 1"}, {"BEGIN", ""}, {"SELECT q('s1')", "= 1"}, {"SAVEPOINT a", ""}, {"SELECT q('s1')", "= 1"},
			{"SELECT e('s1')", "ERROR 22012 division by zero"}, {"ROLLBACK TO a", ""}, {"COMMIT", ""},
			{"SELECT e('s1')", "ERROR 22012 division by zero"},
		} {
			if got := l.extended(s.sql); got != s.want {
				t.Errorf("%s: %s", s.sql, got)
			}
		}
		const start = "START TRANSACTION ISOLATION LEVEL REPEATABLE READ"
		want := []string{start, "COMMIT TRANSACTION", start, "SAVEPOINT s2", "ROLLBACK TO SAVEPOINT s2; RELEASE SAVEPOINT s2", "COMMIT TRANSACTION", start, "ABORT TRANSACTION"}
		got := log.take(t)
		if got = got[min(5, len(got)):]; strings.Join(got, "\n") != "  s1: "+strings.Join(want, "\n  s1: ") {
			t.Errorf("remote statements\n%s", strings.Join(got, "\n"))
		}
		l.conn.Close()
		waitRemote(t, remote, backends, "0")
	})

	t.Run("statement_timeout and wait events", func(t *testing.T) {
		l := connectLocal(t, addr)
		l.must("SET statement_timeout = '700ms'")
		done := make(chan string)
		go func() { done <- l.run("SELECT sl('s1')") }()
		waitRemote(t, remote, sleeping, "1")
		waits := ""
		for _, b := range server.cfg.Activity.Snapshot() {
			if b.WaitEventType == activity.WaitTypeExtension {
				waits += b.WaitEvent
			}
		}
		if waits != "PostgresFdwGetResult" {
			t.Errorf("wait events %q", waits)
		}
		if out := <-done; out != "ERROR 57014 canceling statement due to statement timeout" {
			t.Error(out)
		}
		waitRemote(t, remote, sleeping, "0")
		if n := remotePG(remote, backends); n != "1" {
			t.Errorf("%s remote backends, want the connection to be kept", n)
		}
		l.must("SET statement_timeout = 0")
		l.want("SELECT q('s1')", "= 1")
		for _, e := range []string{"PostgresFdwConnect", "PostgresFdwCleanupResult", "PostgresFdwGetResult"} {
			l.want("SELECT type || ' ' || description FROM pg_wait_events WHERE name = '"+e+"'",
				`= Extension Waiting for custom wait event "`+e+`" defined by extension module`)
		}
	})

	t.Run("terminated local backend", func(t *testing.T) {
		waitRemote(t, remote, backends, "0") // of the previous test
		l := connectLocal(t, addr)
		l.must("BEGIN", "SELECT q('s1')")
		log.take(t)
		done := make(chan struct{})
		go func() { defer close(done); l.extendedQuiet("SELECT sl('s1')") }()
		waitRemote(t, remote, sleeping, "1")
		admin.want(fmt.Sprintf("SELECT pg_terminate_backend(%d)", l.conn.BackendPID()), "= t")
		<-done
		waitRemote(t, remote, sleeping, "0")
		if got := strings.Join(log.take(t), "\n"); got != "  s1: ABORT TRANSACTION" {
			t.Errorf("remote statements\n%s", got)
		}
		waitRemote(t, remote, backends, "0")
	})

	t.Run("cancel while connecting", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0") // never answers
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		admin.must(fmt.Sprintf("CREATE SERVER silent FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '%d', sslmode 'disable')", ln.Addr().(*net.TCPAddr).Port),
			"CREATE USER MAPPING FOR postgres SERVER silent")
		l := connectLocal(t, addr)
		l.must("SET statement_timeout = '500ms'")
		l.want("SELECT q('silent')", "ERROR 57014 canceling statement due to statement timeout")
		l.want("SELECT conns1()", "= ")
	})

	t.Run("application_name", func(t *testing.T) {
		l := connectLocal(t, addr, client.KV{Key: "application_name", Value: "me"})
		admin.must("ALTER SERVER s1 OPTIONS (SET application_name '%a/%u/%d/%p')")
		l.want("SELECT app('s1')", fmt.Sprintf("= me/postgres/postgres/%d", l.conn.BackendPID()))
		admin.must("ALTER SERVER s1 OPTIONS (SET application_name '%q')")
		l.want("SELECT app('s1')", "= postgres_fdw")
	})

	// A password that belongs to the user the server runs as must not serve an
	// ordinary role.
	t.Run("password of the environment", func(t *testing.T) {
		dir := t.TempDir()
		port := strconv.Itoa(remote.Port())
		for name, text := range map[string]string{
			"pass":    "127.0.0.1:" + port + ":*:scram_user:secret\n",
			"service": "[svc]\nhost=127.0.0.1\nport=" + port + "\ndbname=postgres\nuser=scram_user\npassword=secret\n",
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		const denied = "ERROR 2F003 password or GSSAPI delegated credentials required\n    DETAIL Non-superusers must delegate GSSAPI credentials, provide a password, or enable SCRAM pass-through in user mapping."
		admin.must("CREATE SERVER svc FOREIGN DATA WRAPPER postgres_fdw OPTIONS (service 'svc')",
			"CREATE USER MAPPING FOR PUBLIC SERVER svc",
			"CREATE SERVER env FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '"+port+"', dbname 'postgres')",
			"CREATE USER MAPPING FOR PUBLIC SERVER env OPTIONS (user 'scram_user')")
		for _, tc := range []struct{ variable, value, server string }{
			{"PGPASSWORD", "secret", "env"},
			{"PGPASSFILE", filepath.Join(dir, "pass"), "env"},
			{"PGSERVICEFILE", filepath.Join(dir, "service"), "svc"},
		} {
			t.Run(tc.variable, func(t *testing.T) {
				t.Setenv(tc.variable, tc.value)
				l := connectLocal(t, addr)
				l.must("SET ROLE alice")
				l.want("SELECT q('"+tc.server+"')", denied)
				// The superuser may, which shows that it would have worked.
				l.must("RESET ROLE")
				l.want("SELECT q('"+tc.server+"')", "= 1")
			})
		}
	})

}

// extendedQuiet is extended for a connection that is about to break.
func (l *fdwLocal) extendedQuiet(sql string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if l.conn.SendQueryParams(sql, nil, nil) == nil {
		_, _ = l.conn.GetResultLast(ctx)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *lockedBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.String()
}

func TestPostgresFdwSCRAMPassthrough(t *testing.T) {
	remote := startRemote(t, localInstallBin(t))
	remote.Exec(t, "CREATE ROLE scram_user LOGIN PASSWORD 'secret'; CREATE ROLE other LOGIN")
	cred, err := auth.CredentialFromSecret(remotePG(remote, "SELECT rolpassword FROM pg_authid WHERE rolname = 'scram_user'"))
	if err != nil {
		t.Fatal(err)
	}
	store := auth.NewMapUserStore()
	store.Set("alice", cred)
	store.Set("bob", auth.NewPlaintextCredential("secret"))
	hba, err := auth.ParseHBAReader(strings.NewReader("host all alice all scram-sha-256\nhost all bob all password\nhost all all all trust\n"), "test.conf")
	if err != nil {
		t.Fatal(err)
	}
	var logged lockedBuffer
	var mu sync.Mutex
	sessions := map[string]*executor.SessionModules{}
	addr, _ := startFdwServer(t, func(s *Server) {
		s.cfg.Policy, s.cfg.UserStore = hba, store
		s.cfg.Logger = slog.New(slog.NewTextHandler(io.MultiWriter(&logged), &slog.HandlerOptions{Level: slog.LevelDebug - 4}))
		s.cfg.ServerLog = &logged
		s.onSession = func(c *connTxState) {
			mu.Lock()
			defer mu.Unlock()
			sessions[c.Modules.LoginUser] = c.Modules
		}
	})
	admin := connectLocal(t, addr)
	createServer(admin, remote.Port(), "s1", ", use_scram_passthrough 'true'", false)
	createServer(admin, remote.Port(), "off", ", use_scram_passthrough 'false'", false)
	admin.must("CREATE USER MAPPING FOR PUBLIC SERVER s1 OPTIONS (user 'scram_user')",
		"CREATE USER MAPPING FOR PUBLIC SERVER off OPTIONS (user 'scram_user', use_scram_passthrough 'true')",
		"CREATE SERVER trust FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '"+strconv.Itoa(remote.Port())+"', dbname 'postgres', use_scram_passthrough 'true')",
		"CREATE USER MAPPING FOR PUBLIC SERVER trust OPTIONS (user 'other')")
	secret := []client.KV{{Key: "password", Value: "secret"}}
	alice := connectLocal(t, addr, append(secret, client.KV{Key: "user", Value: "alice"})...)
	bob := connectLocal(t, addr, append(secret, client.KV{Key: "user", Value: "bob"})...)

	const denied = "ERROR 2F003 password or GSSAPI delegated credentials required"
	alice.want("SELECT q('s1')", "= 1")
	alice.want("SELECT conns()", "= s1|public|t|f|f")
	if out := alice.run("SELECT q('off')"); !strings.HasPrefix(out, denied) {
		t.Errorf("turned off on the server: %s", out)
	}
	// The remote must ask for SCRAM; it must not be satisfied with less.
	if out := alice.run("SELECT q('trust')"); !strings.HasPrefix(out, "ERROR 08001") || !strings.Contains(out, `authentication method requirement "scram-sha-256" failed`) {
		t.Errorf("a server that trusts everyone: %s", out)
	}
	// These sessions have no keys, whatever others have.
	if out := bob.run("SELECT q('s1')"); !strings.HasPrefix(out, denied) {
		t.Errorf("login with password: %s", out)
	}
	admin.must("SET SESSION AUTHORIZATION alice")
	if out := admin.run("SELECT q('s1')"); !strings.HasPrefix(out, denied) {
		t.Errorf("login with trust: %s", out)
	}

	mu.Lock()
	defer mu.Unlock()
	if sessions["bob"].SCRAMKeys != nil || sessions["postgres"].SCRAMKeys != nil {
		t.Error("a session has keys without a SCRAM login")
	}
	mod := sessions["alice"]
	clientKey, serverKey := mod.SCRAMKeys.Reveal()
	dump := fmt.Sprintf("%v %+v %#v %v %+v %#v", mod, mod, mod, *mod.SCRAMKeys, mod.SessionInfo, mod.SCRAMKeys)
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "keys", mod.SCRAMKeys, "info", mod.SessionInfo)
	dump += logged.text()
	if !strings.Contains(dump, "alice") {
		t.Fatal("nothing was logged")
	}
	for _, key := range [][]byte{clientKey, serverKey} {
		for _, form := range []string{string(key), base64.StdEncoding.EncodeToString(key), fmt.Sprintf("%x", key), strings.Trim(fmt.Sprint(key), "[]"), strings.ReplaceAll(strings.Trim(fmt.Sprint(key), "[]"), " ", ", ")} {
			if strings.Contains(dump, form) {
				t.Errorf("a key can be read as %q", form)
			}
		}
	}
}
