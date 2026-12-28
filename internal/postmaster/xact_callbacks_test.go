package postmaster

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
)

// xactRecorder is a pair of transaction callbacks that logs the events it
// gets, and fails the ones listed in fail.
type xactRecorder struct {
	mu   sync.Mutex
	log  []string
	fail map[string]bool
	warn bool // send a WARNING at each abort
}

func (r *xactRecorder) add(e string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, e)
	if r.fail[e] {
		return &executor.ExecError{Code: "08006", Message: "remote " + e + " failed"}
	}
	return nil
}

func (r *xactRecorder) register(c *connTxState) {
	warn := func(ev string) {
		if r.warn {
			c.XactCallbacks.Warning("01000", "cleanup at "+ev, "", "", "remote SQL command: ABORT")
		}
	}
	c.XactCallbacks.Register(func(_ context.Context, e executor.XactEvent) error {
		if e == executor.XactAbort {
			warn(e.String())
		}
		return r.add(e.String())
	}, func(_ context.Context, e executor.SubXactEvent, level int) error {
		ev := fmt.Sprintf("%s(%d)", e, level)
		if e == executor.SubXactAbort {
			warn(ev)
		}
		return r.add(ev)
	})
}

func (r *xactRecorder) take() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := strings.Join(r.log, " ")
	r.log = nil
	return s
}

func startXactServer(t *testing.T) (addr string, rec *xactRecorder) {
	t.Helper()
	rec = &xactRecorder{}
	addr, _, stop := startCopyExecServerWith(t, func(s *Server) { s.onSession = rec.register })
	t.Cleanup(stop)
	return addr, rec
}

// xactStep is one message and the events it must raise.
type xactStep struct{ sql, want string }

// runXactSteps sends each step as one message with send and compares the
// events.
func runXactSteps(t *testing.T, rec *xactRecorder, send func(sql string), steps []xactStep) {
	t.Helper()
	rec.take()
	for i, s := range steps {
		send(s.sql)
		if got := rec.take(); got != s.want {
			t.Errorf("step %d, %s\n got %q\nwant %q", i, s.sql, got, s.want)
		}
	}
}

const ok = "PRE_COMMIT COMMIT"

// xactTopSteps are transactions without savepoints; both protocols must raise
// the same events. Expected sequences follow xact.c: CommitTransaction,
// AbortTransaction, AbortCurrentTransaction.
var xactTopSteps = []xactStep{
	{"INSERT INTO t VALUES (1)", ok},
	{"SELECT 1/(a-1) FROM t", "ABORT"},
	{"SELECT 1/0", "ABORT"}, // fails in the planner
	{"SELECT count(*) FROM t", ok},
	// A block.
	{"BEGIN", ""},
	{"INSERT INTO t VALUES (2)", ""},
	{"COMMIT", ok},
	{"BEGIN", ""},
	{"INSERT INTO t VALUES (3)", ""},
	{"ROLLBACK", "ABORT"},
	// The error aborts; what follows until the end of the block raises nothing.
	{"BEGIN", ""},
	{"INSERT INTO t VALUES (3)", ""},
	{"SELECT 1/0", "ABORT"},
	{"SELECT 1", ""},
	{"ROLLBACK", ""},
	{"BEGIN", ""},
	{"SELECT nosuch", "ABORT"},
	{"COMMIT", ""},
	{"SELECT count(*) FROM t", ok},
	// Deferred constraints fire ahead of PRE_COMMIT.
	{"BEGIN", ""},
	{"INSERT INTO d VALUES (1), (1)", ""},
	{"COMMIT", "ABORT"},
	{"INSERT INTO d VALUES (1), (1)", "ABORT"},
	// Transaction control in a procedure.
	{"CALL two(false)", "PRE_COMMIT COMMIT PRE_COMMIT COMMIT"},
	{"CALL two(true)", "ABORT PRE_COMMIT COMMIT"},
	{"DO $$ BEGIN COMMIT; PERFORM 1/0; END $$", "PRE_COMMIT COMMIT ABORT"},
	{"BEGIN", ""},
	{"CALL two(false)", "ABORT"},
	{"ROLLBACK", ""},
	// Reached through a query or EXECUTE it is atomic.
	{"SELECT commits()", "ABORT"},
	{"DO $$ BEGIN EXECUTE 'CALL two(false)'; END $$", "ABORT"},
}

