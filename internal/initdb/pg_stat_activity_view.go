package initdb

import (
	"time"

	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/catalog"
)

// activityTimestamptz renders a registry timestamp (RFC 3339, UTC) as a
// timestamptz cell — backend_start, xact_start, query_start and state_change
// are timestamptz in pg_stat_activity (pg_stat_get_activity), so `now() -
// backend_start` is an interval. An unset one is SQL NULL. M0095-0004c3.
func activityTimestamptz(v string) string {
	if v == "" {
		return catalog.VirtualNull
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return catalog.VirtualNull
	}
	return t.UTC().Format("2006-01-02 15:04:05.999999-07")
}

// numericPIDOrNull returns pid unchanged when it is a non-empty decimal
// integer (regular client backends use monotonic numeric pids), or
// catalog.VirtualNull (SQL NULL) otherwise. Background-worker pids such as
// "cp-0" are non-numeric and would fail an int4 decode, so they surface as
// NULL in the int4 pid column. VirtualNull is the only correct sentinel
// for an int4 column — an empty string falls through TypedVirtualCell's
// int4 branch (strconv.ParseInt fails) and lands as a StringConst, which
// the Go pq driver rejects with "parsing "": invalid syntax".
func numericPIDOrNull(pid string) string {
	if pid == "" {
		return catalog.VirtualNull
	}
	for _, r := range pid {
		if r < '0' || r > '9' {
			return catalog.VirtualNull
		}
	}
	return pid
}

// nullIfEmpty is SQL NULL for a column the registry leaves unset: PG's
// pg_stat_get_activity returns NULL for a backend with no database (a
// physical walsender), no transaction, no query yet, no wait, no xid and no
// xmin, not an empty string. M0149-0078c. An auxiliary process such as the
// walreceiver also has no user, client address or port, and no state
// (STATE_UNDEFINED), so state and state_change are NULL. M0149-0078f.
func nullIfEmpty(v string) string {
	if v == "" {
		return catalog.VirtualNull
	}
	return v
}

// registerPgStatActivityView registers the pg_catalog.pg_stat_activity
// virtual view (M0022 Stage A).
func registerPgStatActivityView(cat *catalog.InMemory, reg *activity.Registry) error {
	tbl := &catalog.Table{
		Schema:  "pg_catalog",
		Name:    "pg_stat_activity",
		Virtual: true,
		Columns: []catalog.Column{
			{Name: "datid", Type: catalog.Type{Name: "text"}},
			{Name: "datname", Type: catalog.Type{Name: "text"}},
			// pid / leader_pid are int4 in PostgreSQL. Typing them as int4 (not
			// text) lets pg_locks JOIN pg_stat_activity USING (pid) match — the
			// pg_locks.pid column is int4, and a text↔int4 join silently yields
			// zero rows. Non-numeric internal pids (background workers such as
			// "cp-0") are emitted as NULL so the int4 decode never fails.
			// M0100-0006b.
			{Name: "pid", Type: catalog.Type{Name: "int4"}},
			{Name: "leader_pid", Type: catalog.Type{Name: "int4"}},
			{Name: "usesysid", Type: catalog.Type{Name: "text"}},
			{Name: "usename", Type: catalog.Type{Name: "text"}},
			{Name: "application_name", Type: catalog.Type{Name: "text"}},
			{Name: "client_addr", Type: catalog.Type{Name: "text"}},
			{Name: "client_hostname", Type: catalog.Type{Name: "text"}},
			{Name: "client_port", Type: catalog.Type{Name: "text"}},
			{Name: "backend_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "xact_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "query_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "state_change", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "wait_event_type", Type: catalog.Type{Name: "text"}},
			{Name: "wait_event", Type: catalog.Type{Name: "text"}},
			{Name: "state", Type: catalog.Type{Name: "text"}},
			{Name: "backend_xid", Type: catalog.Type{Name: "text"}},
			{Name: "backend_xmin", Type: catalog.Type{Name: "text"}},
			{Name: "query", Type: catalog.Type{Name: "text"}},
			{Name: "backend_type", Type: catalog.Type{Name: "text"}},
		},
	}
	tbl.VirtualRows = func() [][]string {
		if reg == nil {
			return nil
		}
		snap := reg.Snapshot()
		rows := make([][]string, 0, len(snap))
		for _, b := range snap {
			rows = append(rows, []string{
				nullIfEmpty(b.DatID),
				nullIfEmpty(b.DatName),
				numericPIDOrNull(b.PID),
				catalog.VirtualNull, // leader_pid: always NULL
				nullIfEmpty(b.UserSysID),
				nullIfEmpty(b.UserName),
				b.ApplicationName,
				nullIfEmpty(b.ClientAddr),
				"", // client_hostname: always NULL
				nullIfEmpty(b.ClientPort),
				activityTimestamptz(b.BackendStart),
				activityTimestamptz(b.XactStart),
				activityTimestamptz(b.QueryStart),
				activityTimestamptz(b.StateChange),
				nullIfEmpty(b.WaitEventType),
				nullIfEmpty(b.WaitEvent),
				nullIfEmpty(b.State),
				nullIfEmpty(b.BackendXID),
				nullIfEmpty(b.BackendXMin),
				b.Query,
				upstreamBackendType(b.BackendType),
			})
		}
		return rows
	}
	return cat.RegisterVirtualTable(tbl)
}

// upstreamBackendType maps the registry's internal backend-type codes to the
// literals vanilla PostgreSQL exposes in pg_stat_activity.backend_type
// (upstream src/backend/utils/activity/backend_status.c GetBackendType /
// pgstat_get_backend_desc): e.g. "client backend" with a space, not
// "client_backend". Unknown codes pass through unchanged.
func upstreamBackendType(t string) string {
	if t == "client_backend" {
		return "client backend"
	}
	return t
}
