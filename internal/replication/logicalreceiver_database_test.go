package replication

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/libpq"
)

// TestPublisherConnSendsDatabase pins M0149-0073b against PG 18.3's
// libpqrcv_connect: the subscription conninfo's dbname reaches the
// publisher as the startup packet's database parameter, so every
// connection a subscription makes (apply worker, table sync,
// fetch_table_list, the publication check) runs in that database. goopg
// never sent it, so a publisher in another database of the node
// (100_bugs.pl bug #16643) was looked up in the user-name database.
func TestPublisherConnSendsDatabase(t *testing.T) {
	if got := subscriptionConninfoDBName("port=5533 host=127.0.0.1 user=postgres dbname=d1"); got != "d1" {
		t.Errorf("dbname = %q, want d1", got)
	}
	if got := subscriptionConninfoDBName("host=h port=1"); got != "" {
		t.Errorf("no dbname = %q, want empty", got)
	}
	l := &ApplyLauncher{cfg: ApplyLauncherConfig{User: "postgres"}}
	if cfg := l.publisherConfig("host=127.0.0.1 port=1 dbname='d2'", "s"); cfg.Database != "d2" {
		t.Errorf("publisherConfig Database = %q, want d2", cfg.Database)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			got <- nil
			return
		}
		defer c.Close()
		fr, fw := libpq.NewFrameReader(c), libpq.NewFrameWriter(c)
		_, payload, err := fr.ReadStartupPacket()
		if err != nil {
			got <- nil
			return
		}
		got <- payload
		_ = fw.WriteAuthenticationOk()
		_ = fw.WriteReadyForQuery(libpq.TxStatusIdle)
		_ = fw.Flush()
		if err := answerSecureSearchPath(fr, fw); err != nil {
			t.Error(err)
			return
		}
		_, _ = fr.ReadFrame() // Terminate / EOF
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pc, err := OpenPublisherConn(ctx, LogicalReceiverConfig{PrimaryAddr: ln.Addr().String(), User: "postgres", Database: "d1",
		Options: subscriptionConninfoOptions("host=h options='-c log_statement_stats=on'")})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	payload := <-got
	if !bytes.Contains(payload, []byte("database\x00d1\x00")) {
		t.Errorf("startup packet %q lacks database=d1", payload)
	}
	// libpqrcv_connect: the conninfo's options, then its own settings.
	if !bytes.Contains(payload, []byte("options\x00-c log_statement_stats=on -c datestyle=ISO -c intervalstyle=postgres -c extra_float_digits=3\x00")) {
		t.Errorf("startup packet %q lacks the conninfo options", payload)
	}
	if !bytes.Contains(payload, []byte("replication\x00database\x00")) {
		t.Errorf("startup packet %q lacks replication=database", payload)
	}
}
