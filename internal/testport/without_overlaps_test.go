package testport

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WithoutOverlaps: PRIMARY KEY / UNIQUE (…, period WITHOUT
// OVERLAPS) — a GiST-backed temporal key checked as an exclusion constraint
// (= on the leading columns, && on the period), its catalog rows, its
// refusals, ON CONFLICT against it, ALTER TABLE ADD with the rows already
// there, and its survival of a restart into pg_dump's output, which
// 002_pg_dump.pl checks. M0110-0001j; output is PG 18.3's.
func TestPort_WithoutOverlaps(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "withoutoverlaps")
	n.Start()

	n.SafePSQL("postgres", `create schema dump_test;
CREATE TABLE dump_test.test_table_tpk (col1 int4range, col2 tstzrange,
	CONSTRAINT test_table_tpk_pkey PRIMARY KEY (col1, col2 WITHOUT OVERLAPS));
CREATE TABLE dump_test.test_table_tuq (col1 int4range, col2 tstzrange,
	CONSTRAINT test_table_tuq_uq UNIQUE (col1, col2 WITHOUT OVERLAPS));
create table w(a int4range, b int4multirange, unique (a, b without overlaps));
insert into w values ('[1,2)', '{[1,5)}'), (null, '{[1,5)}'), ('[1,2)', null), ('[1,3)', '{[1,5)}')`)
	errs := []struct{ sql, want string }{
		{"insert into w values ('[1,2)', '{[3,4)}')", `conflicting key value violates exclusion constraint "w_a_b_key"`},
		{"insert into w values ('[1,2)', '{}')", `empty WITHOUT OVERLAPS value found in column "b" in relation "w"`},
		{"insert into w values (null, '{}')", `empty WITHOUT OVERLAPS value found in column "b" in relation "w"`},
		{"update w set a = '[1,2)' where a = '[1,3)'", `conflicting key value violates exclusion constraint "w_a_b_key"`},
		{"insert into dump_test.test_table_tpk values ('[1,2)', null)", `null value in column "col2"`},
		{"create table e1(a int, b tstzrange, primary key (a, b without overlaps))", `data type integer has no default operator class for access method "gist"`},
		{"create table e2(a box, b tstzrange, primary key (a, b without overlaps))", "could not identify an equality operator for type box"},
		{"create table e3(a int4range, b int, unique (a, b without overlaps))", `column "b" in WITHOUT OVERLAPS is not a range or multirange type`},
		{"create table e4(b int4range, unique (b without overlaps))", "constraint using WITHOUT OVERLAPS needs at least two columns"},
		{"insert into w values ('[1,2)', '{[2,3)}') on conflict (a, b) do nothing", "there is no unique or exclusion constraint matching the ON CONFLICT specification"},
		{"insert into w values ('[1,2)', '{[2,3)}') on conflict on constraint w_a_b_key do update set a = null", "ON CONFLICT DO UPDATE not supported with exclusion constraints"},
		{`create table w2(a int4range, b int4range); insert into w2 values ('[1,2)', '[2,6)'), ('[1,2)', '[1,3)');
alter table w2 add constraint w2k unique (a, b without overlaps)`, `could not create exclusion constraint "w2k"`},
	}
	for _, tc := range errs {
		if out, err := n.PSQL("postgres", tc.sql); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %q, %v; want %q", tc.sql, out, err, tc.want)
		}
	}
	if _, err := n.PSQL("postgres", "alter table w2 add constraint w2k unique (a, b without overlaps)"); err == nil ||
		!strings.Contains(err.Error(), "Key (a, b)=([1,2), [2,6)) conflicts with key (a, b)=([1,2), [1,3)).") {
		t.Errorf("ALTER TABLE ADD detail: %v", err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"insert into w values ('[1,2)', '{[2,3)}') on conflict do nothing; insert into w values ('[1,2)', '{[7,8)}') on conflict on constraint w_a_b_key do nothing; select count(*) from w", "5"},
		{"select pg_get_constraintdef(oid) from pg_constraint where conname = 'w_a_b_key'", "UNIQUE (a, b WITHOUT OVERLAPS)"},
		{"select contype, conperiod from pg_constraint where conname in ('test_table_tpk_pkey', 'w_a_b_key') order by conname", "p|t\nu|t"},
		{"select indisunique, indisprimary, indisexclusion, amname from pg_index i join pg_class c on c.oid = indexrelid join pg_am a on a.oid = c.relam where indrelid = 'dump_test.test_table_tpk'::regclass", "t|t|t|gist"},
		{"select pg_get_indexdef('w_a_b_key'::regclass)", "CREATE UNIQUE INDEX w_a_b_key ON public.w USING gist (a, b)"},
		{"create table w3 (like dump_test.test_table_tpk including all); select pg_get_constraintdef(oid) from pg_constraint where conrelid = 'w3'::regclass and contype = 'p'", "PRIMARY KEY (col1, col2 WITHOUT OVERLAPS)"},
	} {
		if got := n.SafePSQL("postgres", tc.sql); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.sql, got, tc.want)
		}
	}

	n.Restart()
	if out, err := n.PSQL("postgres", "insert into dump_test.test_table_tpk values ('[1,2)', '[2020-01-01,2021-01-01)'), ('[1,2)', '[2020-06-01,2022-01-01)')"); err == nil ||
		!strings.Contains(err.Error(), `conflicting key value violates exclusion constraint "test_table_tpk_pkey"`) {
		t.Errorf("after restart: %q, %v", out, err)
	}
	out, err := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_dump"), "--restrict-key=x", "-n", "dump_test",
		"-h", n.Host(), "-p", n.Port(), "-U", n.User(), "postgres").CombinedOutput()
	if err != nil {
		t.Fatalf("pg_dump: %v\n%s", err, out)
	}
	for _, want := range []string{
		"ALTER TABLE ONLY dump_test.test_table_tpk\n    ADD CONSTRAINT test_table_tpk_pkey PRIMARY KEY (col1, col2 WITHOUT OVERLAPS);",
		"ALTER TABLE ONLY dump_test.test_table_tuq\n    ADD CONSTRAINT test_table_tuq_uq UNIQUE (col1, col2 WITHOUT OVERLAPS);",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("pg_dump lacks %q", want)
		}
	}
}
