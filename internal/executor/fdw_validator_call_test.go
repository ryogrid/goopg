package executor

import (
	"strings"
	"testing"
)

// TestUserDefinedFDWValidator: a wrapper's plpgsql validator sees the merged
// options and the catalog they are for, at every place that stores options.
func TestUserDefinedFDWValidator(t *testing.T) {
	ctx, im := foreignFixture(t)
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE FUNCTION v(opts text[], cat oid) RETURNS bool LANGUAGE plpgsql AS $$
			DECLARE o text;
			BEGIN
				FOR o IN SELECT unnest(opts) LOOP
					IF o LIKE 'bad%' THEN RAISE EXCEPTION '% in % of %', o, cat, cardinality(opts) USING ERRCODE = 'HV00D'; END IF;
				END LOOP;
				IF cat = 1418 AND cardinality(opts) = 0 THEN RAISE EXCEPTION 'mapping without options'; END IF;
				RETURN false;
			END $$`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER w VALIDATOR v OPTIONS (ok '1', bad 'x')`, `HV00D: bad=x in 2328 of 2`},
		{"", `CREATE FOREIGN DATA WRAPPER w VALIDATOR v OPTIONS (ok '1')`, ``},
		{"", `ALTER FOREIGN DATA WRAPPER w OPTIONS (bad '{,}')`, `HV00D: bad={,} in 2328 of 2`},
		{"", `CREATE SERVER s FOREIGN DATA WRAPPER w OPTIONS (bad '')`, `HV00D: bad= in 1417 of 1`},
		{"", `CREATE SERVER s FOREIGN DATA WRAPPER w`, ``},
		{"", `ALTER SERVER s OPTIONS (bad '1')`, `HV00D: bad=1 in 1417 of 1`},
		{"", `CREATE USER MAPPING FOR alice SERVER s`, `P0001: mapping without options`},
		{"", `CREATE USER MAPPING FOR alice SERVER s OPTIONS (a '1')`, ``},
		{"", `ALTER USER MAPPING FOR alice SERVER s OPTIONS (DROP a)`, `P0001: mapping without options`},
		{"", `CREATE FOREIGN TABLE ft (a int OPTIONS (bad '1')) SERVER s`, `HV00D: bad=1 in 1249 of 1`},
		{"", `CREATE FOREIGN TABLE ft (a int) SERVER s OPTIONS (bad '1')`, `HV00D: bad=1 in 3118 of 1`},
		{"", `CREATE FOREIGN TABLE ft (a int) SERVER s`, ``},
		{"", `ALTER FOREIGN TABLE ft OPTIONS (bad '1')`, `HV00D: bad=1 in 3118 of 1`},
		{"", `ALTER FOREIGN TABLE ft ALTER a OPTIONS (bad '1')`, `HV00D: bad=1 in 1249 of 1`},

		// The new validator checks the options that are there already.
		{"", `CREATE FUNCTION none(text[], oid) RETURNS int LANGUAGE sql AS 'SELECT 1 / (1 - cardinality($1))'`, ``},
		{"", `ALTER FOREIGN DATA WRAPPER w VALIDATOR none OPTIONS (SET ok '2')`, `22012: division by zero`},
		{"", `ALTER FOREIGN DATA WRAPPER w VALIDATOR none`, ``},
	})
	// A NULL result is an error (OidFunctionCall2). A void one is NULL in
	// LANGUAGE sql, not in plpgsql.
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE FUNCTION vp(text[], oid) RETURNS void LANGUAGE plpgsql AS 'BEGIN END'`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER wp VALIDATOR vp`, ``},
		{"", `CREATE FUNCTION vs(text[], oid) RETURNS void LANGUAGE sql AS 'SELECT'`, ``},
		{"", `CREATE FUNCTION vn(text[], oid) RETURNS int LANGUAGE sql AS 'SELECT NULL::int'`, ``},
	})
	for _, name := range []string{"vs", "vn"} {
		err := runDDL(t, ctx, "CREATE FOREIGN DATA WRAPPER wn VALIDATOR "+name)
		if !execErrIs(err, "XX000") || !strings.HasSuffix(err.(*ExecError).Message, " returned NULL") {
			t.Errorf("validator %s: %v", name, err)
		}
	}
	if w, _ := im.LookupForeignDataWrapper("w"); w.Options[0] != "ok=1" {
		t.Errorf("options after failed ALTERs: %q", w.Options)
	}
}

// TestDropSchemaWithValidator: DROP SCHEMA CASCADE takes the wrappers whose
// functions are in the schema, and what depends on them, with it.
func TestDropSchemaWithValidator(t *testing.T) {
	ctx, im := foreignFixture(t)
	runForeignScript(t, ctx, []foreignStep{
		{"", `CREATE SCHEMA hs`, ``},
		{"", `CREATE FUNCTION hs.v(text[], oid) RETURNS int LANGUAGE sql AS 'SELECT 1'`, ``},
		{"", `CREATE FOREIGN DATA WRAPPER w VALIDATOR hs.v`, ``},
		{"", `CREATE SERVER s FOREIGN DATA WRAPPER w`, ``},
		{"", `CREATE FOREIGN TABLE ft (a int) SERVER s`, ``},
		{"", `CREATE FOREIGN TABLE hs.ft (a int) SERVER s`, ``},
		{"", `DROP SCHEMA hs CASCADE`, ``},
	})
	if _, ok := im.LookupForeignDataWrapper("w"); ok {
		t.Error("the wrapper is left")
	}
	if fts := im.ListForeignTables("s"); len(fts) != 0 {
		t.Errorf("foreign tables are left: %v", fts)
	}
}
