package autovacuum

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/misc"
)

// tickLog gets a value for each round of the launcher.
type tickLog chan struct{}

func (c tickLog) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("launcher tick")) {
		c <- struct{}{}
	}
	return len(p), nil
}

// autovacuum_naptime takes a unit, and a reload changes it for a launcher that
// runs (HandleAutoVacLauncherInterrupts).
func TestNaptimeFollowsReload(t *testing.T) {
	reg := misc.BuildDefaultRegistry()
	set := func(v string) {
		t.Helper()
		if err := reg.Set("autovacuum_naptime", v, misc.SourceConfigFile); err != nil {
			t.Fatal(err)
		}
	}
	l := NewLauncher(nil, nil, catalog.NewInMemory())
	l.GUCs = reg
	set("1h")
	if got := l.napTime(); got != time.Hour {
		t.Fatalf("autovacuum_naptime = 1h: %v", got)
	}
	ticks := make(tickLog, 10)
	l.SetLogger(slog.New(slog.NewTextHandler(ticks, &slog.HandlerOptions{Level: slog.LevelDebug})))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Run(ctx) }()
	set("1s")
	select {
	case <-ticks:
	case <-time.After(20 * time.Second):
		t.Error("the launcher still sleeps for the old time")
	}
	cancel()
	<-done
}