func xactSetup(t *testing.T, conn net.Conn) {
	t.Helper()
	mustRun(t, conn, "CREATE TABLE t(a int)", "CREATE TABLE d(a int UNIQUE DEFERRABLE INITIALLY DEFERRED)",
		`CREATE PROCEDURE two(undo bool) LANGUAGE plpgsql AS $$ BEGIN
			INSERT INTO t VALUES (100);
			IF undo THEN ROLLBACK; ELSE COMMIT; END IF;
			INSERT INTO t VALUES (101);
		END $$`,
		`CREATE FUNCTION commits() RETURNS int LANGUAGE plpgsql AS $$ BEGIN COMMIT; RETURN 1; END $$`)
}

func TestXactCallbacksSimple(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	send := func(sql string) { simpleTrace(t, conn, sql) }
	runXactSteps(t, rec, send, xactTopSteps)

	// Messages of several statements share one transaction.
	runXactSteps(t, rec, send, []xactStep{
		{"INSERT INTO t VALUES (4); INSERT INTO t VALUES (5)", ok},
		{"INSERT INTO t VALUES (4); SELECT 1/0; SELECT 1", "ABORT"},
		{"BEGIN; INSERT INTO t VALUES (6); COMMIT; SELECT 1", ok + " " + ok},
		{"BEGIN; INSERT INTO t VALUES (6); ROLLBACK; SELECT 1", "ABORT " + ok},
		{"INSERT INTO t VALUES (4); BEGIN; SELECT 1/0", "ABORT"},
		{"ROLLBACK", ""},
		{"COMMIT", ok},
		{"", ""},
	})
}

func TestXactCallbacksExtended(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	r := libpq.NewFrameReader(conn)
	_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	n := 0
	send := func(sql string) {
		n++
		extendedStmt(t, conn, r, fmt.Sprintf("s%d", n), sql)
	}
	runXactSteps(t, rec, send, xactTopSteps)
}

// TestXactCallbacksPreCommitError: a PRE_COMMIT callback that fails turns the
// commit into an abort.
func TestXactCallbacksPreCommitError(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	rec.fail = map[string]bool{"PRE_COMMIT": true}
	rec.warn = true
	const reply = "E 08006 remote PRE_COMMIT failed / N WARNING cleanup at ABORT / Z I"
	const events = "PRE_COMMIT ABORT"
	check := func(sql, want string) {
		t.Helper()
		rec.take()
		wantTrace(t, conn, sql, want)
		if got := rec.take(); got != events {
			t.Errorf("%s: events %q", sql, got)
		}
	}
	check("INSERT INTO t VALUES (1)", reply)
	check("INSERT INTO t VALUES (1); INSERT INTO t VALUES (2)", "C INSERT 0 1 / "+reply)
	check("BEGIN; INSERT INTO t VALUES (1); COMMIT", "C BEGIN / C INSERT 0 1 / "+reply)
	check("CALL two(false)", reply)
	rec.fail = nil
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 0 / C SELECT 1 / Z I")

	rec.fail = map[string]bool{"PRE_PREPARE": true}
	rec.take()
	wantTrace(t, conn, "BEGIN; INSERT INTO t VALUES (1); PREPARE TRANSACTION 'g'",
		"C BEGIN / C INSERT 0 1 / E 08006 remote PRE_PREPARE failed / N WARNING cleanup at ABORT / Z I")
	if got := rec.take(); got != "PRE_PREPARE ABORT" {
		t.Errorf("PREPARE: events %q", got)
	}
	wantTrace(t, conn, "COMMIT PREPARED 'g'", `E 42704 prepared transaction with identifier "g" does not exist / N WARNING cleanup at ABORT / Z I`)
}

