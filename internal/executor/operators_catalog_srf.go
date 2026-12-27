package executor

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/tsearch"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Table functions of pg_catalog that no other file has.

// viewFunctions are those that a view of PostgreSQL shows. goopg has their rows in the
// view.
var viewFunctions = map[string]string{
	"pg_config":                         "pg_config",
	"pg_cursor":                         "pg_cursors",
	"pg_get_backend_memory_contexts":    "pg_backend_memory_contexts",
	"pg_get_wait_events":                "pg_wait_events",
	"pg_hba_file_rules":                 "pg_hba_file_rules",
	"pg_ident_file_mappings":            "pg_ident_file_mappings",
	"pg_lock_status":                    "pg_locks",
	"pg_prepared_statement":             "pg_prepared_statements",
	"pg_show_all_file_settings":         "pg_file_settings",
	"pg_show_all_settings":              "pg_settings",
	"pg_show_replication_origin_status": "pg_replication_origin_status",
	"pg_stat_get_archiver":              "pg_stat_archiver",
	"pg_stat_get_io":                    "pg_stat_io",
	"pg_stat_get_slru":                  "pg_stat_slru",
	"pg_stat_get_wal":                   "pg_stat_wal",
	"pg_stat_get_wal_senders":           "pg_stat_replication",
}

// queryFunctions are written as queries, with the literals of the arguments for %s.
var queryFunctions = map[string]string{
	"pg_prepared_xact": `select transaction, gid, prepared, (select oid from pg_catalog.pg_roles where rolname = owner),
		(select oid from pg_catalog.pg_database where datname = database) from pg_catalog.pg_prepared_xacts`,
	"pg_get_replication_slots": `select slot_name, plugin, slot_type, datoid, temporary, active, active_pid, xmin, catalog_xmin, restart_lsn,
		confirmed_flush_lsn, wal_status, safe_wal_size, two_phase, two_phase_at, inactive_since, conflicting, invalidation_reason,
		failover, synced from pg_catalog.pg_replication_slots`,
	// One row in any case.
	"pg_stat_get_wal_receiver": `select r.* from (select 1) o left join pg_catalog.pg_stat_wal_receiver r on true`,
	"pg_stat_get_replication_slot": `select %[1]s::text, coalesce(spill_txns, 0), coalesce(spill_count, 0), coalesce(spill_bytes, 0), coalesce(stream_txns, 0),
		coalesce(stream_count, 0), coalesce(stream_bytes, 0), coalesce(total_txns, 0), coalesce(total_bytes, 0), stats_reset
		from (select 1) o left join pg_catalog.pg_stat_replication_slots s on s.slot_name = %[1]s`,
	"pg_stat_get_subscription_stats": `select %[1]s::oid, coalesce(apply_error_count, 0), coalesce(sync_error_count, 0), coalesce(confl_insert_exists, 0),
		coalesce(confl_update_origin_differs, 0), coalesce(confl_update_exists, 0), coalesce(confl_update_missing, 0), coalesce(confl_delete_origin_differs, 0),
		coalesce(confl_delete_missing, 0), coalesce(confl_multiple_unique_conflicts, 0), stats_reset
		from (select 1) o left join pg_catalog.pg_stat_subscription_stats s on s.subid = %[1]s::oid`,
	"pg_stat_get_subscription": `select subid, relid, pid, leader_pid, received_lsn, last_msg_send_time, last_msg_receipt_time, latest_end_lsn, latest_end_time,
		worker_type from pg_catalog.pg_stat_subscription where pid is not null and (%[1]s::oid is null or subid = %[1]s::oid)`,
	// system_functions.sql
	"ts_debug": `select tt.alias, tt.description, parse.token,
		array(select m.mapdict::regdictionary from pg_catalog.pg_ts_config_map m
			where m.mapcfg = %[1]s::regconfig and m.maptokentype = parse.tokid order by m.mapseqno),
		(select mapdict::regdictionary from pg_catalog.pg_ts_config_map m
			where m.mapcfg = %[1]s::regconfig and m.maptokentype = parse.tokid
			order by ts_lexize(mapdict, parse.token) is null, m.mapseqno limit 1),
		(select ts_lexize(mapdict, parse.token) from pg_catalog.pg_ts_config_map m
			where m.mapcfg = %[1]s::regconfig and m.maptokentype = parse.tokid
			order by ts_lexize(mapdict, parse.token) is null, m.mapseqno limit 1)
		from ts_parse('default', %[2]s) parse, ts_token_type('default') tt where tt.tokid = parse.tokid`,
}

