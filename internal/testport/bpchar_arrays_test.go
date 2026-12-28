package testport

import (
	"encoding/binary"
	"io"
	"net"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_BpcharArrays: the elements of char(n)[] and "char"[] columns stay whole over a
// restart, COPY in binary format, a dump, and as binary parameters. PostgreSQL runs the
// same.
func TestPort_BpcharArrays(t *testing.T) {
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, n := range []*tapnode.Node{tapnode.NewPG(t, repo, "pg"), tapnode.NewGoopg(t, repo, "main")} {
		t.Run(n.Name(), func(t *testing.T) { bpcharArrays(t, n) })
	}
}

func bpcharArrays(t *testing.T, n *tapnode.Node) {
	n.Start()
	n.SafePSQL("postgres", `
		CREATE DOMAIN dom AS char(4)[] CHECK (cardinality(VALUE) < 9);
		CREATE TYPE comp AS (p char(4)[], q "char"[]);
		CREATE TABLE t (id int, a char(4)[] DEFAULT '{abc,x}', b bpchar[], c "char"[], d dom, e comp);
		CREATE INDEX ON t (a);
		INSERT INTO t VALUES (1, '{ab,NULL,abcd}', '{ab,abcde}', '{a,b}', '{ab,abc}', ROW('{ab,abc}', '{x,y}')), (2, '{{ab,c},{d,NULL}}', '{}', NULL, NULL, NULL);
		INSERT INTO t(id) VALUES (3);`)
	const state = `SELECT * FROM t ORDER BY id;
		SELECT string_agg(atttypid || '/' || atttypmod, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 't'::regclass AND attnum > 0;
		SET enable_seqscan = off; SELECT id FROM t WHERE a = '{ab,NULL,abcd}'`
	const want = `1|{"ab  ",NULL,abcd}|{ab,abcde}|{a,b}|{"ab  ","abc "}|("{""ab  "",""abc ""}","{x,y}")
2|{{"ab  ","c   "},{"d   ",NULL}}|{}|||
3|{"abc ","x   "}||||`
	check := func(db, when string) {
		t.Helper()
		got := n.SafePSQL(db, state)
		if !strings.HasPrefix(got, want+"\n23/-1,1014/8,1014/-1,1002/-1,") || !strings.HasSuffix(got, "\n1") {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}
	check("postgres", "created")
	n.Stop(tapnode.StopFast)
	n.Start()
	check("postgres", "after a restart")

	file := filepath.Join(t.TempDir(), "t.bin")
	n.SafePSQL("postgres", "CREATE TABLE copy AS TABLE t; COPY t TO '"+file+"' WITH (FORMAT binary); TRUNCATE t; COPY t FROM '"+file+"' WITH (FORMAT binary)")
	check("postgres", "after COPY in binary format")

	cmd := n.PSQLCommandsCmd(n.ConnStr())
	for _, args := range [][]string{nil, {"--inserts"}} {
		script := filepath.Join(t.TempDir(), "dump.sql")
		dump := exec.Command(strings.TrimSuffix(cmd.Path, "psql")+"pg_dump", append(args, "-d", n.ConnStr(), "-f", script)...)
		dump.Env = cmd.Env
		if out, err := dump.CombinedOutput(); err != nil {
			t.Fatalf("pg_dump: %v\n%s", err, out)
		}
		db := "restored" + strings.Trim(strings.Join(args, ""), "-")
		n.SafePSQL("postgres", "CREATE DATABASE "+db)
		n.SafePSQL(db, `\i `+script)
		check(db, "restored "+strings.Join(args, ""))
	}

	c := dialBinary(t, n)
	arr := func(elem uint32, elems ...string) []byte {
		b := binary.BigEndian.AppendUint32(nil, 1)
		b = binary.BigEndian.AppendUint32(b, 0)
		b = binary.BigEndian.AppendUint32(b, elem)
		b = binary.BigEndian.AppendUint32(b, uint32(len(elems)))
		b = binary.BigEndian.AppendUint32(b, 1)
		for _, e := range elems {
			b = append(binary.BigEndian.AppendUint32(b, uint32(len(e))), e...)
		}
		return b
	}
	for _, q := range []struct {
		sql  string
		oid  uint32
		in   []byte
		want string
	}{
		{"SELECT $1", 1014, arr(1042, "ab", "abc"), "{ab,abc}"},
		{"SELECT $1::char(4)[]", 1014, arr(1042, "ab", "abcde"), `{"ab  ",abcd}`},
		{"SELECT $1", 1002, arr(18, "a", "b"), "{a,b}"},
		{"UPDATE t SET a = $1 WHERE id = 3 RETURNING a", 0, arr(1042, "ab", "abc"), `{"ab  ","abc "}`},
		{"SELECT a FROM t WHERE a = $1", 1014, arr(1042, "ab", "abc"), `{"ab  ","abc "}`},
		{"INSERT INTO t(id, d) VALUES (4, $1) RETURNING d", 1014, arr(1042, "ab", "abc"), `{"ab  ","abc "}`},
		{"INSERT INTO t(id, c) VALUES (5, $1) RETURNING c", 0, arr(18, "a", "b"), "{a,b}"},
	} {
		if got := string(c.query(q.sql, q.oid, q.in)); got != q.want {
			t.Errorf("%s: %s, want %s", q.sql, got, q.want)
		}
	}
}

// binaryConn is a connection for statements with one parameter in binary format.
type binaryConn struct {
	t *testing.T
	net.Conn
}

func dialBinary(t *testing.T, n *tapnode.Node) *binaryConn {
	network, addr := "tcp", net.JoinHostPort(n.Host(), n.Port())
	if strings.HasPrefix(n.Host(), "/") {
		network, addr = "unix", n.Host()+"/.s.PGSQL."+n.Port()
	}
	conn, err := net.Dial(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(time.Minute))
	c := &binaryConn{t, conn}
	body := append(binary.BigEndian.AppendUint32(nil, 3<<16), "user\x00"+n.User()+"\x00database\x00postgres\x00\x00"...)
	conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)), body...))
	c.untilReady()
	return c
}

func (c *binaryConn) send(kind byte, body []byte) {
	msg := append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4)), body...)
	if _, err := c.Write(msg); err != nil {
		c.t.Fatal(err)
	}
}

// untilReady returns the first column of the last row.
func (c *binaryConn) untilReady() (col []byte) {
	c.t.Helper()
	for {
		head := make([]byte, 5)
		if _, err := io.ReadFull(c, head); err != nil {
			c.t.Fatal(err)
		}
		body := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
		if _, err := io.ReadFull(c, body); err != nil {
			c.t.Fatal(err)
		}
		switch head[0] {
		case 'D':
			if size := int32(binary.BigEndian.Uint32(body[2:])); size >= 0 {
				col = body[6 : 6+size]
			}
		case 'E':
			c.t.Errorf("error: %q", body)
		case 'Z':
			return col
		}
	}
}

func (c *binaryConn) query(sql string, oid uint32, param []byte) []byte {
	c.t.Helper()
	c.send('P', binary.BigEndian.AppendUint32([]byte("\x00"+sql+"\x00\x00\x01"), oid))
	bind := binary.BigEndian.AppendUint32([]byte("\x00\x00\x00\x01\x00\x01\x00\x01"), uint32(len(param)))
	c.send('B', append(append(bind, param...), 0, 0))
	c.send('E', []byte("\x00\x00\x00\x00\x00"))
	c.send('S', nil)
	return c.untilReady()
}
