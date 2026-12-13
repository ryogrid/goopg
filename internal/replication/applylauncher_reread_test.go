package replication

import (
	"context"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
)

// TestApplyLauncherRestartsOnParameterChange pins maybe_reread_subscription
// (worker.c): a change to a parameter that affects the publisher connection
// restarts the apply worker with the new value; a wake with no change, or a
// change the worker reads as it goes, does not. M0149-0080d.
func TestApplyLauncherRestartsOnParameterChange(t *testing.T) {
	ps := catalog.NewPubSub()
	if _, err := ps.CreateSubscription("s", "host=old", []string{"p1"}, "s", true); err != nil {
		t.Fatal(err)
	}
	started := make(chan catalog.Subscription, 8)
	l := NewApplyLauncher(ApplyLauncherConfig{
		PubSub:       ps,
		PollInterval: time.Hour, // only Wake reconciles
		LaunchFn: func(ctx context.Context, _ ApplyLauncherConfig, sub catalog.Subscription) error {
			started <- sub
			<-ctx.Done()
			return ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	defer func() { cancel(); <-done }()

	next := func(what string) catalog.Subscription {
		t.Helper()
		select {
		case sub := <-started:
			return sub
		case <-time.After(5 * time.Second):
			t.Fatalf("no worker start after %s", what)
			return catalog.Subscription{}
		}
	}
	quiet := func(what string) {
		t.Helper()
		l.Wake()
		select {
		case <-started:
			t.Fatalf("worker restarted after %s", what)
		case <-time.After(150 * time.Millisecond):
		}
	}
	next("launch")
	quiet("a wake with no change")
	_ = ps.SetSubscriptionRunAsOwner("s", true)
	quiet("run_as_owner")

	_ = ps.SetSubscriptionConninfo("s", "host=new")
	l.Wake()
	if sub := next("CONNECTION"); sub.Conninfo != "host=new" {
		t.Errorf("restarted with conninfo %q", sub.Conninfo)
	}
	_ = ps.SetSubscriptionPublications("s", []string{"p2"})
	l.Wake()
	if sub := next("SET PUBLICATION"); len(sub.Publications) != 1 || sub.Publications[0] != "p2" {
		t.Errorf("restarted with publications %v", sub.Publications)
	}
	_ = ps.SetSubscriptionSlotName("s", "other")
	l.Wake()
	next("SET (slot_name)")
	_ = ps.SetSubscriptionOwner("s", 4242)
	l.Wake()
	next("OWNER TO")
	if _, err := ps.RenameSubscription("s", "s2"); err != nil {
		t.Fatal(err)
	}
	l.Wake()
	if sub := next("RENAME TO"); sub.Name != "s2" || sub.SlotName != "other" {
		t.Errorf("restarted as %q with slot %q, want s2 / other", sub.Name, sub.SlotName)
	}
	quiet("the last restart")
}

// TestApplyLauncherNameSwap: workers follow their subscription's OID. After
// two subscriptions swap names, both restart, each under its new name with
// its own slot. M0149-0080e.
func TestApplyLauncherNameSwap(t *testing.T) {
	ps := catalog.NewPubSub()
	slots := map[uint32]string{}
	for _, n := range []string{"a", "b"} {
		sub, err := ps.CreateSubscription(n, "host=h", []string{"p"}, "slot_"+n, true)
		if err != nil {
			t.Fatal(err)
		}
		slots[sub.OID] = sub.SlotName
	}
	started := make(chan catalog.Subscription, 8)
	l := NewApplyLauncher(ApplyLauncherConfig{
		PubSub:       ps,
		PollInterval: time.Hour,
		LaunchFn: func(ctx context.Context, _ ApplyLauncherConfig, sub catalog.Subscription) error {
			started <- sub
			<-ctx.Done()
			return ctx.Err()
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); l.Run(ctx) }()
	defer func() { cancel(); <-done }()
	take := func(what string) map[uint32]string {
		t.Helper()
		names := map[uint32]string{}
		for len(names) < 2 {
			select {
			case sub := <-started:
				names[sub.OID] = sub.Name
				if sub.SlotName != slots[sub.OID] {
					t.Errorf("%s: %s has slot %q, want %q", what, sub.Name, sub.SlotName, slots[sub.OID])
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: only %v started", what, names)
			}
		}
		return names
	}
	before := take("launch")
	for _, r := range [][2]string{{"a", "tmp"}, {"b", "a"}, {"tmp", "b"}} {
		if _, err := ps.RenameSubscription(r[0], r[1]); err != nil {
			t.Fatal(err)
		}
	}
	l.Wake()
	for oid, name := range take("swap") {
		if name == before[oid] {
			t.Errorf("subscription %d restarted under its old name %q", oid, name)
		}
	}
}

// TestApplyLauncherStopBeforeStart: a worker stopped before it started
// still closes its done channel, which StopWorker waits for, and never runs.
// M0149-0080e.
func TestApplyLauncherStopBeforeStart(t *testing.T) {
	l := NewApplyLauncher(ApplyLauncherConfig{
		PubSub: catalog.NewPubSub(),
		LaunchFn: func(context.Context, ApplyLauncherConfig, catalog.Subscription) error {
			t.Error("a stopped worker was launched")
			return nil
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lw := &launchedWorker{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	l.runWorker(lw)
	select {
	case <-lw.done:
	default:
		t.Error("done was not closed")
	}
}
