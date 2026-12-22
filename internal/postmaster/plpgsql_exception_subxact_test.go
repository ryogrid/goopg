package postmaster

import (
	"fmt"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// The expected results of these tests were checked against PostgreSQL 18.3.

// TestPLpgSQLExceptionUndoes: what an EXCEPTION block did before the error is
// rolled back, and what happened before the block or in the handler stays.
func TestPLpgSQLExceptionUndoes(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int PRIMARY KEY)", "CREATE TABLE u(a int)",
		`CREATE FUNCTION f(n int) RETURNS text LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO t VALUES (n);
			BEGIN
				INSERT INTO t VALUES (n + 1);
				PERFORM set_config('work_mem', '3MB', false);
				RAISE EXCEPTION 'boom';
			EXCEPTION WHEN unique_violation THEN RETURN 'wrong handler';
			WHEN others THEN INSERT INTO t VALUES (n + 2); RETURN SQLERRM;
			END;
		END $$`,
		`CREATE FUNCTION nested(n int) RETURNS void LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO t VALUES (n);
			BEGIN
				INSERT INTO t VALUES (n + 1);
				BEGIN
					INSERT INTO t VALUES (n + 2);
					PERFORM 1/0;
				EXCEPTION WHEN unique_violation THEN NULL;
				END;
			EXCEPTION WHEN division_by_zero THEN NULL;
			END;
			BEGIN INSERT INTO t VALUES (n + 3); EXCEPTION WHEN others THEN NULL; END;
		END $$`,
		`CREATE FUNCTION uncaught() RETURNS void LANGUAGE plpgsql AS $$ BEGIN
			BEGIN INSERT INTO t VALUES (90); PERFORM 1/0; EXCEPTION WHEN unique_violation THEN NULL; END;
		END $$`)
	workMem := func() string { return fmt.Sprint(simpleTrace(t, conn, "SHOW work_mem")) }
	before := workMem()

	t.Run("autocommit", func(t *testing.T) {
		wantTrace(t, conn, "SELECT f(1)", "T / D boom / C SELECT 1 / Z I")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM t", "T / D 1 3 / C SELECT 1 / Z I")
		if got := workMem(); got != before {
			t.Errorf("work_mem is %s, want %s", got, before)
		}
	})
	t.Run("block", func(t *testing.T) {
		mustRun(t, conn, "DELETE FROM t", "BEGIN", "SELECT f(10)", "SAVEPOINT s", "SELECT f(20)")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM t", "T / D 10 12 20 22 / C SELECT 1 / Z T")
		mustRun(t, conn, "ROLLBACK TO s", "RELEASE s", "SELECT f(30)", "COMMIT")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM t", "T / D 10 12 30 32 / C SELECT 1 / Z I")
	})
	t.Run("nested", func(t *testing.T) {
		mustRun(t, conn, "DELETE FROM t", "SELECT nested(1)")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM t", "T / D 1 4 / C SELECT 1 / Z I")
	})
	t.Run("uncaught", func(t *testing.T) {
		mustRun(t, conn, "DELETE FROM t", "BEGIN", "SAVEPOINT s")
		simpleTrace(t, conn, "SELECT uncaught()")
		mustRun(t, conn, "ROLLBACK TO s", "INSERT INTO t VALUES (90)", "COMMIT")
		wantTrace(t, conn, "SELECT a FROM t", "T / D 90 / C SELECT 1 / Z I")
	})
	t.Run("trigger and COPY", func(t *testing.T) {
		mustRun(t, conn, "DELETE FROM t",
			`CREATE FUNCTION tf() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				BEGIN INSERT INTO t VALUES (new.a); IF new.a % 2 = 0 THEN RAISE EXCEPTION 'even'; END IF;
				EXCEPTION WHEN others THEN new.a := -new.a; END;
				RETURN new;
			END $$`,
			"CREATE TRIGGER tr BEFORE INSERT ON u FOR EACH ROW EXECUTE FUNCTION tf()",
			"INSERT INTO u VALUES (1), (2), (3)")
		copyInTrace(t, conn, "COPY u FROM STDIN", "4\n5\n")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM t", "T / D 1 3 5 / C SELECT 1 / Z I")
		wantTrace(t, conn, "SELECT string_agg(a::text, ' ' ORDER BY a) FROM u", "T / D -4 -2 1 3 5 / C SELECT 1 / Z I")
	})
	t.Run("DDL", func(t *testing.T) {
		for _, block := range []bool{false, true} {
			mustRun(t, conn, "DROP TABLE IF EXISTS d1, d2", "CREATE TABLE d1(a int)", "INSERT INTO d1 VALUES (1)")
			if block {
				mustRun(t, conn, "BEGIN")
			}
			mustRun(t, conn, `DO $$ BEGIN
				BEGIN CREATE TABLE d2(a int); TRUNCATE d1; ALTER TABLE d1 ADD b int; DROP TABLE d1; RAISE EXCEPTION 'x';
				EXCEPTION WHEN others THEN NULL; END;
				INSERT INTO d1 VALUES (2);
			END $$`)
			if block {
				mustRun(t, conn, "COMMIT")
			}
			wantTrace(t, conn, "SELECT * FROM d1 ORDER BY a", "T / D 1 / D 2 / C SELECT 2 / Z I")
			wantTrace(t, conn, "SELECT count(*) FROM pg_class WHERE relname = 'd2'", "T / D 0 / C SELECT 1 / Z I")
		}
	})
}

