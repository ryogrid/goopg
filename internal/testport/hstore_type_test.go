package testport

import (
	"database/sql"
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
