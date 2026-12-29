package testport

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestPort_PostgresFdwSharding runs testdata/fdwsharding/steps.sql, a table
// partitioned over three servers, and compares the answers, the plans and the
// statements that the shards receive (docs/design/postgres-fdw/16-sharding.md).
//
//   - coordinator: goopg against PostgreSQL as the coordinator, over shards of
//     PostgreSQL.
//   - shards: goopg against PostgreSQL as the shards of a PostgreSQL
//     coordinator.
//   - both: goopg as coordinator and shards. Only the answers of statements
//     other than EXPLAIN are compared.
//
// The differences are listed as those of TestPort_PostgresFdwUpstream.
func TestPort_PostgresFdwSharding(t *testing.T) {
	compareFdwSharding(t, "steps.sql", "", "GOOPG_FDW_SHARDING_OUT")
}

// TestPort_PostgresFdwShardingPlacement does the same with placement.sql: where
// INSERT, COPY and UPDATE of the key put rows, in which batches, with which
// triggers and errors, and partitions that come and go.
func TestPort_PostgresFdwShardingPlacement(t *testing.T) {
	compareFdwSharding(t, "placement.sql", "placement_", "GOOPG_FDW_PLACEMENT_OUT")
}

// TestPort_PostgresFdwShardingRouting does the same with routing.sql: the hash of many
// values and of several keys, errors within a batch, moves between a local partition and
// a shard, ATTACH and DETACH, levels, defaults and prepared statements.
func TestPort_PostgresFdwShardingRouting(t *testing.T) {
	compareFdwSharding(t, "routing.sql", "routing_", "GOOPG_FDW_ROUTING_OUT")
}

// TestPort_PostgresFdwShardingSingle does the same with single.sql: what is sent if
// one member of a partitioned table or a UNION ALL is left.
func TestPort_PostgresFdwShardingSingle(t *testing.T) {
	compareFdwSharding(t, "single.sql", "single_", "GOOPG_FDW_SINGLE_OUT")
}

// TestPort_PostgresFdwShardingUnions does the same with unions.sql: ORDER BY over UNION
// and UNION ALL, which the shards sort and the coordinator merges.
func TestPort_PostgresFdwShardingUnions(t *testing.T) {
	compareFdwSharding(t, "unions.sql", "unions_", "GOOPG_FDW_UNIONS_OUT")
}

