package autovacuum

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// TestLauncherStartStop verifies the launcher runs and stops cleanly.
func TestLauncherStartStop(t *testing.T) {
	cat := catalog.NewInMemory()
	l := NewLauncher(nil, nil, cat)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := l.Run(ctx)
	if err != nil && err != context.Canceled && err != context.DeadlineExceeded {
		t.Fatalf("Run: %v", err)
	}
}

func databases(t *testing.T, names ...string) (*catalog.InMemory, []uint32) {
	t.Helper()
	cat := catalog.NewInMemory()
	oids := []uint32{5}
	for _, n := range names {
		oid, err := cat.CreateDatabase(n, 10)
		if err != nil {
			t.Fatal(err)
		}
		oids = append(oids, oid)
	}
	for _, oid := range oids {
		executor.FlushSessionStats(1, oid)
	}
	return cat, oids
}

func order(l *Launcher) (oids []uint32) {
	for _, t := range l.list {
		oids = append(oids, t.oid)
	}
	return oids
}

// Every database that somebody has used gets its turn within
// autovacuum_naptime, also through a catalog that wraps another.
func TestDatabasesTakeTurns(t *testing.T) {
	cat, oids := databases(t, "av1", "av2")
	unused, err := cat.CreateDatabase("av_unused", 10)
	if err != nil {
		t.Fatal(err)
	}
	reg := misc.BuildDefaultRegistry()
	l := NewLauncher(nil, nil, catalog.WithSearchPath(cat, func() []string { return []string{"public"} }))
	l.GUCs = reg
	l.rebuild(0)
	if want := []uint32{oids[2], oids[1], oids[0]}; !slices.Equal(order(l), want) {
		t.Fatalf("list %v, want %v (not %d)", order(l), want, unused)
	}
	step := l.list[1].next.Sub(l.list[2].next)
	if step != 20*time.Second {
		t.Errorf("%v between two databases, want a third of a minute", step)
	}
	if s := l.sleepTime(); s < 19*time.Second || s > 20*time.Second {
		t.Errorf("sleeps for %v", s)
	}

	// It is the turn of the last one, and then of the one before it.
	var got []uint32
	for range 4 {
		last := &l.list[len(l.list)-1]
		last.next = time.Now().Add(-time.Second)
		want := last.oid
		l.tick(context.Background())
		l.wg.Wait()
		if l.list[0].oid != want {
			t.Errorf("%d is not at the head of %v", want, order(l))
		}
		got = append(got, l.list[0].oid)
	}
	if want := []uint32{oids[0], oids[1], oids[2], oids[0]}; !slices.Equal(got, want) {
		t.Errorf("workers in %v, want %v", got, want)
	}

	// A dropped database leaves the list.
	if err := cat.DropDatabase("av1"); err != nil {
		t.Fatal(err)
	}
	l.rebuild(0)
	if slices.Contains(order(l), oids[1]) {
		t.Errorf("%v still has %d", order(l), oids[1])
	}
}

// With autovacuum off no database gets a worker.
func TestAutovacuumOff(t *testing.T) {
	cat, _ := databases(t, "av3")
	reg := misc.BuildDefaultRegistry()
	l := NewLauncher(nil, nil, cat)
	l.GUCs = reg
	l.rebuild(0)
	if _, ok := l.choose(time.Now().Add(time.Hour)); !ok {
		t.Error("nothing to do with autovacuum on")
	}
	for _, name := range []string{"autovacuum", "track_counts"} {
		if err := reg.Set(name, "off", misc.SourceConfigFile); err != nil {
			t.Fatal(err)
		}
		if db, ok := l.choose(time.Now().Add(time.Hour)); ok {
			t.Errorf("%s off: %v", name, db)
		}
		if err := reg.Set(name, "on", misc.SourceConfigFile); err != nil {
			t.Fatal(err)
		}
	}
}

// Two workers do not take the same table; the cost limit is shared by those that
// work with the general settings.
func TestWorkersClaimTables(t *testing.T) {
	l := NewLauncher(nil, nil, catalog.NewInMemory())
	a, b, c := &worker{db: 5, balance: true}, &worker{db: 5, balance: true}, &worker{db: 6, balance: true}
	l.workers = map[*worker]bool{a: true, b: true, c: true}
	release, ok := l.claim(a, 100, false)
	if !ok {
		t.Fatal("a free table")
	}
	if _, ok := l.claim(b, 100, false); ok {
		t.Error("a table that another worker has")
	}
	if _, ok := l.claim(c, 100, false); !ok {
		t.Error("the table with this OID in another database")
	}
	release()
	if _, ok := l.claim(b, 100, false); !ok {
		t.Error("a table that was released")
	}
	if _, ok := l.claim(a, 1262, true); !ok {
		t.Fatal("a shared table")
	}
	if _, ok := l.claim(c, 1262, true); ok {
		t.Error("a shared table that a worker of another database has")
	}
	b.balance = false
	if n := l.sharing(); n != 2 {
		t.Errorf("%d workers share the limit", n)
	}
}
