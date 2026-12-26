package postgresfdw

import (
	"fmt"
	"strings"
	"testing"
)

// The orders are those of postgres_fdw_get_connections() in PostgreSQL 18.3,
// with servers used one after the other whose user mappings have these OIDs.
func TestConnectionOrder(t *testing.T) {
	want := map[int]string{
		3:  "1 2 3",
		8:  "1 2 5 6 8 3 4 7",
		9:  "1 2 5 6 8 3 4 7 9",
		12: "11 1 2 5 6 12 8 3 4 7 9 10",
		17: "11 17 1 5 8 4 15 10 13 2 6 12 16 3 7 9 14",
		20: "11 20 17 1 5 8 4 15 10 13 2 6 12 16 3 7 9 14 18 19",
		// The first server again: a lookup can split a bucket too.
		21: "11 20 17 8 4 15 10 13 2 6 12 16 3 7 9 14 18 19 1 5",
	}
	cc := &connCache{}
	for i := 1; i <= 21; i++ {
		n := (i-1)%20 + 1
		umid := uint32(16391 + 5*n)
		if e := cc.enterEntry(umid); e.umid != umid {
			t.Fatalf("entry of %d for %d", e.umid, umid)
		}
		if want[i] == "" {
			continue
		}
		var got []string
		for _, e := range cc.entries {
			got = append(got, fmt.Sprint((e.umid-16391)/5))
		}
		if s := strings.Join(got, " "); s != want[i] {
			t.Errorf("after %d uses:\n got %s\nwant %s", i, s, want[i])
		}
	}
}
