package analyzer

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// TestNowIsTimestamptz: now(), CURRENT_TIMESTAMP, transaction_timestamp(),
// statement_timestamp() and clock_timestamp() are timestamptz (pg_proc), so
// `now() - tscol` is an interval — psql 001_basic's `now() - backend_start`
// — where an `unknown` now() fell into the numeric-operand check. Adding an
// integer stays an error, as in PG. M0095-0004c3.
func TestNowIsTimestamptz(t *testing.T) {
	cat := newTestCatalog(t, "tt", []catalog.Column{{Name: "a", Type: catalog.Type{Name: "timestamptz"}}})
	for _, sql := range []string{
		"SELECT now() - a FROM tt",
		"SELECT a - now() FROM tt",
		"SELECT current_timestamp - a FROM tt",
		"SELECT clock_timestamp() - a FROM tt",
		"SELECT now() - a < interval '2 seconds' FROM tt",
		"SELECT pg_catalog.now() - a FROM tt",
	} {
		if err := analyzeWithCat(t, sql, cat); err != nil {
			t.Errorf("%s: %v", sql, err)
		}
	}
	if err := analyzeWithCat(t, "SELECT now() + 1 FROM tt", cat); err == nil || !strings.Contains(err.Error(), "operator") {
		t.Errorf("now() + 1: %v, want an operator error", err)
	}
}
