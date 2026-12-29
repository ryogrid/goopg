package testport

import "testing"

// The rows of pg_proc and pg_constraint cannot be changed directly. That is an
// error, and not a command that changed nothing.
func TestPort_ChangeOfShownCatalogRows(t *testing.T) {
	c := userTypeCluster(t, "shown_catalog_rows")
	const refused = `" is not supported`
	userTypeSteps(t, c, [][2]string{
		{`create function f1(int) returns int language sql as 'select 1'; create table t (a int, constraint c1 check (a > 0))`, ""},
		{`update pg_proc set procost = 5 where proname = 'f1'`, `changing a row of "pg_proc` + refused},
		{`delete from pg_proc where proname = 'f1'`, `changing a row of "pg_proc` + refused},
		{`merge into pg_constraint c using (select 1) s on c.conname = 'c1' when matched then delete`, `changing a row of "pg_constraint` + refused},
		{`delete from pg_constraint where conname = 'c1' and contype = 'p'`, ""},
	})
	userTypeWant(t, c, "after", [][2]string{{`select f1(1), (select count(*) from pg_constraint where conname = 'c1')`, "1|1"}})
}
