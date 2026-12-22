package replication

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/libpq"
)

// sentQueries lists the queries in a subscriber → publisher byte stream.
func sentQueries(t *testing.T, stream []byte) []string {
	t.Helper()
	var out []string
	r := libpq.NewFrameReader(bytes.NewReader(stream))
	for {
		f, err := r.ReadFrame()
		if err != nil {
			return out
		}
		out = append(out, strings.TrimRight(string(f.Payload), "\x00"))
	}
}

// TestRunTableSyncUsesSyncSlotSnapshot pins LogicalRepSyncTableStart's
// protocol: the copy runs in the transaction that created the sync slot with
// SNAPSHOT 'use', the slot's consistent point is the sync LSN, and the slot
// is dropped at the end. A table left in state d first drops the slot of the
// earlier attempt, which need not exist. M0149-0069a2.
func TestRunTableSyncUsesSyncSlotSnapshot(t *testing.T) {
	for _, retry := range []bool{false, true} {
		ps := catalog.NewPubSub()
		if _, err := ps.CreateSubscription("sub1", "x", []string{"p"}, "", true); err != nil {
			t.Fatal(err)
		}
		oid := ps.SubscriptionOID("sub1")

		var pub bytes.Buffer
		w := libpq.NewFrameWriter(&pub)
		done := func(tag string) {
			_ = w.WriteCommandComplete(tag)
			_ = w.WriteReadyForQuery(libpq.TxStatusIdle)
			_ = w.Flush()
		}
		want := []string{
			"BEGIN READ ONLY ISOLATION LEVEL REPEATABLE READ",
			`CREATE_REPLICATION_SLOT "pg_1_sync_2_3" LOGICAL pgoutput (SNAPSHOT 'use')`,
			"COPY public.items TO STDOUT",
			"COMMIT",
			`DROP_REPLICATION_SLOT "pg_1_sync_2_3" WAIT`,
		}
		if retry {
			if _, err := ps.AddSubscriptionRel(oid, 16400); err != nil {
				t.Fatal(err)
			}
			if _, err := ps.AdvanceSubscriptionRel(oid, 16400, catalog.SubRelStateDataCopy, 0); err != nil {
				t.Fatal(err)
			}
			_ = w.WriteErrorResponse([]libpq.ErrorField{
				{Code: 'S', Value: "ERROR"}, {Code: 'C', Value: "42704"},
				{Code: 'M', Value: `replication slot "pg_1_sync_2_3" does not exist`}})
			_ = w.WriteReadyForQuery(libpq.TxStatusIdle)
			want = append([]string{`DROP_REPLICATION_SLOT "pg_1_sync_2_3" WAIT`}, want...)
		}
		done("BEGIN")
		_ = w.WriteRowDescription([]libpq.FieldDescription{{Name: "slot_name"}, {Name: "consistent_point"}, {Name: "snapshot_name"}, {Name: "output_plugin"}})
		_ = w.WriteDataRow([][]byte{[]byte("pg_1_sync_2_3"), []byte("1/ABCD"), nil, []byte("pgoutput")})
		done("CREATE_REPLICATION_SLOT")
		pub.Write(pubRespond(t, []string{"1", "2"}))
		done("COMMIT")
		done("DROP_REPLICATION_SLOT")

		var sent bytes.Buffer
		rows, err := RunTableSync(TableSyncConfig{
			PubSub: ps, SubName: "sub1", SubOID: oid, RelOID: 16400, Relname: "public.items",
			SyncSlot: "pg_1_sync_2_3", From: &recordingLineWriter{},
			Reader: libpq.NewFrameReader(&pub), Writer: libpq.NewFrameWriter(&sent),
		})
		if err != nil || rows != 2 {
			t.Fatalf("retry=%v: rows=%d err=%v", retry, rows, err)
		}
		if got := sentQueries(t, sent.Bytes()); !reflect.DeepEqual(got, want) {
			t.Errorf("retry=%v: sent\n%s\nwant\n%s", retry, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		sr, _ := ps.LookupSubscriptionRel(oid, 16400)
		if sr.State != catalog.SubRelStateSyncDone || sr.LSN != 0x1_0000_ABCD {
			t.Errorf("retry=%v: state %s at %X, want s at 10000ABCD", retry, sr.State, sr.LSN)
		}
	}
}

// TestRunTableSyncSlotFailureLeavesStateD: without a slot there is no copy,
// and state d tells the next attempt and DROP SUBSCRIPTION to clean up.
func TestRunTableSyncSlotFailureLeavesStateD(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("sub1", "x", []string{"p"}, "", true); err != nil {
		t.Fatal(err)
	}
	var pub bytes.Buffer
	w := libpq.NewFrameWriter(&pub)
	_ = w.WriteCommandComplete("BEGIN")
	_ = w.WriteReadyForQuery(libpq.TxStatusIdle)
	_ = w.WriteErrorResponse([]libpq.ErrorField{{Code: 'S', Value: "ERROR"}, {Code: 'C', Value: "53400"}, {Code: 'M', Value: "all replication slots are in use"}})
	_ = w.WriteReadyForQuery(libpq.TxStatusIdle)
	_ = w.Flush()
	from := &recordingLineWriter{}
	_, err := RunTableSync(TableSyncConfig{
		PubSub: ps, SubOID: ps.SubscriptionOID("sub1"), RelOID: 16400, Relname: "public.items", SyncSlot: "slot",
		From: from, Reader: libpq.NewFrameReader(&pub), Writer: libpq.NewFrameWriter(&bytes.Buffer{}),
	})
	if err == nil || err.Error() != `could not create replication slot "slot": ERROR:  all replication slots are in use` {
		t.Errorf("err = %v", err)
	}
	if sr, _ := ps.LookupSubscriptionRel(ps.SubscriptionOID("sub1"), 16400); sr.State != catalog.SubRelStateDataCopy || len(from.lines) != 0 {
		t.Errorf("state %s, %d rows copied; want d and none", sr.State, len(from.lines))
	}
}

// TestApplyLauncherHoldWorker: no apply worker runs between HoldWorker and
// its release, so nothing is confirmed past a running copy's sync LSN.
func TestApplyLauncherHoldWorker(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("s", "host=127.0.0.1 port=1", []string{"p"}, "", true); err != nil {
		t.Fatal(err)
	}
	starts, stops := make(chan struct{}, 10), make(chan struct{}, 10)
	l := NewApplyLauncher(ApplyLauncherConfig{
		PubSub: ps, PollInterval: 5 * time.Millisecond,
		LaunchFn: func(ctx context.Context, _ ApplyLauncherConfig, _ catalog.Subscription) error {
			starts <- struct{}{}
			<-ctx.Done()
			stops <- struct{}{}
			return errors.Join(ctx.Err())
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.Run(ctx)
	<-starts
	first := l.HoldWorker(ps.SubscriptionOID("s"))
	second := l.HoldWorker(ps.SubscriptionOID("s"))
	select {
	case <-stops:
	default:
		t.Fatal("HoldWorker returned before the worker had stopped")
	}
	first()
	first() // releasing twice counts once
	select {
	case <-starts:
		t.Fatal("a worker started while one hold was left")
	case <-time.After(100 * time.Millisecond):
	}
	second()
	select {
	case <-starts:
	case <-time.After(5 * time.Second):
		t.Fatal("no worker started after the release")
	}
}
