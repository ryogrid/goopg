package catalog

import "strings"

// BuiltinSRFColumns are the result columns of the built-in table functions
// planned as optimizer.BuiltinSRFScan, shared by the planner's binding and
// the analyzer's FROM-clause column list so the two cannot drift apart. A
// nil Names means one column named after the range alias (a SETOF scalar).
// Column names and types follow pg_proc (proargnames / proallargtypes OUT
// entries). M0149-0016c.
type BuiltinSRFColumns struct {
	Names []string
	Types []string
}

var builtinSRFColumns = map[string]BuiltinSRFColumns{
	// genfile.c pg_ls_dir: SETOF text.
	"pg_ls_dir": {Types: []string{"text"}},

	"pg_ls_tmpdir":            {Names: []string{"name", "size", "modification"}, Types: []string{"text", "int8", "timestamptz"}},
	"pg_ls_waldir":            {Names: []string{"name", "size", "modification"}, Types: []string{"text", "int8", "timestamptz"}},
	"pg_ls_archive_statusdir": {Names: []string{"name", "size", "modification"}, Types: []string{"text", "int8", "timestamptz"}},

	"generate_subscripts": {Types: []string{"int4"}},
	// genfile.c pg_stat_file: record (size, access, modification, change,
	// creation, isdir).
	// logicalfuncs.c pg_logical_slot_{get,peek}_binary_changes: SETOF
	// (lsn pg_lsn, xid xid, data bytea).
	"pg_logical_slot_get_binary_changes":  {Names: []string{"lsn", "xid", "data"}, Types: []string{"pg_lsn", "xid", "bytea"}},
	"pg_logical_slot_peek_binary_changes": {Names: []string{"lsn", "xid", "data"}, Types: []string{"pg_lsn", "xid", "bytea"}},
	// pg_logical_slot_{get,peek}_changes: the same with data text.
	"pg_logical_slot_get_changes":  {Names: []string{"lsn", "xid", "data"}, Types: []string{"pg_lsn", "xid", "text"}},
	"pg_logical_slot_peek_changes": {Names: []string{"lsn", "xid", "data"}, Types: []string{"pg_lsn", "xid", "text"}},
	// datetime.c pg_timezone_names: SETOF (name text, abbrev text,
	// utc_offset interval, is_dst bool). M0095-0004d1.
	"pg_timezone_names": {
		Names: []string{"name", "abbrev", "utc_offset", "is_dst"},
		Types: []string{"text", "text", "interval", "bool"},
	},
	// dfmgr.c and extension.c. M0110-0003.
	"pg_get_loaded_modules": {
		Names: []string{"module_name", "version", "file_name"},
		Types: []string{"text", "text", "text"},
	},
	"pg_available_extensions": {
		Names: []string{"name", "default_version", "comment"},
		Types: []string{"name", "text", "text"},
	},
	"pg_available_extension_versions": {
		Names: []string{"name", "version", "superuser", "trusted", "relocatable", "schema", "requires", "comment"},
		Types: []string{"name", "text", "bool", "bool", "bool", "name", "name[]", "text"},
	},
	"pg_extension_update_paths": {
		Names: []string{"source", "target", "path"},
		Types: []string{"text", "text", "text"},
	},
	"pg_stat_get_activity": {
		Names: []string{"datid", "pid", "usesysid", "application_name", "state", "query", "wait_event_type", "wait_event",
			"xact_start", "query_start", "backend_start", "state_change", "client_addr", "client_hostname", "client_port",
			"backend_xid", "backend_xmin", "backend_type", "ssl", "sslversion", "sslcipher", "sslbits", "ssl_client_dn",
			"ssl_client_serial", "ssl_issuer_dn", "gss_auth", "gss_princ", "gss_enc", "gss_delegation", "leader_pid", "query_id"},
		Types: []string{"oid", "int4", "oid", "text", "text", "text", "text", "text",
			"timestamptz", "timestamptz", "timestamptz", "timestamptz", "inet", "text", "int4",
			"xid", "xid", "text", "bool", "text", "text", "int4", "text",
			"numeric", "text", "bool", "text", "bool", "bool", "int4", "int8"},
	},
	"pg_stat_file": {
		Names: []string{"size", "access", "modification", "change", "creation", "isdir"},
		Types: []string{"int8", "timestamptz", "timestamptz", "timestamptz", "timestamptz", "bool"},
	},
}

// LookupBuiltinSRFColumns returns name's result columns, if it is planned
// as a BuiltinSRFScan.
func LookupBuiltinSRFColumns(name string) (BuiltinSRFColumns, bool) {
	c, ok := builtinSRFColumns[strings.ToLower(name)]
	return c, ok
}

// Columns builds the range's columns for alias with the given column
// aliases (a shorter alias list renames a prefix, as in PG).
func (s BuiltinSRFColumns) Columns(alias string, colAliases []string) []Column {
	names := s.Names
	if names == nil {
		names = []string{alias}
	}
	cols := make([]Column, len(names))
	for i, n := range names {
		if i < len(colAliases) && colAliases[i] != "" {
			n = colAliases[i]
		}
		cols[i] = Column{Name: n, Type: Type{Name: s.Types[i]}, Ordinal: i}
	}
	return cols
}
