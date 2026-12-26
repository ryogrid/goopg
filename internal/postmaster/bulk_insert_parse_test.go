package postmaster

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/misc"
)

func bulkInsert(rows int, last string) string {
	var b strings.Builder
	b.WriteString("INSERT INTO items(id, label) VALUES ")
	for i := range rows {
		fmt.Fprintf(&b, "($%d, $%d), ", 2*i+1, 2*i+2)
	}
	return b.String() + last
}

// TestBulkInsertIsAnalysedByOneRow: postgres_fdw sends an INSERT with thousands
// of parameters that often runs only once. Its first row has all there is to
// analyse, so the tree is left for Execute and Describe needs no plan.
func TestBulkInsertIsAnalysedByOneRow(t *testing.T) {
	var server *Server
	addr, _, stop := startCopyExecServerWith(t, func(s *Server) { server = s })
	defer stop()
	sess := misc.NewSessionRegistry(server.cfg.Registry)
	analyze := func(sql string) (analyzedStmt, *extendedMessageError) {
		return server.analyzeAtParse(context.Background(), sql, sess, "postgres", nil, inferParamCount(sql))
	}
	for _, c := range []struct {
		sql  string
		tree bool
	}{
		{bulkInsert(40, "($81, $82)"), true},
		{bulkInsert(2, "($5, 'x')"), false},
		{bulkInsert(2, "($5, $1)"), false},
		{bulkInsert(2, "($5, DEFAULT)"), false},
		{bulkInsert(2, "($5, $6) RETURNING id"), false},
	} {
		a, em := analyze(c.sql)
		if em != nil || (a.tree != nil) != c.tree || a.noResult != !strings.Contains(c.sql, "RETURNING") {
			t.Fatalf("%s: %+v %v", c.sql, a, em)
		}
		for i, typ := range a.types[:4] {
			if want := []string{"int4", "text"}[i%2]; typ.Name != want || a.oids[i] == 0 {
				t.Errorf("%s: $%d is %q %d, want %s", c.sql, i+1, typ.Name, a.oids[i], want)
			}
		}
		if typ := a.types[4]; typ.Name != "int4" {
			t.Errorf("%s: $5 is %q", c.sql, typ.Name)
		}
		if c.tree && len(a.tree.(*parser.InsertStmt).Rows) != 41 {
			t.Errorf("the tree lost rows: %d", len(a.tree.(*parser.InsertStmt).Rows))
		}
	}
	for _, sql := range []string{bulkInsert(2, "($5)"), bulkInsert(2, "($5, $6, $7)")} {
		if _, em := analyze(sql); em == nil || em.Code != "42601" {
			t.Errorf("%s: error %v, want 42601", sql, em)
		}
	}
	if _, em := analyze("INSERT INTO items(id, nosuch) VALUES ($1, $2), ($3, $4)"); em == nil || em.Code != "42703" {
		t.Errorf("unknown column: %v", em)
	}

	conn := dialAndCompleteDB(t, addr, "postgres")
	defer conn.Close()
	const rows = 41
	params := make([]bindParam, 0, 2*rows)
	for i := range rows {
		params = append(params, bindParam{value: fmt.Sprint(1000 + i)}, bindParam{value: "n", isNull: i%2 == 1})
	}
	run := func(params []bindParam) []libpq.Frame {
		writeFrontendFrame(t, conn, libpq.MsgBind, bindPayload("", "bulk", nil, params, nil))
		writeFrontendFrame(t, conn, libpq.MsgDescribe, describePayload('P', ""))
		writeFrontendFrame(t, conn, libpq.MsgExecute, executePayload("", 0))
		writeFrontendFrame(t, conn, libpq.MsgSync, nil)
		return readUntilReady(t, conn)
	}
	writeFrontendFrame(t, conn, libpq.MsgParse, parsePayload("bulk", bulkInsert(rows-1, "($81, $82)"), nil))
	writeFrontendFrame(t, conn, libpq.MsgDescribe, describePayload('S', "bulk"))
	writeFrontendFrame(t, conn, libpq.MsgSync, nil)
	var types []uint32
	noData := false
	for _, f := range readUntilReady(t, conn) {
		if f.Type == libpq.MsgParameterDesc {
			for p := f.Payload[2:]; len(p) >= 4; p = p[4:] {
				types = append(types, binary.BigEndian.Uint32(p))
			}
		}
		noData = noData || f.Type == libpq.MsgNoData
	}
	if len(types) != 2*rows || !slices.Equal(types[len(types)-2:], []uint32{23, 25}) || !noData {
		t.Errorf("Describe: parameters %v, NoData %v", types, noData)
	}
	for range 3 {
		if tag, e := commandCompleteTag(t, run(params)); e != "" || tag != "INSERT 0 41" {
			t.Fatalf("tag %q, error %q", tag, e)
		}
	}
	params[80].value = "1x"
	if _, e := commandCompleteTag(t, run(params)); !strings.Contains(e, `invalid input syntax for type integer: "1x"`) {
		t.Errorf("a wrong value in the last row: %q", e)
	}
	connectLocal(t, addr).want("SELECT count(*) || '|' || count(label) || '|' || sum(id) FROM items WHERE id >= 1000", "= 123|63|125460")
}
