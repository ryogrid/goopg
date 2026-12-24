package testport

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/testutil/cluster"
	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pg_xact is not truncated while a table can have an older transaction, and it is
// once no table of any database can: relfrozenxid, relminmxid and their minimum in
// pg_database are in the catalogs, over a crash too. A rolled back row came back
// when goopg kept them in memory.
func TestE2E_FrozenIDs(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	bin := tapnode.BinDir(repo)
	n := tapnode.NewGoopg(t, repo, "frozen")
	n.AppendConf("autovacuum = off")
	n.Start()
	n.SafePSQL("postgres", `create table lost (a int); insert into lost values (1);
begin; insert into lost values (2); rollback;
create table other (a int); insert into other values (1);
create table m (a int primary key, b int); insert into m values (1, 0), (2, 0);
begin; select from m where a = 1 for key share; savepoint s; update m set b = 1 where a = 1; release s; commit;
begin; select from m where a = 2 for key share; savepoint s; update m set b = 1 where a = 2; rollback to s; commit`)
	n.Stop(tapnode.StopFast)

	// Past the first segment of pg_xact.
	const next = 1_100_000
	if out, err := exec.Command(filepath.Join(bin, "pg_resetwal"), "-x", strconv.Itoa(next), "-D", n.DataDir()).CombinedOutput(); err != nil {
		t.Fatalf("pg_resetwal: %v\n%s", err, out)
	}
	n.Start()
	firstSegment := func() bool {
		_, err := os.Stat(filepath.Join(n.DataDir(), "pg_xact", "0000"))
		return err == nil
	}
	rows := func(n *tapnode.Node, when string) {
		t.Helper()
		if got := n.SafePSQL("postgres", "select a from lost"); got != "1" {
			t.Errorf("%s: lost has the rows %q, want 1", when, got)
		}
		if got := n.SafePSQL("postgres", "select a || ':' || b from m order by a"); got != "1:1\n2:0" {
			t.Errorf("%s: m has the rows %q", when, got)
		}
	}
	ids := func(n *tapnode.Node, what string) (xid, multi int) {
		t.Helper()
		if _, err := fmt.Sscanf(n.SafePSQL("postgres", what), "%d|%d", &xid, &multi); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return xid, multi
	}
	class := func(name string) string {
		return "select relfrozenxid, relminmxid from pg_class where relname = '" + name + "'"
	}
	const database = "select datfrozenxid, datminmxid from pg_database where datname = 'postgres'"
	rows(n, "before")
	n.SafePSQL("postgres", "vacuum freeze other; vacuum freeze m")
	n.SafePSQL("postgres", "checkpoint")
	lost, _ := ids(n, class("lost"))
	other, _ := ids(n, class("other"))
	_, multi := ids(n, class("m"))
	if lost >= next || other < next || multi < 3 {
		t.Errorf("relfrozenxid of lost %d and other %d, relminmxid of m %d", lost, other, multi)
	}
	if xid, _ := ids(n, database); xid > lost {
		t.Errorf("datfrozenxid %d, but lost has %d", xid, lost)
	}
	n.Stop(tapnode.StopImmediate)
	n.Start()
	rows(n, "after a crash")
	if !firstSegment() {
		t.Error("pg_xact was truncated")
	}
	if xid, _ := ids(n, class("other")); xid != other {
		t.Errorf("relfrozenxid of other is %d after a crash, was %d", xid, other)
	}

	// Autovacuum takes every database, template0 too.
	n.AppendConf("autovacuum = on\nautovacuum_naptime = 1\nautovacuum_freeze_max_age = 100000\nvacuum_freeze_min_age = 0")
	n.Restart()
	const oldest = "select min(datfrozenxid::text::bigint), min(datminmxid::text::bigint) from pg_database"
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		xid, m := ids(n, oldest)
		if xid >= next && m >= multi {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("oldest datfrozenxid %d and datminmxid %d", xid, m)
		}
	}
	n.SafePSQL("postgres", "checkpoint")
	n.SafePSQL("postgres", "checkpoint")
	if firstSegment() {
		t.Error("pg_xact was not truncated")
	}
	rows(n, "after the truncation")
	n.Stop(tapnode.StopImmediate)
	n.Start()
	rows(n, "after the truncation and a crash")
	xid, multi := ids(n, oldest)
	n.Stop(tapnode.StopFast)

	out, err := exec.Command(filepath.Join(bin, "pg_controldata"), n.DataDir()).CombinedOutput()
	if err != nil {
		t.Fatalf("pg_controldata: %v\n%s", err, out)
	}
	for field, want := range map[string]int{"oldestXID": xid, "oldestMultiXid": multi} {
		m := regexp.MustCompile(`checkpoint's ` + field + `: +(\d+)`).FindSubmatch(out)
		if m == nil || string(m[1]) != strconv.Itoa(want) {
			t.Errorf("pg_controldata has %s %s, want %d", field, m, want)
		}
	}
	pg := tapnode.ColdStartPG(t, n, "pg")
	defer pg.Stop(tapnode.StopFast)
	rows(pg, "PostgreSQL")
	if x, m := ids(pg, oldest); x != xid || m != multi {
		t.Errorf("PostgreSQL reads datfrozenxid %d and datminmxid %d, want %d and %d", x, m, xid, multi)
	}
	pg.SafePSQL("postgres", "vacuum freeze")
	rows(pg, "PostgreSQL after VACUUM")
}

// A directory of an older goopg, whose datfrozenxid left out the tables that were
// never vacuumed: the first start puts it back before pg_xact is truncated.
func TestPort_FrozenIDsOfOlderDirectory(t *testing.T) {
	c := newCluster(t, "frozen_old")
	if err := c.Init(); err != nil {
		t.Fatal(err)
	}
	if err := c.AppendPostgresqlConf("autovacuum = off"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	datfrozenxid := func() string {
		t.Helper()
		rows, err := c.Query(context.Background(), "select datfrozenxid::text from pg_database where datname = 'postgres'")
		if err != nil {
			t.Fatal(err)
		}
		return rows[0][0]
	}
	before := datfrozenxid()
	if err := c.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	// Its row begins with the oid 5 and the name.
	name := filepath.Join(c.DataDir(), "global", "1262")
	heap, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	row := bytes.Index(heap, append([]byte{5, 0, 0, 0}, "postgres"...))
	if row < 0 {
		t.Fatal("no row of the database postgres")
	}
	binary.LittleEndian.PutUint32(heap[row+84:], 700)
	blk := row / storage.BlockSize
	page := heap[blk*storage.BlockSize:][:storage.BlockSize]
	copy(page, storage.PageSetChecksumCopy(page, storage.BlockNumber(blk)))
	if err := os.WriteFile(name, heap, 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(c.DataDir(), "goopg_features")
	features, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, bytes.Replace(features, []byte("frozen-ids\n"), nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if got := datfrozenxid(); got != before {
		t.Errorf("datfrozenxid %s, want %s", got, before)
	}
	if err := c.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if features, err = os.ReadFile(marker); err != nil || !bytes.Contains(features, []byte("frozen-ids\n")) {
		t.Errorf("the features are %q, %v", features, err)
	}
}
