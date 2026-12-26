package postmaster

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// bothProtocols runs f with a function that executes one statement and returns
// its trace: the messages of a simple query, or of an unnamed Parse, Bind and
// Execute without the ParseComplete and BindComplete.
func bothProtocols(t *testing.T, conn net.Conn, f func(t *testing.T, run func(sql string) string)) {
	t.Run("simple", func(t *testing.T) {
		f(t, func(sql string) string { return strings.Join(simpleTrace(t, conn, sql), " / ") })
	})
	t.Run("extended", func(t *testing.T) {
		r := libpq.NewFrameReader(conn)
		f(t, func(sql string) string {
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			return strings.TrimPrefix(strings.Join(frameTrace(extendedStmt(t, conn, r, "", sql)), " / "), "1 / 2 / ")
		})
	})
}

// TestStatementTimeoutBothProtocols: statement_timeout and lock_timeout stop a
// statement, with their own messages, and leave the commit alone.
func TestStatementTimeoutBothProtocols(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	other := dialAndComplete(t, addr)
	defer other.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)", "CREATE TABLE d(a int)", "INSERT INTO t VALUES (1)",
		"CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.3); RETURN new; END $$",
		"CREATE CONSTRAINT TRIGGER tr AFTER INSERT ON d DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION slow()")
	mustRun(t, other, "BEGIN", "UPDATE t SET a = 2")
	const timeout = "E 57014 canceling statement due to statement timeout"

	bothProtocols(t, conn, func(t *testing.T, run func(string) string) {
		expect := func(sql, want string) {
			t.Helper()
			start := time.Now()
			if got := run(sql); got != want {
				t.Errorf("%s\n got %s\nwant %s", sql, got, want)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("%s took %v", sql, d)
			}
		}
		mustRun(t, conn, "SET statement_timeout = '100ms'")
		expect("DO $$ BEGIN PERFORM pg_sleep(10); END $$", timeout+" / Z I")
		expect("SELECT count(*) FROM generate_series(1, 200000) a, generate_series(1, 200000) b", timeout+" / Z I")
		expect("UPDATE t SET a = 3", timeout+" / Z I")
		expect("COPY (SELECT pg_sleep(10)) TO STDOUT", "H / "+timeout+" / Z I")
		// OTHERS does not catch a cancel.
		expect("DO $$ BEGIN PERFORM pg_sleep(10); EXCEPTION WHEN others THEN NULL; END $$", timeout+" / Z I")
		expect("DO $$ BEGIN LOOP END LOOP; END $$", timeout+" / Z I")
		expect("DO $$ DECLARE i int := 0; BEGIN WHILE true LOOP i := i + 1; END LOOP; END $$", timeout+" / Z I")
		expect("DO $$ BEGIN PERFORM pg_sleep(10); EXCEPTION WHEN query_canceled THEN PERFORM pg_sleep(0.01); RAISE NOTICE '%', SQLERRM; END $$",
			"N NOTICE canceling statement due to statement timeout / C DO / Z I")
		mustRun(t, conn, "BEGIN")
		expect("DO $$ BEGIN PERFORM pg_sleep(10); END $$", timeout+" / Z E")
		mustRun(t, conn, "ROLLBACK", "BEGIN", "INSERT INTO d VALUES (1)")
		expect("COMMIT", "C COMMIT / Z I")
		mustRun(t, conn, "RESET statement_timeout", "SET lock_timeout = '100ms'")
		expect("UPDATE t SET a = 3", "E 55P03 canceling statement due to lock timeout / Z I")
		mustRun(t, conn, "RESET lock_timeout")
	})
}

// TestCopyFromStdinContext: the statement of a COPY FROM STDIN runs until its
// data has arrived, and only then ends its context.
func TestCopyFromStdinContext(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)",
		"CREATE FUNCTION slow() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(new.a * 0.01); RETURN new; END $$",
		"CREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW EXECUTE FUNCTION slow()")
	if got, want := copyInTrace(t, conn, "COPY t FROM STDIN", "1\n2\n"), "C COPY 2 / Z I"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	mustRun(t, conn, "SET statement_timeout = '100ms'")
	if got, want := copyInTrace(t, conn, "COPY t FROM STDIN", "1\n1000\n"),
		"E 57014 canceling statement due to statement timeout / Z I"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 2 / C SELECT 1 / Z I")
}

// TestNoticesBothProtocols: a notice or warning reaches the client when it is
// raised, ahead of the error and of anything the statement still does.
func TestNoticesBothProtocols(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, `CREATE FUNCTION f(fail bool) RETURNS int LANGUAGE plpgsql AS $$ BEGIN
		RAISE NOTICE 'n1'; RAISE WARNING 'w1'; RAISE INFO 'i1'; RAISE LOG 'l1'; RAISE DEBUG 'd1'; RAISE NOTICE 'n2';
		IF fail THEN RAISE EXCEPTION 'e'; END IF;
		RETURN 1; END $$`)
	const raised = "N NOTICE n1 / N WARNING w1 / N INFO i1 / N NOTICE n2 / "
	bothProtocols(t, conn, func(t *testing.T, run func(string) string) {
		if got, want := run("SELECT f(true)"), raised+"E P0001 e / Z I"; !strings.HasSuffix(got, want) {
			t.Errorf("got %s, want %s", got, want)
		}
		if got := run("SELECT f(false)"); !strings.Contains(got, raised) || !strings.HasSuffix(got, "D 1 / C SELECT 1 / Z I") {
			t.Errorf("got %s", got)
		}
	})

	// All fields, and at once.
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("", `DO $$ BEGIN
		RAISE WARNING 'w' USING ERRCODE = '08006', DETAIL = 'dt', HINT = 'hn'; PERFORM pg_sleep(1); END $$`, nil))
	writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "", nil, nil, nil))
	writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	r := libpq.NewFrameReader(conn)
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	start := time.Now()
	for {
		f, err := r.ReadFrame()
		if err != nil {
			t.Fatal(err)
		}
		if f.Type != libpq.MsgNoticeResponse {
			continue
		}
		if d := time.Since(start); d > 900*time.Millisecond {
			t.Errorf("the warning took %v", d)
		}
		if got, want := string(f.Payload), "SWARNING\x00VWARNING\x00C08006\x00Mw\x00Ddt\x00Hhn\x00WPL/pgSQL function inline_code_block line 2 at RAISE\x00\x00"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		break
	}
	drainToReady(t, r)
}
