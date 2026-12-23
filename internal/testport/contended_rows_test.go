package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// contendedCase is one way to add 1 to the counter b of the row a = 1.
type contendedCase struct {
	name string
	iso  sql.IsolationLevel
	// add reports whether it has added 1; whether that lasts, the commit says.
	add func(tx contendedTx) (bool, error)
	// norow: PostgreSQL finds no row at times too.
	norow bool
	// foreign: also through a foreign table of postgres_fdw.
	foreign bool
}

// contendedTx runs statements as simple queries or with parameters.
type contendedTx struct {
	*sql.Tx
	table    string
	extended bool
}

func (tx contendedTx) sql(format string) string { return strings.ReplaceAll(format, "$t", tx.table) }

func (tx contendedTx) exec(q string) (int64, error) {
	var r sql.Result
	var err error
	if tx.extended {
		// A parameter makes lib/pq use the extended protocol.
		r, err = tx.Exec(tx.sql(q)+" and $1::int = 7", 7)
	} else {
		r, err = tx.Exec(tx.sql(q))
	}
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}

// read returns b of the row that q finds.
func (tx contendedTx) read(q string) (b int, err error) {
	if tx.extended {
		// As text, since goopg has no binary results.
		err = tx.QueryRow(tx.sql(strings.NewReplacer("a = 1", "a = $1", "select b ", "select b::text ", "returning b", "returning b::text").Replace(q)), 1).Scan(&b)
	} else {
		err = tx.QueryRow(tx.sql(q)).Scan(&b)
	}
	return b, err
}

// lockThenSet reads the counter with a row lock and writes what it read plus 1.
func lockThenSet(clause string) func(contendedTx) (bool, error) {
	return func(tx contendedTx) (bool, error) {
		b, err := tx.read("select b from $t where a = 1 " + clause)
		if err != nil {
			return false, err
		}
		n, err := tx.exec(fmt.Sprintf("update $t set b = %d where a = 1", b+1))
		return n == 1, err
	}
}

func oneStatement(q string) func(contendedTx) (bool, error) {
	return func(tx contendedTx) (bool, error) {
		n, err := tx.exec(q)
		return n == 1, err
	}
}

var contendedCases = []contendedCase{
	{name: "for update", add: lockThenSet("for update"), foreign: true},
	{name: "for no key update", add: lockThenSet("for no key update")},
	{name: "for share", add: lockThenSet("for share")},
	{name: "for key share, for update", add: func(tx contendedTx) (bool, error) {
		if _, err := tx.read("select b from $t where a = 1 for key share"); err != nil {
			return false, err
		}
		return lockThenSet("for update")(tx)
	}},
	{name: "for update, for key share", add: func(tx contendedTx) (bool, error) {
		b, err := tx.read("select b from $t where a = 1 for update")
		if err != nil {
			return false, err
		}
		if _, err := tx.read("select b from $t where a = 1 for key share"); err != nil {
			return false, err
		}
		n, err := tx.exec(fmt.Sprintf("update $t set b = %d where a = 1", b+1))
		return n == 1, err
	}},
	{name: "for update skip locked", add: lockThenSet("for update skip locked"), norow: true},
	{name: "for update nowait", add: lockThenSet("for update nowait")},
	{name: "for update of a join", add: lockThenSet("and exists (select from o where o.a = $t.a) for update")},
	{name: "update", add: oneStatement("update $t set b = b + 1 where a = 1"), foreign: true},
	{name: "update from", add: oneStatement("update $t set b = $t.b + o.one from o where o.a = $t.a and $t.a = 1")},
	{name: "update of the key too", add: oneStatement("update $t set b = b + 1, a = 1 where a = 1")},
	{name: "delete and insert", norow: true, foreign: true, add: func(tx contendedTx) (bool, error) {
		b, err := tx.read("delete from $t where a = 1 returning b")
		if err != nil {
			return false, err
		}
		_, err = tx.Exec(tx.sql(fmt.Sprintf("insert into $t (a, b) values (1, %d)", b+1)))
		return true, err
	}},
	{name: "on conflict", add: func(tx contendedTx) (bool, error) {
		r, err := tx.Exec(tx.sql("insert into $t as x (a, b) values (1, 0) on conflict (a) do update set b = x.b + 1"))
		if err != nil {
			return false, err
		}
		n, err := r.RowsAffected()
		return n == 1, err
	}},
	{name: "merge", add: func(tx contendedTx) (bool, error) {
		var b int
		err := tx.QueryRow(tx.sql("merge into $t using o on o.a = $t.a and o.a = 1 when matched then update set b = $t.b + 1 returning $t.b")).Scan(&b)
		return err == nil, err
	}},
	{name: "where current of", add: func(tx contendedTx) (bool, error) {
		if _, err := tx.Exec(tx.sql("declare c cursor for select b from $t where a = 1 for update")); err != nil {
			return false, err
		}
		var b int
		if err := tx.QueryRow("fetch c").Scan(&b); err != nil {
			return false, err
		}
		r, err := tx.Exec(tx.sql(fmt.Sprintf("update $t set b = %d where current of c", b+1)))
		if err != nil {
			return false, err
		}
		n, err := r.RowsAffected()
		return n == 1, err
	}},
	{name: "repeatable read, update", iso: sql.LevelRepeatableRead, add: oneStatement("update $t set b = b + 1 where a = 1")},
	{name: "repeatable read, for update", iso: sql.LevelRepeatableRead, add: lockThenSet("for update")},
	{name: "repeatable read, plain read", iso: sql.LevelRepeatableRead, add: lockThenSet("")},
	{name: "repeatable read, on conflict", iso: sql.LevelRepeatableRead, add: func(tx contendedTx) (bool, error) {
		_, err := tx.Exec(tx.sql("insert into $t as x (a, b) values (1, 0) on conflict (a) do update set b = x.b + 1"))
		return err == nil, err
	}},
	{name: "serializable, plain read", iso: sql.LevelSerializable, add: lockThenSet("")},
}

