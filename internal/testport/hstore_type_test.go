package testport

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The type of the extension hstore can be named with its schema, and it is a member of
// the extension.
func TestPort_HstoreType(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	c := newCluster(t, "hstore_type")
	mustInitStart(t, c)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{
		`create extension hstore`,
		`create table h (a public.hstore)`,
		`insert into h values ('b=>2, a=>1')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var got string
	if err := db.QueryRow(`select a from h`).Scan(&got); err != nil || got != `"a"=>"1", "b"=>"2"` {
		t.Errorf("value %q, %v", got, err)
	}
	for _, tc := range []struct{ q, want string }{
		{`drop type hstore`, "cannot drop type hstore because extension hstore requires it"},
		{`drop extension hstore`, "cannot drop extension hstore because other objects depend on it"},
	} {
		if _, err := db.Exec(tc.q); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", tc.q, err, tc.want)
		}
	}
	if _, err := db.Exec(`drop extension hstore cascade`); err != nil {
		t.Fatal(err)
	}
	var columns int
	if err := db.QueryRow(`select count(*) from pg_attribute where attrelid = 'h'::regclass and attnum > 0 and not attisdropped`).Scan(&columns); err != nil || columns != 0 {
		t.Errorf("%d columns after DROP EXTENSION … CASCADE, %v", columns, err)
	}
	if _, err := db.Exec(`create table h2 (a public.hstore)`); err == nil {
		t.Error("the type is still there")
	}
}

// With hstore in the option "extensions", postgres_fdw ships its operators, with the constants
// as hstore_out prints them. The expected texts are from PostgreSQL 18.3.
func TestPort_HstorePostgresFdw(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	c := newCluster(t, "hstore_fdw")
	mustInitStart(t, c)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var port string
	if err := db.QueryRow(`show port`).Scan(&port); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`create extension hstore`,
		`create extension postgres_fdw`,
		`create table r (id int, h hstore)`,
		`insert into r values (1, 'a=>1, b=>2'), (2, 'a=>5')`,
		fmt.Sprintf(`create server lo foreign data wrapper postgres_fdw options (host '127.0.0.1', port '%s', dbname 'postgres', extensions 'hstore')`, port),
		`create user mapping for current_user server lo options (user 'postgres')`,
		`create foreign table f (id int, h hstore) server lo options (table_name 'r')`,
		`update f set h['z'] = 'q' where id = 2`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct{ cond, remote string }{
		{`h @> 'a=>5'`, `Remote SQL: SELECT id FROM public.r WHERE ((h OPERATOR(public.@>) '"a"=>"5"'))`},
		{`h = 'z=>q,  a=>5'::hstore`, `Remote SQL: SELECT id FROM public.r WHERE ((h OPERATOR(public.=) '"a"=>"5", "z"=>"q"'))`},
		{`h['a'] = '5'`, `Remote SQL: SELECT id, h FROM public.r`}, // the collation is not that of a column
	} {
		rows, err := db.Query(`explain (verbose, costs off) select id from f where ` + tc.cond)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, strings.TrimSpace(line))
		}
		rows.Close()
		if !slices.Contains(plan, tc.remote) {
			t.Errorf("%s: plan %q, want %s", tc.cond, plan, tc.remote)
		}
		var id int
		if err := db.QueryRow(`select id from f where ` + tc.cond).Scan(&id); err != nil || id != 2 {
			t.Errorf("%s: row %d, %v", tc.cond, id, err)
		}
	}
}
