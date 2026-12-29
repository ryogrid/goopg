package testport

import (
	"database/sql"
	"strings"
	"testing"
)

// Types are registered by name, so a range type must not take the place of one
// with the same name in another schema.
func TestPort_RangeTypeOfTwoSchemas(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cluster test in short mode")
	}
	c := newCluster(t, "range_type_schemas")
	mustInitStart(t, c)
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{`create schema s2`, `create type r as range (subtype = int4)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := db.Exec(`create type s2.r as range (subtype = text, multirange_type_name = mm)`); err == nil || !strings.Contains(err.Error(), "same name in two schemas") {
		t.Fatalf("second range type: %v", err)
	}
	var got string
	if err := db.QueryRow(`select '[1,3)'::r`).Scan(&got); err != nil || got != "[1,3)" {
		t.Fatalf("%q, %v", got, err)
	}
}
