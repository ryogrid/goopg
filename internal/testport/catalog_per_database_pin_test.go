package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_CatalogRowsStayInTheirDatabase: pg_am, pg_opclass and
// pg_subscription_rel are catalogs of one database in PG, so another
// database's access methods, operator classes and subscribed tables are not
// listed (and another database may create an access method of the same
// name). pg_sequences shows the owner and CACHE of a sequence
// (pg_get_userbyid(c.relowner), s.seqcache). M0150-0036 found the first three
// listing every database's rows and cache_size always 1;
// the other sub-items were fixed by earlier work and are pinned here too. The expected values
// are PostgreSQL 18.3's.
func TestPort_CatalogRowsStayInTheirDatabase(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	pub := tapnode.NewGoopg(t, repo, "pub")
	pub.AppendConf("wal_level = logical\n")
	pub.Start()
	sub := tapnode.NewGoopg(t, repo, "sub")
	sub.Start()

	sub.SafePSQL("postgres", "CREATE DATABASE sub2")
	sub.SafePSQL("postgres", `CREATE ACCESS METHOD am1 TYPE TABLE HANDLER heap_tableam_handler;
CREATE OPERATOR CLASS oc1 FOR TYPE int4 USING btree AS OPERATOR 1 <, FUNCTION 1 btint4cmp(int4, int4);
CREATE ROLE r1;
CREATE SEQUENCE sq CACHE 10;
CREATE SEQUENCE sq3 AS smallint;
ALTER SEQUENCE sq3 OWNER TO r1`)
	for _, c := range []struct{ db, q, want string }{
		{"postgres", "SELECT count(*) FROM pg_am WHERE amname = 'am1'", "1"},
		{"sub2", "SELECT count(*) FROM pg_am WHERE amname = 'am1'", "0"},
		{"postgres", "SELECT count(*) FROM pg_opclass WHERE opcname = 'oc1'", "1"},
		{"sub2", "SELECT count(*) FROM pg_opclass WHERE opcname = 'oc1'", "0"},
		{"postgres", "SELECT string_agg(sequencename || ' ' || sequenceowner || ' ' || data_type || ' ' || cache_size, ',' ORDER BY sequencename) FROM pg_sequences", "sq postgres bigint 10,sq3 r1 smallint 1"},
	} {
		if got := sub.SafePSQL(c.db, c.q); got != c.want {
			t.Errorf("%s: %s: %s, want %s", c.db, c.q, got, c.want)
		}
	}
	sub.SafePSQL("sub2", "CREATE ACCESS METHOD am1 TYPE TABLE HANDLER heap_tableam_handler")
	// CREATE OPERATOR CLASS writes its operators to pg_amop; a clean restart
	// goes on with the next sequence value.
	if got := sub.SafePSQL("postgres", "SELECT count(*) FROM pg_amop a JOIN pg_opclass c ON c.opcfamily = a.amopfamily WHERE c.opcname = 'oc1'"); got != "1" {
		t.Errorf("pg_amop rows of oc1: %s, want 1", got)
	}
	sub.SafePSQL("postgres", "SELECT nextval('sq3')")
	sub.Restart()
	if got := sub.SafePSQL("postgres", "SELECT nextval('sq3')"); got != "2" {
		t.Errorf("nextval after a clean restart: %s, want 2", got)
	}

	pub.SafePSQL("postgres", "CREATE TABLE t (a int PRIMARY KEY); INSERT INTO t VALUES (1); CREATE PUBLICATION p FOR TABLE t")
	sub.SafePSQL("sub2", "CREATE TABLE t (a int PRIMARY KEY)")
	sub.SafePSQL("sub2", "CREATE SUBSCRIPTION s CONNECTION '"+pub.ConnStr()+" dbname=postgres' PUBLICATION p")
	if !sub.PollQueryUntil("sub2", "SELECT count(*) = 1 FROM pg_subscription_rel WHERE srsubstate = 'r'", "t") {
		t.Fatalf("table sync: %s", sub.SafePSQL("sub2", "SELECT string_agg(srrelid::regclass || ' ' || srsubstate, ',') FROM pg_subscription_rel"))
	}
	if got := sub.SafePSQL("postgres", "SELECT count(*) FROM pg_subscription_rel"); got != "0" {
		t.Errorf("pg_subscription_rel in postgres lists %s rows of sub2's subscription, want 0", got)
	}
	sub.SafePSQL("sub2", "DROP SUBSCRIPTION s")
}