// The counter must be the number of increments that were committed, however many
// clients change it, and the table and its indexes must agree, also after VACUUM
// and a restart. PostgreSQL passes with GOOPG_CONTENDED_DSN.
func TestPort_ContendedRows(t *testing.T) {
	dsn := os.Getenv("GOOPG_CONTENDED_DSN")
	var c *cluster.Cluster
	if dsn == "" {
		c = newCluster(t, "contended_rows")
		if err := c.Init(); err != nil {
			t.Fatal(err)
		}
		if err := c.AppendPostgresqlConf("max_connections = 230"); err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
		dsn = buildDSNForDB(t, c, "postgres")
	}
	// Some cases end in deadlocks.
	db, err := sql.Open("postgres", dsn+" deadlock_timeout=20ms")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxIdleConns(110)
	mustExec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`drop table if exists o; create table o (a int primary key, one int); insert into o values (1, 1), (2, 1);
		drop extension if exists postgres_fdw cascade; create extension postgres_fdw;
		do $d$ begin
			execute $$create server contended foreign data wrapper postgres_fdw options (dbname 'postgres', port '$$||current_setting('port')||$$')$$;
		end; $d$;
		create user mapping for public server contended`)
	var amcheck bool
	if err := db.QueryRow("select exists (select from pg_available_extensions where name = 'amcheck')").Scan(&amcheck); err != nil {
		t.Fatal(err)
	}
	if amcheck {
		mustExec("create extension if not exists amcheck")
	} else if c != nil {
		t.Fatal("no amcheck")
	}

	variants := []struct {
		name, ddl         string
		extended, foreign bool
	}{
		{name: "hot", ddl: "create table $t (a int primary key, b int not null) with (fillfactor = 50)"},
		{name: "indexed column, vacuum", ddl: "create table $t (a int primary key, b int not null); create index on $t (b)", extended: true},
		{name: "partition, vacuum", ddl: "create table $t (a int primary key, b int not null) partition by range (a); create table $t_1 partition of $t for values from (0) to (10); create table $t_2 partition of $t for values from (10) to (20)"},
		{name: "foreign table", ddl: "create table $t (a int primary key, b int not null); create foreign table $tf (a int, b int not null) server contended options (table_name '$t')", foreign: true},
	}
	want := map[string]int64{} // by table
	n := 0
	for _, clients := range []int{25, 50, 100} {
		for _, tc := range contendedCases {
			for _, v := range variants {
				// Each client of the foreign table needs two connections.
				if clients == 50 && tc.name != "update" || v.foreign && (!tc.foreign || clients == 100) ||
					// The cursor has no row of the pruned partition: an error.
					tc.name == "where current of" && strings.HasPrefix(v.name, "partition") {
					continue
				}
				n++
				table := fmt.Sprintf("contended%03d", n)
				t.Run(fmt.Sprintf("%s/%s/%d", tc.name, v.name, clients), func(t *testing.T) {
					mustExec("drop table if exists " + table + " cascade")
					mustExec(strings.ReplaceAll(v.ddl, "$t", table))
					mustExec("insert into " + table + " values (1, 0), (2, 0)")
					target := table
					if v.foreign {
						target += "f"
					}
					added := runContended(t, db, tc, target, clients, v.extended, strings.Contains(v.name, "vacuum"))
					want[table] = added
					checkContended(t, db, table, added, amcheck)
					mustExec("vacuum " + table)
					checkContended(t, db, table, added, amcheck)
				})
			}
		}
	}
	if c == nil {
		return
	}
	t.Run("restart", func(t *testing.T) {
		if err := c.Stop(cluster.ShutdownFast); err != nil {
			t.Fatal(err)
		}
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for table, added := range want {
			checkContended(t, db, table, added, amcheck)
		}
	})
}

