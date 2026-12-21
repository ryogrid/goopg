package client

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/testutil/pgcluster"
)

// Tests against PostgreSQL 18.3 from postgres/local_install. That build has no
// OpenSSL, so nothing here uses TLS; see tls_test.go.

var live struct {
	once sync.Once
	pg   *pgcluster.Cluster
	err  error
	dir  string
}

func livePG(t *testing.T) (pg *pgcluster.Cluster, binDir string) {
	t.Helper()
	if testing.Short() {
		t.Skip("needs a PostgreSQL server")
	}
	binDir = repoFile(t, "postgres/local_install/bin")
	pgcluster.Available(t, binDir)
	live.once.Do(func() {
		atExit = append(atExit, stopLive)
		live.err = startLive(binDir)
	})
	if live.err != nil {
		t.Fatal(live.err)
	}
	return live.pg, binDir
}

func startLive(binDir string) (err error) {
	if live.dir, err = os.MkdirTemp("", "pqlive"); err != nil {
		return err
	}
	pg, err := pgcluster.New("libpqclient", pgcluster.Options{
		BinDir: binDir, DataDir: filepath.Join(live.dir, "data"), LogPath: filepath.Join(live.dir, "log"),
		User: "postgres", InitDBArgs: []string{"--encoding=UTF8", "--locale=C"},
		ExtraConf: []string{"unix_socket_directories = '" + live.dir + "'", "fsync = off", "max_prepared_transactions = 5"},
	})
	if err != nil {
		return err
	}
	hba := "local all all trust\n" +
		"host all scram_user all scram-sha-256\nhost all md5_user all md5\nhost all plain_user all password\n" +
		"host all rejected all reject\nhost all postgres all trust\n"
	if err := os.WriteFile(filepath.Join(pg.DataDir(), "pg_hba.conf"), []byte(hba), 0o600); err != nil {
		return err
	}
	if err := pg.Start(); err != nil {
		return err
	}
	live.pg = pg
	for _, sql := range []string{
		"CREATE ROLE scram_user LOGIN PASSWORD 'secret'", "CREATE ROLE plain_user LOGIN PASSWORD 'secret'",
		"SET password_encryption = md5; CREATE ROLE md5_user LOGIN PASSWORD 'secret'", "CREATE ROLE rejected LOGIN",
	} {
		if err := pg.ExecErr(sql); err != nil {
			return err
		}
	}
	return nil
}

func stopLive() {
	if live.pg != nil {
		_ = live.pg.Kill()
	}
	if live.dir != "" {
		os.RemoveAll(live.dir)
	}
}

func liveKV(pg *pgcluster.Cluster, extra ...string) []KV {
	return append(kvs("host=127.0.0.1", "port="+strconv.Itoa(pg.Port()), "user=postgres", "dbname=postgres"), kvs(extra...)...)
}