// TestPLpgSQLExceptionXact: transaction control and transaction ids in an
// EXCEPTION block.
func TestPLpgSQLExceptionXact(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE t(a int)")
	wantTrace(t, conn, `DO $$ BEGIN
		INSERT INTO t VALUES (1); COMMIT;
		BEGIN INSERT INTO t VALUES (2); COMMIT; EXCEPTION WHEN others THEN RAISE NOTICE '% %', SQLSTATE, SQLERRM; END;
		BEGIN ROLLBACK; EXCEPTION WHEN others THEN RAISE NOTICE '% %', SQLSTATE, SQLERRM; COMMIT; END;
		INSERT INTO t VALUES (3); ROLLBACK;
	END $$`, "N NOTICE 2D000 cannot commit while a subtransaction is active / "+
		"N NOTICE 2D000 cannot roll back while a subtransaction is active / C DO / Z I")
	wantTrace(t, conn, "SELECT a FROM t", "T / D 1 / C SELECT 1 / Z I")
	wantTrace(t, conn, "DO $$ BEGIN EXECUTE 'COMMIT'; END $$", "E 0A000 EXECUTE of transaction commands is not implemented / Z I")

	// Without a write the block takes no transaction id.
	mustRun(t, conn, `CREATE FUNCTION ro(i int) RETURNS int LANGUAGE plpgsql AS $$ BEGIN
		BEGIN RETURN i; EXCEPTION WHEN others THEN RETURN -1; END; END $$`)
	xid := func() (x int) {
		t.Helper()
		if _, err := fmt.Sscanf(simpleTrace(t, conn, "SELECT pg_current_xact_id()")[1], "D %d", &x); err != nil {
			t.Fatal(err)
		}
		return x
	}
	first := xid()
	mustRun(t, conn, "SELECT sum(ro(i)) FROM generate_series(1, 10) i")
	if next := xid(); next != first+1 {
		t.Errorf("transaction id went from %d to %d", first, next)
	}
}

