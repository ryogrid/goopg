package postmaster

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
)

// TestQualStopsAtNull: ExecQual rejects a row at the first condition that is false or
// NULL, so that what follows it is not evaluated and cannot fail.
func TestQualStopsAtNull(t *testing.T) {
	addr, _, stop := startCopyExecServer(t)
	defer stop()
	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	run := func(q string) ([]libpq.Frame, string) {
		writeFrontendFrame(t, conn, libpq.MsgQuery, append([]byte(q), 0))
		frames := readUntilReady(t, conn)
		_, e := commandCompleteTag(t, frames)
		return frames, e
	}
	for _, q := range []string{
		"insert into items values (5, null), (6, 'x'), (7, 'y'), (5, 'a')",
		"create table two (k int, v text)", "insert into two values (5, 'q'), (6, 'q')",
		"create index two_k on two (k)",
	} {
		if _, e := run(q); e != "" {
			t.Fatal(q, e)
		}
	}
	const cond = "label > 'b' and 1/(id-5) > 0" // the second divides by zero where label is NULL
	for _, q := range []string{
		"select id from items where " + cond,
		"select id from (select id, label from items offset 0) s where " + cond,
		"select id from items join two on k <> id + 1 where v < 'z' and k = 6 and " + cond,
		"select id from items join two on k = id where label > v and 1/(id-5+k-k) > 0",
		"select id from items where label > 'b' and (select 1/(id-5) from two where k = 5) > 0",
		"update items set id = id where " + cond + " returning id",
		"delete from items where " + cond + " returning id",
	} {
		frames, e := run(q)
		var got []string
		for _, f := range frames {
			if f.Type == libpq.MsgDataRow {
				got = append(got, string(f.Payload[6:]))
			}
		}
		if e != "" || strings.Join(got, " ") != "6" {
			t.Errorf("%s: %v %s", q, got, e)
		}
	}
}
