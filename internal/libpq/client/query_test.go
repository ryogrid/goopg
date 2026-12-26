package client

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	parseComplete = "1\x00\x00\x00\x04"
	bindComplete  = "2\x00\x00\x00\x04"
)

func complete(tag string) string { return msg('C', tag+"\x00") }

// connectTo connects to a server that runs session after the login.
func connectTo(t *testing.T, session func(s *fakeSession)) *Conn {
	t.Helper()
	srv := serve(t, func(_ int, s *fakeSession) {
		s.plainStartup()
		s.welcome()
		session(s)
	})
	c, err := Connect(testContext(t), srv.kv())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// answer replies to each command with the next of replies, which stands for
// everything up to and including ReadyForQuery.
func answer(replies ...string) func(s *fakeSession) {
	return func(s *fakeSession) {
		for _, r := range replies {
			for {
				typ, _ := s.recv()
				if typ == 0 {
					return
				}
				if typ == 'Q' || typ == 'S' {
					break
				}
			}
			s.raw(r)
		}
		s.drain()
	}
}

func get(t *testing.T, c *Conn) *Result {
	t.Helper()
	r, err := c.GetResult(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func send(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSimpleQuery(t *testing.T) {
	null := msg('D', be16(2)+be32(0xffffffff)+be32(0))
	c := connectTo(t, answer(
		rowDescription("a", "b")+dataRow("1", "x")+null+complete("SELECT 2")+complete("UPDATE 7")+msg('I', "")+"Z\x00\x00\x00\x05T",
		complete("INSERT 0 3")+"Z\x00\x00\x00\x05E"))
	send(t, c.SendQuery("SELECT ...; UPDATE ...;"))
	if c.TransactionStatus() != TxActive {
		t.Error("not active while a command runs")
	}
	wantError(t, c.SendQuery("SELECT 1"), "another command is already in progress")

	r := get(t, c)
	if r.Status != TuplesOK || r.NumRows() != 2 || len(r.Columns) != 2 || r.Columns[1].Name != "b" || r.Columns[0].TypeOID != 25 ||
		r.Columns[0].TypeLen != -1 || r.Columns[0].TypeMod != -1 || r.Tag != "SELECT 2" || r.CmdTuples() != "2" {
		t.Errorf("result %+v", r)
	}
	if string(r.Value(0, 1)) != "x" || r.Value(1, 0) != nil || r.Value(1, 1) == nil || len(r.Value(1, 1)) != 0 || len(r.Row(1)) != 2 {
		t.Errorf("cells %q: NULL is nil, the empty string is not", r.rows)
	}
	if r := get(t, c); r.Status != CommandOK || r.RowsAffected() != 7 {
		t.Errorf("second result %+v", r)
	}
	if r := get(t, c); r.Status != EmptyQuery {
		t.Errorf("third result %+v", r)
	}
	if r := get(t, c); r != nil || c.TransactionStatus() != TxInTrans {
		t.Errorf("after the last result: %+v, %v", r, c.TransactionStatus())
	}
	if r := get(t, c); r != nil {
		t.Error("GetResult without a command must return nil")
	}

	send(t, c.SendQuery("INSERT"))
	last, err := c.GetResultLast(testContext(t))
	if err != nil || last.RowsAffected() != 3 || c.TransactionStatus() != TxInError {
		t.Errorf("last result %+v %v", last, err)
	}
}

func TestCmdTuples(t *testing.T) {
	for tag, want := range map[string]string{"INSERT 0 5": "5", "SELECT 0": "0", "MERGE 2": "2", "BEGIN": "", "CREATE TABLE": "", "FETCH 100": "100", "DELETE x": ""} {
		if got := (&Result{Tag: tag}).CmdTuples(); got != want {
			t.Errorf("%s: %q", tag, got)
		}
	}
}

func TestExtendedProtocolMessages(t *testing.T) {
	type m struct {
		typ  byte
		body string
	}
	got := make(chan []m, 3)
	c := connectTo(t, func(s *fakeSession) {
		for _, reply := range []string{
			parseComplete + bindComplete + rowDescription("x") + dataRow("v") + complete("SELECT 1") + readyIdle,
			parseComplete + readyIdle,
			bindComplete + msg('n', "") + complete("DELETE 1") + readyIdle,
		} {
			var msgs []m
			for {
				typ, body := s.recv()
				msgs = append(msgs, m{typ, body})
				if typ == 'S' || typ == 0 {
					break
				}
			}
			got <- msgs
			s.raw(reply)
		}
		s.drain()
	})
	check := func(what string, want []m) {
		t.Helper()
		if g := <-got; !reflect.DeepEqual(g, want) {
			t.Errorf("%s:\ngot  %q\nwant %q", what, g, want)
		}
	}
	allText := be16(1) + be16(0)
	run := []m{{'D', "P\x00"}, {'E', "\x00" + be32(0)}, {'S', ""}}

	v := "val"
	send(t, c.SendQueryParams("SELECT $1, $2", []uint32{23, 0}, []*string{&v, nil}))
	check("SendQueryParams", append([]m{
		{'P', "\x00SELECT $1, $2\x00" + be16(2) + be32(23) + be32(0)},
		{'B', "\x00\x00" + be16(0) + be16(2) + be32(3) + "val" + be32(0xffffffff) + allText}}, run...))
	if r := get(t, c); r.Status != TuplesOK || string(r.Value(0, 0)) != "v" {
		t.Errorf("result %+v", r)
	}
	if get(t, c) != nil {
		t.Error("more results")
	}

	send(t, c.SendPrepare("p1", "DELETE", nil))
	check("SendPrepare", []m{{'P', "p1\x00DELETE\x00" + be16(0)}, {'S', ""}})
	if r, _ := c.GetResultLast(testContext(t)); r == nil || r.Status != CommandOK {
		t.Errorf("prepare: %+v", r)
	}

	send(t, c.SendQueryPrepared("p1", strs("")))
	check("SendQueryPrepared", append([]m{{'B', "\x00p1\x00" + be16(0) + be16(1) + be32(0) + allText}}, run...))
	if r, _ := c.GetResultLast(testContext(t)); r == nil || r.Status != CommandOK || r.RowsAffected() != 1 {
		t.Errorf("execute: %+v", r)
	}

	wantError(t, c.SendQueryParams("x", nil, make([]*string, 65536)), "number of parameters must be between 0 and 65535")
	if err := c.SendQuery("a\x00b"); err == nil {
		t.Error("a query with a NUL byte was sent")
	}
}

func TestErrorFields(t *testing.T) {
	body := "SERROR\x00VERROR\x00C23505\x00Mdup\x00Dd\x00Hh\x00P8\x00p3\x00qiq\x00Wctx\x00ss\x00tt\x00cc\x00dd\x00nn\x00Ff.c\x00L12\x00Rfn\x00\x00"
	c := connectTo(t, answer(msg('E', body)+readyIdle, msg('E', errorBody("ERROR", "XX000", "x"))+readyIdle))
	send(t, c.SendQuery("SELECT nope"))
	r := get(t, c)
	if r.Status != FatalError || r.Err == nil {
		t.Fatalf("%+v", r)
	}
	want := Fields{Severity: "ERROR", SeverityNonLocalized: "ERROR", SQLState: "23505", Message: "dup", Detail: "d", Hint: "h",
		Position: 8, InternalPosition: 3, InternalQuery: "iq", Context: "ctx", Schema: "s", Table: "t", Column: "c",
		Datatype: "d", Constraint: "n", File: "f.c", Line: "12", Routine: "fn"}
	got := *r.Err
	got.raw = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fields %+v", got)
	}
	text := "ERROR:  dup\nLINE 1: SELECT nope\n               ^\nDETAIL:  d\nHINT:  h\nQUERY:  iq\nCONTEXT:  ctx\n"
	if r.ErrMsg != text || c.ErrorMessage() != strings.TrimSuffix(text, "\n") {
		t.Errorf("message:\n%s", r.ErrMsg)
	}
	if _, ok := r.Err.Lookup(DiagMessageDetail); !ok {
		t.Error("detail is present")
	}
	get(t, c)

	send(t, c.SendQuery("SELECT"))
	r = get(t, c)
	if _, ok := r.Err.Lookup(DiagMessageDetail); ok || c.ErrorMessage() != "ERROR:  x" {
		t.Errorf("second error: %q", c.ErrorMessage())
	}
	var none *Fields
	if _, ok := none.Lookup(DiagSQLState); ok {
		t.Error("nil fields")
	}
}

// The expected excerpts are psql's for the same statements.
func TestErrorPosition(t *testing.T) {
	ones := strings.Repeat("1", 40)
	for _, c := range []struct {
		query string
		pos   int
		want  string
	}{
		{"select\n\t 1,\n\t\tnope\n from x", 15, "LINE 3:   nope\n          ^\n"},
		{"select " + ones + ones + ", nope, " + ones, 90, "LINE 1: ...111111111111111111111111111111111111111111111111, nope, 1111...\n" + strings.Repeat(" ", 61) + "^\n"},
		{"select '日本', nope", 14, "LINE 1: select '日本', nope\n" + strings.Repeat(" ", 23) + "^\n"},
		{"abc", 4, "LINE 1: abc\n           ^\n"},
		{"abc", 9, ""},
	} {
		if got := errorPosition(c.query, c.pos, true); got != c.want {
			t.Errorf("%q at %d:\n%s\nwant:\n%s", c.query, c.pos, got, c.want)
		}
	}
}

func TestNotices(t *testing.T) {
	c := connectTo(t, answer(
		msg('N', errorBody("NOTICE", "00000", "one"))+complete("DO")+msg('N', errorBody("WARNING", "01000", "two"))+readyIdle+
			msg('E', errorBody("FATAL", "57P01", "bye"))))
	var got []string
	c.SetNoticeHandler(func(f *Fields) { got = append(got, f.Severity+" "+f.SQLState+" "+f.Message) })
	if _, err := c.Exec(testContext(t), "DO"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"NOTICE 00000 one", "WARNING 01000 two"}; len(got) < 2 || !reflect.DeepEqual(got[:2], want) {
		t.Errorf("notices %q", got)
	}
	// An error that belongs to no command is a notice too.
	for len(got) < 3 {
		<-c.Ready()
		send(t, c.ConsumeInput())
		c.IsBusy()
	}
	if got[2] != "FATAL 57P01 bye" || c.Status() != StatusOK {
		t.Errorf("idle error: %q", got)
	}
}

// What postgres_fdw reports when the remote backend is terminated: checked
// against the real thing, "invalid socket" included.
func TestConnectionLost(t *testing.T) {
	c := connectTo(t, func(s *fakeSession) {
		s.recv()
		s.send('E', errorBody("FATAL", "57P01", "terminating connection due to administrator command"))
	})
	send(t, c.SendQuery("SELECT 1"))
	r, err := c.GetResultLast(testContext(t))
	if err != nil {
		t.Fatal(err)
	}
	lost := serverClosedMsg + "\ninvalid socket"
	if r.Status != FatalError || r.Err != nil || r.ErrMsg != lost+"\n" {
		t.Errorf("last result: %q", r.ErrMsg)
	}
	if got, want := c.ErrorMessage(), "FATAL:  terminating connection due to administrator command\n"+lost; got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if c.Status() != StatusBad || c.TransactionStatus() != TxUnknown || !c.PeerClosed() {
		t.Error("the connection must be bad now")
	}
	err = c.SendQuery("ABORT")
	if err == nil || !strings.HasSuffix(err.Error(), "no connection to the server") {
		t.Errorf("send on a broken connection: %v", err)
	}
	if r := get(t, c); r != nil {
		t.Errorf("result on a broken connection: %+v", r)
	}
	if err := c.ConsumeInput(); err == nil || !strings.HasSuffix(err.Error(), "connection not open") {
		t.Errorf("ConsumeInput: %v", err)
	}
}

// The server's last words are worth more than "broken pipe".
func TestWriteFailureReportsServerMessage(t *testing.T) {
	connected, closed := make(chan struct{}), make(chan struct{})
	c := connectTo(t, func(s *fakeSession) {
		<-connected
		s.send('E', errorBody("FATAL", "57P01", "terminating"))
		s.conn.Close()
		close(closed)
	})
	close(connected)
	<-closed
	for i := 0; ; i++ { // until the kernel has noticed the closed peer
		if _, err := c.stream.Write([]byte{0}); err != nil {
			break
		}
		if i > 1000 {
			t.Skip("writes to the closed connection do not fail")
		}
		time.Sleep(time.Millisecond)
	}
	send(t, c.SendQuery("SELECT 1"))
	if !c.writeFailed {
		t.Fatal("the write should have failed")
	}
	r, err := c.GetResultLast(testContext(t))
	if err != nil || r.Status != FatalError {
		t.Fatalf("%+v %v", r, err)
	}
	if msg := c.ErrorMessage(); !strings.Contains(msg, "FATAL:  terminating") {
		t.Errorf("message %q", msg)
	}
}

func TestProtocolViolations(t *testing.T) {
	for _, c := range []struct{ reply, want string }{
		{dataRow("x"), "server sent data (\"D\" message) without prior row description (\"T\" message)\n"},
		{rowDescription("a") + dataRow("x", "y"), "unexpected field count in \"D\" message\n"},
		{rowDescription("a") + msg('D', be16(1)+be32(9)+"x"), "insufficient data in \"D\" message\n"},
		{rowDescription("a") + msg('D', be16(1)+be32(1)+"xyz"), "message contents do not agree with length in message type \"D\"\n"},
		{msg('T', be16(3)+"a\x00"), "insufficient data in \"T\" message\n"},
		{msg('y', ""), "unexpected response from server; first received character was \"y\"\n"},
	} {
		conn := connectTo(t, answer(c.reply+complete("SELECT 1")+readyIdle, complete("OK")+readyIdle))
		send(t, conn.SendQuery("SELECT"))
		r := get(t, conn)
		if r.Status != FatalError || r.Err != nil || r.ErrMsg != c.want {
			t.Errorf("%q: %v %q", c.reply, r.Status, r.ErrMsg)
		}
		// The connection survives.
		if r, err := conn.Exec(testContext(t), "x"); err != nil || r.Tag != "OK" {
			t.Errorf("%q: afterwards %+v %v", c.reply, r, err)
		}
	}
}

func TestLostSynchronization(t *testing.T) {
	for reply, want := range map[string]string{
		"D\x00\x00\x00\x03":     `lost synchronization with server: got message type "D", length 3`,
		"C\x7f\x00\x00\x00abcd": `lost synchronization with server: got message type "C", length 2130706432`,
		"D\xff\xff\xff\xffabcd": `lost synchronization with server: got message type "D", length -1`,
	} {
		c := connectTo(t, answer(complete("A")+reply))
		send(t, c.SendQuery("SELECT"))
		if r := get(t, c); r.Tag != "A" {
			t.Errorf("the message before must arrive, got %+v", r)
		}
		if r := get(t, c); r.Status != FatalError || r.ErrMsg != want+"\n" || c.Status() != StatusBad {
			t.Errorf("got %q", r.ErrMsg)
		}
	}
}

func TestContextEndsWaitOnly(t *testing.T) {
	proceed := make(chan struct{})
	c := connectTo(t, func(s *fakeSession) {
		s.recv()
		<-proceed
		s.raw(complete("DONE") + readyIdle)
		s.drain()
	})
	send(t, c.SendQuery("SELECT pg_sleep(1)"))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if r, err := c.GetResult(ctx); !errors.Is(err, context.DeadlineExceeded) || r != nil {
		t.Fatalf("%+v %v", r, err)
	}
	if c.Status() != StatusOK || c.TransactionStatus() != TxActive || !c.IsBusy() {
		t.Error("the command must still be in progress")
	}
	close(proceed)
	if r := get(t, c); r.Tag != "DONE" {
		t.Errorf("%+v", r)
	}
}

func TestExecDiscardsPendingResults(t *testing.T) {
	c := connectTo(t, answer(
		complete("A")+complete("B")+readyIdle, complete("C")+complete("D")+readyIdle,
		msg('H', "\x00"+be16(1)+be16(0))+msg('d', "1\n")+msg('c', "")+complete("COPY 1")+readyIdle, complete("E")+readyIdle))
	send(t, c.SendQuery("1"))
	if r, err := c.Exec(testContext(t), "2"); err != nil || r.Tag != "D" {
		t.Errorf("%+v %v", r, err)
	}
	if r, err := c.Exec(testContext(t), "COPY TO"); err != nil || r.Status != CopyOut {
		t.Errorf("%+v %v", r, err)
	}
	if r, err := c.Exec(testContext(t), "3"); err != nil || r.Tag != "E" {
		t.Errorf("after COPY: %+v %v", r, err)
	}
}

// The pattern of an Append over several foreign scans: send on all
// connections, then take the results as they arrive.
func TestReadyChannel(t *testing.T) {
	var proceed [2]chan struct{}
	var conns [2]*Conn
	for i := range conns {
		proceed[i] = make(chan struct{})
		conns[i] = connectTo(t, func(s *fakeSession) {
			s.recv()
			<-proceed[i]
			s.raw(rowDescription("i") + dataRow(fmt.Sprint(i)))
			s.raw(complete("SELECT 1") + readyIdle)
			s.drain()
		})
		send(t, conns[i].SendQuery("SELECT"))
	}
	ready := func(c *Conn) bool {
		select {
		case <-c.Ready():
			return true
		default:
			return false
		}
	}
	if ready(conns[0]) || ready(conns[1]) {
		t.Error("ready without input")
	}
	for _, i := range []int{1, 0} {
		close(proceed[i])
		for conns[i].IsBusy() {
			select {
			case <-conns[i].Ready():
			case <-conns[1-i].Ready():
				if i == 1 {
					t.Fatal("the wrong connection is ready")
				}
			}
			send(t, conns[i].ConsumeInput())
		}
		if r := get(t, conns[i]); string(r.Value(0, 0)) != fmt.Sprint(i) {
			t.Errorf("connection %d: %q", i, r.Value(0, 0))
		}
		if get(t, conns[i]) != nil || ready(conns[i]) {
			t.Error("everything was taken, so nothing is ready")
		}
	}
}

// A server that sends more than is read must be slowed down, not buffered.
func TestReaderIsBounded(t *testing.T) {
	const rows, size = 400, 64 << 10
	value := strings.Repeat("v", size)
	c := connectTo(t, func(s *fakeSession) {
		s.recv()
		s.raw(rowDescription("v"))
		for range rows {
			s.raw(dataRow(value))
		}
		s.raw(complete("SELECT 400") + readyIdle)
		s.drain()
	})
	send(t, c.SendQuery("SELECT"))
	queued := func() int {
		c.inbox.mu.Lock()
		defer c.inbox.mu.Unlock()
		return c.inbox.bytes
	}
	for deadline := time.Now().Add(5 * time.Second); queued() < queueLimit && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if n := queued(); n < queueLimit || n > queueLimit+size+100 {
		t.Errorf("%d bytes queued, limit %d", n, queueLimit)
	}
	r := get(t, c)
	if r.NumRows() != rows {
		t.Fatalf("%d rows", r.NumRows())
	}
	for i := range rows {
		if string(r.Value(i, 0)) != value {
			t.Fatalf("row %d is damaged", i)
		}
	}
}

func TestCloseStopsReader(t *testing.T) {
	c := connectTo(t, func(s *fakeSession) {
		s.recv()
		row := dataRow(strings.Repeat("v", 1<<16))
		for range 200 {
			if _, err := s.conn.Write([]byte(row)); err != nil {
				return
			}
		}
	})
	send(t, c.SendQuery("SELECT"))
	<-c.Ready()
	stopped := make(chan struct{})
	in := c.inbox
	go func() { // put returns false as soon as the inbox is closed
		for in.put(message{typ: 'x', payload: make([]byte, queueLimit)}) {
		}
		close(stopped)
	}()
	c.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("a full queue keeps the reader after Close")
	}
}

func TestPeerClosed(t *testing.T) {
	if !CanDetectPeerClose {
		t.Skip("not supported here")
	}
	leave := make(chan struct{})
	c := connectTo(t, func(s *fakeSession) {
		<-leave
		s.send('N', errorBody("NOTICE", "00000", "unread"))
	})
	if c.PeerClosed() {
		t.Error("closed too early")
	}
	close(leave)
	for deadline := time.Now().Add(5 * time.Second); !c.PeerClosed(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("not noticed")
		}
	}
	if c.Status() != StatusOK {
		t.Error("PeerClosed must not change the status")
	}
}

func TestStringHidesSecrets(t *testing.T) {
	c := &Conn{cfg: &config{opts: optionValues{"password": "hunter2"}}}
	c.pid = 5
	if s := fmt.Sprintf("%v %+v %#v", c, c, c); strings.Contains(s, "hunter2") || !strings.Contains(s, "pid 5") {
		t.Error(s)
	}
}

func TestSendQueryAhead(t *testing.T) {
	c := connectTo(t, func(s *fakeSession) {
		s.recv()
		s.recv()
		s.raw(msg('E', errorBody("ERROR", "42601", "bad")) + msg('Z', "T") + complete("FETCH 0") + readyIdle)
	})
	if c.SendQueryAhead("FETCH") == nil {
		t.Error("sent ahead without a command in progress")
	}
	send(t, c.SendQuery("DECLARE"))
	send(t, c.SendQueryAhead("FETCH"))
	if c.NextCommand() {
		t.Error("the first command is not finished")
	}
	r, err := c.GetResultLast(testContext(t))
	if err != nil || r.Status != FatalError || r.Err.SQLState != "42601" {
		t.Fatalf("first command: %+v, %v", r, err)
	}
	if c.TransactionStatus() != TxActive || c.SendQuery("SELECT") == nil {
		t.Error("the second command is in progress")
	}
	if !c.NextCommand() || c.NextCommand() {
		t.Error("there is one more command")
	}
	if r, err = c.GetResultLast(testContext(t)); err != nil || r.Status != CommandOK || r.Tag != "FETCH 0" {
		t.Errorf("second command: %+v, %v", r, err)
	}
	if c.TransactionStatus() != TxIdle || c.NextCommand() {
		t.Error("nothing is left")
	}
}