// TestPLpgSQLExceptionSessionState: a rolled-back EXCEPTION block takes back
// notifications, deferred checks and the role; so does ROLLBACK TO.
func TestPLpgSQLExceptionSessionState(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE p(a int PRIMARY KEY)",
		"CREATE TABLE c(a int REFERENCES p DEFERRABLE INITIALLY DEFERRED)", "CREATE ROLE r1")
	wantTrace(t, conn, "SELECT current_user", "T / D postgres / C SELECT 1 / Z I")
	undone := func(sql string) string {
		return "DO $$ BEGIN BEGIN " + sql + "; RAISE EXCEPTION 'x'; EXCEPTION WHEN others THEN NULL; END; END $$"
	}
	mustRun(t, conn, "BEGIN", undone("INSERT INTO c VALUES (1)"), "SAVEPOINT s", "INSERT INTO c VALUES (2)", "ROLLBACK TO s", "COMMIT")
	// The failed SET CONSTRAINTS leaves the check queued.
	mustRun(t, conn, "BEGIN", "INSERT INTO c VALUES (3)",
		"DO $$ BEGIN BEGIN SET CONSTRAINTS ALL IMMEDIATE; EXCEPTION WHEN foreign_key_violation THEN NULL; END; END $$")
	wantTrace(t, conn, "COMMIT", `E 23503 insert or update on table "c" violates foreign key constraint "c_a_fkey" / Z I`)

	mustRun(t, conn, undone("SET ROLE r1"))
	wantTrace(t, conn, "SELECT current_user", "T / D postgres / C SELECT 1 / Z I")
	mustRun(t, conn, "BEGIN", "SET work_mem = '9MB'", "SAVEPOINT s", "SET ROLE r1", "SET work_mem = '10MB'", "ROLLBACK TO s", "COMMIT")
	wantTrace(t, conn, "SELECT current_user, current_setting('work_mem')", "T / D postgres|9MB / C SELECT 1 / Z I")

	mustRun(t, conn, "LISTEN ch")
	wantTrace(t, conn, `DO $$ BEGIN
		PERFORM pg_notify('ch', 'before');
		BEGIN PERFORM pg_notify('ch', 'undone'); RAISE EXCEPTION 'x'; EXCEPTION WHEN others THEN NULL; END;
		BEGIN PERFORM pg_notify('ch', 'kept'); EXCEPTION WHEN others THEN NULL; END;
	END $$`, "C DO / A ch before / A ch kept / Z I")
}

// TestXactCallbacksExceptionBlock: the events of EXCEPTION blocks, as seen by
// postgres_fdw in PostgreSQL.
func TestXactCallbacksExceptionBlock(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	mustRun(t, conn, `CREATE FUNCTION f(n int) RETURNS void LANGUAGE plpgsql AS $$ BEGIN
			BEGIN
				BEGIN IF n = 1 THEN PERFORM 1/0; END IF; EXCEPTION WHEN unique_violation THEN NULL; END;
			EXCEPTION WHEN division_by_zero THEN IF n = 2 THEN RETURN; END IF;
			END;
			IF n = 3 THEN PERFORM 1/0; END IF;
		END $$`,
		`CREATE FUNCTION uncaught() RETURNS void LANGUAGE plpgsql AS $$ BEGIN
			BEGIN PERFORM 1/0; EXCEPTION WHEN unique_violation THEN NULL; END; END $$`)
	steps := []xactStep{
		{"SELECT f(0)", "PRE_COMMIT_SUB(3) PRE_COMMIT_SUB(2) " + ok},
		{"SELECT f(1)", "ABORT_SUB(3) ABORT_SUB(2) " + ok},
		{"SELECT f(3)", "PRE_COMMIT_SUB(3) PRE_COMMIT_SUB(2) ABORT"},
		{"SELECT uncaught()", "ABORT_SUB(2) ABORT"},
		{"BEGIN", ""},
		{"SAVEPOINT a", ""},
		{"SELECT f(1)", "ABORT_SUB(4) ABORT_SUB(3)"},
		{"SELECT uncaught()", "ABORT_SUB(3) ABORT_SUB(2)"},
		{"ROLLBACK TO a", ""},
		{"COMMIT", "PRE_COMMIT_SUB(2) " + ok},
	}
	t.Run("simple", func(t *testing.T) {
		runXactSteps(t, rec, func(sql string) { simpleTrace(t, conn, sql) }, steps)
	})
	t.Run("extended", func(t *testing.T) {
		r := libpq.NewFrameReader(conn)
		_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
		n := 0
		runXactSteps(t, rec, func(sql string) {
			n++
			extendedStmt(t, conn, r, fmt.Sprintf("s%d", n), sql)
		}, steps)
	})
	t.Run("failing callback", func(t *testing.T) {
		rec.fail = map[string]bool{"PRE_COMMIT_SUB(2)": true}
		defer func() { rec.fail = nil }()
		runXactSteps(t, rec, func(sql string) { simpleTrace(t, conn, sql) }, []xactStep{
			{"DO $$ BEGIN BEGIN INSERT INTO t VALUES (7); EXCEPTION WHEN others THEN NULL; END; END $$",
				"PRE_COMMIT_SUB(2) ABORT_SUB(2) " + ok},
		})
		wantTrace(t, conn, "SELECT count(*) FROM t WHERE a = 7", "T / D 0 / C SELECT 1 / Z I")
	})
}
