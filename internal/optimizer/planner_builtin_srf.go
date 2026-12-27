package optimizer

import (
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// builtinSRFSpec is the accepted argument counts of a built-in table
// function; what it returns is in catalog.LookupBuiltinSRFColumns.
type builtinSRFSpec struct {
	minArgs, maxArgs int
}

var builtinSRFSpecs = map[string]builtinSRFSpec{
	// pg_ls_dir(dirname text [, missing_ok bool, include_dot_dirs bool])
	// RETURNS SETOF text — the 1- and 3-argument pg_proc entries.
	"pg_ls_dir": {minArgs: 1, maxArgs: 3},
	// generate_subscripts(anyarray, int4 [, bool]) RETURNS SETOF int4.
	"generate_subscripts": {minArgs: 2, maxArgs: 3},
	// pg_stat_file(filename text [, missing_ok bool]) RETURNS record.
	"pg_stat_file": {minArgs: 1, maxArgs: 2},
	// RETURNS SETOF record (name text, size int8, modification timestamptz).
	"pg_ls_tmpdir":            {minArgs: 0, maxArgs: 1},
	"pg_ls_waldir":            {minArgs: 0, maxArgs: 0},
	"pg_ls_archive_statusdir": {minArgs: 0, maxArgs: 0},
	// pg_logical_slot_{get,peek}_binary_changes(slot_name name, upto_lsn
	// pg_lsn, upto_nchanges int, VARIADIC options text[]): the option
	// name/value pairs arrive as further arguments.
	"pg_logical_slot_get_binary_changes":  {minArgs: 3, maxArgs: 1 << 16},
	"pg_logical_slot_peek_binary_changes": {minArgs: 3, maxArgs: 1 << 16},
	"pg_logical_slot_get_changes":         {minArgs: 3, maxArgs: 1 << 16},
	"pg_logical_slot_peek_changes":        {minArgs: 3, maxArgs: 1 << 16},
	// pg_timezone_names(OUT name, OUT abbrev, OUT utc_offset, OUT is_dst)
	// RETURNS SETOF record (datetime.c). psql's timezone completion calls
	// it in FROM. M0095-0004d1.
	"pg_timezone_names": {minArgs: 0, maxArgs: 0},

	"pg_stat_get_activity": {minArgs: 1, maxArgs: 1},

	"pg_get_loaded_modules":           {minArgs: 0, maxArgs: 0},
	"pg_available_extensions":         {minArgs: 0, maxArgs: 0},
	"pg_available_extension_versions": {minArgs: 0, maxArgs: 0},
	"pg_extension_update_paths":       {minArgs: 1, maxArgs: 1},

	"pg_config":                         {minArgs: 0, maxArgs: 0},
	"pg_cursor":                         {minArgs: 0, maxArgs: 0},
	"pg_get_backend_memory_contexts":    {minArgs: 0, maxArgs: 0},
	"pg_get_wait_events":                {minArgs: 0, maxArgs: 0},
	"pg_hba_file_rules":                 {minArgs: 0, maxArgs: 0},
	"pg_ident_file_mappings":            {minArgs: 0, maxArgs: 0},
	"pg_lock_status":                    {minArgs: 0, maxArgs: 0},
	"pg_prepared_statement":             {minArgs: 0, maxArgs: 0},
	"pg_show_all_file_settings":         {minArgs: 0, maxArgs: 0},
	"pg_show_all_settings":              {minArgs: 0, maxArgs: 0},
	"pg_show_replication_origin_status": {minArgs: 0, maxArgs: 0},
	"pg_stat_get_archiver":              {minArgs: 0, maxArgs: 0},
	"pg_stat_get_io":                    {minArgs: 0, maxArgs: 0},
	"pg_stat_get_slru":                  {minArgs: 0, maxArgs: 0},
	"pg_stat_get_wal":                   {minArgs: 0, maxArgs: 0},
	"pg_prepared_xact":                  {minArgs: 0, maxArgs: 0},
	"pg_get_replication_slots":          {minArgs: 0, maxArgs: 0},
	"pg_get_keywords":                   {minArgs: 0, maxArgs: 0},
	"aclexplode":                        {minArgs: 1, maxArgs: 1},
	"pg_snapshot_xip":                   {minArgs: 1, maxArgs: 1},
	"txid_snapshot_xip":                 {minArgs: 1, maxArgs: 1},
	"pg_split_walfile_name":             {minArgs: 1, maxArgs: 1},
	"pg_tablespace_databases":           {minArgs: 1, maxArgs: 1},
	"pg_walfile_name_offset":            {minArgs: 1, maxArgs: 1},
	"ts_debug":                          {minArgs: 1, maxArgs: 2},
	"ts_parse":                          {minArgs: 2, maxArgs: 2},
	"pg_ls_logicalmapdir":               {minArgs: 0, maxArgs: 0},
	"pg_ls_logicalsnapdir":              {minArgs: 0, maxArgs: 0},
	"pg_ls_summariesdir":                {minArgs: 0, maxArgs: 0},
	"pg_ls_logdir":                      {minArgs: 0, maxArgs: 0},
	"pg_control_init":                   {minArgs: 0, maxArgs: 0},
	"pg_control_recovery":               {minArgs: 0, maxArgs: 0},
	"pg_get_wal_resource_managers":      {minArgs: 0, maxArgs: 0},
	"pg_last_committed_xact":            {minArgs: 0, maxArgs: 0},
	"pg_listening_channels":             {minArgs: 0, maxArgs: 0},
	"pg_stat_get_backend_idset":         {minArgs: 0, maxArgs: 0},
	"pg_timezone_abbrevs_abbrevs":       {minArgs: 0, maxArgs: 0},
	"pg_timezone_abbrevs_zone":          {minArgs: 0, maxArgs: 0},
	"pg_stat_get_wal_senders":           {minArgs: 0, maxArgs: 0},
	"pg_stat_get_wal_receiver":          {minArgs: 0, maxArgs: 0},
	"pg_sequence_parameters":            {minArgs: 1, maxArgs: 1},
	"pg_identify_object":                {minArgs: 3, maxArgs: 3},
	"pg_identify_object_as_address":     {minArgs: 3, maxArgs: 3},
	"pg_get_object_address":             {minArgs: 3, maxArgs: 3},
	"pg_ls_replslotdir":                 {minArgs: 1, maxArgs: 1},
	"pg_get_multixact_members":          {minArgs: 1, maxArgs: 1},
	"pg_xact_commit_timestamp_origin":   {minArgs: 1, maxArgs: 1},
	"pg_mcv_list_items":                 {minArgs: 1, maxArgs: 1},
	"pg_stat_get_progress_info":         {minArgs: 1, maxArgs: 1},
	"pg_stat_get_replication_slot":      {minArgs: 1, maxArgs: 1},
	"pg_stat_get_subscription_stats":    {minArgs: 1, maxArgs: 1},
	"pg_stat_get_subscription":          {minArgs: 1, maxArgs: 1},
	"ts_stat":                           {minArgs: 1, maxArgs: 2},

	"json_each":                 {minArgs: 1, maxArgs: 1},
	"json_each_text":            {minArgs: 1, maxArgs: 1},
	"json_array_elements":       {minArgs: 1, maxArgs: 1},
	"json_array_elements_text":  {minArgs: 1, maxArgs: 1},
	"json_object_keys":          {minArgs: 1, maxArgs: 1},
	"jsonb_each":                {minArgs: 1, maxArgs: 1},
	"jsonb_each_text":           {minArgs: 1, maxArgs: 1},
	"jsonb_array_elements":      {minArgs: 1, maxArgs: 1},
	"jsonb_array_elements_text": {minArgs: 1, maxArgs: 1},
	"jsonb_object_keys":         {minArgs: 1, maxArgs: 1},
}

// IsBuiltinSRF reports whether the executor has name in builtinSRFFuncs.
func IsBuiltinSRF(name string) bool {
	_, ok := builtinSRFSpecs[strings.ToLower(name)]
	return ok
}

// planBuiltinSRF plans FROM <builtin>(args) [AS alias(cols)] [WITH
// ORDINALITY]. Argument counts follow pg_proc: pg_ls_dir has 1- and
// 3-argument forms only, so a 2-argument call does not resolve, as in PG.
func planBuiltinSRF(rv parser.RangeVar, cat catalog.Catalog, sourceIdx int16, lateralCtx *resolveContext) (Node, rangeBinding, error) {
	tf := rv.TableFunc
	name := strings.ToLower(tf.Name)
	spec := builtinSRFSpecs[name]
	nargs := len(tf.Args)
	ctx := functionArgContext(lateralCtx, cat)
	args := make([]Expr, nargs)
	for i, a := range tf.Args {
		e, err := resolveExpr(a, ctx)
		if err != nil {
			return nil, rangeBinding{}, err
		}
		args[i] = e
	}
	if nargs < spec.minArgs || nargs > spec.maxArgs || (name == "pg_ls_dir" && nargs == 2) {
		types := make([]string, nargs)
		for i, e := range args {
			types[i] = "unknown"
			if t := exprType(e); t.Name != "" && !isUntypedLiteral(e) {
				types[i] = pgTypeofDisplayName(t)
			}
		}
		return nil, rangeBinding{}, undefinedFunction(tf.Pos(), name, types)
	}
	if err := coerceSetFuncArgs(cat, name, args, tf.Pos()); err != nil {
		return nil, rangeBinding{}, err
	}
	return planUserTableFunc(rv, cat, &boundCall{routine: catalog.BuiltinSRFRoutine(name), args: args}, sourceIdx)
}
