package testport

import (
	"fmt"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_NumericPrecisionOnlyCast: a cast to numeric(p) has scale 0 and
// applies numeric()'s apply_typmod — round to the scale, raise 22003
// "numeric field overflow" when the value needs more than p-s integer
// digits or is infinite — exactly as a numeric(p[,s]) column does on
// INSERT. goopg packed numeric(p) as a bare p that the cast read back as the
// scale (1.5::numeric(3) printed 1.500), and its cast only rounded, so
// 12345::numeric(3) and 123.45::numeric(4,2) were accepted. The PG 18.3 arm
// is the oracle. M0149-0001l.
func TestPort_NumericPrecisionOnlyCast(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	queries := []string{
		`select 1.5::numeric(3), 1::numeric(3), 999.4::numeric(3), cast(2.5 as numeric(4)), cast('7.49' as numeric(2))`,
		`select 1.25::numeric(4,1), 1.25::numeric(4,0), 12.345::numeric(5,2), (-1.5)::numeric(2), (-0.5)::numeric(1)`,
		`select x::numeric(3) from (values (1.5), (2.4)) v(x)`,
		`select '1.5'::numeric(3), 1.5::decimal(3), 'NaN'::numeric(3), 1.5::float8::numeric(3), 3::int::numeric(3,1)`,
		`create table nt as select 1.5::numeric(3) a; select a, format_type(atttypid, atttypmod) from nt, pg_attribute where attrelid = 'nt'::regclass and attnum = 1`,
		`select 12345::numeric(3)`,
		`select 999.5::numeric(3)`,
		`select 123.45::numeric(4,2)`,
		`select 'Infinity'::numeric(3)`,
		`select 1e5::numeric(3)`,
		`create table nn (a numeric(3)); insert into nn values ('-Infinity')`,
	}
	results := map[string][]string{}
	for _, kind := range pgAndGoopg {
		t.Run(kind.name, func(t *testing.T) {
			n := kind.new(t, repo, "n")
			n.Start()
			var got []string
			for _, q := range queries {
				out, stderr, rc := n.PSQLExit("postgres", q)
				msg := strings.TrimSpace(out)
				if i := strings.Index(stderr, "ERROR:"); i >= 0 {
					msg = strings.TrimSpace(stderr[i:])
				}
				got = append(got, fmt.Sprintf("%s rc=%d", msg, rc))
			}
			results[kind.name] = got
		})
	}
	pg, g := results["pg18"], results["goopg"]
	if pg == nil || g == nil {
		return
	}
	for i, q := range queries {
		if g[i] != pg[i] {
			t.Errorf("%s:\ngoopg: %s\nPG 18.3: %s", q, g[i], pg[i])
		}
	}
}