// TestXactCallbacksPrepare: PREPARE TRANSACTION raises its own events, and the
// prepared transaction none afterwards; COMMIT PREPARED is a transaction of its
// own.
func TestXactCallbacksPrepare(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	send := func(sql string) { simpleTrace(t, conn, sql) }
	runXactSteps(t, rec, send, []xactStep{
		{"BEGIN", ""},
		{"INSERT INTO t VALUES (1)", ""},
		{"PREPARE TRANSACTION 'a'", "PRE_PREPARE PREPARE"},
		{"SELECT count(*) FROM t", ok},
		{"COMMIT PREPARED 'a'", ok},
		{"BEGIN", ""},
		{"INSERT INTO t VALUES (1)", ""},
		{"PREPARE TRANSACTION 'a'", "PRE_PREPARE PREPARE"},
		{"ROLLBACK PREPARED 'a'", ok},
		{"BEGIN", ""},
		{"SELECT 1/0", "ABORT"},
		{"PREPARE TRANSACTION 'a'", ""},
		{"BEGIN", ""},
		{"INSERT INTO d VALUES (1), (1)", ""},
		{"PREPARE TRANSACTION 'a'", "ABORT"},
	})
	wantTrace(t, conn, "BEGIN; PREPARE TRANSACTION 'b'; COMMIT PREPARED 'b'",
		"C BEGIN / C PREPARE TRANSACTION / E 25001 COMMIT PREPARED cannot run inside a transaction block / Z I")
	wantTrace(t, conn, "COMMIT PREPARED 'b'", "C COMMIT PREPARED / Z I")
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 1 / C SELECT 1 / Z I")
}

// TestXactCallbacksCopy covers COPY in both directions, in and out of a block.
func TestXactCallbacksCopy(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	mustRun(t, conn, "CREATE TABLE u(a int UNIQUE)")
	const dup = `E 23505 duplicate key value violates unique constraint "d_a_key"`
	in := func(sql, data, reply, events string) {
		t.Helper()
		rec.take()
		if got := copyInTrace(t, conn, sql, data); got != reply {
			t.Errorf("%s: got %s, want %s", sql, got, reply)
		}
		if got := rec.take(); got != events {
			t.Errorf("%s: events %q, want %q", sql, got, events)
		}
	}
	in("COPY t FROM STDIN", "1\n2\n", "C COPY 2 / Z I", ok)
	in("COPY d FROM STDIN", "1\n1\n", dup+" / Z I", "ABORT")
	rec.fail = map[string]bool{"PRE_COMMIT": true}
	in("COPY t FROM STDIN", "3\n", "E 08006 remote PRE_COMMIT failed / Z I", "PRE_COMMIT ABORT")
	wantTrace(t, conn, "COPY (SELECT 1) TO STDOUT", "H / d / c / E 08006 remote PRE_COMMIT failed / Z I")
	rec.fail = nil
	send := func(sql string) { simpleTrace(t, conn, sql) }
	runXactSteps(t, rec, send, []xactStep{
		{"COPY t TO STDOUT", ok},
		{"COPY (SELECT 1/a FROM (VALUES (1),(0)) v(a)) TO STDOUT", "ABORT"},
		{"COPY nosuch TO STDOUT", ""},
		{"BEGIN", ""},
		{"COPY t TO STDOUT", ""},
	})
	in("COPY t FROM STDIN", "3\n", "C COPY 1 / Z T", "")
	in("COPY u FROM STDIN", "1\n1\n", strings.ReplaceAll(dup, "d_a_key", "u_a_key")+" / Z E", "ABORT")
	runXactSteps(t, rec, send, []xactStep{{"ROLLBACK", ""}})
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 2 / C SELECT 1 / Z I")
}

