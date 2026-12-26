package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// inPairs runs f with a publisher and a subscriber in another time zone, one of
// them goopg at least.
func inPairs(t *testing.T, f func(t *testing.T, pub, sub *tapnode.Node)) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	goopg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewGoopg(t, repo, name) }
	pg := func(t *testing.T, name string) *tapnode.Node { return tapnode.NewPG(t, repo, name) }
	for _, tc := range []struct {
		name     string
		pub, sub func(t *testing.T, name string) *tapnode.Node
	}{
		{"goopg_to_goopg", goopg, goopg}, {"goopg_to_pg", goopg, pg}, {"pg_to_goopg", pg, goopg},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pub, sub := tc.pub(t, "publisher"), tc.sub(t, "subscriber")
			pub.AppendConf("wal_level = logical")
			pub.Start()
			defer pub.Stop(tapnode.StopFast)
			sub.AppendConf("timezone = 'Asia/Tokyo'")
			sub.Start()
			defer sub.Stop(tapnode.StopFast)
			f(t, pub, sub)
		})
	}
}

// TestPort_SubscriptionTimes replicates date and time values that need their
// zone, their era or a name.
func TestPort_SubscriptionTimes(t *testing.T) {
	inPairs(t, func(t *testing.T, pub, sub *tapnode.Node) {
		const ddl = "CREATE TABLE v (id int PRIMARY KEY, tz timestamptz, ts timestamp, d date, t time, ttz timetz)"
		pub.SafePSQL("postgres", ddl)
		sub.SafePSQL("postgres", ddl)
		insert := func(from string) {
			pub.SafePSQL("postgres", "INSERT INTO v VALUES ("+from+", '2020-01-02 03:04:05.6+00', '2020-01-02 03:04:05.6', '2020-01-02', '24:00', '10:00:00.5+02'), ("+
				from+"+1, 'infinity', '-infinity', 'infinity', '0:00', '24:00:00-05'), ("+
				from+"+2, '0044-03-15 12:00+00 BC', '0044-03-15 12:00 BC', '0044-03-15 BC', '1:02:03.000001', '0:00+05:30')")
		}
		insert("1") // goes with the initial copy
		pub.SafePSQL("postgres", "CREATE PUBLICATION p FOR TABLE v")
		sub.SafePSQL("postgres", "CREATE SUBSCRIPTION s CONNECTION '"+pub.ConnStr()+" dbname=postgres' PUBLICATION p")
		waitForSubscriptionSync(t, sub, pub, "s")
		insert("11")
		waitForSubCatchup(t, pub, "s")
		const q = "SET timezone = 'UTC'; SELECT * FROM v ORDER BY id"
		if p, s := pub.SafePSQL("postgres", q), sub.SafePSQL("postgres", q); p != s {
			t.Errorf("publisher\n%s\nsubscriber\n%s", p, s)
		}
	})
}