func init() {
	for name, view := range viewFunctions {
		cols, _ := catalog.LookupBuiltinSRFColumns(name)
		sql := "select " + strings.Join(cols.Names, ", ") + " from pg_catalog." + view
		builtinSRFFuncs[name] = func(ctx *Context, _ []Datum) ([]Row, error) { return internalCatalogQuery(ctx, sql) }
	}
	for name, sql := range queryFunctions {
		builtinSRFFuncs[name] = func(ctx *Context, args []Datum) ([]Row, error) {
			literals := make([]any, len(args))
			for i, a := range args {
				if literals[i] = "null"; !a.IsNull() {
					literals[i] = pgQuoteLiteral(plainText(a))
				}
			}
			if name == "ts_debug" && len(args) == 1 {
				literals = []any{"get_current_ts_config()", literals[0]}
			}
			if len(args) == 0 {
				return internalCatalogQuery(ctx, sql)
			}
			return internalCatalogQuery(ctx, fmt.Sprintf(sql, literals...))
		}
	}
	builtinSRFFuncs["aclexplode"] = aclexplode
	builtinSRFFuncs["pg_get_keywords"] = pgGetKeywords
	builtinSRFFuncs["pg_snapshot_xip"] = snapshotXip
	builtinSRFFuncs["txid_snapshot_xip"] = snapshotXip
	builtinSRFFuncs["pg_split_walfile_name"] = pgSplitWalfileName
	builtinSRFFuncs["pg_tablespace_databases"] = pgTablespaceDatabases
	builtinSRFFuncs["pg_walfile_name_offset"] = pgWalfileNameOffset
	builtinSRFFuncs["ts_parse"] = tsParse
}

// aclRightNames are convert_aclright_to_string's, in the order of the bits.
var aclRightNames = [...]string{"INSERT", "SELECT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER", "EXECUTE",
	"USAGE", "CREATE", "TEMPORARY", "CONNECT", "SET", "ALTER SYSTEM", "MAINTAIN"}

func aclexplode(ctx *Context, args []Datum) ([]Row, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, &ExecError{Code: "XX000", Message: "aclexplode: catalog unavailable"}
	}
	items, err := aclParseItems(im, args[0].StringValue())
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, it := range items {
		for bit, name := range aclRightNames {
			if aclPrivsOf(it)&(1<<bit) != 0 {
				rows = append(rows, Row{NewIntDatum(int64(it.Grantor)), NewIntDatum(int64(it.Grantee)), NewStringDatum(name),
					NewBoolDatum(aclGoptionsOf(it)&(1<<bit) != 0)})
			}
		}
	}
	return rows, nil
}

func snapshotXip(_ *Context, args []Datum) ([]Row, error) {
	text := args[0].StringValue()
	_, _, xips, ok := parsePgSnapshotParts(text)
	if !ok {
		return nil, &ExecError{Code: "22P02", Message: fmt.Sprintf("invalid input syntax for type pg_snapshot: \"%s\"", text)}
	}
	rows := make([]Row, len(xips))
	for i, x := range xips {
		rows[i] = Row{NewIntDatum(int64(x))}
	}
	return rows, nil
}

func walSegmentSize(ctx *Context) uint64 {
	if ctx.WAL != nil {
		if s := ctx.WAL.SegmentSize(); s > 0 {
			return uint64(s)
		}
	}
	return 16 * 1024 * 1024
}

