package executor

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/adt/datetime"
	"github.com/goopg/goopg/internal/utils/misc"
)

func init() {
	dir := func(path string, missingOK bool) builtinSRFFunc {
		return func(ctx *Context, _ []Datum) ([]Row, error) { return lsDirFiles(ctx, path, missingOK) }
	}
	for name, fn := range map[string]builtinSRFFunc{
		"pg_ls_logicalmapdir":             dir("pg_logical/mappings", false),
		"pg_ls_logicalsnapdir":            dir("pg_logical/snapshots", false),
		"pg_ls_summariesdir":              dir("pg_wal/summaries", true),
		"pg_ls_logdir":                    pgLsLogdir,
		"pg_ls_replslotdir":               pgLsReplslotdir,
		"pg_control_init":                 pgControlInit,
		"pg_control_recovery":             pgControlRecovery,
		"pg_get_multixact_members":        pgGetMultixactMembers,
		"pg_get_wal_resource_managers":    pgGetWalResourceManagers,
		"pg_last_committed_xact":          pgLastCommittedXact,
		"pg_xact_commit_timestamp_origin": pgXactCommitTimestampOrigin,
		"pg_listening_channels":           pgListeningChannels,
		"pg_mcv_list_items":               pgMcvListItems,
		"pg_stat_get_backend_idset":       pgStatGetBackendIdset,
		"pg_stat_get_progress_info":       pgStatGetProgressInfo,
		"pg_timezone_abbrevs_abbrevs":     pgTimezoneAbbrevsAbbrevs,
		"pg_timezone_abbrevs_zone":        pgTimezoneAbbrevsZone,
		"ts_stat":                         tsStat,
		"tsvector_unnest":                 tsvectorUnnest,
	} {
		builtinSRFFuncs[name] = fn
	}
}

func settingOf(ctx *Context, name string) string {
	if ctx.GetSetting != nil {
		if v, ok := ctx.GetSetting(name); ok {
			return v
		}
	}
	return ""
}

func pgLsLogdir(ctx *Context, _ []Datum) ([]Row, error) {
	return lsDirFiles(ctx, cmp.Or(settingOf(ctx, "log_directory"), "log"), false)
}

func pgLsReplslotdir(ctx *Context, args []Datum) ([]Row, error) {
	name := args[0].StringValue()
	rows, err := internalCatalogQuery(ctx, "select 1 from pg_catalog.pg_replication_slots where slot_name = "+pgQuoteLiteral(name))
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("replication slot \"%s\" does not exist", name)}
	}
	return lsDirFiles(ctx, "pg_replslot/"+name, false)
}

func controlFile(ctx *Context) (*control.ControlFileData, error) {
	if ctx.DataDir == "" {
		return nil, &ExecError{Code: "58P01", Message: "could not read control file"}
	}
	cf, err := control.ReadControlFile(ctx.DataDir)
	if err != nil {
		return nil, &ExecError{Code: "58030", Message: err.Error()}
	}
	return cf, nil
}

// pgControlInit shows the sizes that initdb writes as constants (pgcontrol.go).
func pgControlInit(ctx *Context, _ []Datum) ([]Row, error) {
	cf, err := controlFile(ctx)
	if err != nil {
		return nil, err
	}
	row := Row{}
	for _, v := range []int64{8, storage.BlockSize, 131072, 8192, int64(cf.XLogSegSize), 64, 32, 1996, 2048} {
		row = append(row, NewIntDatum(v))
	}
	return []Row{append(row, NewBoolDatum(true), NewIntDatum(int64(cf.DataChecksumVersion)), NewBoolDatum(true))}, nil
}

func pgControlRecovery(ctx *Context, _ []Datum) ([]Row, error) {
	cf, err := controlFile(ctx)
	if err != nil {
		return nil, err
	}
	return []Row{{NewStringDatum(pgLSNText(cf.MinRecoveryPoint)), NewIntDatum(int64(cf.MinRecoveryPointTLI)),
		NewStringDatum(pgLSNText(cf.BackupStartPoint)), NewStringDatum(pgLSNText(cf.BackupEndPoint)), NewBoolDatum(cf.BackupEndRequired)}}, nil
}

// multixactStatusNames is mxstatus_to_string.
var multixactStatusNames = [...]string{"keysh", "sh", "fornokeyupd", "forupd", "nokeyupd", "upd"}