func liveConn(t *testing.T, extra ...string) *Conn {
	t.Helper()
	pg, _ := livePG(t)
	c, err := ConnectPoll(testContext(t), liveKV(pg, extra...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func mustExec(t *testing.T, c *Conn, sql string) *Result {
	t.Helper()
	r, err := c.Exec(testContext(t), sql)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status == FatalError {
		t.Fatalf("%s: %s", sql, r.ErrMsg)
	}
	return r
}

func TestLiveQueries(t *testing.T) {
	c := liveConn(t, "application_name=livetest", "client_encoding=UTF8")
	if c.ServerVersion() != 180003 || c.BackendPID() == 0 || c.UsedPassword() {
		t.Errorf("version %d, pid %d", c.ServerVersion(), c.BackendPID())
	}
	r := mustExec(t, c, "SELECT 1 AS a, NULL::text, '', current_setting('application_name'), '日本'::varchar(5)")
	if string(r.Value(0, 0)) != "1" || r.Value(0, 1) != nil || r.Value(0, 2) == nil || string(r.Value(0, 3)) != "livetest" || string(r.Value(0, 4)) != "日本" {
		t.Errorf("cells %q", r.Row(0))
	}
	if col := r.Columns[4]; col.TypeOID != 1043 || col.TypeMod != 9 || r.Columns[0].Name != "a" || r.Columns[0].TypeLen != 4 {
		t.Errorf("columns %+v", r.Columns)
	}

	mustExec(t, c, "CREATE TEMP TABLE t (id int PRIMARY KEY, v text)")
	send(t, c.SendPrepare("ins", "INSERT INTO t VALUES ($1, $2)", nil))
	if r, _ := c.GetResultLast(testContext(t)); r == nil || r.Status != CommandOK {
		t.Fatalf("prepare: %+v", r)
	}
	for i := range 3 {
		vals := strs(strconv.Itoa(i), "v")
		if i == 2 {
			vals[1] = nil
		}
		send(t, c.SendQueryPrepared("ins", vals))
		if r, _ := c.GetResultLast(testContext(t)); r == nil || r.RowsAffected() != 1 {
			t.Fatalf("insert: %+v", r)
		}
	}
	send(t, c.SendQueryPrepared("ins", strs("1", "x")))
	r, _ = c.GetResultLast(testContext(t))
	if r.Status != FatalError || r.Err.SQLState != "23505" || r.Err.Constraint != "t_pkey" || r.Err.Table != "t" || r.Err.Detail != "Key (id)=(1) already exists." {
		t.Errorf("unique violation: %+v", r.Err)
	}
	// A cursor as postgres_fdw opens and reads it.
	mustExec(t, c, "START TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	send(t, c.SendQueryParams("DECLARE c1 CURSOR FOR\nSELECT id FROM t WHERE id >= $1::int ORDER BY id", nil, strs("1")))
	if r, _ := c.GetResultLast(testContext(t)); r == nil || r.Status != CommandOK || c.TransactionStatus() != TxInTrans {
		t.Fatalf("declare: %+v", r)
	}
	if r := mustExec(t, c, "FETCH 100 FROM c1"); r.NumRows() != 2 || r.CmdTuples() != "2" {
		t.Errorf("fetch: %d rows", r.NumRows())
	}
	mustExec(t, c, "CLOSE c1")
	mustExec(t, c, "COMMIT TRANSACTION")
	mustExec(t, c, "DEALLOCATE ins")

	var notices []string
	c.SetNoticeHandler(func(f *Fields) { notices = append(notices, f.Severity+f.SQLState+f.Message) })
	mustExec(t, c, "DO $$ BEGIN RAISE NOTICE 'hello'; END $$")
	if fmt.Sprint(notices) != "[NOTICE00000hello]" {
		t.Errorf("notices %q", notices)
	}
	// Errors that are reported with the statement text.
	if r, _ := c.Exec(testContext(t), "SELECT\n  nope"); r.ErrMsg != "ERROR:  column \"nope\" does not exist\nLINE 2:   nope\n          ^\n" {
		t.Errorf("error text %q", r.ErrMsg)
	}
}

func TestLiveLargeMessages(t *testing.T) {
	c := liveConn(t)
	const size = 20 << 20 // more than the 16 MiB libpq.FrameReader accepts by default
	big := strings.Repeat("x", size)
	send(t, c.SendQueryParams("SELECT $1::text, length($1)", nil, strs(big)))
	r, _ := c.GetResultLast(testContext(t))
	if r.Status != TuplesOK || string(r.Value(0, 0)) != big || string(r.Value(0, 1)) != strconv.Itoa(size) {
		t.Fatalf("large value: %v %.100s", r.Status, r.ErrMsg)
	}
	r = mustExec(t, c, "SELECT i, 'row ' || i FROM generate_series(1, 300000) i")
	if r.NumRows() != 300000 {
		t.Fatalf("%d rows", r.NumRows())
	}
	for i := range r.NumRows() {
		if n := strconv.Itoa(i + 1); string(r.Value(i, 0)) != n || string(r.Value(i, 1)) != "row "+n {
			t.Fatalf("row %d: %q", i, r.Row(i))
		}
	}
}

// Send COMMIT on all connections first, then collect.
func TestLiveParallelCommit(t *testing.T) {
	var conns []*Conn
	for range 4 {
		c := liveConn(t)
		mustExec(t, c, "BEGIN")
		mustExec(t, c, "SELECT pg_advisory_xact_lock_shared(1)")
		conns = append(conns, c)
	}
	for _, c := range conns {
		send(t, c.SendQuery("COMMIT TRANSACTION"))
	}
	for _, c := range conns {
		if r, err := c.GetResultLast(testContext(t)); err != nil || r.Tag != "COMMIT" || c.TransactionStatus() != TxIdle {
			t.Errorf("%+v %v", r, err)
		}
	}
}

func TestLiveCancelAndReuse(t *testing.T) {
	c := liveConn(t)
	mustExec(t, c, "BEGIN")
	send(t, c.SendQuery("SELECT pg_sleep(60)"))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := c.GetResult(ctx); err == nil {
		t.Fatal("pg_sleep has ended")
	}
	if err := c.Cancel(testContext(t)); err != nil {
		t.Fatal(err)
	}
	r, err := c.GetResultLast(testContext(t))
	if err != nil || r.Err == nil || r.Err.SQLState != "57014" || c.TransactionStatus() != TxInError {
		t.Fatalf("%+v %v", r, err)
	}
	mustExec(t, c, "ABORT TRANSACTION")
	if r := mustExec(t, c, "SELECT 5"); string(r.Value(0, 0)) != "5" {
		t.Error("the connection cannot be used after the cancel")
	}
	// From another goroutine, while this one waits for the result.
	send(t, c.SendQuery("SELECT pg_sleep(60)"))
	cancelled := make(chan error, 1)
	time.AfterFunc(100*time.Millisecond, func() { cancelled <- c.Cancel(context.Background()) })
	if r, err := c.GetResultLast(testContext(t)); err != nil || r.Err == nil || r.Err.SQLState != "57014" {
		t.Fatalf("%+v %v", r, err)
	}
	if err := <-cancelled; err != nil {
		t.Error(err)
	}
	// A cancel with nothing to cancel is harmless.
	if err := c.Cancel(testContext(t)); err != nil {
		t.Error(err)
	}
}

func TestLiveTerminated(t *testing.T) {
	c, admin := liveConn(t), liveConn(t)
	if c.PeerClosed() {
		t.Error("closed too early")
	}
	mustExec(t, admin, fmt.Sprintf("SELECT pg_terminate_backend(%d, 10000)", c.BackendPID()))
	if CanDetectPeerClose && !c.PeerClosed() {
		t.Error("PeerClosed has not noticed")
	}
	send(t, c.SendQuery("SELECT 1"))
	if _, err := c.GetResultLast(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if got, want := c.ErrorMessage(), "FATAL:  terminating connection due to administrator command\n"+serverClosedMsg+"\ninvalid socket"; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestLiveAuthentication(t *testing.T) {
	pg, _ := livePG(t)
	for _, user := range []string{"scram_user", "md5_user", "plain_user"} {
		c, err := Connect(testContext(t), liveKV(pg, "user="+user, "password=secret"))
		if err != nil {
			t.Fatal(err)
		}
		if r := mustExec(t, c, "SELECT current_user"); string(r.Value(0, 0)) != user || !c.UsedPassword() {
			t.Errorf("%s: logged in as %s", user, r.Value(0, 0))
		}
		c.Close()
		got := connectFails(t, liveKV(pg, "user="+user, "password=wrong", "sslmode=disable"))
		if want := fmt.Sprintf("connection to server at \"127.0.0.1\", port %d failed: FATAL:  password authentication failed for user \"%s\"", pg.Port(), user); got != want {
			t.Errorf("wrong password: %s", got)
		}
	}

	// The keys of a login, as MyProcPort has them, are enough to log in again.
	c := liveConn(t)
	secret := string(mustExec(t, c, "SELECT rolpassword FROM pg_authid WHERE rolname = 'scram_user'").Value(0, 0))
	params, keys, _ := strings.Cut(strings.TrimPrefix(secret, "SCRAM-SHA-256$"), "$")
	iters, saltText, _ := strings.Cut(params, ":")
	_, serverKey, _ := strings.Cut(keys, ":")
	salt, err := base64.StdEncoding.DecodeString(saltText)
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(iters)
	clientKey := base64.StdEncoding.EncodeToString(auth.SCRAMClientKey(auth.SCRAMSaltedPassword("secret", salt, n)))
	k, err := Connect(testContext(t), liveKV(pg, "user=scram_user", "scram_client_key="+clientKey, "scram_server_key="+serverKey, "require_auth=scram-sha-256"))
	if err != nil {
		t.Fatal(err)
	}
	k.Close()
}

// Our messages against those of the libpq in the same installation.
func TestLiveMessagesEqualLibpq(t *testing.T) {
	pg, binDir := livePG(t)
	port := strconv.Itoa(pg.Port())
	for _, conninfo := range []string{
		"host=127.0.0.1 port=" + port + " user=postgres dbname=nosuch",
		"host=127.0.0.1 port=" + port + " user=nosuch dbname=postgres",
		"host=127.0.0.1 port=" + port + " user=rejected dbname=postgres",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres options=-cnosuch=1",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres target_session_attrs=standby",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres target_session_attrs=read-only",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres require_auth=scram-sha-256",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres require_auth=foo",
		"host=127.0.0.1 port=" + port + " user=scram_user dbname=postgres require_auth=md5 password=secret",
		"host=127.0.0.1 port=" + port + " user=scram_user dbname=postgres password=wrong",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres keepalives=x",
		"host=127.0.0.1 port=" + port + " user=postgres dbname=postgres max_protocol_version=9",
		"host=127.0.0.1,127.0.0.1 port=70000,1 user=postgres",
		"host=127.0.0.1 port=1,2 user=postgres",
		"host=/nonexistent port=1 user=postgres",
		"host=" + live.dir + " port=" + port + " user=postgres dbname=postgres requirepeer=nosuch",
		"hostaddr=1.2.3 port=x user=postgres",
		"service=nosuch",
	} {
		cmd := exec.Command(filepath.Join(binDir, "psql"), "-X", "-w", "-c", "SELECT 1", conninfo)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Errorf("%s: psql connects", conninfo)
			continue
		}
		want := strings.TrimSuffix(strings.TrimPrefix(string(out), "psql: error: "), "\n")
		// The name psql sets matters: with one, "nosuch" is tried a second time.
		if got := connectFails(t, append(kvs(strings.Fields(conninfo)...), kvs("sslmode=disable", "fallback_application_name=psql")...)); got != want {
			t.Errorf("%s:\ngot  %s\nlibpq %s", conninfo, got, want)
		}
	}
}

func TestLiveUnixSocket(t *testing.T) {
	pg, _ := livePG(t)
	c, err := Connect(testContext(t), liveKV(pg, "host="+live.dir))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if r := mustExec(t, c, "SELECT inet_client_addr() IS NULL"); string(r.Value(0, 0)) != "t" {
		t.Error("not a Unix-domain socket")
	}
	if err := c.Cancel(testContext(t)); err != nil {
		t.Errorf("cancel over the socket: %v", err)
	}
}

func TestLiveProtocol32(t *testing.T) {
	c := liveConn(t, "max_protocol_version=3.2")
	if len(c.cancelKey) != 32 {
		t.Errorf("cancel key of %d bytes", len(c.cancelKey))
	}
	send(t, c.SendQuery("SELECT pg_sleep(60)"))
	for deadline := time.Now().Add(10 * time.Second); c.IsBusy(); {
		if time.Now().After(deadline) {
			t.Fatal("the long key does not cancel")
		}
		if err := c.Cancel(testContext(t)); err != nil {
			t.Fatal(err)
		}
		select {
		case <-c.Ready():
		case <-time.After(50 * time.Millisecond):
		}
		send(t, c.ConsumeInput())
	}
}
