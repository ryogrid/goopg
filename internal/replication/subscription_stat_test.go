package replication

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq"
)

// TestLogicalReceiverWorkerStat pins the apply worker's pg_stat_subscription
// lifetime. PG's worker exits on any error and is started again, so each
// connection attempt is registered with a new pid, two are never registered
// at once, and none is left after the receiver stops. M0149-0081a.
func TestLogicalReceiverWorkerStat(t *testing.T) {
	subs := xlog.NewSubscribers()
	var pid uint32
	cfg := ApplyLauncherConfig{Subscribers: subs, NextPID: func() uint32 { pid++; return pid }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	attempts := 0
	rec := NewLogicalReceiver(LogicalReceiverConfig{
		PrimaryAddr:    "127.0.0.1:1", // refused: every attempt fails
		SlotName:       "s",
		Publications:   []string{"p"},
		InitialBackoff: time.Millisecond,
		MaxBackoff:     time.Millisecond,
		Apply:          executor.NewApplyWorker(nil, nil, nil),
		OpenStat: func() (*xlog.Subscriber, func()) {
			attempts++
			h, done := cfg.OpenWorkerStat(7, xlog.SubscriberWorkerApply, 0, 0)
			if got := subs.Snapshot(); len(got) != 1 || got[0].PID != uint32(attempts) || got[0].SubID != 7 {
				t.Errorf("attempt %d: workers = %+v", attempts, got)
			}
			if attempts == 3 {
				cancel()
			}
			return h, done
		},
	})
	done := make(chan error, 1)
	go func() { done <- rec.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the receiver did not stop")
	}
	if attempts != 3 {
		t.Errorf("%d attempts, want 3", attempts)
	}
	if got := subs.Snapshot(); len(got) != 0 {
		t.Errorf("workers left after the receiver stopped: %+v", got)
	}
}

// TestLogicalReceiverUpdatesStat: a WAL data frame records the received
// position and its send time, and only a keepalive also records the latest
// end (LogicalRepApplyLoop's UpdateWorkerStats calls). M0149-0081a.
func TestLogicalReceiverUpdatesStat(t *testing.T) {
	subs := xlog.NewSubscribers()
	rec := NewLogicalReceiver(LogicalReceiverConfig{Apply: executor.NewApplyWorker(nil, nil, nil)})
	rec.stat = subs.Register(xlog.SubscriberState{SubID: 7, PID: 1})
	rec.inXact.Store(true) // no subscription to check or tables to promote
	sent := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	if err := rec.handleCopyData(libpq.EncodeWALData(0x100, 0x180, sent, nil)); err != nil {
		t.Fatal(err)
	}
	got := subs.Snapshot()[0]
	if got.ReceivedLSN != 0x180 || !got.LastMsgSendTime.Equal(sent) || got.LastMsgReceiptTime.IsZero() ||
		got.LatestEndLSN != 0 || !got.LatestEndTime.IsZero() {
		t.Errorf("after WAL data: %+v", got)
	}

	// The reply needs a connection, so its error is expected here.
	_ = rec.handleCopyData(libpq.EncodeKeepalive(0x200, sent.Add(time.Second), false))
	got = subs.Snapshot()[0]
	if got.ReceivedLSN != 0x200 || got.LatestEndLSN != 0x200 || !got.LatestEndTime.Equal(sent.Add(time.Second)) {
		t.Errorf("after a keepalive: %+v", got)
	}
}