func pgGetMultixactMembers(ctx *Context, args []Datum) ([]Row, error) {
	multi, err := xidArg(args[0])
	if err != nil {
		return nil, err
	}
	if multi == 0 {
		return nil, &ExecError{Code: "22023", Message: "invalid MultiXactId: 0"}
	}
	if ctx.MultiXact == nil {
		return nil, &ExecError{Code: "XX000", Message: "pg_get_multixact_members: no multixacts"}
	}
	c := ctx.MultiXact.Counters()
	switch id := multixact.MultiXactId(multi); {
	case multixact.Precedes(id, c.Oldest):
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("MultiXactId %d does no longer exist -- apparent wraparound", multi)}
	case !multixact.Precedes(id, c.Next):
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("MultiXactId %d has not been created yet -- apparent wraparound", multi)}
	default:
		members, _ := ctx.MultiXact.Members(id)
		var rows []Row
		for _, m := range members {
			rows = append(rows, Row{NewIntDatum(int64(m.Xid)), NewStringDatum(multixactStatusNames[m.Status])})
		}
		return rows, nil
	}
}

func plainText(d Datum) string {
	if d.Kind == KindInt {
		return strconv.FormatInt(d.Int, 10)
	}
	return d.StringValue()
}

// xidArg reads a value of type xid, which can still be text.
func xidArg(d Datum) (uint32, error) {
	if d.Kind == KindInt {
		return uint32(d.Int), nil
	}
	s := d.StringValue()
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 32)
	if err != nil {
		return 0, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type xid: \"%s\"", s)}
	}
	return uint32(v), nil
}

// resourceManagers are the names of rmgrlist.h, in the order of the ids.
var resourceManagers = [...]string{"XLOG", "Transaction", "Storage", "CLOG", "Database", "Tablespace", "MultiXact", "RelMap", "Standby",
	"Heap2", "Heap", "Btree", "Hash", "Gin", "Gist", "Sequence", "SPGist", "BRIN", "CommitTs", "ReplicationOrigin", "Generic", "LogicalMessage"}

func pgGetWalResourceManagers(_ *Context, _ []Datum) (rows []Row, _ error) {
	for id, name := range resourceManagers {
		rows = append(rows, Row{NewIntDatum(int64(id)), NewStringDatum(name), NewBoolDatum(true)})
	}
	return rows, nil
}

func commitTsEnabled(ctx *Context) error {
	if ctx.TxnMgr != nil && ctx.TxnMgr.TrackCommitTimestamp() {
		return nil
	}
	return &ExecError{Code: "55000", Message: "could not get commit timestamp data",
		Hint: `Make sure the configuration parameter "track_commit_timestamp" is set.`}
}

func pgLastCommittedXact(ctx *Context, _ []Datum) ([]Row, error) {
	if err := commitTsEnabled(ctx); err != nil {
		return nil, err
	}
	xid, info := ctx.TxnMgr.LastCommitTs()
	if xid < storage.FirstNormalTransactionID {
		return []Row{{NullDatum, NullDatum, NullDatum}}, nil
	}
	return []Row{{NewIntDatum(int64(xid)), NewTimestampTZDatum(info.Time), NewIntDatum(int64(info.Origin))}}, nil
}

func pgXactCommitTimestampOrigin(ctx *Context, args []Datum) ([]Row, error) {
	xid, err := xidArg(args[0])
	if err != nil {
		return nil, err
	}
	if xid == 0 {
		return nil, &ExecError{Code: "22023", Message: "cannot retrieve commit timestamp for transaction 0"}
	}
	none := []Row{{NullDatum, NullDatum}}
	if storage.TransactionID(xid) < storage.FirstNormalTransactionID {
		return none, nil
	}
	if err := commitTsEnabled(ctx); err != nil {
		return nil, err
	}
	info, ok := ctx.TxnMgr.CommitTsData(storage.TransactionID(xid))
	if !ok || info.Time.IsZero() {
		return none, nil
	}
	return []Row{{NewTimestampTZDatum(info.Time), NewIntDatum(int64(info.Origin))}}, nil
}

func pgXactCommitTimestamp(ctx *Context, args []Datum) (Datum, error) {
	if len(args) != 1 || args[0].IsNull() {
		return NullDatum, nil
	}
	rows, err := pgXactCommitTimestampOrigin(ctx, args)
	if err != nil {
		return NullDatum, err
	}
	return rows[0][0], nil
}

func pgListeningChannels(ctx *Context, _ []Datum) (rows []Row, _ error) {
	if ctx.ListeningChannels != nil {
		for _, c := range ctx.ListeningChannels() {
			rows = append(rows, Row{NewStringDatum(c)})
		}
	}
	return rows, nil
}

