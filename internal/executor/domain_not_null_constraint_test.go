package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// TestDomainNotNullConstraint pins M0110-0001e: PG 17+ records a domain's
// NOT NULL as a pg_constraint row (contype 'n', domainAddNotNullConstraint)
// named by `CONSTRAINT name NOT NULL` — which goopg's grammar rejected — or
// generated as `<domain>_not_null`. ALTER DOMAIN SET / DROP NOT NULL add and
// remove it, DROP CONSTRAINT and RENAME CONSTRAINT act on it, and COMMENT ON
// CONSTRAINT … ON DOMAIN finds it (002_pg_dump comments on `nn`).
func TestDomainNotNullConstraint(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	mustDDL := func(sql string) {
		t.Helper()
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	dom := func(name string) *catalog.Domain {
		t.Helper()
		d, ok := im.LookupDomain(name, ctx.CurrentDatabaseOid)
		if !ok {
			t.Fatalf("domain %s not found", name)
		}
		return d
	}
	mustDDL(`CREATE DOMAIN dnn AS text DEFAULT '10014' CONSTRAINT nn NOT NULL CHECK (VALUE <> '')`)
	if d := dom("dnn"); !d.NotNull || d.NotNullName != "nn" || d.NotNullOID == 0 {
		t.Fatalf("named NOT NULL: %+v", *d)
	}
	mustDDL(`COMMENT ON CONSTRAINT nn ON DOMAIN dnn IS 'not null'`)
	mustDDL(`CREATE DOMAIN dplain AS int NOT NULL`)
	if d := dom("dplain"); d.NotNullName != "dplain_not_null" || d.NotNullOID == 0 {
		t.Fatalf("generated name: got %q (oid %d)", d.NotNullName, d.NotNullOID)
	}
	mustDDL(`ALTER DOMAIN dplain RENAME CONSTRAINT dplain_not_null TO pnn`)
	if d := dom("dplain"); d.NotNullName != "pnn" {
		t.Fatalf("RENAME CONSTRAINT: got %q", d.NotNullName)
	}
	mustDDL(`ALTER DOMAIN dplain DROP CONSTRAINT pnn`)
	if d := dom("dplain"); d.NotNull || d.NotNullOID != 0 {
		t.Fatalf("DROP CONSTRAINT of the not-null: %+v", *d)
	}
	mustDDL(`CREATE DOMAIN dlater AS int`)
	mustDDL(`ALTER DOMAIN dlater SET NOT NULL`)
	if d := dom("dlater"); d.NotNullName != "dlater_not_null" || d.NotNullOID == 0 {
		t.Fatalf("SET NOT NULL: %+v", *d)
	}
	mustDDL(`ALTER DOMAIN dlater DROP NOT NULL`)
	if d := dom("dlater"); d.NotNull || d.NotNullOID != 0 || d.NotNullName != "" {
		t.Fatalf("DROP NOT NULL: %+v", *d)
	}
	// DefineDomain's NULL-ness clause checks (typecmds.c CONSTR_NOTNULL /
	// CONSTR_NULL), positioned at the offending clause.
	for _, c := range []struct{ sql, code string }{
		{`CREATE DOMAIN dbad1 AS int CONSTRAINT nn1 NOT NULL CONSTRAINT nn2 NOT NULL`, "42P17"},
		{`CREATE DOMAIN dbad2 AS int NOT NULL NULL`, "42601"},
		{`CREATE DOMAIN dbad3 AS int NULL NOT NULL`, "42601"},
	} {
		err := runDDL(t, ctx, c.sql)
		if ee, ok := err.(*ExecError); !ok || ee.Code != c.code || ee.Pos == 0 {
			t.Fatalf("%s: got %v, want %s with a position", c.sql, err, c.code)
		}
	}
}

// TestDomainCollate pins M0110-0001e1: CREATE DOMAIN … COLLATE c records c as
// the domain's typcollation (DefineDomain domaincoll; both parsers dropped the
// clause), a qualified pg_catalog name resolves, an uncollatable base is
// 42804 and an unknown collation 42704 — neither leaves a domain behind.
func TestDomainCollate(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	for _, c := range []struct {
		sql, name string
		want      uint32
	}{
		{`CREATE DOMAIN dc AS text COLLATE "C" NOT NULL`, "dc", 950},
		{`CREATE DOMAIN dp AS varchar(10) COLLATE pg_catalog."POSIX"`, "dp", 951},
		{`CREATE DOMAIN dn AS text`, "dn", 0},
	} {
		if err := runDDL(t, ctx, c.sql); err != nil {
			t.Fatalf("%s: %v", c.sql, err)
		}
		d, ok := im.LookupDomain(c.name, ctx.CurrentDatabaseOid)
		if !ok || d.Collation != c.want {
			t.Fatalf("%s: collation = %v, want %d", c.sql, d, c.want)
		}
	}
	for _, c := range []struct{ sql, name, code string }{
		{`CREATE DOMAIN dbad AS int COLLATE "C"`, "dbad", "42804"},
		{`CREATE DOMAIN dbad2 AS text COLLATE nosuch`, "dbad2", "42704"},
	} {
		err := runDDL(t, ctx, c.sql)
		if ee, ok := err.(*ExecError); !ok || ee.Code != c.code {
			t.Fatalf("%s: got %v, want %s", c.sql, err, c.code)
		}
		if _, ok := im.LookupDomain(c.name, ctx.CurrentDatabaseOid); ok {
			t.Fatalf("%s left domain %s registered", c.sql, c.name)
		}
	}
}

// TestDomainSchemaAndColumnCollation pins M0110-0001e2: a schema-qualified
// CREATE DOMAIN renders its schema as typnamespace (domain and array rows) and
// as connamespace of its constraint rows — it was hard-coded public — and an
// unknown schema is 3F000 instead of a silent fallback to public. It also pins
// the e1 follow-up: a column of a COLLATE domain takes the domain's collation
// as its index-key collation (and attcollation), so pg_dump does not add
// `COLLATE pg_catalog."default"` to the column.
func TestDomainSchemaAndColumnCollation(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	for _, sql := range []string{
		`CREATE SCHEMA dts`,
		`CREATE DOMAIN dts.dzip AS text COLLATE "C" CONSTRAINT nn NOT NULL CHECK (VALUE <> '')`,
		`CREATE TABLE dts.tz (a dts.dzip)`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	nsOID := ctx.Catalog.SchemaOID("dts", catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	d, ok := im.LookupDomain("dzip", ctx.CurrentDatabaseOid)
	if !ok || nsOID == 0 {
		t.Fatalf("domain or schema missing (ns %d)", nsOID)
	}
	if got := buildUserPGTypeRowForDomain(d)[2].Int; uint32(got) != nsOID {
		t.Fatalf("domain typnamespace = %d, want %d", got, nsOID)
	}
	if got := buildUserPGTypeRowForDomainArray(d)[2].Int; uint32(got) != nsOID {
		t.Fatalf("array typnamespace = %d, want %d", got, nsOID)
	}
	if got := buildPGConstraintRowForDomainNotNull(d)[2].Int; uint32(got) != nsOID {
		t.Fatalf("not-null connamespace = %d, want %d", got, nsOID)
	}
	tbl, ok := ctx.Catalog.LookupTable(parser.ObjectName{Schema: "dts", Name: "tz"})
	if !ok {
		t.Fatal("table dts.tz missing")
	}
	if got := IndexKeyColumnCollationOID(ctx.Catalog, tbl, "a"); got != 950 {
		t.Fatalf("column collation of a COLLATE \"C\" domain = %d, want 950", got)
	}
	err := runDDL(t, ctx, `CREATE DOMAIN nosuch.dx AS int`)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "3F000" {
		t.Fatalf("unknown schema: got %v, want 3F000", err)
	}
}

// TestDomainPerSchemaRegistry pins M0110-0001e2a: the domain registry is
// keyed per schema (pg_type's unique (typname, typnamespace)), so two schemas
// each hold a domain `d`; a duplicate inside one schema is still 42710; a
// schema-qualified ALTER / DROP acts on that schema's domain only; and a
// column of the domain the bare name would not resolve to is refused rather
// than silently bound to the other one (until M0110-0001e2b).
func TestDomainPerSchemaRegistry(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	im := ctx.Catalog.(*catalog.InMemory)
	for _, sql := range []string{
		`CREATE SCHEMA sa`, `CREATE SCHEMA sb`,
		`CREATE DOMAIN sa.d AS int`,
		`CREATE DOMAIN sb.d AS text`,
		`ALTER DOMAIN sb.d SET NOT NULL`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	a, okA := im.LookupDomain("sa.d", ctx.CurrentDatabaseOid)
	b, okB := im.LookupDomain("sb.d", ctx.CurrentDatabaseOid)
	if !okA || !okB || a == b {
		t.Fatalf("per-schema lookup: sa.d=%v sb.d=%v", a, b)
	}
	if a.NotNull || !b.NotNull {
		t.Fatalf("ALTER DOMAIN sb.d SET NOT NULL hit the wrong domain: sa.d NotNull=%v sb.d NotNull=%v", a.NotNull, b.NotNull)
	}
	err := runDDL(t, ctx, `CREATE DOMAIN sb.d AS int`)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42710" {
		t.Fatalf("duplicate in one schema: got %v, want 42710", err)
	}
	// M0110-0001e2b: a column of the non-preferred sb.d records `sb.d` and
	// binds that domain; its dependency is on sb.d only.
	for _, sql := range []string{`CREATE TABLE tsb (x sb.d)`, `CREATE TABLE tsa (y sa.d)`} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	tsb, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "tsb"})
	if tsb == nil || tsb.Columns[0].DeclaredTypeName != "sb.d" || tsb.Columns[0].Type.Name != "text" {
		t.Fatalf("tsb.x = %+v, want DeclaredTypeName sb.d over text", tsb.Columns[0])
	}
	err = runDDL(t, ctx, `DROP DOMAIN sb.d`)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "2BP01" || !strings.Contains(ee.Detail, "tsb") || strings.Contains(ee.Detail, "tsa") {
		t.Fatalf("DROP DOMAIN sb.d with a dependent column: got %v, want 2BP01 naming tsb only", err)
	}
	if err := runDDL(t, ctx, `DROP DOMAIN sb.d CASCADE`); err != nil {
		t.Fatalf("DROP DOMAIN sb.d CASCADE: %v", err)
	}
	if tsa, _ := ctx.Catalog.LookupTable(parser.ObjectName{Name: "tsa"}); tsa == nil || len(tsa.Columns) == 0 || tsa.Columns[0].Dropped {
		t.Fatal("DROP DOMAIN sb.d CASCADE dropped the column of sa.d")
	}
	if _, ok := im.LookupDomain("sa.d", ctx.CurrentDatabaseOid); !ok {
		t.Fatal("DROP DOMAIN sb.d removed sa.d")
	}
	if _, ok := im.LookupDomain("sb.d", ctx.CurrentDatabaseOid); ok {
		t.Fatal("sb.d survived its DROP")
	}
}

// TestDomainBareNameFollowsSearchPath pins M0110-0001e2c: a bare column type
// resolves along search_path (TypenameGetTypid): a domain only in a schema
// off the path is 42704 at the type's position, the first schema on the path
// that holds the name wins, and a qualified name that is not a domain in its
// schema does not fall through to another schema's domain.
func TestDomainBareNameFollowsSearchPath(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	searchPath := `"$user", public`
	ctx.GetSetting = func(name string) (string, bool) {
		if name == "search_path" {
			return searchPath, true
		}
		return "", false
	}
	for _, sql := range []string{
		`CREATE SCHEMA sp1`, `CREATE SCHEMA sp2`,
		`CREATE DOMAIN sp1.dd AS int`,
		`CREATE DOMAIN sp2.dd AS text`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	err := runDDL(t, ctx, `CREATE TABLE toff (x dd)`)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42704" || ee.Pos == 0 {
		t.Fatalf("domain off search_path: got %v, want 42704 with a position", err)
	}
	searchPath = "sp2, sp1, public"
	if err := runDDL(t, ctx, `CREATE TABLE ton (x dd)`); err != nil {
		t.Fatalf("domain on search_path: %v", err)
	}
	ton, _ := ctx.Catalog.LookupTable(parser.ObjectName{Schema: "sp2", Name: "ton"}) // created in the first schema on the path
	if ton == nil || ton.Columns[0].DeclaredTypeName != "sp2.dd" || ton.Columns[0].Type.Name != "text" {
		t.Fatalf("ton.x = %+v, want sp2.dd over text (first on the path)", ton.Columns[0])
	}
	if err := runDDL(t, ctx, `CREATE TABLE tint (x int)`); err != nil {
		t.Fatalf("built-in type: %v", err)
	}
	err = runDDL(t, ctx, `CREATE TABLE tq (x public.dd)`)
	if ee, ok := err.(*ExecError); !ok || ee.Code != "42704" {
		t.Fatalf("qualified name that is no domain there: got %v, want 42704", err)
	}
}

// TestDomainBareNameInCastsAndRoutines: a bare type name in a cast, in CREATE
// DOMAIN ... AS and in a function's argument or result type finds a domain
// only along search_path (TypenameGetTypid); one only off the path is 42704,
// as PG 18.3 reports `(-1)::d`, `CREATE DOMAIN d2 AS d`, `CREATE FUNCTION
// f(x d)` and `RETURNS d`. M0110-0001e2d.
func TestDomainBareNameInCastsAndRoutines(t *testing.T) {
	ctx, cleanup := newFSMFixture(t)
	defer cleanup()
	searchPath := `"$user", public`
	ctx.GetSetting = func(name string) (string, bool) {
		if name == "search_path" {
			return searchPath, true
		}
		return "", false
	}
	for _, sql := range []string{
		`CREATE SCHEMA ca`,
		`CREATE DOMAIN ca.cd AS int CHECK (VALUE > 0)`,
		`CREATE DOMAIN pubd AS text`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	want42704 := func(sql string, wantPos bool) {
		t.Helper()
		err := runDDL(t, ctx, sql)
		ee, ok := err.(*ExecError)
		if !ok || ee.Code != "42704" || (ee.Pos != 0) != wantPos {
			t.Fatalf("%s: got %v, want 42704 (position %v)", sql, err, wantPos)
		}
	}
	want42704(`CREATE DOMAIN cd2 AS cd`, true)
	want42704(`CREATE FUNCTION fcd(x cd) RETURNS int LANGUAGE sql AS 'select 1'`, true)
	want42704(`CREATE FUNCTION fcd() RETURNS cd LANGUAGE sql AS 'select 1'`, false)
	want42704(`CREATE PROCEDURE pcd(x cd) LANGUAGE sql AS 'select 1'`, true)
	for _, sql := range []string{
		`CREATE DOMAIN cd3 AS ca.cd`,
		`CREATE FUNCTION fq(x ca.cd) RETURNS ca.cd LANGUAGE sql AS 'select x'`,
		`CREATE FUNCTION fp(x pubd) RETURNS pubd LANGUAGE sql AS 'select x'`,
	} {
		if err := runDDL(t, ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}

	// The analyzer's cast check reads the path from the session layer.
	im := ctx.Catalog.(*catalog.InMemory)
	session := catalog.WithSearchPath(im, func() []string { return searchPathSchemas(ctx) })
	if parsefunc.TypeNameError(session, parser.ObjectName{Name: "cd"}) == nil || parsefunc.TypeNameError(session, parser.ObjectName{Name: "cd[]"}) == nil {
		t.Fatalf("cast to a domain off search_path must not resolve")
	}
	for _, n := range [][2]string{{"ca", "cd"}, {"", "pubd"}, {"", "int4"}} {
		if parsefunc.TypeNameError(session, parser.ObjectName{Schema: n[0], Name: n[1]}) != nil {
			t.Fatalf("cast to %v must resolve", n)
		}
	}
	searchPath = "ca, public"
	if parsefunc.TypeNameError(session, parser.ObjectName{Name: "cd"}) != nil {
		t.Fatalf("cast to a domain on search_path must resolve")
	}
	if err := runDDL(t, ctx, `CREATE DOMAIN cd4 AS cd`); err != nil {
		t.Fatalf("domain base on search_path: %v", err)
	}
	if err := runDDL(t, ctx, `CREATE FUNCTION fon(x cd) RETURNS cd LANGUAGE sql AS 'select x'`); err != nil {
		t.Fatalf("routine types on search_path: %v", err)
	}
	// Without a session layer the check is skipped.
	searchPath = `"$user", public`
	if parsefunc.TypeNameError(im, parser.ObjectName{Name: "cd"}) != nil {
		t.Fatalf("session-less check must not refuse a domain")
	}
}