func pgWalfileNameOffset(ctx *Context, args []Datum) ([]Row, error) {
	name, err := evalPgWalfileName(args[0], ctx)
	if err != nil {
		if ee, ok := err.(*ExecError); ok && ee.Hint != "" {
			ee.Hint = "pg_walfile_name_offset() cannot be executed during recovery."
		}
		return nil, err
	}
	lsn, err := parsePgLSN(args[0].StringValue())
	if err != nil {
		return nil, err
	}
	return []Row{{name, NewIntDatum(int64(lsn % walSegmentSize(ctx)))}}, nil
}

var walFileName = regexp.MustCompile(`^[0-9A-F]{24}$`)

func pgSplitWalfileName(ctx *Context, args []Datum) ([]Row, error) {
	name := strings.ToUpper(args[0].StringValue())
	if !walFileName.MatchString(name) {
		return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid WAL file name \"%s\"", args[0].StringValue())}
	}
	var part [3]uint64
	for i := range part {
		part[i], _ = strconv.ParseUint(name[8*i:8*i+8], 16, 32)
	}
	segno, err := evalCast(NewStringDatum(strconv.FormatUint(part[1]*(0x100000000/walSegmentSize(ctx))+part[2], 10)), "numeric", 0, ctx)
	if err != nil {
		return nil, err
	}
	return []Row{{segno, NewIntDatum(int64(part[0]))}}, nil
}

func pgTablespaceDatabases(ctx *Context, args []Datum) ([]Row, error) {
	oid := uint32(args[0].Int)
	location := "base"
	switch oid {
	case 1664:
		ctx.AddWarningFields("01000", "global tablespace never has databases", "", "", "")
		return nil, nil
	case 1663:
	default:
		location = fmt.Sprintf("pg_tblspc/%d/%s", oid, misc.TablespaceVersionDirectory)
	}
	entries, err := os.ReadDir(filepath.Join(ctx.DataDir, location))
	if os.IsNotExist(err) {
		ctx.AddWarningFields("01000", fmt.Sprintf("%d is not a tablespace OID", oid), "", "", "")
		return nil, nil
	} else if err != nil {
		return nil, fileAccessError("could not open directory", location, err)
	}
	var rows []Row
	for _, e := range entries {
		db, err := strconv.ParseUint(e.Name(), 10, 32)
		if err != nil || db == 0 {
			continue
		}
		if files, err := os.ReadDir(filepath.Join(ctx.DataDir, location, e.Name())); err == nil && !slices.ContainsFunc(files, func(fs.DirEntry) bool { return true }) {
			continue // nothing in it
		}
		rows = append(rows, Row{NewIntDatum(int64(db))})
	}
	return rows, nil
}

func tsParse(_ *Context, args []Datum) ([]Row, error) {
	switch d := args[0]; {
	case d.Kind == KindInt && d.Int != 3722:
		return nil, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for text search parser %d", d.Int)}
	case d.Kind != KindInt && d.StringValue() != "default" && d.StringValue() != "pg_catalog.default":
		return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("text search parser \"%s\" does not exist", d.StringValue())}
	}
	p := tsearch.NewParser(args[1].StringValue())
	var rows []Row
	for {
		kind, token := p.Next()
		if kind == 0 {
			return rows, nil
		}
		rows = append(rows, Row{NewIntDatum(int64(kind)), NewStringDatum(token)})
	}
}

func pgGetKeywords(_ *Context, _ []Datum) ([]Row, error) {
	categories := map[byte]string{'U': "unreserved", 'C': "unreserved (cannot be function or type name)",
		'T': "reserved (can be function or type name)", 'R': "reserved"}
	words := strings.Fields(keywordList)
	rows := make([]Row, len(words))
	for i, w := range words {
		bare, desc := w[1] == '+', "requires AS"
		if bare {
			desc = "can be bare label"
		}
		rows[i] = Row{NewStringDatum(w[2:]), NewStringDatum(w[:1]), NewBoolDatum(bare), NewStringDatum(categories[w[0]]), NewStringDatum(desc)}
	}
	return rows, nil
}
