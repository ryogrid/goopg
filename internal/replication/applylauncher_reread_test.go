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
	quiet("the last restart")
}