// TestXactCallbacksDisconnect: a session that ends in a transaction aborts it.
func TestXactCallbacksDisconnect(t *testing.T) {
	addr, rec := startXactServer(t)
	for _, c := range []struct {
		name, want string
		run        func(net.Conn)
	}{
		{"block", "ABORT", func(conn net.Conn) { mustRun(t, conn, "BEGIN", "SELECT 1") }},
		{"failed block", "ABORT", func(conn net.Conn) { mustRun(t, conn, "BEGIN"); simpleTrace(t, conn, "SELECT 1/0") }},
		{"idle", ok, func(conn net.Conn) { mustRun(t, conn, "SELECT count(*) FROM items") }},
		{"copy", "ABORT", func(conn net.Conn) {
			writeQuery(t, conn, "COPY items FROM STDIN")
			if f, err := libpq.NewFrameReader(conn).ReadFrame(); err != nil || f.Type != libpq.MsgCopyInResponse {
				t.Fatalf("COPY: %v %v", f, err)
			}
		}},
	} {
		conn := dialAndComplete(t, addr)
		rec.take()
		c.run(conn)
		_ = conn.Close()
		deadline := time.Now().Add(5 * time.Second)
		got := ""
		for time.Now().Before(deadline) {
			if got = strings.TrimSpace(got + " " + rec.take()); got == c.want {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		if got = strings.TrimSpace(got + " " + rec.take()); got != c.want {
			t.Errorf("%s: events %q, want %q", c.name, got, c.want)
		}
	}
}


// xactSubSteps follow the subtransaction part of xact.c: CommitSubTransaction
// and AbortSubTransaction as driven by CommitTransactionCommand and
// AbortCurrentTransaction. Level N is the (N-1)th open savepoint's.
var xactSubSteps = []xactStep{
	// RELEASE commits from the innermost level out.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"SAVEPOINT c", ""},
	{"RELEASE b", "PRE_COMMIT_SUB(4) PRE_COMMIT_SUB(3)"},
	{"RELEASE a", "PRE_COMMIT_SUB(2)"},
	{"COMMIT", ok},
	// COMMIT commits the open levels first.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"INSERT INTO t VALUES (1)", ""},
	{"COMMIT", "PRE_COMMIT_SUB(3) PRE_COMMIT_SUB(2) " + ok},
	// ROLLBACK aborts them.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"ROLLBACK", "ABORT_SUB(3) ABORT_SUB(2) ABORT"},
	// ROLLBACK TO aborts down to the named level and starts it again.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"SAVEPOINT c", ""},
	{"ROLLBACK TO b", "ABORT_SUB(4) ABORT_SUB(3)"},
	{"ROLLBACK TO b", "ABORT_SUB(3)"},
	{"RELEASE b", "PRE_COMMIT_SUB(3)"},
	{"COMMIT", "PRE_COMMIT_SUB(2) " + ok},
	// An error aborts only the innermost level, once.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"SELECT 1/(a-1) FROM t", "ABORT_SUB(3)"},
	{"SELECT count(*) FROM t", ""},
	{"ROLLBACK TO b", ""},
	{"SELECT 1/(a-1) FROM t", "ABORT_SUB(3)"},
	{"ROLLBACK TO a", "ABORT_SUB(2)"},
	{"INSERT INTO t VALUES (2)", ""},
	{"COMMIT", "PRE_COMMIT_SUB(2) " + ok},
	// Ending the block from the failed state.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SAVEPOINT b", ""},
	{"SELECT 1/(a-1) FROM t", "ABORT_SUB(3)"},
	{"ROLLBACK", "ABORT_SUB(2) ABORT"},
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"SELECT 1/(a-1) FROM t", "ABORT_SUB(2)"},
	{"COMMIT", "ABORT"},
	// The named savepoint does not exist: an ordinary error at the current level.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"RELEASE nosuch", "ABORT_SUB(2)"},
	{"ROLLBACK TO nosuch", ""},
	{"ROLLBACK TO a", ""},
	{"RELEASE a", "PRE_COMMIT_SUB(2)"},
	{"ROLLBACK TO a", "ABORT"},
	{"ROLLBACK", ""},
	// A deferred constraint fails after the levels have committed.
	{"BEGIN", ""},
	{"SAVEPOINT a", ""},
	{"INSERT INTO d VALUES (1), (1)", ""},
	{"COMMIT", "PRE_COMMIT_SUB(2) ABORT"},
	// Outside a block.
	{"SAVEPOINT a", "ABORT"},
}

func TestXactCallbacksSavepoints(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	mustRun(t, conn, "INSERT INTO t VALUES (1)")
	t.Run("simple", func(t *testing.T) {
		send := func(sql string) { simpleTrace(t, conn, sql) }
		runXactSteps(t, rec, send, xactSubSteps)
		runXactSteps(t, rec, send, []xactStep{
			{"BEGIN", ""},
			{"SAVEPOINT a", ""},
			{"PREPARE TRANSACTION 'g'", "PRE_COMMIT_SUB(2) PRE_PREPARE PREPARE"},
			{"ROLLBACK PREPARED 'g'", ok},
		})
	})
	t.Run("extended", func(t *testing.T) {
		r := libpq.NewFrameReader(conn)
		_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
		n := 0
		runXactSteps(t, rec, func(sql string) {
			n++
			extendedStmt(t, conn, r, fmt.Sprintf("s%d", n), sql)
		}, xactSubSteps)
	})
}

// TestXactCallbacksSubError: a PRE_COMMIT_SUB callback that fails aborts its
// level and then, with the error, the level the RELEASE would have returned to.
func TestXactCallbacksSubError(t *testing.T) {
	addr, rec := startXactServer(t)
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	xactSetup(t, conn)
	send := func(sql string) { simpleTrace(t, conn, sql) }
	rec.fail = map[string]bool{"PRE_COMMIT_SUB(3)": true}
	runXactSteps(t, rec, send, []xactStep{
		{"BEGIN", ""},
		{"INSERT INTO t VALUES (1)", ""},
		{"SAVEPOINT a", ""},
		{"SAVEPOINT b", ""},
		{"SAVEPOINT c", ""},
		{"RELEASE b", "PRE_COMMIT_SUB(4) PRE_COMMIT_SUB(3) ABORT_SUB(3) ABORT_SUB(2)"},
		{"ROLLBACK TO b", ""}, // gone
		{"ROLLBACK TO a", ""},
		{"INSERT INTO t VALUES (2)", ""},
		{"SAVEPOINT b", ""},
		{"INSERT INTO t VALUES (3)", ""},
		{"COMMIT", "PRE_COMMIT_SUB(3) ABORT_SUB(3) ABORT_SUB(2) ABORT"},
	})
	rec.fail = nil
	wantTrace(t, conn, "SELECT count(*) FROM t", "T / D 0 / C SELECT 1 / Z I")

	// The warning of an aborted level comes after the error.
	rec.warn = true
	mustRun(t, conn, "BEGIN", "SAVEPOINT a")
	wantTrace(t, conn, "SELECT nosuch", `E 42703 column "nosuch" does not exist / N WARNING cleanup at ABORT_SUB(2) / Z E`)
	mustRun(t, conn, "ROLLBACK")
}

// TestSavepointReleaseKeepsParentsUndo: a released savepoint's DROP TABLE
// belongs to the parent, so a later savepoint's rollback leaves it alone.
func TestSavepointReleaseKeepsParentsUndo(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()
	mustRun(t, conn, "CREATE TABLE gone(a int)", "BEGIN", "SAVEPOINT a", "DROP TABLE gone", "RELEASE a",
		"SAVEPOINT b", "ROLLBACK TO b", "COMMIT")
	wantTrace(t, conn, "SELECT * FROM gone", `E 42P01 relation "gone" does not exist / Z I`)
}
