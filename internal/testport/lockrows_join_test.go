package testport

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_LockRowsJoinColumns compares locked joins with the same joins without
// a locking clause. The ctids that the scans add to their rows for LockRows move
// the columns to the right of them, and every expression of the plan must follow:
// joins read a ctid in place of a key once.
func TestPort_LockRowsJoinColumns(t *testing.T) {
	c := newCluster(t, "lockrows_join_columns")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`CREATE TABLE a (id int PRIMARY KEY, x int); CREATE TABLE b (id int PRIMARY KEY, a_id int); CREATE TABLE c (id int PRIMARY KEY, b_id int, w int);
		INSERT INTO a SELECT g, g % 10 FROM generate_series(1, 300) g; INSERT INTO b SELECT g + 5, g FROM generate_series(1, 600) g;
		INSERT INTO c SELECT g + 9, g, g * 2 FROM generate_series(1, 600) g;
		CREATE INDEX ON b (a_id); CREATE INDEX ON c (b_id); ANALYZE a, b, c`)
	// The rows as a sorted list. The locks go at the end of the transaction.
	run := func(q string) (string, error) {
		rows, err := db.Query(q)
		if err != nil {
			return "", err
		}
		defer rows.Close()
		cols, _ := rows.Columns()
		var out []string
		for rows.Next() {
			vals, ptrs := make([]sql.NullString, len(cols)), make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				return "", err
			}
			out = append(out, fmt.Sprint(vals))
		}
		slices.Sort(out)
		return strings.Join(out, "\n"), rows.Err()
	}
	targets := []string{"a.id, c.w", "*", "a.id, c.w, a.ctid", "c.w, a.ctid, b.ctid, c.ctid", "b.ctid, a.x, c.id, c.b_id", "c.ctid, c.w, a.x + b.id"}
	froms := []string{
		"a JOIN b ON b.a_id = a.id JOIN c ON c.b_id = b.id WHERE a.id = 7",
		"a JOIN b ON b.a_id = a.id JOIN c ON c.b_id = b.id WHERE a.x = 5 AND c.w > a.id",
		"c JOIN b ON c.b_id = b.id JOIN a ON b.a_id = a.id WHERE a.x < 3 ORDER BY c.w, a.id",
		"a JOIN (SELECT id, a_id, a_id + 1 AS n, ctid FROM b) b ON b.a_id = a.id JOIN c ON c.b_id = b.n WHERE a.x = 5",
		"a, b, c WHERE b.a_id = a.id AND c.b_id = b.id AND a.x = 5 AND EXISTS (SELECT 1 FROM c c2 WHERE c2.b_id = b.id AND c2.w > a.x)",
	}
	locks := []string{" FOR UPDATE", " FOR UPDATE OF a", " FOR SHARE OF b", " FOR UPDATE OF c", " FOR UPDATE OF c FOR SHARE OF a"}
	methods := []string{"hashjoin", "mergejoin", "nestloop"}
	// Semi and anti joins, whose output is one of the inputs.
	single := map[string][]string{
		"FROM c WHERE c.id < 40 AND EXISTS (SELECT 1 FROM b WHERE b.a_id = c.b_id AND b.id > 20)":     {"id, b_id, w", "*", "w, ctid", "ctid, b_id, w + 1"},
		"FROM c WHERE c.id < 40 AND NOT EXISTS (SELECT 1 FROM b WHERE b.a_id = c.b_id AND b.id > 20)": {"id, b_id, w", "*", "w, ctid", "ctid, b_id, w + 1"},
	}
	for _, method := range methods {
		for _, other := range methods {
			exec(fmt.Sprintf("SET enable_%s = %v", other, other == method))
		}
		for from, targets := range single {
			for _, target := range targets {
				q := "SELECT " + target + " " + from
				want, err := run(q)
				if err != nil || want == "" {
					t.Fatalf("%s, %s: %q, %v", method, q, want, err)
				}
				if got, err := run(q + " FOR UPDATE"); err != nil || got != want {
					t.Errorf("%s, %s FOR UPDATE: %v, got\n%.300s\nwant\n%.300s", method, q, err, got, want)
				}
			}
		}
		for _, from := range froms {
			for _, target := range targets {
				q := "SELECT " + target + " FROM " + from
				want, err := run(q)
				if err != nil || want == "" {
					t.Fatalf("%s, %s: %q, %v", method, q, want, err)
				}
				for _, lock := range locks {
					if got, err := run(q + lock); err != nil || got != want {
						t.Errorf("%s, %s%s: %v, got\n%.300s\nwant\n%.300s", method, q, lock, err, got, want)
					}
				}
			}
		}
	}
}

