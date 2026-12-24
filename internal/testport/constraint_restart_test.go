package testport

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const constraintTables = `
create table rf(a int primary key, x int unique);
create table a1(a int, b int, c int references rf, constraint u1 unique (b, c) include (a), constraint k1 primary key (a) deferrable initially deferred);
create table a2(a int, b int);
alter table a2 add constraint u2 unique (b) include (a), add constraint k2 primary key (a) include (b) deferrable, add foreign key (b) references rf;
alter table a2 add column z int; alter table a2 drop column z; alter table a2 rename constraint k2 to k22;
create table a3(a int primary key deferrable, b int unique deferrable initially deferred);
alter table a3 drop constraint a3_pkey;
create table a4(a int, b int, exclude using btree (a with =) include (b) where (b is not null) deferrable initially deferred);
create table a5(a int, b int); alter table a5 add exclude using btree (a with =) include (b);
create table p(a int, b text, c int default 3) partition by list (a);
create table p1 partition of p (b primary key check (b <> 'x') no inherit, c references rf(x) on delete cascade deferrable) for values in (1);
create table p2 partition of p (constraint nn not null b, constraint ck check (c > 0) not enforced, unique nulls not distinct (c),
	foreign key (c) references rf, exclude using btree (b with =)) for values in (2);
create table i1(a int default 5, b varchar(5) default 'q', g int generated always as (a + 1) stored);
create table i2(a int default 7, g int generated always as (a + 2) stored) inherits (i1);
`

// TestConstraintsSurviveRestart: the constraints of tables, also in a database
// other than postgres, are the same after a restart and in what pg_dump writes.
func TestConstraintsSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	for _, db := range []string{"r", "again"} {
		n.SafePSQL("postgres", "create database "+db)
	}
	n.SafePSQL("r", constraintTables)
	dump := func(db string) string {
		t.Helper()
		out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x",
			"-h", n.Host(), "-p", n.Port(), "-U", n.User(), db).CombinedOutput()
		if err != nil {
			t.Fatalf("pg_dump: %v\n%s", err, out)
		}
		return string(out)
	}
	before := dump("r")
	for _, want := range []string{
		"CONSTRAINT k1 PRIMARY KEY (a) DEFERRABLE INITIALLY DEFERRED;",
		"CONSTRAINT k22 PRIMARY KEY (a) INCLUDE (b) DEFERRABLE;",
		"CONSTRAINT u1 UNIQUE (b, c) INCLUDE (a);",
		"CONSTRAINT a2_b_fkey FOREIGN KEY (b) REFERENCES public.rf(a);",
		"CONSTRAINT a4_a_b_excl EXCLUDE USING btree (a WITH =) INCLUDE (b) WHERE (",
		"CONSTRAINT a5_a_b_excl EXCLUDE USING btree (a WITH =) INCLUDE (b);",
		"CONSTRAINT p1_pkey PRIMARY KEY (b);",
		"CONSTRAINT p1_c_fkey FOREIGN KEY (c) REFERENCES public.rf(x) ON DELETE CASCADE DEFERRABLE;",
		"CONSTRAINT p2_c_key UNIQUE NULLS NOT DISTINCT (c);",
		"CONSTRAINT p2_c_fkey FOREIGN KEY (c) REFERENCES public.rf(a);",
	} {
		if !strings.Contains(before, want) {
			t.Errorf("the dump lacks %s", want)
		}
	}
	n.Stop(tapnode.StopFast)
	n.Start()
	if after := dump("r"); after != before {
		t.Errorf("after a restart:\n%s", scriptDiff(t, before, after))
	}
	n.Crash()
	n.Start()
	if after := dump("r"); after != before {
		t.Errorf("after a crash:\n%s", scriptDiff(t, before, after))
	}
	for sql, want := range map[string]string{
		"insert into p values (1, 'x')":                                "p1_b_check",
		"insert into p values (1, null)":                               `null value in column "b"`,
		"insert into p values (1, 'y', 9)":                             "p1_c_fkey",
		"insert into p values (2, 'y', 9)":                             "p2_c_fkey",
		"insert into p values (2, null, 1)":                            `null value in column "b"`,
		"insert into p values (2, 'a', null), (2, 'b', null)":          "p2_c_key",
		"insert into p values (2, 'a', null), (2, 'a', 1)":             "p2_b_excl",
		"begin; insert into a1 values (1), (1); select 'late'; commit": "k1",
	} {
		if out, err := n.PSQL("r", sql); err == nil || !strings.Contains(out+err.Error(), want) {
			t.Errorf("%s: %s %v, want an error with %s", sql, out, err, want)
		}
	}
	if got := n.SafePSQL("r", "insert into i2 default values; select * from i2"); !strings.Contains(got, "7|q|9") {
		t.Errorf("defaults of the child: %s", got)
	}
	n.SafePSQL("r", "delete from i2")
	n.SafePSQL("again", regexp.MustCompile(`(?m)^\\(un)?restrict.*$`).ReplaceAllString(before, ""))
	if again := dump("again"); again != before {
		t.Errorf("the dump of the restored dump:\n%s", scriptDiff(t, before, again))
	}
}

// TestDropTablespaceOfOtherDatabase: a table or an index in any database keeps
// its tablespace.
func TestDropTablespaceOfOtherDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.Start()
	n.PSQLCommands(n.ConnStr(), "set allow_in_place_tablespaces = on", "create tablespace t1 location ''", "create tablespace t2 location ''", "create database r")
	n.SafePSQL("r", "create table a(a int) tablespace t1; insert into a values (1); create index on a(a) tablespace t2")
	for _, ts := range []string{"t1", "t2"} {
		if out, err := n.PSQL("postgres", "drop tablespace "+ts); err == nil || !strings.Contains(out+err.Error(), "is not empty") {
			t.Errorf("drop tablespace %s: %s %v", ts, out, err)
		}
	}
	if got := n.SafePSQL("r", "select pg_indexes_size('a') > 0"); strings.TrimSpace(got) != "t" {
		t.Errorf("pg_indexes_size > 0: %s", got)
	}
	n.SafePSQL("r", "drop table a")
	n.SafePSQL("postgres", "drop tablespace t1; drop tablespace t2")
}
