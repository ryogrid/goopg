package testport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/lib/pq"
)

// TestPort_ExclusionConcurrent has many sessions insert boxes that overlap at the
// same time. A check that only runs before the row is written lets several in,
// because none of them sees another's row yet.
func TestPort_ExclusionConcurrent(t *testing.T) {
	c := newCluster(t, "exclusion_concurrent")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	db, err := sql.Open("postgres", buildDSNForDB(t, c, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const sessions, rounds = 8, 60
	db.SetMaxOpenConns(sessions)
	if _, err := db.Exec(`CREATE TABLE x (r int, b box, CONSTRAINT x_excl EXCLUDE USING gist (b WITH &&))`); err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{"", " ON CONFLICT DO NOTHING", " ON CONFLICT ON CONSTRAINT x_excl DO NOTHING"} {
		if _, err := db.Exec(`DELETE FROM x`); err != nil {
			t.Fatal(err)
		}
		for r := range rounds {
			start := make(chan struct{})
			errs := make([]error, sessions)
			var wg sync.WaitGroup
			for s := range sessions {
				conn, err := db.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer conn.Close()
					<-start
					_, errs[s] = conn.ExecContext(context.Background(),
						fmt.Sprintf(`INSERT INTO x VALUES (%d, '(%d,0),(%d,1)')%s`, r, 10*r, 10*r+1+s%3, tail))
				}()
			}
			close(start)
			wg.Wait()
			for _, err := range errs {
				var pe *pq.Error
				// Sessions that wait for each other are a deadlock in
				// PostgreSQL too.
				if err != nil && (!errors.As(err, &pe) || pe.Code != "40P01" && (tail != "" || pe.Code != "23P01")) {
					t.Fatalf("round %d%s: %v", r, tail, err)
				}
			}
		}
		var over int
		if err := db.QueryRow(`SELECT count(*) FROM (SELECT r FROM x GROUP BY r HAVING count(*) > 1) s`).Scan(&over); err != nil {
			t.Fatal(err)
		}
		if over != 0 {
			t.Errorf("INSERT%s: %d of %d rounds stored overlapping boxes", tail, over, rounds)
		}
	}
}