// TestPort_LockRowsNewCtid reads the ctid of a row that is updated while the
// query waits for it: it is that of the new version. The results are those of
// PostgreSQL 18.
func TestPort_LockRowsNewCtid(t *testing.T) {
	c := newCluster(t, "lockrows_new_ctid")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	exec := func(c interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}, q string) {
		t.Helper()
		if _, err := c.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	locker, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	for _, method := range []string{"hashjoin", "nestloop"} {
		for _, other := range []string{"hashjoin", "mergejoin", "nestloop"} {
			exec(locker, fmt.Sprintf("SET enable_%s = %v", other, other == method))
		}
		for _, tc := range []struct{ query, want string }{
			{"SELECT ROW(ctid, x) FROM a WHERE id = 7 FOR UPDATE", `("(0,21)",107)`},
			{"SELECT ROW(ctid, x) FROM a WHERE id = 7 AND ctid <> '(0,1)' FOR UPDATE", `("(0,21)",107)`},
			{"SELECT ROW(a.ctid, a.x, b.id, b.ctid) FROM a JOIN b ON b.a_id = a.id WHERE a.id = 7 FOR UPDATE OF a", `("(0,21)",107,7,"(0,7)")`},
			{"SELECT ROW(a.ctid, a.x, b.id, b.ctid) FROM a JOIN b ON b.a_id = a.id WHERE a.id = 7 FOR UPDATE", `("(0,21)",107,7,"(0,7)")`},
			{"SELECT ROW(a.ctid, a.x) FROM a WHERE id = 7 AND EXISTS (SELECT 1 FROM b WHERE b.a_id = a.id) FOR UPDATE", `("(0,21)",107)`},
			{"SELECT ROW(a.x) FROM a WHERE id = 7 AND EXISTS (SELECT 1 FROM b WHERE b.a_id = a.id AND b.id + 50 > a.x) FOR UPDATE", ""},
			{"SELECT ROW(a.ctid, a.x) FROM a WHERE id = 7 AND NOT EXISTS (SELECT 1 FROM b WHERE b.a_id = a.id AND b.id > a.x) FOR UPDATE", `("(0,21)",107)`},
			// The new row has a match in b, but that is not looked at again.
			{"SELECT ROW(a.ctid, a.x) FROM a WHERE id = 7 AND NOT EXISTS (SELECT 1 FROM b WHERE b.a_id = a.id AND b.id + 50 < a.x) FOR UPDATE", `("(0,21)",107)`},
			{"SELECT ROW(a.ctid, a.x) FROM a JOIN b ON b.a_id = a.id WHERE a.id = 7 AND a.x < 50 FOR UPDATE OF a", ""},
		} {
			exec(db, `DROP TABLE IF EXISTS a, b; CREATE TABLE a (id int PRIMARY KEY, x int); CREATE TABLE b (id int PRIMARY KEY, a_id int);
				INSERT INTO a SELECT g, g FROM generate_series(1, 20) g; INSERT INTO b SELECT g, g FROM generate_series(1, 20) g; ANALYZE a, b`)
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			exec(tx, "UPDATE a SET x = x + 100 WHERE id = 7")
			done := make(chan struct{})
			var got string
			var qerr error
			go func() {
				defer close(done)
				if qerr = locker.QueryRowContext(ctx, tc.query).Scan(&got); qerr == sql.ErrNoRows {
					qerr = nil
				}
			}()
			for waits := 0; waits == 0; time.Sleep(20 * time.Millisecond) {
				select {
				case <-done:
					t.Fatalf("%s, %s does not wait: %s, %v", method, tc.query, got, qerr)
				default:
				}
				if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock'").Scan(&waits); err != nil {
					t.Fatalf("%s does not wait: %v", tc.query, err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			<-done
			if qerr != nil || got != tc.want {
				t.Errorf("%s, %s: %s, %v; want %s", method, tc.query, got, qerr, tc.want)
			}
		}
	}
}

// TestPort_LockRowsOneTimeFilter locks rows below a one-time filter: the scan
// under the Result has the position of the row, and an updated row is tested and
// computed again through the Result. The results are those of PostgreSQL 18.
func TestPort_LockRowsOneTimeFilter(t *testing.T) {
	c := newCluster(t, "lockrows_one_time_filter")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := db.ExecContext(ctx, `CREATE TABLE p (a int, b int); INSERT INTO p VALUES (1, 1), (2, 2);
		CREATE TABLE q (a int, b int) PARTITION BY RANGE (a);
		CREATE TABLE q1 PARTITION OF q FOR VALUES FROM (0) TO (5); CREATE TABLE q2 PARTITION OF q FOR VALUES FROM (5) TO (9);
		INSERT INTO q VALUES (1, 1), (6, 6)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, want string }{
		{"SELECT 'x', a, b FROM p WHERE b < 5 AND current_user = session_user FOR UPDATE", "x 2 3;"},
		{"SELECT a, 'x', b FROM p WHERE b < 5 AND current_user = session_user ORDER BY b FOR UPDATE", "2 x 3;"},
		{"SELECT 'x', a, b FROM q WHERE b < 9 AND current_user = session_user FOR UPDATE", "x 6 7;"},
		{"SELECT 'x', a, b FROM q WHERE b < 9 FOR UPDATE", "x 6 7;"},
		{"SELECT q.a, p.b, 'x' FROM p, (VALUES (1), (2)) q(a) WHERE p.a = q.a AND b < 5 AND current_user = session_user FOR UPDATE OF p", "2 3 x;"},
	} {
		update, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := update.ExecContext(ctx, "UPDATE p SET b = CASE a WHEN 1 THEN 9 ELSE 3 END; UPDATE q SET b = CASE a WHEN 1 THEN 9 ELSE 7 END"); err != nil {
			t.Fatal(err)
		}
		got := make(chan string, 1)
		go func() {
			rows, err := db.QueryContext(ctx, tc.query)
			if err != nil {
				got <- err.Error()
				return
			}
			defer rows.Close()
			out := ""
			for rows.Next() {
				var a, b, c string
				if err := rows.Scan(&a, &b, &c); err != nil {
					got <- err.Error()
					return
				}
				out += a + " " + b + " " + c + ";"
			}
			got <- out
		}()
		select {
		case r := <-got:
			t.Errorf("%s: did not wait for the rows: %s", tc.query, r)
			got <- r
		case <-time.After(time.Second):
		}
		if err := update.Commit(); err != nil {
			t.Fatal(err)
		}
		if r := <-got; r != tc.want {
			t.Errorf("%s: got %s, want %s", tc.query, r, tc.want)
		}
		if _, err := db.ExecContext(ctx, "UPDATE p SET b = a; UPDATE q SET b = a"); err != nil {
			t.Fatal(err)
		}
	}
}