// compareFdwSharding runs a script of testdata/fdwsharding. The lists of
// differences have names with prefix; out names the variable with a file for what
// PostgreSQL answers.
func compareFdwSharding(t *testing.T, script, prefix, out string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping server test in short mode")
	}
	repo := repoRoot(t)
	bin := postgresFdwBin(t, repo)
	text, err := os.ReadFile("testdata/fdwsharding/" + script)
	if err != nil {
		t.Fatal(err)
	}
	steps := splitFdwScript(string(text))
	t.Setenv("PGHOST", "127.0.0.1")
	t.Setenv("PGUSER", "postgres")
	pg := func(name string) string { return startUpstreamPG(t, bin, name) }
	goopg := func() string { return startUpstreamGoopg(t, repo) }

	want := runFdwSharding(t, bin, pg("coordinator"), pg("shards"), steps)
	if f := os.Getenv(out); f != "" { // what PostgreSQL answers
		var b strings.Builder
		for i, st := range steps {
			b.WriteString(st.sql + "\n" + want[i].reply + want[i].sent + "\n\n")
		}
		if err := os.WriteFile(f, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	report := func(t *testing.T, file string, got []fdwShardAnswer, answersOnly bool) {
		file = "testdata/fdwsharding/" + prefix + file
		w, g := make([]string, len(steps)), make([]string, len(steps))
		for i, st := range steps {
			if answersOnly && strings.HasPrefix(st.sql, "EXPLAIN") {
				continue
			}
			w[i], g[i] = want[i].reply, got[i].reply
			if !answersOnly {
				w[i], g[i] = w[i]+want[i].sent, g[i]+got[i].sent
			}
		}
		compareFdwUpstream(t, file, steps, w, g)
	}
	t.Run("coordinator", func(t *testing.T) {
		report(t, "coordinator.diff", runFdwSharding(t, bin, goopg(), pg("shards"), steps), false)
	})
	t.Run("shards", func(t *testing.T) {
		report(t, "shards.diff", runFdwSharding(t, bin, pg("coordinator"), goopg(), steps), false)
	})
	t.Run("both", func(t *testing.T) {
		report(t, "both.diff", runFdwSharding(t, bin, goopg(), goopg(), steps), true)
	})
}

type fdwShardAnswer struct {
	reply string
	sent  string // what the shards received
}

// runFdwSharding runs the steps on the coordinator. The shards are three
// databases of one server, each behind a proxy. A line "\shards SQL" runs on
// every shard.
func runFdwSharding(t *testing.T, bin, coordinator, shards string, steps []fdwUpstreamStep) []fdwShardAnswer {
	t.Helper()
	psql := func(db string, args ...string) {
		cmd := exec.Command(filepath.Join(bin, "psql"), append([]string{"-X", "-q", "-v", "ON_ERROR_STOP=1", "-h", "127.0.0.1", "-p", shards, "-d", db}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("shard %s: %v\n%s", db, err, out)
		}
	}
	var names []string
	var proxies []*pgProxy
	ports := []string{coordinator, "COORDINATOR", shards, "SHARDS"}
	params := []string{}
	for i := 1; i <= 3; i++ {
		db := fmt.Sprintf("shard%d", i)
		psql("postgres", "-c", "CREATE DATABASE "+db)
		psql(db, "-f", "testdata/fdwsharding/shard.sql")
		p := startPGProxy(t, "127.0.0.1:"+shards)
		names, proxies = append(names, db), append(proxies, p)
		ports = append(ports, p.port, fmt.Sprintf("PORT%d", i))
		params = append(params, fmt.Sprintf("PORT%d", i), p.port)
	}
	fill, hide := strings.NewReplacer(params...), hidePorts(ports)
	s := openFdwPsql(t, bin, coordinator)
	answers := make([]fdwShardAnswer, len(steps))
	async := false
	for i, st := range steps {
		if sql, ok := strings.CutPrefix(st.sql, `\shards `); ok {
			for _, db := range names {
				psql(db, "-c", sql)
			}
			continue
		}
		if strings.Contains(st.sql, "async_capable") {
			async = strings.Contains(st.sql, "async_capable 'true'")
		}
		reply := s.run(fill.Replace(st.sql))
		var sent strings.Builder
		for n, p := range proxies {
			messages := p.take()
			if async { // which cursor goes first depends on the time
				slices.Sort(messages)
			}
			for _, m := range messages {
				if strings.HasPrefix(m, "EXPLAIN ") {
					continue // use_remote_estimate; the plan shows what comes of it
				}
				fmt.Fprintf(&sent, "\ns%d < %s", n+1, m)
			}
		}
		answers[i] = fdwShardAnswer{hide(reply), renameFdwStatements(sent.String())}
	}
	return answers
}

// hidePorts replaces the ports, which come before their names in the list, after the
// word "port": a value in the answer can be the same number.
func hidePorts(ports []string) func(string) string {
	name := map[string]string{}
	var any []string
	for i := 0; i < len(ports); i += 2 {
		name[ports[i]] = ports[i+1]
		any = append(any, ports[i])
	}
	re := regexp.MustCompile(`\bport\W{1,3}(` + strings.Join(any, "|") + `)\b`)
	return func(s string) string {
		return re.ReplaceAllStringFunc(s, func(found string) string {
			at := strings.LastIndexFunc(found, func(r rune) bool { return r < '0' || r > '9' }) + 1
			return found[:at] + name[found[at:]]
		})
	}
}

var fdwPreparedRE = regexp.MustCompile(`pgsql_fdw_prep_\d+`)

// renameFdwStatements numbers the prepared statements of one step from 1. Their
// real numbers depend on all statements before.
func renameFdwStatements(sent string) string {
	names := map[string]string{}
	return fdwPreparedRE.ReplaceAllStringFunc(sent, func(name string) string {
		if names[name] == "" {
			names[name] = fmt.Sprintf("p%d", len(names)+1)
		}
		return names[name]
	})
}

// pgProxy passes on connections to a server and keeps what the clients ask it.
type pgProxy struct {
	port   string
	target string
	ln     net.Listener

	mu       sync.Mutex
	received []string
	conns    map[net.Conn]bool
	clients  map[*pgProxyClient]bool // those that requests reads
	breakAt  string // the connection breaks at a statement that begins so
	answered bool   // but the server gets it
	bytes    int64  // with answered: that much of the reply arrives
}

func startPGProxy(t *testing.T, target string) *pgProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	p := &pgProxy{port: port, target: target, ln: ln, conns: map[net.Conn]bool{}, clients: map[*pgProxyClient]bool{}}
	go p.serve()
	t.Cleanup(func() {
		ln.Close()
		p.cut()
	})
	return p
}

func (p *pgProxy) serve() {
	for {
		client, err := p.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			continue
		}
		server, err := net.Dial("tcp", p.target)
		if err != nil {
			client.Close()
			continue
		}
		p.mu.Lock()
		p.conns[client], p.conns[server] = true, true
		p.mu.Unlock()
		end := func() {
			client.Close()
			server.Close()
			p.mu.Lock()
			delete(p.conns, client)
			delete(p.conns, server)
			p.mu.Unlock()
		}
		var silent atomic.Bool // the next reply is lost
		go func() {
			buf := make([]byte, 32<<10)
			left := int64(-1)
			for {
				n, err := server.Read(buf)
				if err != nil {
					break
				}
				if silent.Load() {
					if left < 0 {
						p.mu.Lock()
						left = p.bytes
						p.mu.Unlock()
					}
					if left <= int64(n) {
						client.Write(buf[:left])
						break
					}
					left -= int64(n)
				}
				if _, err := client.Write(buf[:n]); err != nil {
					break
				}
			}
			end()
		}()
		go func() {
			from := &pgProxyClient{conn: client.(*net.TCPConn), p: p}
			p.mu.Lock()
			p.clients[from] = true
			p.mu.Unlock()
			err := p.requests(from, server, &silent)
			p.mu.Lock()
			delete(p.clients, from)
			p.mu.Unlock()
			if err != errReplyLost {
				end()
			}
		}()
	}
}

