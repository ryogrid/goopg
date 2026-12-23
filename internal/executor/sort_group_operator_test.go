package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestSortGroupOperatorRequired pins get_sort_group_operators
// (parse_oper.c): ORDER BY needs a type with a default btree operator
// class, and DISTINCT, GROUP BY and a deduplicating set operation need an
// equality operator (btree or hash). Types without them raise 42883 at plan
// time; goopg used to sort or deduplicate them anyway. Messages are PG
// 18.3's. M0149-0001h1a41.
func TestSortGroupOperatorRequired(t *testing.T) {
	ctx, _, cleanup := newDDLFixture(t)
	t.Cleanup(cleanup)
	runSQL(t, ctx, "CREATE TABLE sgo (p point, j json, x xid, pa point[], v varchar, i int)")
	for _, tc := range []struct{ sql, msg string }{
		{"SELECT pg_sleep(0) ORDER BY 1", "could not identify an ordering operator for type void"},
		{"SELECT DISTINCT pg_sleep(0)", "could not identify an equality operator for type void"},
		{"SELECT p FROM sgo ORDER BY p", "could not identify an ordering operator for type point"},
		{"SELECT DISTINCT i, j FROM sgo", "could not identify an equality operator for type json"},
		{"SELECT p, count(*) FROM sgo GROUP BY p", "could not identify an equality operator for type point"},
		{"SELECT x FROM sgo ORDER BY x", "could not identify an ordering operator for type xid"},
		{"SELECT pa FROM sgo ORDER BY 1", "could not identify an ordering operator for type point[]"},
		{"SELECT j FROM sgo UNION SELECT j FROM sgo", "could not identify an equality operator for type json"},
		{"SELECT j FROM sgo INTERSECT SELECT j FROM sgo", "could not identify an equality operator for type json"},
	} {
		_, err := runSQLCtxErr(t, ctx, tc.sql)
		var pe *optimizer.PlanError
		if !errors.As(err, &pe) || pe.Code != "42883" || pe.Message != tc.msg {
			t.Errorf("%s: got %v, want 42883 %q", tc.sql, err, tc.msg)
		}
	}
	// Still allowed: hash equality without btree (xid DISTINCT), a type
	// binary-coercible to one with a class (varchar), and UNION ALL.
	for _, sql := range []string{
		"SELECT DISTINCT x FROM sgo",
		"SELECT v FROM sgo ORDER BY v",
		"SELECT j FROM sgo UNION ALL SELECT j FROM sgo",
		"SELECT i FROM sgo GROUP BY i ORDER BY i",
	} {
		if _, err := runSQLCtxErr(t, ctx, sql); err != nil {
			t.Errorf("%s: unexpected error %v", sql, err)
		}
	}
}