// runContended lets the clients add to the counter and returns how often they
// did.
func runContended(t *testing.T, db *sql.DB, tc contendedCase, table string, clients int, extended, vacuum bool) int64 {
	each := 400 / clients
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var added, refused atomic.Int64
	var mu sync.Mutex
	failed := map[string]int{}
	fail := func(what string) {
		mu.Lock()
		failed[what]++
		mu.Unlock()
	}
	stop := make(chan struct{})
	var vac sync.WaitGroup
	if vacuum {
		vac.Add(1)
		go func() {
			defer vac.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := db.Exec("vacuum " + table); err != nil {
					fail("vacuum: " + err.Error())
					return
				}
			}
		}()
	}
	var wg sync.WaitGroup
	for range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				ok, err := addOne(ctx, db, tc, contendedTx{table: table, extended: extended})
				var pe *pq.Error
				switch {
				case ok:
					added.Add(1)
				case errors.As(err, &pe) && (pe.Code == "40001" || pe.Code == "40P01" || pe.Code == "55P03" || tc.norow && pe.Code == "23505"):
					refused.Add(1)
				case errors.Is(err, sql.ErrNoRows) && tc.norow:
					refused.Add(1)
				case err != nil:
					fail(err.Error())
				default:
					fail("no row was changed")
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	vac.Wait()
	if added.Load() == 0 || len(failed) > 0 {
		t.Errorf("%d increments committed, %d refused, failures %v", added.Load(), refused.Load(), failed)
	}
	return added.Load()
}

// checkContended compares the counter with want, and the table with its indexes.
func checkContended(t *testing.T, db *sql.DB, table string, want int64, amcheck bool) {
	t.Helper()
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, by := range []string{"seqscan", "indexscan"} {
		set := "set enable_seqscan = off; set enable_indexscan = on"
		if by == "seqscan" {
			set = "set enable_seqscan = on; set enable_indexscan = off; set enable_indexonlyscan = off; set enable_bitmapscan = off"
		}
		var b sql.NullInt64
		var rows int
		if _, err := conn.ExecContext(ctx, set); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "select sum(b), count(*) from "+table+" where a = 1").Scan(&b, &rows); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, "reset all"); err != nil {
			t.Fatal(err)
		}
		if b.Int64 != want || rows != 1 {
			t.Errorf("%s by %s: counter %d in %d rows, want %d in one", table, by, b.Int64, rows, want)
		}
	}
	var total int
	if err := conn.QueryRowContext(ctx, "select count(*) from "+table).Scan(&total); err != nil || total != 2 {
		t.Errorf("%s: %d rows, want 2 (%v)", table, total, err)
	}
	if !amcheck {
		return
	}
	names := func(q string) (out []string) {
		rows, err := conn.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Errorf("%s: %v", q, err)
		}
		return out
	}
	for _, heap := range names("select relname from pg_class where relkind = 'r' and relname like '" + table + "%'") {
		for _, msg := range names("select blkno || ',' || offnum || ': ' || msg from verify_heapam('" + heap + "')") {
			t.Errorf("verify_heapam(%s): %s", heap, msg)
		}
	}
	for _, index := range names("select relname from pg_class where relkind = 'i' and relname like '" + table + "%'") {
		if _, err := conn.ExecContext(ctx, "select bt_index_check('"+index+"', true)"); err != nil {
			t.Errorf("bt_index_check(%s): %v", index, err)
		}
	}
}

func addOne(ctx context.Context, db *sql.DB, tc contendedCase, tx contendedTx) (bool, error) {
	var err error
	if tx.Tx, err = db.BeginTx(ctx, &sql.TxOptions{Isolation: tc.iso}); err != nil {
		return false, err
	}
	ok, err := tc.add(tx)
	if err != nil || !ok {
		tx.Rollback()
		return false, err
	}
	err = tx.Commit()
	return err == nil, err
}
