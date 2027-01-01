package postmaster

import (
	"testing"

	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/executor"
)

// P1 of docs/design/parallel-query/10-roadmap.md — the parallel GUCs must
// reach execution. Before this stage every one of them was accepted by SET and
// read by nothing.
//
// The readers follow the sessionStatsTarget shape: three layers of defensive
// fallback (nil registry / unregistered GUC / unparseable value). What matters
// per reader is which value each layer falls back TO — a wrong default here is
// silent, so each case below states the direction it protects.

func TestSessionMaxParallelWorkersPerGather(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  string // "" ⇒ leave at boot default (4, goopg deliberate; PG ships 2)
		want int
	}{
		{name: "unset-default", set: "", want: 4},
		{name: "explicit-zero-disables", set: "0", want: 0},
		{name: "four", set: "4", want: 4},
		{name: "max", set: "1024", want: 1024},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
			if tc.set != "" {
				if err := sess.Set("max_parallel_workers_per_gather", tc.set, false); err != nil {
					t.Fatalf("Set(%q): %v", tc.set, err)
				}
			}
			if got := sessionMaxParallelWorkersPerGather(sess); got != tc.want {
				t.Errorf("= %d, want %d", got, tc.want)
			}
		})
	}
	// A nil registry must read as "serial", never as "some default degree of
	// parallelism" — the several NewContext() sites that pass no session
	// (COPY, DDL) rely on this.
	if got := sessionMaxParallelWorkersPerGather(nil); got != 0 {
		t.Errorf("nil registry = %d, want 0 (serial)", got)
	}
}

func TestSessionMaxParallelWorkers(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	if got := sessionMaxParallelWorkers(sess); got != 8 {
		t.Errorf("default = %d, want 8 (PG 18.3)", got)
	}
	if err := sess.Set("max_parallel_workers", "0", false); err != nil {
		t.Fatalf("Set(0): %v", err)
	}
	if got := sessionMaxParallelWorkers(sess); got != 0 {
		t.Errorf("after SET 0 = %d, want 0", got)
	}
	if got := sessionMaxParallelWorkers(nil); got != 0 {
		t.Errorf("nil registry = %d, want 0 (serial)", got)
	}
}

// TestSessionMinParallelTableScanSize pins both the unit and the fallback
// direction. The value is in BLOCKS as of P0, and an unreadable GUC must fall
// back to PG's 1024-block default — NOT to zero, which would mean "every
// relation qualifies for a parallel path", the unsafe direction.
func TestSessionMinParallelTableScanSize(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	if got := sessionMinParallelTableScanSize(sess); got != 1024 {
		t.Errorf("default = %d blocks, want 1024 (8MB / BLCKSZ)", got)
	}
	// A byte-suffixed SET is converted to blocks by the GUC layer, so the
	// reader sees a plain block count and must not try to parse a suffix.
	if err := sess.Set("min_parallel_table_scan_size", "16MB", false); err != nil {
		t.Fatalf("Set(16MB): %v", err)
	}
	if got := sessionMinParallelTableScanSize(sess); got != 2048 {
		t.Errorf("after SET 16MB = %d blocks, want 2048", got)
	}
	if got := sessionMinParallelTableScanSize(nil); got != 1024 {
		t.Errorf("nil registry = %d, want 1024 (PG default, not 0)", got)
	}
}

func TestSessionParallelLeaderParticipation(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	if !sessionParallelLeaderParticipation(sess) {
		t.Error("default should be on (PG 18.3)")
	}
	if err := sess.Set("parallel_leader_participation", "off", false); err != nil {
		t.Fatalf("Set(off): %v", err)
	}
	if sessionParallelLeaderParticipation(sess) {
		t.Error("after SET off should be false")
	}
	if !sessionParallelLeaderParticipation(nil) {
		t.Error("nil registry should keep PG's default of on")
	}
}

// TestSessionDebugParallelQuery also exercises the P0 synonym work end to end:
// a user writing `SET debug_parallel_query = true` must be observed here as
// the canonical "on".
func TestSessionDebugParallelQuery(t *testing.T) {
	for _, tc := range []struct{ set, want string }{
		{"", "off"},
		{"on", "on"},
		{"off", "off"},
		{"regress", "regress"},
		{"true", "on"},   // P0 hidden synonym
		{"1", "on"},      // P0 hidden synonym
		{"false", "off"}, // P0 hidden synonym
	} {
		name := tc.set
		if name == "" {
			name = "unset-default"
		}
		t.Run(name, func(t *testing.T) {
			sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
			if tc.set != "" {
				if err := sess.Set("debug_parallel_query", tc.set, false); err != nil {
					t.Fatalf("Set(%q): %v", tc.set, err)
				}
			}
			if got := sessionDebugParallelQuery(sess); got != tc.want {
				t.Errorf("= %q, want %q", got, tc.want)
			}
		})
	}
	if got := sessionDebugParallelQuery(nil); got != "off" {
		t.Errorf("nil registry = %q, want %q", got, "off")
	}
}

// TestSessionLimits: what operators read follows the settings of the session.
func TestSessionLimits(t *testing.T) {
	sess := misc.NewSessionRegistry(misc.BuildDefaultRegistry())
	limits := func() executor.ExecLimits { return *sessionLimits(sess) }
	set := func(name, val string) {
		if err := sess.Set(name, val, false); err != nil {
			t.Fatalf("Set(%s=%s): %v", name, val, err)
		}
	}
	set("work_mem", "1MB")
	if got := limits().WorkMem; got != 1<<20 {
		t.Errorf("WorkMem = %d", got)
	}
	set("work_mem", "64kB")
	set("default_statistics_target", "5")
	set("max_parallel_workers", "6")
	set("min_parallel_table_scan_size", "16MB")
	set("parallel_leader_participation", "off")
	set("jit", "off") // a pointer otherwise, see TestJitSettings
	want := executor.ExecLimits{WorkMem: 64 << 10, StatsTarget: 5, MaxParallelWorkers: 6, MinParallelTableScanBlocks: 2048}
	if got := limits(); got != want {
		t.Errorf("limits = %+v, want %+v", got, want)
	}
}