// pgMcvListItems: ANALYZE of goopg makes no MCV lists of several columns, and the type
// takes no input.
func pgMcvListItems(_ *Context, _ []Datum) ([]Row, error) {
	return nil, &ExecError{Code: "0A000", Message: "multi-column MCV lists are not supported"}
}

// backendWithID finds the row of pg_stat_get_activity of a backend. PostgreSQL's ids are
// slots in shared memory; goopg has only the process ids, which are as stable.
func backendWithID(ctx *Context, id int64) (Row, error) {
	rows, err := pgStatGetActivity(ctx, []Datum{NewIntDatum(id)})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func pgStatGetBackendIdset(ctx *Context, _ []Datum) ([]Row, error) {
	rows, err := pgStatGetActivity(ctx, []Datum{NullDatum})
	var ids []Row
	for _, r := range rows {
		if !r[actPid].IsNull() {
			ids = append(ids, Row{r[actPid]})
		}
	}
	return ids, err
}

// backendColumns are the functions pg_stat_get_backend_X(id) that read one column.
var backendColumns = map[string]int{
	"pg_stat_get_backend_activity":        actQuery,
	"pg_stat_get_backend_activity_start":  actQueryStart,
	"pg_stat_get_backend_client_addr":     actClientAddr,
	"pg_stat_get_backend_client_port":     actClientPort,
	"pg_stat_get_backend_dbid":            actDatid,
	"pg_stat_get_backend_pid":             actPid,
	"pg_stat_get_backend_start":           actBackendStart,
	"pg_stat_get_backend_userid":          actUsesysid,
	"pg_stat_get_backend_wait_event":      actWaitEvent,
	"pg_stat_get_backend_wait_event_type": actWaitEventType,
	"pg_stat_get_backend_xact_start":      actXactStart,
}

func statGetBackend(ctx *Context, name string, args []Datum) (Datum, error) {
	if len(args) != 1 || args[0].IsNull() {
		return NullDatum, nil
	}
	r, err := backendWithID(ctx, args[0].Int)
	if err != nil {
		return NullDatum, err
	}
	if r == nil {
		if name == "pg_stat_get_backend_activity" {
			return NewStringDatum("<backend information not available>"), nil
		}
		return NullDatum, nil
	}
	return r[backendColumns[name]], nil
}

// progressQueries undo what the views make of the parameters. goopg reports the progress
// of these commands only.
var progressQueries = map[string]string{
	"VACUUM": `select pid, datid, relid, array_position('{initializing,scanning heap,vacuuming indexes,vacuuming heap,cleaning up indexes,truncating heap,performing final cleanup}'::text[], phase) - 1,
		heap_blks_total, heap_blks_scanned, heap_blks_vacuumed, index_vacuum_count, max_dead_tuple_bytes, dead_tuple_bytes, num_dead_item_ids,
		indexes_total, indexes_processed, (delay_time * 1000000)::int8 from pg_catalog.pg_stat_progress_vacuum`,
	"BASEBACKUP": `select pid, 0::oid, 0::oid, array_position('{initializing,waiting for checkpoint to finish,estimating backup size,streaming database files,waiting for wal archiving to finish,transferring wal files}'::text[], phase) - 1,
		coalesce(backup_total, -1), backup_streamed, tablespaces_total, tablespaces_streamed from pg_catalog.pg_stat_progress_basebackup`,
	"ANALYZE": "", "CLUSTER": "", "CREATE INDEX": "", "COPY": "",
}

func pgStatGetProgressInfo(ctx *Context, args []Datum) ([]Row, error) {
	sql, ok := progressQueries[strings.ToUpper(args[0].StringValue())]
	if !ok {
		return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid command name: \"%s\"", args[0].StringValue())}
	}
	if sql == "" {
		return nil, nil
	}
	rows, err := internalCatalogQuery(ctx, sql)
	for i := range rows {
		for len(rows[i]) < 23 {
			rows[i] = append(rows[i], NewIntDatum(0))
		}
	}
	return rows, err
}

func abbrevRows(from []datetime.AbbrevRow) (rows []Row, _ error) {
	for _, r := range from {
		rows = append(rows, Row{NewStringDatum(r.Abbrev), NewIntervalDatumFull(0, 0, int64(r.Offset)*1_000_000), NewBoolDatum(r.IsDST)})
	}
	return rows, nil
}

