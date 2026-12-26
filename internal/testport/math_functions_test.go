package testport

import (
	"os"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

const mathFunctionsSetup = `SET client_min_messages = error;
CREATE TABLE t (id int, i2 smallint, i4 int, i8 bigint, n numeric, r real, d float8);
INSERT INTO t VALUES (1, 7, 1234, 98765, 12.345, 1.5, 2.5), (2, -7, -1234, -98765, -12.345, -1.5, -2.5),
	(3, 0, 0, 0, 0, 0, 0), (4, null, null, null, null, null, null), (5, 3, 27, 8, 2.500, 0.25, 1e-5),
	(6, 12, 18, 30, 'NaN', 'NaN', 'NaN'), (7, 32767, 2147483647, 9223372036854775807, 'Infinity', 'Infinity', '-Infinity'),
	(8, -32768, -2147483648, -9223372036854775808, '-Infinity', 3.4e38, 1e308), (9, 1, 1, 1, 1, 1, 1),
	(10, 2, 5, 3, 100.0, 0.5, 0.5);
CREATE FUNCTION half(a int, b int) RETURNS float8 LANGUAGE sql AS 'SELECT round(a + b) / 2';
CREATE FUNCTION half_round(int) RETURNS float8 LANGUAGE sql AS 'SELECT round($1) / 2';
CREATE FUNCTION half_pl(int, float8) RETURNS text LANGUAGE plpgsql AS
	'DECLARE i int; BEGIN i := $2 / 2; RETURN concat(round($1) / 2, '' '', $2 / 2, '' '', cbrt(8), '' '', i); END';
`

// The mathematical functions with every type of argument have the overload, the
// value and the error of PostgreSQL. A line of testdata/math_functions.txt is a
// statement, a tab and what PostgreSQL 18.3 printed.
func TestPort_MathFunctions(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, "mathfunctions", "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	recorded, err := os.ReadFile("testdata/math_functions.txt")
	if err != nil {
		t.Fatal(err)
	}
	const mark = "-- next"
	lines := strings.Split(strings.TrimSpace(string(recorded)), "\n")
	sql := strings.Builder{}
	sql.WriteString("\\pset null NULL\n" + mathFunctionsSetup)
	for _, line := range lines {
		statement, _, _ := strings.Cut(line, "\t")
		sql.WriteString("\\echo " + mark + "\n" + statement + "\n\\if :ERROR\n\\echo :SQLSTATE :LAST_ERROR_MESSAGE\n\\endif\n")
	}
	stdout, stderr, _ := n.PSQLConnstr(n.ConnStr(), sql.String(), false)
	got := strings.Split(stdout, mark+"\n")
	if len(got) != len(lines)+1 {
		t.Fatalf("%d results of %d statements\n%s", len(got)-1, len(lines), stderr)
	}
	for i, line := range lines {
		statement, want, _ := strings.Cut(line, "\t")
		if have := strings.ReplaceAll(strings.TrimSpace(got[i+1]), "\n", "; "); have != want {
			t.Errorf("%s\n got %s\nwant %s", statement, have, want)
		}
	}
}
