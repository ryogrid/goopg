package testport

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// TestPort_WalsenderMessageCuts: many sessions write short and long records
// while a client, pg_receivewal and two standbys stream. Every message ends at
// a page end or at a record end, as XLogSendPhysical promises: a PostgreSQL
// standby reads a record up to the page end as soon as it has its header, and
// otherwise reports "incorrect resource manager data checksum in record".
// P17-211.
func TestPort_WalsenderMessageCuts(t *testing.T) {
	if testing.Short() {
		t.Skip("starts servers")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	for _, tc := range []struct {
		name string
		mk   func(testing.TB, string, string, ...string) *tapnode.Node
	}{
		{"goopg", tapnode.NewGoopg},
		{"pg18", tapnode.NewPG},
	} {
		t.Run(tc.name, func(t *testing.T) { runWalsenderCuts(t, repo, tc.mk(t, repo, "primary")) })
	}
}

func runWalsenderCuts(t *testing.T, repo string, p *tapnode.Node) {
	p.AppendConf("wal_level = replica")
	p.AppendConf("max_wal_senders = 10")
	p.AppendConf("max_connections = 50")
	p.AppendConf("wal_keep_size = 1GB")
	p.AppendConf("wal_sender_timeout = 0") // the raw client sends no replies
	p.Start()
	bkp := p.Backup("b")
	pgs := tapnode.InitFromBackupPG(t, repo, "pgstandby", p, bkp, true)
	pgs.Start()
	gos := tapnode.InitFromBackupGoopg(t, repo, "gostandby", p, bkp, true)
	gos.Start()
	p.SafePSQL("postgres", "CREATE TABLE t (id int, pad text); CREATE TABLE big (a int)")

	p.SafePSQL("postgres", "SELECT pg_switch_wal()")
	p.SafePSQL("postgres", "INSERT INTO t VALUES (0, 'first')")
	const segSize = 16 << 20
	at := parseLSN(t, p.SafePSQL("postgres", "SELECT pg_current_wal_flush_lsn()"))
	at -= at % segSize
	first := fmt.Sprintf("%X/%X", at>>32, uint32(at))

	dir := t.TempDir()
	recv := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_receivewal"), "-d", p.ConnStr()+" application_name=recv", "-D", dir, "--synchronous", "--no-loop")
	recv.Env = append(os.Environ(), "PGPASSWORD=")
	var recvErr bytes.Buffer
	recv.Stderr = &recvErr
	if err := recv.Start(); err != nil {
		t.Fatal(err)
	}
	recvDone := false
	defer func() {
		if !recvDone {
			_ = recv.Process.Kill()
			_ = recv.Wait()
		}
	}()
	raw := startRawWAL(t, p, first)

	var wg sync.WaitGroup
	for c := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var b strings.Builder
			for i := range 150 {
				fmt.Fprintf(&b, "INSERT INTO t VALUES (%d, repeat('x', %d));\n", i, i*37%2000)
				fmt.Fprintf(&b, "SELECT pg_logical_emit_message(%v, 'p', repeat('y', %d));\n", i%2 == 0, (i*c*7919+i*313)%120000)
			}
			if _, e, rc := p.PSQLExit("postgres", b.String()); rc != 0 {
				t.Errorf("writer %d: %s", c, e)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 4 {
			if _, e, rc := p.PSQLExit("postgres", "INSERT INTO big SELECT generate_series(1, 5000); CREATE INDEX ON big (a); CHECKPOINT;"); rc != 0 {
				t.Errorf("index writer: %s", e)
			}
		}
	}()
	wg.Wait()
	// The last record is one that is flushed.
	p.SafePSQL("postgres", "INSERT INTO t VALUES (-1, 'last')")
	end := p.SafePSQL("postgres", "SELECT pg_current_wal_flush_lsn()")
	if !p.PollQueryUntil("postgres", "SELECT count(*) FROM pg_stat_replication WHERE flush_lsn >= '"+end+"' AND application_name <> 'raw'", "3") {
		t.Fatalf("not everybody has the WAL up to %s: %s\npg_receivewal: %s", end, p.SafePSQL("postgres", "SELECT application_name, flush_lsn FROM pg_stat_replication"), recvErr.String())
	}
	stream, cuts := raw.until(t, parseLSN(t, end))
	_ = recv.Process.Signal(os.Interrupt)
	err := recv.Wait()
	recvDone = true
	if err != nil {
		t.Errorf("pg_receivewal: %v\n%s", err, recvErr.String())
	}

	// What pg_receivewal has stored is valid and the same as the raw stream.
	partial, _ := filepath.Glob(filepath.Join(dir, "*.partial"))
	for _, f := range partial {
		if err := os.Rename(f, strings.TrimSuffix(f, ".partial")); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "0*"))
	var stored []byte
	for _, f := range files {
		base := filepath.Base(f)
		seg, _ := strconv.ParseUint(base[16:], 16, 32)
		if seg*segSize >= parseLSN(t, first) {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			stored = append(stored, b...)
		}
	}
	if n := parseLSN(t, end) - parseLSN(t, first); uint64(len(stored)) < n || !bytes.Equal(stored[:n], stream[:n]) {
		t.Errorf("pg_receivewal stored %d bytes that differ from the raw stream", len(stored))
	}
	dump := exec.Command(filepath.Join(tapnode.BinDir(repo), "pg_waldump"), "-p", dir, "-s", first, "-e", end)
	dump.Env = append(os.Environ(), "LC_ALL=C")
	out, err := dump.CombinedOutput()
	if err != nil {
		t.Errorf("pg_waldump: %v\n%.500s", err, out[max(0, len(out)-500):])
	}

	ends := map[uint64]bool{parseLSN(t, end): true}
	for _, m := range regexp.MustCompile(`lsn: ([0-9A-F]+/[0-9A-F]+),`).FindAllStringSubmatch(string(out), -1) {
		ends[parseLSN(t, m[1])] = true
	}
	bad, unaligned := 0, 0
	for _, c := range cuts {
		if c%8192 == 0 || c > parseLSN(t, end) {
			continue
		}
		unaligned++
		if !ends[c] {
			if bad++; bad <= 5 {
				t.Errorf("a message ends at %X/%X, inside a page and inside a record", c>>32, uint32(c))
			}
		}
	}
	t.Logf("%d records, %d messages, %d end inside a page, %d inside a record", len(ends)-1, len(cuts), unaligned, bad)

	want := p.SafePSQL("postgres", "SELECT count(*), sum(id), sum(length(pad)) FROM t")
	for _, s := range []*tapnode.Node{pgs, gos} {
		waitForReplayOf(t, p, s)
		if got := s.SafePSQL("postgres", "SELECT count(*), sum(id), sum(length(pad)) FROM t"); got != want {
			t.Errorf("%s has %q, the primary %q", s.Name(), got, want)
		}
	}
	for _, l := range strings.Split(pgs.LogFrom(0), "\n") {
		if strings.Contains(l, "incorrect resource manager data checksum") || strings.Contains(l, "terminating walreceiver") {
			t.Errorf("pg standby: %s", l)
		}
	}
}