func pgTimezoneAbbrevsAbbrevs(ctx *Context, _ []Datum) ([]Row, error) {
	return abbrevRows(datetime.AbbrevRows(abbrevSetFromCtx(ctx), time.Now(), misc.ZoneByName))
}

func pgTimezoneAbbrevsZone(ctx *Context, _ []Datum) ([]Row, error) {
	loc, ok := misc.ZoneByName(timeZoneFromCtx(ctx))
	if !ok {
		return nil, nil
	}
	return abbrevRows(datetime.ZoneAbbrevRows(loc, time.Now()))
}

func tsvectorUnnest(_ *Context, args []Datum) ([]Row, error) {
	v, err := tsearch.ParseVector(args[0].StringValue())
	if err != nil {
		return nil, tsError(err, 0)
	}
	rows := make([]Row, len(v))
	for i, l := range v {
		rows[i] = Row{NewStringDatum(l.Word), NullDatum, NullDatum}
		if len(l.Positions) == 0 {
			continue
		}
		var positions, weights []string
		for _, p := range l.Positions {
			positions = append(positions, strconv.Itoa(p.Pos()))
			weights = append(weights, string(rune('D'-p.Weight())))
		}
		rows[i][1] = NewStringDatum("{" + strings.Join(positions, ",") + "}")
		rows[i][2] = NewStringDatum("{" + strings.Join(weights, ",") + "}")
	}
	return rows, nil
}

// tsStat is ts_stat_sql. The query runs with the rights of the session.
func tsStat(ctx *Context, args []Datum) ([]Row, error) {
	var weights [4]bool
	for _, c := range strings.ToUpper(args[len(args)-1].StringValue()) {
		if len(args) == 2 && c >= 'A' && c <= 'D' {
			weights['D'-c] = true
		}
	}
	var stmts []parser.Stmt
	var schema optimizer.Schema
	var rows []Row
	query := args[0].StringValue()
	within := ctx.inErrContext
	if err := within(sqlStatementContext(query), func() (err error) {
		if stmts, err = parser.Parse(query); err != nil {
			return syntaxError(err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(stmts) != 1 {
		return nil, &ExecError{Code: "42P11", Message: "cannot open multi-query plan as cursor"}
	}
	if _, ok := stmts[0].(*parser.SelectStmt); !ok {
		return nil, &ExecError{Code: "42P11", Message: fmt.Sprintf("cannot open %s query as cursor", strings.ToUpper(firstWord(query)))}
	}
	if err := within(sqlStatementContext(query), func() (err error) {
		schema, rows, err = queryRows(ctx, stmts[0])
		return err
	}); err != nil {
		return nil, err
	}
	if len(schema) != 1 || schema[0].Type.Name != "tsvector" || schema[0].Type.IsArray {
		return nil, &ExecError{Code: "22023", Message: "ts_stat query must return one tsvector column"}
	}
	type entry struct{ docs, entries int64 }
	words := map[string]entry{}
	for _, r := range rows {
		if r[0].IsNull() {
			continue
		}
		v, err := tsearch.ParseVector(r[0].StringValue())
		if err != nil {
			return nil, tsError(err, 0)
		}
		for _, l := range v {
			n := int64(len(l.Positions))
			if weights != [4]bool{} {
				n = 0
				for _, p := range l.Positions {
					if weights[p.Weight()] {
						n++
					}
				}
			} else if n == 0 {
				n = 1
			}
			if n > 0 {
				e := words[l.Word]
				words[l.Word] = entry{e.docs + 1, e.entries + n}
			}
		}
	}
	out := make([]Row, 0, len(words))
	for w, e := range words {
		out = append(out, Row{NewStringDatum(w), NewIntDatum(e.docs), NewIntDatum(e.entries)})
	}
	slices.SortFunc(out, func(a, b Row) int { return strings.Compare(b[0].StringValue(), a[0].StringValue()) }) // as walkStatEntryTree
	return out, nil
}

func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return ""
}

// queryRows runs stmt as part of the statement that runs.
func queryRows(ctx *Context, stmt parser.Stmt) (optimizer.Schema, []Row, error) {
	plan, err := optimizer.Plan(stmt, ctxPlanCatalog(ctx))
	if err != nil {
		return nil, nil, err
	}
	op, err := buildStatementScoped(plan)
	if err != nil {
		return nil, nil, err
	}
	defer op.Close()
	if err := op.Open(ctx); err != nil {
		return nil, nil, err
	}
	rows, err := drainRows(op)
	return op.Schema(), rows, err
}
