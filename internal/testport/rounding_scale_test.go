package testport

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/cluster"
)

// TestPort_RoundWithScale: round and trunc with a scale exist for numeric
// only, so an integer is cast and the result shows the scale. The values are
// PostgreSQL 18.3's.
func TestPort_RoundWithScale(t *testing.T) {
	c := newCluster(t, "roundscale")
	mustInitStart(t, c)
	defer func() { _ = c.Stop(cluster.ShutdownImmediate) }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	db, conn := scConn(t, c, ctx)
	defer db.Close()
	defer conn.Close()

	const from = " FROM (VALUES (7::int2, 1234, 98765::int8, 12.345)) v(i2, i4, i8, n)"
	for _, x := range []struct{ expr, want string }{
		{"concat_ws('|', round(i2, 2), round(i4, 2), round(i8, 2), round(n, 2))", "7.00|1234.00|98765.00|12.35"},
		{"concat_ws('|', trunc(i2, 2), trunc(i4, 2), trunc(i8, 2), trunc(n, 2))", "7.00|1234.00|98765.00|12.34"},
		{"concat_ws('|', round(i4, -2), trunc(i4, -2), round(i8, 0), round(-i4, 1))", "1200|1200|98765|-1234.0"},
		{"concat_ws('|', pg_typeof(round(i4, 2))::text, pg_typeof(trunc(i8, 1))::text)", "numeric|numeric"},
		{"round(i8 / i4, 2)::text", "80.00"},
	} {
		var got string
		if err := conn.QueryRowContext(ctx, "SELECT "+x.expr+from).Scan(&got); err != nil {
			t.Errorf("%s: %v", x.expr, err)
		} else if got != x.want {
			t.Errorf("%s = %s, want %s", x.expr, got, x.want)
		}
	}
}
