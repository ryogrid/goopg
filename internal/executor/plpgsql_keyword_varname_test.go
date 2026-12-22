package executor

import "testing"

// TestPlpgsqlKeywordNamedVariable runs pgbench 001's retry-script shape: a
// variable named `exists` next to the EXISTS sublink. A word followed by '('
// is a function call or keyword construct, never a ColumnRef, so it is not
// replaced by a same-named variable (EXISTS (...), count(*), lower(...)),
// while the bare references still read the variable. M0095-0004i8.
func TestPlpgsqlKeywordNamedVariable(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	defer cleanup()

	if err := runDDL(t, ctx, `CREATE TABLE kv_t (a int)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE FUNCTION kv_f() RETURNS text LANGUAGE plpgsql AS $$
declare
  exists boolean;
  count int := 7;
  n int;
  lower text := 'AbC';
  r text := '';
begin
  select exists (select * from kv_t) into strict exists;
  if not exists then
    r := r || 'empty;';
  end if;
  insert into kv_t values (1);
  select exists (select * from kv_t) into strict exists;
  if exists then
    r := r || 'nonempty;';
  end if;
  exists := not exists;
  select count(*) into n from kv_t;
  select count + n, lower(lower) into n, lower;
  return r || exists || ';' || n || ';' || lower;
end;
$$`); err != nil {
		t.Fatalf("create function: %v", err)
	}
	if got := runQuery(t, ctx, `SELECT kv_f()`)[0][0].Format(); got != "empty;nonempty;false;8;abc" {
		t.Errorf("kv_f() = %q, want %q", got, "empty;nonempty;false;8;abc")
	}

	// plpgsql.sql unreserved_test: PL/pgSQL unreserved keywords as variables,
	// including one that starts an SQL statement (COMMENT ON ...).
	for _, c := range []struct{ body, want string }{
		{"declare return int := 42; begin return := return + 1; return return; end", "43"},
		{"declare comment int := 21; begin comment := comment * 2; comment on function kv_u() is 'x'; return comment; end", "42"},
	} {
		if err := runDDL(t, ctx, "CREATE OR REPLACE FUNCTION kv_u() RETURNS int LANGUAGE plpgsql AS $$"+c.body+"$$"); err != nil {
			t.Fatalf("create kv_u: %v", err)
		}
		if got := runQuery(t, ctx, `SELECT kv_u()`)[0][0].Format(); got != c.want {
			t.Errorf("%s: kv_u() = %q, want %q", c.body, got, c.want)
		}
	}
}
