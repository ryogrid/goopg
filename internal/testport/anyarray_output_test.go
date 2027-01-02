package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_AnyarrayOutput: a column of the anyarray pseudo-type prints its
// value with the output function of the element type named in the array's
// header (anyarray_out → array_out, arrayfuncs.c): pg_attribute.attmissingval
// after ALTER TABLE ... ADD COLUMN ... DEFAULT, for a built-in, enum and array
// element type and with the session's DateStyle, and pg_stats over
// pg_statistic.stavalues*. M0150-0030 found the raw bytes printed instead.
// RowDescription types them anyarray (M0150-0134). The expected values are
// PostgreSQL 18.3's.
func TestPort_AnyarrayOutput(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "main")
	n.AppendConf("timezone = 'UTC'\n")
	n.Start()
	n.SafePSQL("postgres", `CREATE TYPE mood AS ENUM ('sad', 'happy');
CREATE TABLE t (i int);
INSERT INTO t VALUES (1);
ALTER TABLE t ADD COLUMN a int DEFAULT 4;
ALTER TABLE t ADD COLUMN b text DEFAULT 'xy';
ALTER TABLE t ADD COLUMN c date DEFAULT '2020-01-02';
ALTER TABLE t ADD COLUMN d numeric(5,2) DEFAULT 1.5;
ALTER TABLE t ADD COLUMN e int[] DEFAULT '{1,2}';
ALTER TABLE t ADD COLUMN f mood DEFAULT 'happy';
ALTER TABLE t ADD COLUMN g timestamptz DEFAULT '2020-01-02 03:04:05+00'`)
	const q = `SELECT attname || ' ' || attmissingval::text FROM pg_attribute
		WHERE attrelid = 't'::regclass AND attnum > 1 ORDER BY attnum`
	want := "a {4}\nb {xy}\nc {2020-01-02}\nd {1.50}\ne {\"{1,2}\"}\nf {happy}\ng {\"2020-01-02 03:04:05+00\"}"
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("attmissingval:\n%s\nwant:\n%s", got, want)
	}
	if got, want := n.SafePSQL("postgres", "SET datestyle = German; SELECT attmissingval FROM pg_attribute WHERE attrelid = 't'::regclass AND attname = 'c'"), "{02.01.2020}"; got != want {
		t.Errorf("attmissingval under DateStyle German: %s, want %s", got, want)
	}
	n.Restart()
	if got := n.SafePSQL("postgres", q); got != want {
		t.Errorf("attmissingval after a restart:\n%s\nwant:\n%s", got, want)
	}

	n.SafePSQL("postgres", `CREATE TABLE s (x text[]);
INSERT INTO s SELECT ARRAY['a', 'b'] FROM generate_series(1, 100);
ANALYZE s`)
	if got, want := n.SafePSQL("postgres", "SELECT most_common_vals FROM pg_stats WHERE tablename = 's' AND attname = 'x'"), `{"{a,b}"}`; got != want {
		t.Errorf("pg_stats.most_common_vals of a text[] column: %s, want %s", got, want)
	}
	// RowDescription types the columns anyarray (OID 2277), not text, as PG
	// does; attoptions and attfdwoptions are text[]. M0150-0134.
	const desc = `SELECT attoptions, attfdwoptions, attmissingval FROM pg_attribute LIMIT 1 \gdesc
SELECT most_common_vals, histogram_bounds, most_common_elems FROM pg_stats LIMIT 1 \gdesc`
	if got, want := n.SafePSQL("postgres", desc), "attoptions|text[]\nattfdwoptions|text[]\nattmissingval|anyarray\nmost_common_vals|anyarray\nhistogram_bounds|anyarray\nmost_common_elems|anyarray"; got != want {
		t.Errorf("RowDescription types:\n%s\nwant:\n%s", got, want)
	}
}
