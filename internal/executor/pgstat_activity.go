package executor

import (
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/activity"
)

// The result columns of pg_stat_get_activity that the views select.
const (
	actDatid = iota
	actPid
	actUsesysid
	actApplicationName
	actState
	actQuery
	actWaitEventType
	actWaitEvent
	actXactStart
	actQueryStart
	actBackendStart
	actStateChange
	actClientAddr
	actClientHostname
	actClientPort
	actBackendXid
	actBackendXmin
	actBackendType
	actSSL
	actSSLVersion
	actSSLCipher
	actSSLBits
	actSSLClientDN
	actSSLClientSerial
	actSSLIssuerDN
	actGSSAuth
	actGSSPrinc
	actGSSEnc
	actGSSDelegation
	actLeaderPid
	actQueryID
	actColumns
)

// backendActivity is one row of pg_stat_get_activity, as cells of a virtual
// table, with the names that pg_stat_activity adds from its joins.
type backendActivity struct {
	cells            [actColumns]string
	datname, usename string
}

// backendActivityRows is pg_stat_get_activity (pgstatfuncs.c). role is the
// role that asks, 0 for one that may see everything. ctx is nil without a session.
func backendActivityRows(ctx *Context, reg *activity.Registry, im *catalog.InMemory, role uint32) []backendActivity {
	if reg == nil {
		return nil
	}
	orNull := func(v string) string {
		if v == "" {
			return catalog.VirtualNull
		}
		return v
	}
	var out []backendActivity
	for _, b := range reg.Snapshot() {
		r := backendActivity{datname: orNull(b.DatName), usename: orNull(b.UserName)}
		c := &r.cells
		for i := range c {
			c[i] = catalog.VirtualNull
		}
		if oid, ok := im.DatabaseDisplayOIDByName(b.DatName); ok {
			c[actDatid] = strconv.FormatUint(uint64(oid), 10)
		}
		if _, err := strconv.ParseInt(b.PID, 10, 32); err == nil {
			c[actPid] = b.PID // the background workers' are names like "cp-0"
		}
		userid, _ := im.RoleOID(b.UserName)
		if userid != 0 {
			c[actUsesysid] = strconv.FormatUint(uint64(userid), 10)
		}
		c[actApplicationName] = b.ApplicationName
		c[actBackendXid], c[actBackendXmin] = orNull(b.BackendXID), orNull(b.BackendXMin)
		if role != 0 && !im.HasPrivsOfRole(role, roleOIDPgReadAllStats) && (userid == 0 || !im.HasPrivsOfRole(role, userid)) {
			c[actQuery] = "<insufficient privilege>"
			out = append(out, r)
			continue
		}
		c[actState], c[actQuery] = orNull(b.State), b.Query
		c[actWaitEventType], c[actWaitEvent] = orNull(b.WaitEventType), orNull(b.WaitEvent)
		if b.BackendType != "walsender" {
			c[actXactStart] = activityTimestamp(b.XactStart)
		}
		c[actQueryStart] = activityTimestamp(b.QueryStart)
		if ctx != nil && !ctx.Now.IsZero() && b.PID == ctx.backendPID() {
			// They are now() and statement_timestamp() of the session.
			c[actXactStart] = timestampCell(ctx.Now)
			if !ctx.StatementNow.IsZero() {
				c[actQueryStart] = timestampCell(ctx.StatementNow)
			}
		}
		c[actBackendStart] = activityTimestamp(b.BackendStart)
		c[actStateChange] = activityTimestamp(b.StateChange)
		c[actClientAddr], c[actClientPort] = orNull(b.ClientAddr), orNull(b.ClientPort)
		c[actBackendType] = b.BackendType
		if b.BackendType == "client_backend" {
			c[actBackendType] = "client backend"
		}
		c[actSSL], c[actGSSAuth], c[actGSSEnc], c[actGSSDelegation] = "f", "f", "f", "f"
		out = append(out, r)
	}
	return out
}

// activityTimestamp turns a time of the registry into a timestamptz cell.
func activityTimestamp(v string) string {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return catalog.VirtualNull
	}
	return timestampCell(t)
}

func timestampCell(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05.999999-07") }

// ActivityViewRows makes the rows of pg_stat_activity, pg_stat_ssl or
// pg_stat_gssapi, which all select from pg_stat_get_activity(NULL).
func ActivityViewRows(ctx *Context, view string, reg *activity.Registry, im *catalog.InMemory, role uint32) [][]string {
	var out [][]string
	for _, r := range backendActivityRows(ctx, reg, im, role) {
		c := &r.cells
		var row []string
		switch view {
		case "pg_stat_activity":
			row = []string{c[actDatid], r.datname, c[actPid], c[actLeaderPid], c[actUsesysid], r.usename, c[actApplicationName],
				c[actClientAddr], c[actClientHostname], c[actClientPort], c[actBackendStart], c[actXactStart], c[actQueryStart],
				c[actStateChange], c[actWaitEventType], c[actWaitEvent], c[actState], c[actBackendXid], c[actBackendXmin],
				c[actQueryID], c[actQuery], c[actBackendType]}
		case "pg_stat_ssl":
			row = append([]string{c[actPid]}, c[actSSL:actSSLIssuerDN+1]...)
		case "pg_stat_gssapi":
			row = append([]string{c[actPid]}, c[actGSSAuth:actGSSDelegation+1]...)
		}
		if view != "pg_stat_activity" && c[actClientPort] == catalog.VirtualNull {
			continue
		}
		out = append(out, row)
	}
	return out
}

// activityViewRowsFor is ActivityViewRows for the current role; ok is false
// for every other view.
func activityViewRowsFor(ctx *Context, tbl *catalog.Table) (rows [][]string, ok bool) {
	if ctx == nil || tbl.Schema != "pg_catalog" {
		return nil, false
	}
	switch tbl.Name {
	case "pg_stat_activity", "pg_stat_ssl", "pg_stat_gssapi":
	default:
		return nil, false
	}
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, false
	}
	return ActivityViewRows(ctx, tbl.Name, ctx.Activity, im, currentRoleOID(im, ctx)), true
}

func pgStatGetActivity(ctx *Context, args []Datum) ([]Row, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, &ExecError{Code: "XX000", Message: "pg_stat_get_activity: catalog unavailable"}
	}
	cols, _ := catalog.LookupBuiltinSRFColumns("pg_stat_get_activity")
	var rows []Row
	for _, r := range backendActivityRows(ctx, ctx.Activity, im, currentRoleOID(im, ctx)) {
		if !args[0].IsNull() && r.cells[actPid] != strconv.FormatInt(args[0].Int, 10) {
			continue
		}
		row := make(Row, actColumns)
		for i, cell := range r.cells {
			d, err := evalExpr(optimizer.TypedVirtualCell(0, cell, cols.Types[i]), nil, ctx)
			if err != nil {
				return nil, err
			}
			row[i] = d
		}
		rows = append(rows, row)
	}
	return rows, nil
}
