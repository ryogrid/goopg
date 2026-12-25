package testport

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/testutil/cluster"
)

func openSessions(t *testing.T, c *cluster.Cluster) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", c.DSN())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxIdleConns(0) // a closed connection ends its session
	t.Cleanup(func() { db.Close() })
	return db
}

// Objects made in pg_temp belong to the session, are found by the name with the
// schema only (types also without), and end with it. They used to be system
// functions for everybody after a restart. The expected values are those of
// PostgreSQL 18.3 except where a comment says otherwise.
func TestPort_TemporarySchemaObjects(t *testing.T) {
	c := newRewriteCluster(t, "temp-schema-objects")
	db := openSessions(t, c)
	const make = `CREATE FUNCTION pg_temp.f(int) RETURNS text LANGUAGE sql AS $$SELECT current_user::text$$;
		CREATE FUNCTION pg_temp.abs(int) RETURNS int LANGUAGE sql AS $$SELECT -7$$;
		CREATE PROCEDURE pg_temp.p() LANGUAGE plpgsql AS $$BEGIN NULL; END$$;
		CREATE FUNCTION pg_temp.eq(int, int) RETURNS bool LANGUAGE sql AS $$SELECT true$$;
		CREATE OPERATOR pg_temp.=== (LEFTARG = int, RIGHTARG = int, FUNCTION = pg_temp.eq);
		CREATE AGGREGATE pg_temp.ag(int) (SFUNC = int4pl, STYPE = int);
		CREATE TYPE pg_temp.cty AS (a int);
		CREATE TYPE pg_temp.ety AS ENUM ('x', 'y');
		CREATE DOMAIN pg_temp.dty AS int CHECK (VALUE > 0);
		CREATE TYPE pg_temp.rty AS RANGE (SUBTYPE = int4)`
	unknown := []sessionStep{
		{sql: `SELECT f(1)`, want: "public"},
		{sql: `SELECT abs(3)`, want: "3"},
		{sql: `SELECT ag(1)`, want: "ERROR: function ag(integer) does not exist"},
		{sql: `SELECT eq(1, 2)`, want: "ERROR: function eq(integer, integer) does not exist"},
		{sql: `SELECT 1 === 2`, want: "ERROR: operator does not exist: integer === integer"},
		{sql: `SELECT 'x'::ety`, want: `ERROR: type "ety" does not exist`},
		{sql: `SELECT 1::dty`, want: `ERROR: type "dty" does not exist`},
		{sql: `SELECT ROW(1)::cty`, want: `ERROR: type "cty" does not exist`},
		{sql: `SELECT '[1,2)'::rty`, want: `ERROR: type "rty" does not exist`},
		{sql: `SELECT count(*) FROM pg_proc WHERE oid >= 16384 AND pronamespace = 'pg_catalog'::regnamespace`, want: "0"},
	}
	in := func(session string, steps []sessionStep) (out []sessionStep) {
		for _, s := range steps {
			s.session = session
			out = append(out, s)
		}
		return out
	}
	conns := runSessionSteps(t, db, append([]sessionStep{
		{session: "S", sql: `CREATE ROLE joe LOGIN; GRANT CREATE ON SCHEMA public TO joe; CREATE FUNCTION f(int) RETURNS text LANGUAGE sql AS $$SELECT 'public'::text$$;
			CREATE TABLE perm (a int); CREATE DOMAIN dperm AS int CHECK (VALUE > 0); CREATE TABLE tperm (d dperm)`},
		{session: "S", sql: `SELECT pg_temp.f(1)`, want: `ERROR: schema "pg_temp" does not exist`},
		{session: "A", sql: `SET SESSION AUTHORIZATION joe`},
		{session: "A", sql: make},
		{session: "A", sql: `SELECT f(1), pg_temp.f(1), abs(3), pg_temp.abs(3), pg_temp.ag(4), 1 OPERATOR(pg_temp.===) 2`, want: "public|joe|3|-7|4|true"},
		{session: "A", sql: `SELECT 'x'::pg_temp.ety, 'y'::ety, 1::pg_temp.dty, 2::dty, ROW(1)::pg_temp.cty, '[1,3)'::rty`, want: "x|y|1|2|(1)|[1,3)"},
		{session: "A", sql: `SELECT 0::dty`, want: `ERROR: value for domain dty violates check constraint "dty_check"`},
		{session: "A", sql: `CALL pg_temp.p()`},
		{session: "A", sql: `SELECT ag(1)`, want: "ERROR: function ag(integer) does not exist"},
		{session: "A", sql: `SELECT 1 === 2`, want: "ERROR: operator does not exist: integer === integer"},
		{session: "A", sql: `SELECT 'pg_temp.f(int)'::regprocedure::oid >= 16384, to_regproc('ag'), 'ety'::regtype, NOT pg_function_is_visible('pg_temp.f(int)'::regprocedure), NOT NOT pg_type_is_visible('ety'::regtype)`,
			want: "true||ety|true|true"},
		{session: "A", sql: `SELECT count(*) FROM pg_proc WHERE pronamespace = pg_my_temp_schema()`, want: "10"},
		{session: "A", sql: `ALTER FUNCTION pg_temp.f(int) SET SCHEMA public`, want: "ERROR: cannot move objects into or out of temporary schemas"},
		// A temporary table can use all of them.
		{session: "A", sql: `CREATE TEMP TABLE tt (e ety, d dty CHECK (pg_temp.eq(d, 1)), x int DEFAULT pg_temp.abs(1)); INSERT INTO tt VALUES ('x', 5); SELECT * FROM tt`, want: "x|5|-7"},
		{session: "A", sql: `INSERT INTO tt VALUES ('x', 0)`, want: `ERROR: value for domain dty violates check constraint "dty_check"`},
		// The schema first on the search path takes new objects.
		{session: "A", sql: `SET search_path = pg_temp, public; CREATE FUNCTION h() RETURNS int LANGUAGE sql AS 'SELECT 6'; SELECT pg_temp.h()`, want: "6"},
		{session: "A", sql: `SELECT h()`, want: "ERROR: function h() does not exist"},
		{session: "A", sql: `RESET search_path`},
		// PostgreSQL accepts these and drops them with the session.
		{session: "S", sql: `CREATE FUNCTION pg_temp.s(int) RETURNS int LANGUAGE sql IMMUTABLE AS 'SELECT 1'; CREATE TYPE pg_temp.st AS (a int)`},
		{session: "S", sql: `CREATE VIEW vf AS SELECT pg_temp.s(a) FROM perm`, want: "ERROR: a permanent view cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `CREATE INDEX ON perm (pg_temp.s(a))`, want: "ERROR: a permanent index cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `CREATE POLICY po ON perm USING (pg_temp.s(a) = 1)`, want: "ERROR: a permanent policy cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `ALTER TABLE perm ADD CHECK (pg_temp.s(a) = 1)`, want: "ERROR: a permanent table cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `CREATE TABLE no (a st)`, want: "ERROR: a permanent table cannot use st of a temporary schema"},
		{session: "S", sql: `CREATE TABLE no (a int GENERATED ALWAYS AS (pg_temp.s(1)) STORED)`, want: "ERROR: a permanent table cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `CREATE TABLE no AS SELECT ROW(1)::st AS a`, want: "ERROR: a permanent object cannot use the temporary type st"},
		{session: "S", sql: `CREATE TEMP TABLE src (a int DEFAULT pg_temp.s(1)); CREATE TEMP TABLE src2 (a st)`},
		{session: "S", sql: `CREATE TABLE no (LIKE src INCLUDING DEFAULTS)`, want: "ERROR: a permanent table cannot use pg_temp.s of a temporary schema"},
		{session: "S", sql: `CREATE TABLE no (LIKE src2)`, want: "ERROR: a permanent object cannot use the temporary type st"},
		{session: "S", sql: `DROP TABLE src, src2`},
		{session: "S", sql: `CREATE FUNCTION no(st) RETURNS int LANGUAGE sql AS 'SELECT 1'`, want: "ERROR: a permanent object cannot use the temporary type st"},
		{session: "S", sql: `CREATE CAST (st AS int) WITH FUNCTION pg_temp.s(int)`, want: "ERROR: casts of a temporary type or by a temporary function are not supported"},
		{session: "S", sql: `CREATE COLLATION pg_temp.co (LOCALE = 'C')`, want: "ERROR: collations in a temporary schema are not supported"},
		// A temporary type must not take the place of a permanent one, whose
		// CHECK it would replace.
		{session: "S", sql: `CREATE DOMAIN pg_temp.dperm AS int`, want: "ERROR: a temporary type cannot have the name of the permanent type dperm"},
		{session: "S", sql: `INSERT INTO tperm VALUES (0)`, want: `ERROR: value for domain dperm violates check constraint "dperm_check"`},
		{session: "S", sql: `DROP FUNCTION pg_temp.s(int); DROP TYPE pg_temp.st`},
		// Rollback.
		{session: "S", sql: `BEGIN; CREATE FUNCTION pg_temp.r() RETURNS int LANGUAGE sql AS 'SELECT 1'; CREATE TYPE pg_temp.rt AS (a int); ROLLBACK`},
		{session: "S", sql: `SELECT pg_temp.r()`, want: "ERROR: function pg_temp.r() does not exist"},
		{session: "S", sql: `SELECT ROW(1)::rt`, want: `ERROR: type "rt" does not exist`},
	}, in("S", unknown)...))

	runSessionSteps(t, db, []sessionStep{{session: "B", sql: `SELECT pg_temp.f(1)`, want: `ERROR: schema "pg_temp" does not exist`}})
	name := sessionQuery(conns["A"], `SELECT nspname FROM pg_namespace WHERE oid = pg_my_temp_schema()`)
	if !strings.HasPrefix(name, "pg_temp_") {
		t.Fatalf("temporary schema %q", name)
	}

	// The end of the session, also in the catalogs.
	conns["A"].Raw(func(any) error { return nil })
	conns["A"].Close()
	for i := 0; i < 200 && sessionQuery(conns["S"], `SELECT count(*) FROM pg_proc WHERE proname = 'abs' AND oid >= 16384`) != "0"; i++ {
		sessionQuery(conns["S"], `SELECT pg_sleep(0.05)`)
	}
	runSessionSteps(t, db, in("after", append([]sessionStep{
		{sql: `SELECT count(*) FROM pg_proc WHERE oid >= 16384`, want: "1"},
		{sql: `DROP OWNED BY joe; DROP ROLE joe`},
		// DISCARD, and the same names again.
		{sql: make},
		{sql: `SELECT pg_temp.f(1), 'x'::ety`, want: "postgres|x"},
		{sql: `DISCARD TEMP`},
		{sql: `SELECT pg_temp.f(1)`, want: "ERROR: function pg_temp.f(integer) does not exist"},
	}, unknown...)))

	for _, kill := range []bool{false, true} {
		db := openSessions(t, c)
		runSessionSteps(t, db, []sessionStep{{session: "X", sql: make}, {session: "X", sql: `CHECKPOINT`}})
		restartAfter(t, c, kill)
		runSessionSteps(t, openSessions(t, c), in("Y", append(unknown, sessionStep{sql: `SELECT count(*) FROM pg_proc WHERE oid >= 16384`, want: "1"})))
	}
}

// The TEMP privilege on the database is needed, and the temporary schema of
// another session is out of reach.
func TestPort_TemporarySchemaPrivileges(t *testing.T) {
	c := newRewriteCluster(t, "temp-schema-privileges")
	db := openSessions(t, c)
	conns := runSessionSteps(t, db, []sessionStep{
		{session: "S", sql: `CREATE ROLE joe LOGIN; CREATE FUNCTION pg_temp.f() RETURNS int LANGUAGE sql AS 'SELECT 1'; REVOKE TEMP ON DATABASE postgres FROM PUBLIC`},
		{session: "A", sql: `SET SESSION AUTHORIZATION joe`},
		{session: "A", sql: `CREATE FUNCTION pg_temp.f() RETURNS int LANGUAGE sql AS 'SELECT 1'`, want: `ERROR: permission denied to create temporary tables in database "postgres"`},
		{session: "A", sql: `CREATE TYPE pg_temp.f AS (a int)`, want: `ERROR: permission denied to create temporary tables in database "postgres"`},
		{session: "A", sql: `CREATE DOMAIN pg_temp.f AS int`, want: `ERROR: permission denied to create temporary tables in database "postgres"`},
	})
	other := sessionQuery(conns["S"], `SELECT pg_my_temp_schema()::regnamespace`)
	for _, s := range []sessionStep{
		{sql: `CREATE FUNCTION ` + other + `.g() RETURNS int LANGUAGE sql AS 'SELECT 1'`, want: "ERROR: "},
		{sql: `SELECT ` + other + `.f()`, want: "ERROR: permission denied for schema " + other},
	} {
		if got := sessionQuery(conns["A"], s.sql); !strings.HasPrefix(got, s.want) {
			t.Errorf("%s: %s, want %s", s.sql, got, s.want)
		}
	}
}

// Versions before this one wrote functions of pg_temp to pg_proc with the OID of
// pg_catalog, and operators with a schema that does not exist. The start of the
// server drops them.
func TestPort_TemporarySchemaLeftovers(t *testing.T) {
	c := newRewriteCluster(t, "temp-schema-leftovers")
	db := openSessions(t, c)
	runSessionSteps(t, db, []sessionStep{
		{session: "S", sql: `CREATE ROLE joe LOGIN; CREATE SCHEMA xg_temp AUTHORIZATION joe; CREATE FUNCTION g() RETURNS text LANGUAGE sql AS $$SELECT 'public'::text$$;
			CREATE FUNCTION pg_catalog.keep() RETURNS int LANGUAGE sql AS 'SELECT 1'; ALTER FUNCTION pg_catalog.keep() OWNER TO joe; SET ROLE joe;
			CREATE FUNCTION xg_temp.g() RETURNS text LANGUAGE sql AS $$SELECT 'bad'::text$$;
			CREATE FUNCTION xg_temp.eq(int, int) RETURNS bool LANGUAGE sql AS $$SELECT true$$;
			CREATE OPERATOR xg_temp.=== (LEFTARG = int, RIGHTARG = int, FUNCTION = xg_temp.eq);
			CREATE AGGREGATE xg_temp.ag(int) (SFUNC = int4pl, STYPE = int)`},
	})
	db.Close()
	if err := c.Stop(cluster.ShutdownFast); err != nil {
		t.Fatal(err)
	}
	patchCatalog(t, c.DataDir(), "1255", func(tuple []byte) bool {
		i := bytes.Index(tuple, []byte(`"Schema":"xg_temp"`))
		if i < 0 {
			return false
		}
		copy(tuple[i:], `"Schema":"pg_temp"`)
		binary.LittleEndian.PutUint32(tuple[tuple[22]+68:], 11) // pronamespace
		return true
	})
	patchCatalog(t, c.DataDir(), "2617", func(tuple []byte) bool {
		if data := tuple[tuple[22]:]; binary.LittleEndian.Uint32(data) >= 16384 {
			binary.LittleEndian.PutUint32(data[68:], 999999) // oprnamespace
			return true
		}
		return false
	})
	for range 2 {
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		log, err := os.ReadFile(c.LogPath())
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range []string{"function g()", "function eq(int4,int4)", "aggregate ag(int4)", "operator ===(int4,int4)"} {
			if n := bytes.Count(log, []byte(`object="`+object+`"`)); n != 1 {
				t.Errorf("%d warnings about %s, want 1", n, object)
			}
		}
		if bytes.Contains(log, []byte(`object="function keep()"`)) {
			t.Error("a function that was made in pg_catalog is dropped")
		}
		db := openSessions(t, c)
		runSessionSteps(t, db, []sessionStep{
			{session: "S", sql: `SELECT g(), keep()`, want: "public|1"},
			{session: "S", sql: `SELECT 1 === 2`, want: "ERROR: operator does not exist: integer === integer"},
			{session: "S", sql: `SELECT ag(1)`, want: "ERROR: function ag(integer) does not exist"},
			{session: "S", sql: `SELECT count(*) FROM pg_proc WHERE oid >= 16384`, want: "2"},
		})
		db.Close()
		if err := c.Stop(cluster.ShutdownFast); err != nil {
			t.Fatal(err)
		}
	}
}

// patchCatalog changes the tuples of a catalog in all databases of a stopped
// cluster.
func patchCatalog(t *testing.T, dataDir, file string, change func(tuple []byte) bool) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dataDir, "base", "*", file))
	changed := 0
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for off := 0; off+storage.BlockSize <= len(data); off += storage.BlockSize {
			page := data[off : off+storage.BlockSize]
			dirty := false
			for lp := 24; lp < int(binary.LittleEndian.Uint16(page[12:])); lp += 4 {
				item := binary.LittleEndian.Uint32(page[lp:])
				if start, n := int(item&0x7fff), int(item>>17); item>>15&3 == 1 && change(page[start:start+n]) {
					dirty = true
					changed++
				}
			}
			if dirty {
				copy(page, storage.PageSetChecksumCopy(page, storage.BlockNumber(off/storage.BlockSize)))
			}
		}
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if changed == 0 {
		t.Fatalf("no tuple changed in %s", file)
	}
}

