package postmaster

import (
	"strings"
	"testing"
)

// TestFloatArithmeticIsStrict: + - * / with a float result return NULL for a
// NULL operand. They used to take it for 0.
func TestFloatArithmeticIsStrict(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndComplete(t, addr)
	defer conn.Close()

	q := func(sql, want string) {
		t.Helper()
		rows, e := allRowsQuery(t, conn, sql)
		if got := strings.Join(rows, "|"); e != "" || got != want {
			t.Errorf("%s = %q %s, want %q", sql, got, e, want)
		}
	}
	q("CREATE TABLE fl (id int, f8 float8, g8 float8, f4 float4, i int)", "")
	q("INSERT INTO fl VALUES (1, NULL, 1, NULL, 1), (2, 2, NULL, 2, NULL), (3, 3, 4, 3, 5)", "")
	for _, op := range []string{"+", "-", "*", "/"} {
		for _, e := range []string{"f8 " + op + " g8", "f8 " + op + " i", "f4 " + op + " i", "i " + op + " f8", "f4 " + op + " g8"} {
			q("SELECT count("+e+") FROM fl", "1")
			q("SELECT id FROM fl WHERE ("+e+") IS NULL ORDER BY id", "1|2")
		}
		q("SELECT (NULL::float8 "+op+" 2) IS NULL, (2 "+op+" NULL::float4) IS NULL", "t|t")
	}
	q("SELECT (NULL::float8 / 0) IS NULL, (1 / NULL::float8) IS NULL", "t|t")
	q("SELECT sum(f8 * g8), avg(f8 + i), f8 * g8 FROM fl WHERE id = 3 GROUP BY f8, g8", "12|8|12")
	q("SELECT sum(f8 * g8) FROM fl WHERE id < 3", "")
}
