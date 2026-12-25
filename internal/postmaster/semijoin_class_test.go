package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestUniqueSemijoinKeepsBothConditions: e is made unique, joined to d and then to c.
// There e.z = c.z has to be checked, which only follows from e.z = b.z and b.z = c.z.
func TestUniqueSemijoinKeepsBothConditions(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	var got string
	for _, q := range []string{
		"create table b (x int, z int)", "insert into b select i % 7, i % 6 from generate_series(1, 80) i",
		"create table c (x int, z int)", "insert into c select i % 7, (i * 5) % 6 from generate_series(1, 25) i",
		"create table d (x int, z int)", "insert into d select i % 7, i % 5 from generate_series(1, 8) i",
		"analyze b", "analyze c", "analyze d",
		"set enable_mergejoin = off", "set enable_nestloop = off",
		`select count(*) from b join c on b.x = c.x and b.z = c.z join d on d.x = c.x
		 where d.x < 3 and exists (select 1 from d e where e.x = c.x and e.z = b.z)`,
	} {
		writeFrontendFrame(t, conn, libpq.MsgQuery, append([]byte(q), 0))
		frames := readUntilReady(t, conn)
		if _, e := commandCompleteTag(t, frames); e != "" {
			t.Fatal(q, e)
		}
		for _, f := range frames {
			if f.Type == libpq.MsgDataRow {
				got = string(f.Payload[6:])
			}
		}
	}
	if got != "6" {
		t.Errorf("%s rows, want 6", got)
	}
}