// cut closes all connections. Not with p.mu held: Close waits for a Read, which takes it.
func (p *pgProxy) cut() {
	p.mu.Lock()
	conns := slices.Collect(maps.Keys(p.conns))
	p.mu.Unlock()
	for _, c := range conns {
		c.Close()
	}
}

// pgProxyClient reads from a client in a way that shows, with p.mu held, whether all
// that the client has sent is in p.received.
type pgProxyClient struct {
	conn *net.TCPConn
	p    *pgProxy
	busy bool // with something that was read
}

func (c *pgProxyClient) Read(b []byte) (n int, err error) {
	raw, err := c.conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var readErr error
	if err := raw.Read(func(fd uintptr) bool {
		c.p.mu.Lock()
		defer c.p.mu.Unlock()
		for {
			if n, readErr = syscall.Read(int(fd), b); readErr != syscall.EINTR {
				break
			}
		}
		c.busy = n > 0
		return readErr != syscall.EAGAIN
	}); err != nil {
		return 0, err
	}
	if readErr != nil {
		return 0, readErr
	}
	if n == 0 {
		return 0, io.EOF
	}
	return n, nil
}

// unread reports that something the client has sent is not recorded yet.
func (c *pgProxyClient) unread() bool {
	raw, err := c.conn.SyscallConn()
	if err != nil {
		return false
	}
	waiting := false
	_ = raw.Control(func(fd uintptr) {
		n, _, err := syscall.Recvfrom(int(fd), make([]byte, 1), syscall.MSG_PEEK)
		waiting = err == nil && n > 0 || err == syscall.EINTR
	})
	return waiting || c.busy
}

// take returns what the clients have sent since the last call. The coordinator can
// answer while a statement for another shard is still on its way through the proxy.
func (p *pgProxy) take() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); {
		settled := true
		for c := range p.clients {
			settled = settled && !c.unread()
		}
		if settled {
			break
		}
		p.mu.Unlock()
		time.Sleep(time.Millisecond)
		p.mu.Lock()
	}
	r := p.received
	p.received = nil
	return r
}

// breakAtNext has the connection break once, at a statement that begins with
// text: before the server gets it, or after it has answered.
func (p *pgProxy) breakAtNext(text string, answered bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.breakAt, p.answered, p.bytes = text, answered, 0
}

// breakInReply has the connection break after so many bytes of the reply to a
// statement that begins with text, and of the next replies if it is shorter.
func (p *pgProxy) breakInReply(text string, bytes int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.breakAt, p.answered, p.bytes = text, true, bytes
}

func (p *pgProxy) losesAll() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bytes == 0
}