// rawWAL is a physical replication client that keeps where each message ends.
type rawWAL struct {
	conn  net.Conn
	r     *libpq.FrameReader
	pos   uint64
	first uint64
	data  []byte
	cuts  []uint64
	err   error
	mu    sync.Mutex
}

func startRawWAL(t *testing.T, n *tapnode.Node, start string) *rawWAL {
	t.Helper()
	conn, err := net.Dial("tcp", net.JoinHostPort(n.Host(), n.Port()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	body := binary.BigEndian.AppendUint32(nil, libpq.ProtocolVersion3_0)
	for _, s := range []string{"user", n.User(), "replication", "true", "application_name", "raw"} {
		body = append(append(body, s...), 0)
	}
	body = append(body, 0)
	pkt := append(binary.BigEndian.AppendUint32(nil, uint32(4+len(body))), body...)
	q := append([]byte("START_REPLICATION PHYSICAL "+start), 0)
	if _, err := conn.Write(pkt); err != nil {
		t.Fatal(err)
	}
	c := &rawWAL{conn: conn, r: libpq.NewFrameReader(conn), pos: parseLSN(t, start), first: parseLSN(t, start)}
	for {
		f, err := c.r.ReadFrame()
		if err != nil || f.Type == 'E' {
			t.Fatalf("raw client: %c %q, %v", f.Type, f.Payload, err)
		}
		if f.Type == 'Z' {
			break
		}
	}
	msg := append(binary.BigEndian.AppendUint32([]byte{'Q'}, uint32(4+len(q))), q...)
	if _, err := conn.Write(msg); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			f, err := c.r.ReadFrame()
			c.mu.Lock()
			switch {
			case err != nil:
				c.err = err
			case f.Type == 'E':
				c.err = fmt.Errorf("%q", f.Payload)
			case f.Type == 'd' && f.Payload[0] == 'w':
				if s := binary.BigEndian.Uint64(f.Payload[1:]); s != c.pos {
					c.err = fmt.Errorf("a message starts at %X, the one before ended at %X", s, c.pos)
				}
				c.data = append(c.data, f.Payload[25:]...)
				c.pos += uint64(len(f.Payload) - 25)
				c.cuts = append(c.cuts, c.pos)
			}
			failed := c.err != nil
			c.mu.Unlock()
			if failed {
				return
			}
		}
	}()
	return c
}

func (c *rawWAL) until(t *testing.T, end uint64) ([]byte, []uint64) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(20 * time.Millisecond) {
		c.mu.Lock()
		pos, err := c.pos, c.err
		c.mu.Unlock()
		if pos >= end {
			break
		}
		if err != nil && err != io.EOF || time.Now().After(deadline) {
			t.Fatalf("raw client at %X of %X: %v", pos, end, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data, append([]uint64(nil), c.cuts...)
}
