package initdb

import (
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
)

// registerPgStatActivityView registers the pg_catalog.pg_stat_activity
// virtual view (M0022 Stage A).
func registerPgStatActivityView(cat *catalog.InMemory, reg *activity.Registry) error {
	tbl := &catalog.Table{
		Schema:  "pg_catalog",
		Name:    "pg_stat_activity",
		Virtual: true,
		Columns: []catalog.Column{
			{Name: "datid", Type: catalog.Type{Name: "oid"}},
			{Name: "datname", Type: catalog.Type{Name: "name"}},
			{Name: "pid", Type: catalog.Type{Name: "int4"}},
			{Name: "leader_pid", Type: catalog.Type{Name: "int4"}},
			{Name: "usesysid", Type: catalog.Type{Name: "oid"}},
			{Name: "usename", Type: catalog.Type{Name: "name"}},
			{Name: "application_name", Type: catalog.Type{Name: "text"}},
			{Name: "client_addr", Type: catalog.Type{Name: "inet"}},
			{Name: "client_hostname", Type: catalog.Type{Name: "text"}},
			{Name: "client_port", Type: catalog.Type{Name: "int4"}},
			{Name: "backend_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "xact_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "query_start", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "state_change", Type: catalog.Type{Name: "timestamptz"}},
			{Name: "wait_event_type", Type: catalog.Type{Name: "text"}},
			{Name: "wait_event", Type: catalog.Type{Name: "text"}},
			{Name: "state", Type: catalog.Type{Name: "text"}},
			{Name: "backend_xid", Type: catalog.Type{Name: "xid"}},
			{Name: "backend_xmin", Type: catalog.Type{Name: "xid"}},
			{Name: "query_id", Type: catalog.Type{Name: "int8"}},
			{Name: "query", Type: catalog.Type{Name: "text"}},
			{Name: "backend_type", Type: catalog.Type{Name: "text"}},
		},
	}
	tbl.VirtualRows = func() [][]string { return executor.ActivityViewRows(nil, tbl.Name, reg, cat, 0) }
	return cat.RegisterVirtualTable(tbl)
}
