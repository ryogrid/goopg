package postmaster

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/storage"
)

// startReadOnlyTestServer is startCopyExecServer with a switchable
// IsStandby: the test flips it to model recovery and promotion.
func startReadOnlyTestServer(t *testing.T, standby *atomic.Bool) (string, func()) {
	t.Helper()
	mgr := storage.NewManager(storage.ManagerConfig{DataDir: t.TempDir()})
	pool, err := storage.NewPool(mgr, storage.PoolConfig{Slots: 32})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	srv := New(Config{
		Address:          "127.0.0.1:0",
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		AcceptDeadline:   25 * time.Millisecond,
		HandshakeTimeout: 2 * time.Second,
		Catalog:          catalog.NewInMemory(),
		Pool:             pool,
		TxnMgr:           transam.NewManager(),
		IsStandby:        standby.Load,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx) }()
	<-srv.Ready()
	return srv.Addr().String(), func() { cancel(); <-done; _ = pool.Close() }
}

// TestReadOnlyTransactionsAndStandby pins M0149-0009a against PG 18.3
// (texts captured from a PG 18.3 primary and its streaming standby):
//   - a hot standby runs every transaction read-only: DML, DDL, row locks,
//     COPY FROM and xid assignment fail with 25006, READ WRITE is refused
//     with 0A000, and SHOW transaction_read_only is on;
//   - the commands allowed in a read-only transaction but not in recovery
//     (VACUUM, ANALYZE, LISTEN, NOTIFY, PREPARE TRANSACTION) fail with
//     "during recovery";
//   - after promotion the same statements succeed;
//   - on a primary, BEGIN READ ONLY / SET TRANSACTION READ ONLY /
//     default_transaction_read_only make writes fail, temp tables excepted.
//
// goopg used to accept CREATE TABLE, INSERT and txid_current() on a standby,
// which then silently diverged from its primary.
func TestReadOnlyTransactionsAndStandby(t *testing.T) {
	var standby atomic.Bool
	addr, stop := startReadOnlyTestServer(t, &standby)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	// run returns "OK:<rows>" or "<SQLSTATE>:<message>" for the first error.
	run := func(sql string) string {
		t.Helper()
		writeQuery(t, conn, sql)
		var rows []string
		for _, f := range readUntilReady(t, conn) {
			switch f.Type {
			case 'E':
				var code, msg string
				for _, fld := range strings.Split(string(f.Payload), "\x00") {
					if len(fld) > 1 && fld[0] == 'C' {
						code = fld[1:]
					}
					if len(fld) > 1 && fld[0] == 'M' && msg == "" {
						msg = fld[1:]
					}
				}
				return code + ":" + msg
			case libpq.MsgDataRow:
				var cells []string
				for _, c := range decodeDataRow(t, f.Payload) {
					cells = append(cells, string(c))
				}
				rows = append(rows, strings.Join(cells, "|"))
			}
		}
		return "OK:" + strings.Join(rows, ",")
	}
	expect := func(sql, want string) {
		t.Helper()
		if got := run(sql); got != want {
			t.Errorf("%s\n got %q\nwant %q", sql, got, want)
		}
	}

	expect("CREATE TABLE t (a int4)", "OK:")
	expect("INSERT INTO t VALUES (1)", "OK:")
	expect("CREATE SEQUENCE s", "OK:")

	// --- a hot standby ---
	standby.Store(true)
	ro := func(cmd string) string { return "25006:cannot execute " + cmd + " in a read-only transaction" }
	rec := func(cmd string) string { return "25006:cannot execute " + cmd + " during recovery" }
	expect("SELECT count(*) FROM t", "OK:1")
	expect("SHOW transaction_read_only", "OK:on")
	expect("INSERT INTO t VALUES (2)", ro("INSERT"))
	expect("UPDATE t SET a = 3", ro("UPDATE"))
	expect("DELETE FROM t", ro("DELETE"))
	expect("SELECT * FROM t FOR UPDATE", ro("SELECT FOR UPDATE"))
	expect("CREATE TABLE z (a int4)", ro("CREATE TABLE"))
	expect("CREATE TEMP TABLE zt (a int4)", ro("CREATE TABLE"))
	expect("DROP TABLE t", ro("DROP TABLE"))
	expect("TRUNCATE t", ro("TRUNCATE TABLE"))
	expect("SELECT nextval('s')", ro("nextval()"))
	expect("SELECT txid_current()", rec("pg_current_xact_id()"))
	expect("VACUUM t", rec("VACUUM"))
	expect("ANALYZE t", rec("ANALYZE"))
	expect("NOTIFY x", rec("NOTIFY"))
	expect("LISTEN x", rec("LISTEN"))
	expect("CREATE ROLE r1", ro("CREATE ROLE"))
	expect("BEGIN READ WRITE", "0A000:cannot set transaction read-write mode during recovery")
	expect("SET transaction_read_only = off", "0A000:cannot set transaction read-write mode during recovery")
	expect("BEGIN", "OK:")
	expect("SET TRANSACTION READ WRITE", "0A000:cannot set transaction read-write mode during recovery")
	expect("ROLLBACK", "OK:")
	expect("BEGIN", "OK:")
	expect("PREPARE TRANSACTION 'g'", rec("PREPARE TRANSACTION"))
	expect("ROLLBACK", "OK:")
	expect("DO $$BEGIN END$$", "OK:")

	// --- promoted ---
	standby.Store(false)
	expect("SHOW transaction_read_only", "OK:off")
	expect("INSERT INTO t VALUES (2)", "OK:")
	expect("SELECT count(*) FROM t", "OK:2")

	// --- read-only transactions on a primary ---
	expect("CREATE TEMP TABLE tt (a int4)", "OK:")
	expect("BEGIN READ ONLY", "OK:")
	expect("SHOW transaction_read_only", "OK:on")
	expect("INSERT INTO t VALUES (9)", ro("INSERT"))
	expect("ROLLBACK", "OK:")
	expect("BEGIN READ ONLY", "OK:")
	expect("INSERT INTO tt VALUES (1)", "OK:")
	expect("CREATE TEMP TABLE x (a int4)", ro("CREATE TABLE"))
	expect("ROLLBACK", "OK:")
	expect("BEGIN", "OK:")
	writeQuery(t, conn, "SET TRANSACTION READ ONLY")
	for _, f := range readUntilReady(t, conn) {
		if f.Type == 'C' && string(f.Payload) != "SET\x00" {
			t.Errorf("SET TRANSACTION tag = %q, want SET", f.Payload)
		}
	}
	expect("INSERT INTO t VALUES (9)", ro("INSERT"))
	expect("ROLLBACK", "OK:")
	expect("BEGIN READ ONLY", "OK:")
	expect("SAVEPOINT p", "OK:")
	expect("SET TRANSACTION READ WRITE", "25001:cannot set transaction read-write mode inside a read-only transaction")
	expect("ROLLBACK", "OK:")
	expect("SET default_transaction_read_only = on", "OK:")
	expect("SHOW transaction_read_only", "OK:on")
	expect("INSERT INTO t VALUES (9)", ro("INSERT"))
	expect("SELECT nextval('s')", ro("nextval()"))
	expect("BEGIN READ WRITE", "OK:")
	expect("INSERT INTO t VALUES (9)", "OK:")
	expect("ROLLBACK", "OK:")
	expect("RESET default_transaction_read_only", "OK:")
	expect("SELECT count(*) FROM t", "OK:2")
}
