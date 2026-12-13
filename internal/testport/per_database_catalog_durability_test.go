package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_PerDatabaseCatalogsSurviveRestart: what CREATE makes in a database
// stays in that database, and only there, over two restarts. Both databases
// hold objects of the same names. A goopg standby that was running when a
// sequence and a publication were created sees them, and a PG 18.3 standby
// reads every catalog row in the right database. M0146-0160.
func TestPort_PerDatabaseCatalogsSurviveRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping replication test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	// Objects by catalog, as each database sees them.
	const objects = `SELECT string_agg(o, E'\n' ORDER BY o) FROM (
  SELECT 'sequence ' || relname AS o FROM pg_class WHERE relkind = 'S'
  UNION ALL SELECT 'collation ' || collname FROM pg_collation WHERE oid >= 16384
  UNION ALL SELECT 'conversion ' || conname FROM pg_conversion WHERE oid >= 16384
  UNION ALL SELECT 'dictionary ' || dictname FROM pg_ts_dict WHERE oid >= 16384
  UNION ALL SELECT 'configuration ' || cfgname FROM pg_ts_config WHERE oid >= 16384
  UNION ALL SELECT 'wrapper ' || fdwname FROM pg_foreign_data_wrapper
  UNION ALL SELECT 'server ' || srvname || ' ' || array_to_string(srvoptions, ',') FROM pg_foreign_server
  UNION ALL SELECT 'mapping ' || srvname || ' ' || array_to_string(umoptions, ',') FROM pg_user_mappings
  UNION ALL SELECT 'foreign table ' || ftrelid::regclass || ' ' || array_to_string(ftoptions, ',') FROM pg_foreign_table
  UNION ALL SELECT 'publication ' || pubname || ' ' || (SELECT string_agg(DISTINCT tablename, ',') FROM pg_publication_tables WHERE pubname = p.pubname) FROM pg_publication p) x`
	const wantObjects = `collation pd_coll
configuration pd_cfg
conversion pd_conv
dictionary pd_dict
foreign table pd_ft tn=q
mapping pd_srv u=x
publication pd_pub pd_pubt
sequence pd_own_seq
sequence pd_renamed
sequence pd_seq
sequence pd_ser_g_seq
sequence pd_ser_id_seq
server pd_srv host=h
wrapper pd_fdw`
	const sequences = `SELECT string_agg(concat_ws(' ', sequencename, start_value, min_value, max_value, increment_by, cycle, cache_size, data_type), E'\n' ORDER BY sequencename) FROM pg_sequences`
	const wantSequences = `pd_own_seq 1 1 9223372036854775807 1 f 1 bigint
pd_renamed 1 1 10 1 t 1 integer
pd_seq 5 1 9223372036854775807 3 f 1 bigint
pd_ser_g_seq 1 1 2147483647 1 f 1 integer
pd_ser_id_seq 1 1 2147483647 1 f 1 integer`

	primary := tapnode.NewGoopg(t, repo, "primary")
	primary.Start()
	dbs := []string{"pd_a", "pd_b"}
	for _, db := range append(dbs, "pd_empty") {
		primary.SafePSQL("postgres", "CREATE DATABASE "+db)
	}
	dbs = append(dbs, "postgres")
	bkp := primary.Backup("bkp")
	goopg := tapnode.InitFromBackupGoopg(t, repo, "goopg_standby", primary, bkp, true)
	goopg.Start()
	pg := tapnode.InitFromBackupPG(t, repo, "pg_standby", primary, bkp, true)
	pg.Start()

	check := func(n *tapnode.Node, what string) {
		t.Helper()
		for _, db := range dbs {
			if got := n.SafePSQL(db, objects); got != wantObjects {
				t.Errorf("%s, database %s: objects\n%s\nwant\n%s", what, db, got, wantObjects)
			}
			if got := n.SafePSQL(db, sequences); got != wantSequences {
				t.Errorf("%s, database %s: sequences\n%s\nwant\n%s", what, db, got, wantSequences)
			}
		}
		if got := n.SafePSQL("pd_empty", objects); got != "" {
			t.Errorf("%s: objects of other databases in pd_empty:\n%s", what, got)
		}
	}
	// Every counter goes on after the last value, and defaults still apply.
	lastID := map[string]string{}
	insert := func(what string) {
		t.Helper()
		for _, db := range dbs {
			if got := primary.SafePSQL(db, "INSERT INTO pd_ser (t) VALUES ('"+what+"') RETURNING id > coalesce(nullif('"+lastID[db]+"', '')::int, 0), id = g, d"); got != "t|t|dflt" {
				t.Errorf("%s, database %s: INSERT into pd_ser returned %q", what, db, got)
			}
			lastID[db] = primary.SafePSQL(db, "SELECT max(id) FROM pd_ser")
			if got := primary.SafePSQL(db, "INSERT INTO pd_own DEFAULT VALUES RETURNING a IS NOT NULL"); got != "t" {
				t.Errorf("%s, database %s: default nextval() gives %q", what, db, got)
			}
			if got := primary.SafePSQL(db, "SELECT (nextval('pd_seq') - 5) % 3"); got != "0" {
				t.Errorf("%s, database %s: nextval is off the sequence's increment: %q", what, db, got)
			}
		}
	}

	for _, db := range dbs {
		for _, q := range []string{
			"CREATE SEQUENCE pd_seq START 5 INCREMENT 3",
			"CREATE SEQUENCE pd_old AS integer MAXVALUE 10 CYCLE; ALTER SEQUENCE pd_old RENAME TO pd_renamed",
			"CREATE TABLE pd_ser (id serial PRIMARY KEY, g int GENERATED ALWAYS AS IDENTITY, t text, d text DEFAULT 'dflt')",
			"CREATE TABLE pd_own (a int); CREATE SEQUENCE pd_own_seq OWNED BY pd_own.a; ALTER TABLE pd_own ALTER COLUMN a SET DEFAULT nextval('pd_own_seq')",
			"CREATE SEQUENCE pd_dropped; DROP SEQUENCE pd_dropped",
			"CREATE TABLE pd_droptab (id serial); DROP TABLE pd_droptab",
			"CREATE COLLATION pd_coll (locale = 'C')",
			"CREATE CONVERSION pd_conv FOR 'LATIN1' TO 'UTF8' FROM iso8859_1_to_utf8",
			"CREATE TEXT SEARCH DICTIONARY pd_dict (TEMPLATE = simple)",
			`CREATE TEXT SEARCH CONFIGURATION pd_cfg (PARSER = "default"); ALTER TEXT SEARCH CONFIGURATION pd_cfg ADD MAPPING FOR asciiword WITH pd_dict`,
			"CREATE FOREIGN DATA WRAPPER pd_fdw; CREATE SERVER pd_srv FOREIGN DATA WRAPPER pd_fdw OPTIONS (host 'h'); CREATE USER MAPPING FOR CURRENT_USER SERVER pd_srv OPTIONS (u 'x'); CREATE FOREIGN TABLE pd_ft (a int) SERVER pd_srv OPTIONS (tn 'q')",
			"CREATE TABLE pd_pubt (a int); CREATE PUBLICATION pd_pub FOR TABLE pd_pubt",
			"CREATE OPERATOR FAMILY pd_fam USING btree; CREATE OPERATOR CLASS pd_class FOR TYPE int4 USING btree FAMILY pd_fam AS OPERATOR 1 <, OPERATOR 2 <=, OPERATOR 3 =, OPERATOR 4 >=, OPERATOR 5 >, FUNCTION 1 btint4cmp(int4, int4)",
		} {
			primary.SafePSQL(db, q)
		}
	}
	insert("before")
	check(primary, "primary")
	lsn := primary.SafePSQL("postgres", "SELECT pg_current_wal_lsn()")
	if !primary.PollQueryUntil("postgres", "SELECT count(*) = 2 FROM pg_stat_replication WHERE state = 'streaming' AND '"+lsn+"'::pg_lsn <= replay_lsn", "t") {
		t.Fatalf("the standbys did not replay %s", lsn)
	}
	check(pg, "PG 18.3 standby")
	if got := pg.SafePSQL("pd_a", "SELECT opcname || ' ' || (SELECT count(*) FROM pg_amproc WHERE amprocfamily = opcfamily) || ' ' || (SELECT count(*) FROM pg_ts_config_map WHERE mapcfg >= 16384) FROM pg_opclass WHERE oid >= 16384"); got != "pd_class 1 1" {
		t.Errorf("PG 18.3 standby: operator class and configuration mappings = %q, want pd_class 1 1", got)
	}
	// A running goopg standby does not refresh the other kinds, and it misses a
	// rename or drop (M0150-0022).
	const running = "SELECT (SELECT count(*) FROM pg_sequences WHERE sequencename IN ('pd_seq', 'pd_own_seq', 'pd_ser_id_seq', 'pd_ser_g_seq')), (SELECT string_agg(pubname, ',') FROM pg_publication)"
	for _, db := range dbs {
		if got := goopg.SafePSQL(db, running); got != "4|pd_pub" {
			t.Errorf("goopg standby, database %s: sequences and publications = %q, want 4|pd_pub", db, got)
		}
	}
	goopg.Restart()
	check(goopg, "restarted goopg standby")

	for _, what := range []string{"first restart", "second restart"} {
		primary.Restart()
		check(primary, what)
		insert(what)
	}
	// Changes made after a restart find the rows they replace.
	for _, db := range dbs {
		primary.SafePSQL(db, "ALTER SEQUENCE pd_seq RENAME TO pd_tmp; ALTER SEQUENCE pd_tmp RENAME TO pd_seq; ALTER FOREIGN DATA WRAPPER pd_fdw OPTIONS (ADD q 'z'); ALTER COLLATION pd_coll RENAME TO pd_coll2; ALTER PUBLICATION pd_pub RENAME TO pd_pub2; DROP CONVERSION pd_conv; DROP SEQUENCE pd_renamed; DROP TEXT SEARCH CONFIGURATION pd_cfg")
	}
	primary.Restart()
	const changed = `SELECT concat_ws(' ', (SELECT fdwoptions::text FROM pg_foreign_data_wrapper), (SELECT collname FROM pg_collation WHERE oid >= 16384), (SELECT pubname FROM pg_publication), (SELECT count(*) FROM pg_conversion WHERE oid >= 16384), (SELECT count(*) FROM pg_sequences), (SELECT count(*) FROM pg_ts_config WHERE oid >= 16384))`
	for _, db := range dbs {
		if got := primary.SafePSQL(db, changed); got != "{q=z} pd_coll2 pd_pub2 0 4 0" {
			t.Errorf("after changes and a restart, database %s: %q", db, got)
		}
	}
	insert("after changes")
}