var errReplyLost = errors.New("the reply is lost")

// requests copies the messages of a client.
func (p *pgProxy) requests(client io.Reader, server net.Conn, silent *atomic.Bool) error {
	head := make([]byte, 5)
	read := func(typed bool) (typ byte, body []byte, err error) {
		h := head[1:]
		if typed {
			h = head
		}
		if _, err = io.ReadFull(client, h); err != nil {
			return 0, nil, err
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n < 4 || n > 1<<30 {
			return 0, nil, fmt.Errorf("message of %d bytes", n)
		}
		body = make([]byte, n-4)
		if _, err = io.ReadFull(client, body); err != nil {
			return 0, nil, err
		}
		if typed {
			typ = head[0]
			if m := describePGRequest(typ, body); m != "" {
				p.mu.Lock()
				p.received = append(p.received, m)
				breaks := p.breakAt != "" && strings.HasPrefix(strings.TrimPrefix(m, "prepare: "), p.breakAt)
				if breaks {
					p.received = append(p.received, "(connection broken)")
					p.breakAt = ""
				}
				answered := p.answered
				p.mu.Unlock()
				if breaks && !answered {
					return typ, nil, io.ErrUnexpectedEOF
				}
				if breaks {
					silent.Store(true)
				}
			}
		}
		_, err = server.Write(append(append([]byte(nil), h...), body...))
		if err == nil && silent.Load() && p.losesAll() {
			err = errReplyLost
		}
		return typ, body, err
	}
	for {
		_, body, err := read(false)
		if err != nil {
			return err
		}
		if len(body) < 4 {
			return errors.New("short startup packet")
		}
		if v := binary.BigEndian.Uint32(body); v>>16 != 1234 { // no request for SSL or GSSAPI
			break
		}
	}
	for {
		if _, _, err := read(true); err != nil {
			return err
		}
	}
}

func describePGRequest(typ byte, body []byte) string {
	str := func() string {
		s, rest, _ := strings.Cut(string(body), "\x00")
		body = []byte(rest)
		return s
	}
	num := func() int {
		if len(body) < 2 {
			return 0
		}
		n := binary.BigEndian.Uint16(body)
		body = body[2:]
		return int(n)
	}
	switch typ {
	case 'Q':
		return oneLine(str())
	case 'P':
		name := str()
		return strings.TrimSpace("prepare "+name) + ": " + oneLine(str())
	case 'B':
		str()
		name := str()
		for range num() {
			num()
		}
		var vals []string
		n := num()
		for i := 0; i < n && len(body) >= 4; i++ {
			size := int(int32(binary.BigEndian.Uint32(body)))
			body = body[4:]
			if size < 0 {
				vals = append(vals, "NULL")
				continue
			}
			vals = append(vals, fmt.Sprintf("%q", body[:size]))
			body = body[size:]
		}
		if n > 12 {
			vals = append(vals[:5:5], fmt.Sprintf("... %d values", n))
		}
		return strings.TrimSpace("bind "+name) + ": " + strings.Join(vals, ", ")
	}
	return ""
}

func oneLine(s string) string { return strings.ReplaceAll(s, "\n", " ") }

// TestPGProxyTake checks that take waits for what a client has sent.
func TestPGProxyTake(t *testing.T) {
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		for {
			c, err := server.Accept()
			if err != nil {
				return
			}
			go io.Copy(io.Discard, c)
		}
	}()
	p := startPGProxy(t, server.Addr().String())
	c, err := net.Dial("tcp", "127.0.0.1:"+p.port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write([]byte{0, 0, 0, 8, 0, 3, 0, 0}); err != nil {
		t.Fatal(err)
	}
	for begin := time.Now(); ; time.Sleep(time.Millisecond) { // until the proxy has accepted it
		p.mu.Lock()
		n := len(p.clients)
		p.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Since(begin) > 10*time.Second {
			t.Fatal("not accepted")
		}
	}
	for i := range 2000 {
		sql := fmt.Sprintf("SELECT %d", i)
		m := binary.BigEndian.AppendUint32([]byte{'Q'}, uint32(len(sql)+5))
		if _, err := c.Write(append(append(m, sql...), 0)); err != nil {
			t.Fatal(err)
		}
		if got := p.take(); len(got) != 1 || got[0] != sql {
			t.Fatalf("%s: %q", sql, got)
		}
	}
}
