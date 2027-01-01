package postmaster

// CREATE DATABASE / DROP DATABASE wire-protocol handler (M0054-0001).
//
// goopg's parser does not yet understand CREATE DATABASE / DROP
// DATABASE — historically the dispatch path absorbed them via
// `compatNoopCommandTag` and returned the canonical CommandComplete
// tag with no further work. That left `pg_database` empty after a
// server crash because nothing was logged or replayed.
//
// This file intercepts the same surface (string-prefix on the raw
// SQL) but performs three real actions instead of zero:
//
//  1. Parse the database name out of the SQL (a permissive lex pass —
//     handles both `CREATE DATABASE foo` and `CREATE DATABASE "Foo"`).
//  2. Mutate the catalog's `databases` registry through the new
//     `CreateDatabase` / `DropDatabase` methods so `pg_database`
//     immediately reflects the change.
//  3. Append a `wal.RecordKindCreateDatabase` /
//     `wal.RecordKindDropDatabase` record so the registration
//     survives a crash. The recovery driver in
//     `internal/initdb/open.go` re-applies these records during
//     startup.
//
// Multi-database storage isolation was NOT in scope when this file was
// first written — every relation routed through `catalog.DefaultDBOid`
// regardless of which database a connection attached to. That has since
// changed (M0122-0007, design docs/design/0122-0018-per-database-catalog-
// namespace.md): each CREATE DATABASE now allocates its own real dbOid
// (DatabaseOid), a connection's DML/DDL keys off its OWN database's
// catalog.tableNamespace and its own base/<dbOid> physical directory
// (internal/storage/smgr.go), and CREATE DATABASE ... TEMPLATE is validated
// against the template's real per-database relation set
// (resolveCreateDatabaseTemplate below) rather than silently ignored.
// TEMPLATE now also actually COPIES the bounded case real PostgreSQL's
// createdb() handles most commonly: a template whose user relations are all
// plain, unindexed heap tables (copyTemplateTables below) — physically
// copying each relation's MainFork file plus registering fresh catalog.Table
// entries and pg_class/pg_attribute catalog-heap rows under the new dbOid.
// Templates containing an index, sequence, view, materialized view, or typed
// table still error with FeatureNotSupported (see
// resolveCreateDatabaseTemplate's doc comment and the deferral ledger) —
// everything else in this file's original scope note (pg_database surviving
// a crash, connections to a recovered database succeeding) still holds.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

// databaseDDLError carries a specific PG SQLSTATE for a
// tryHandleDatabaseDDL/applyAlterDatabaseConfig failure, mirroring
// roleError's shape on the role-DDL side (see role_ddl.go). Errors
// without this wrapper (e.g. a WAL-append failure) fall back to
// sqlstate.SystemError via databaseDDLErrorSQLState, matching an
// internal-error rather than a user-facing PG error condition.
type databaseDDLError struct {
	code errcodes.Code
	msg  string
	hint string
	// detail is the errdetail line, when the error has one (M0149-0035a).
	detail string
	fatal  bool // ereport(FATAL): the session ends after the error (M0149-0005)
}

func (e *databaseDDLError) Error() string { return e.msg }

// databaseDDLErrorSQLState returns the SQLSTATE for a database-DDL error,
// mirroring roleErrorSQLState. M0119-0004-ACLHEAP follow-up (loop #79
// deferral: database-DDL errors previously all mapped to the generic
// sqlstate.SystemError, unlike the role-DDL side's typed dispatch).
func databaseDDLErrorSQLState(err error) errcodes.Code {
	if de, ok := err.(*databaseDDLError); ok && de.code != "" {
		return de.code
	}
	return errcodes.SystemError
}

// databaseDDLKind is the result of inspecting a SQL string for a
// CREATE / DROP DATABASE prefix.
type databaseDDLKind int

const (
	databaseDDLNone databaseDDLKind = iota
	databaseDDLCreate
	databaseDDLDrop
)

// alterDatabaseConfigOp is the result of a successful parseAlterDatabaseConfig
// classification: an `ALTER DATABASE <name> SET <config> = <value>` /
// `RESET <config>` / `RESET ALL` statement. goopg's parser does not
// recognise ALTER DATABASE at all (it requires the literal TABLE keyword
// after ALTER — see parseAlter in internal/parser/ddl.go), so — mirroring
// classifyDatabaseDDL's CREATE/DROP DATABASE bypass — this intercepts the
// same raw-SQL surface at the wire-protocol dispatch layer instead of
// teaching the real parser a new statement shape. M0119-0004-ACLHEAP
// (ALTER DATABASE ... SET follow-up; datacl half's own resume point).
//
// Only `SET name = value` / `RESET name` / `RESET ALL` are modelled — every
// other ALTER DATABASE form (CONNECTION LIMIT, IS_TEMPLATE, RENAME TO,
// OWNER TO, ...) is intentionally NOT recognised here so it keeps falling
// through to the pre-existing `compatNoopCommandTag` no-op absorption
// (dispatch.go), unchanged from before this slice.
type alterDatabaseConfigOp struct {
	dbName      string
	configName  string // empty when resetAll
	configValue string // meaningful only when !reset && !resetAll && !fromCurrent
	valueErr    error  // flatten_set_variable_args failure, raised at apply time
	reset       bool   // RESET <name>
	resetAll    bool   // RESET ALL
	fromCurrent bool   // SET <name> FROM CURRENT — configValue resolved at apply time
}

// currentGUCResolver resolves the calling session's live/current effective
// value for a GUC name — the mechanism `ALTER DATABASE/ROLE ... SET <name>
// FROM CURRENT` needs. Mirrors PG's ExtractSetVariableArgs VAR_SET_CURRENT
// case (postgres/src/backend/utils/misc/guc_funcs.c), which resolves via
// GetConfigOptionByName(name, NULL, false). ok=false means the name is not a
// recognised GUC (a nil resolver — no live session, e.g. some embedded/test
// paths — behaves the same way).
type currentGUCResolver func(name string) (string, bool)

// parseAlterDatabaseConfig recognises the SET/RESET forms of ALTER DATABASE
// described on alterDatabaseConfigOp. Returns ok=false for any other SQL
// (including unrecognised ALTER DATABASE sub-forms), leaving the caller to
// fall through to its existing behaviour.
func parseAlterDatabaseConfig(sql string) (alterDatabaseConfigOp, bool) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "alter database ") {
		return alterDatabaseConfigOp{}, false
	}
	dbName, rest, ok := splitLeadingSQLToken(s[len("alter database "):])
	if !ok || dbName == "" {
		return alterDatabaseConfigOp{}, false
	}
	lowerRest := strings.ToLower(rest)
	switch {
	case strings.HasPrefix(lowerRest, "set "):
		rest = strings.TrimSpace(rest[len("set "):])
		if name, value, reset, matched := parseSetRestSpecialForm(rest); matched {
			if reset {
				return alterDatabaseConfigOp{dbName: dbName, configName: name, reset: true}, true
			}
			return alterDatabaseConfigOp{dbName: dbName, configName: name, configValue: value}, true
		}
		configName, rest, ok := splitLeadingConfigName(rest)
		if !ok || configName == "" {
			return alterDatabaseConfigOp{}, false
		}
		// "var_name FROM CURRENT" (set_rest_more's VAR_SET_CURRENT production,
		// postgres/src/backend/parser/gram.y) — the value is the live session's
		// CURRENT effective value for configName, resolved later at apply time
		// (parseAlterDatabaseConfig stays a pure/session-less parse function).
		if strings.EqualFold(strings.TrimSpace(rest), "from current") {
			return alterDatabaseConfigOp{dbName: dbName, configName: configName, fromCurrent: true}, true
		}
		switch lowerRest := strings.ToLower(rest); {
		case strings.HasPrefix(lowerRest, "to "):
			rest = strings.TrimSpace(rest[len("to "):])
		case strings.HasPrefix(rest, "="):
			rest = strings.TrimSpace(rest[1:])
		default:
			return alterDatabaseConfigOp{}, false
		}
		if strings.EqualFold(rest, "default") {
			return alterDatabaseConfigOp{dbName: dbName, configName: configName, reset: true}, true
		}
		value, ok, valueErr := flattenConfigValueList(configName, rest)
		if !ok {
			return alterDatabaseConfigOp{}, false
		}
		return alterDatabaseConfigOp{dbName: dbName, configName: configName, configValue: value, valueErr: valueErr}, true
	case strings.HasPrefix(lowerRest, "reset "):
		rest = strings.TrimSpace(rest[len("reset "):])
		if strings.EqualFold(rest, "all") {
			return alterDatabaseConfigOp{dbName: dbName, resetAll: true}, true
		}
		configName, _, ok := splitLeadingConfigName(rest)
		if !ok || configName == "" {
			return alterDatabaseConfigOp{}, false
		}
		return alterDatabaseConfigOp{dbName: dbName, configName: configName, reset: true}, true
	}
	return alterDatabaseConfigOp{}, false
}

// splitLeadingConfigName reads the configuration parameter name of a SET /
// RESET clause: an identifier, downcased unless it was double-quoted, as the
// grammar's var_name (ColId) delivers it.
func splitLeadingConfigName(s string) (name, rest string, ok bool) {
	quoted := strings.HasPrefix(strings.TrimLeft(s, " \t\r\n"), `"`)
	name, rest, ok = splitLeadingSQLToken(s)
	if ok && !quoted {
		name = strings.ToLower(name)
	}
	return name, rest, ok
}

// splitLeadingSQLToken reads one SQL token (a double-quoted identifier, or a
// bare run of characters up to the next delimiter) from the start of s and
// returns it alongside the remainder of s (leading whitespace trimmed).
// Stops at whitespace, ';', ',', '(', ')', or '=' for a bare token so a
// config name immediately followed by "=value" (no space) still splits
// correctly. ok=false when s has no leading token.
func splitLeadingSQLToken(s string) (token, rest string, ok bool) {
	s = strings.TrimLeft(s, " \t\r\n")
	if s == "" {
		return "", "", false
	}
	if s[0] == '"' {
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			return "", "", false
		}
		token = s[1 : 1+end]
		rest = strings.TrimLeft(s[1+end+1:], " \t\r\n")
		return token, rest, true
	}
	end := 0
	for end < len(s) {
		c := s[end]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == ',' || c == '(' || c == ')' || c == '=' {
			break
		}
		end++
	}
	if end == 0 {
		return "", "", false
	}
	token = s[:end]
	rest = strings.TrimLeft(s[end:], " \t\r\n")
	return token, rest, true
}

// flattenConfigValueList flattens the `var_list` after `SET name TO` /
// `SET name =` into the text PG stores in pg_db_role_setting.setconfig —
// AlterSetting calls ExtractSetVariableArgs, i.e. flatten_set_variable_args:
// elements joined with ", ", identifiers downcased, string elements of a
// GUC_LIST_QUOTE variable identifier-quoted, and more than one element an
// error for a non-list variable (returned as err, raised at apply time).
// Text that does not lex as a var_list falls back to the old text-level
// flattening.
func flattenConfigValueList(name, s string) (value string, ok bool, err error) {
	if args, ok := parser.ParseSetArgList(s); ok {
		v, err := misc.FlattenSetArgs(strings.ToLower(name), args)
		return v, true, err
	}
	v, ok := flattenConfigValueListLegacy(s)
	return v, ok, nil
}

// flattenSpecialFormValue flattens the value of one of set_rest's dedicated
// forms (SET SCHEMA / NAMES / TIME ZONE / ROLE / SESSION AUTHORIZATION) for
// the variable it maps to. Those forms take a single value, so a flattening
// error is a non-match.
func flattenSpecialFormValue(name, s string) (string, bool) {
	v, ok, err := flattenConfigValueList(name, s)
	if err != nil {
		return "", false
	}
	return v, ok
}

// flattenConfigValueListLegacy is the text-level fallback for a value that
// does not lex as a var_list (e.g. a bare 64MB): string literals unquoted,
// other elements verbatim, comma-joined.
func flattenConfigValueListLegacy(s string) (string, bool) {
	parts, ok := splitTopLevelSQLCommas(s)
	if !ok || len(parts) == 0 {
		return "", false
	}
	flat := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			return "", false
		}
		if p[0] == '\'' {
			val, ok := unquoteSQLStringLiteral(p)
			if !ok {
				return "", false
			}
			flat = append(flat, val)
		} else if p[0] == '"' && strings.HasSuffix(p, `"`) && len(p) >= 2 {
			flat = append(flat, p[1:len(p)-1])
		} else {
			flat = append(flat, p)
		}
	}
	return strings.Join(flat, ","), true
}

// parseSetRestSpecialForm recognizes the SQL-standard/PostgreSQL "special
// syntaxes" that gram.y's set_rest production accepts as alternatives to
// the generic `name TO|= value` form (postgres/src/backend/parser/gram.y,
// set_rest: TIME ZONE / SCHEMA / NAMES / ROLE / SESSION AUTHORIZATION /
// XML OPTION). SetResetClause — used by both the plain SET statement and
// ALTER DATABASE/ROLE's SET clause (AlterDatabaseSetStmt/AlterRoleSetStmt)
// — reduces to the identical set_rest production, so these forms are valid
// there too and PG's AlterSetting stores the same translated name/value
// pair into pg_db_role_setting (dbcommands.c AlterDatabaseSet -> guc_funcs.c
// ExtractSetVariableArgs). rest is the text immediately following the "set "
// keyword (already trimmed). matched=false means rest is not one of these
// forms; the caller should fall back to generic name/value parsing.
//
// TRANSACTION SNAPSHOT is deliberately excluded: its VAR_SET_MULTI kind has
// no case in ExtractSetVariableArgs, so real PG cannot store it via
// AlterSetting either — it is a transaction-scoped command, not a
// persistable GUC.
func parseSetRestSpecialForm(rest string) (configName, configValue string, reset, matched bool) {
	lower := strings.ToLower(rest)
	switch {
	case strings.HasPrefix(lower, "time zone "):
		val := strings.TrimSpace(rest[len("time zone "):])
		// zone_value through the grammar, as the SET TIME ZONE statement
		// itself goes: LOCAL / DEFAULT reset, INTERVAL 'x' [qualifier]
		// coerced to INTERVAL '<interval_out>'.
		if v, reset, ok, err := parser.TimeZoneSetValue(val); ok && err == nil {
			return "timezone", v, reset, true
		}
		v, ok := flattenSpecialFormValue("timezone", val)
		if !ok {
			return "", "", false, false
		}
		return "timezone", v, false, true
	case strings.HasPrefix(lower, "schema "):
		val := strings.TrimSpace(rest[len("schema "):])
		v, ok := flattenSpecialFormValue("search_path", val)
		if !ok {
			return "", "", false, false
		}
		return "search_path", v, false, true
	case lower == "names" || strings.HasPrefix(lower, "names "):
		val := strings.TrimSpace(rest[len("names"):])
		if val == "" || strings.EqualFold(val, "default") {
			return "client_encoding", "", true, true
		}
		v, ok := flattenSpecialFormValue("client_encoding", val)
		if !ok {
			return "", "", false, false
		}
		return "client_encoding", v, false, true
	case strings.HasPrefix(lower, "role "):
		val := strings.TrimSpace(rest[len("role "):])
		v, ok := flattenSpecialFormValue("role", val)
		if !ok {
			return "", "", false, false
		}
		return "role", v, false, true
	case strings.HasPrefix(lower, "session authorization "):
		val := strings.TrimSpace(rest[len("session authorization "):])
		if strings.EqualFold(val, "default") {
			return "session_authorization", "", true, true
		}
		v, ok := flattenSpecialFormValue("session_authorization", val)
		if !ok {
			return "", "", false, false
		}
		return "session_authorization", v, false, true
	case strings.HasPrefix(lower, "xml option "):
		val := strings.TrimSpace(rest[len("xml option "):])
		switch strings.ToUpper(val) {
		case "DOCUMENT":
			return "xmloption", "DOCUMENT", false, true
		case "CONTENT":
			return "xmloption", "CONTENT", false, true
		}
		return "", "", false, false
	}
	return "", "", false, false
}

// splitTopLevelSQLCommas splits s on ',' characters that are not inside a
// single-quoted string (honouring the SQL '' doubled-quote escape). Returns
// ok=false on an unterminated string literal.
func splitTopLevelSQLCommas(s string) ([]string, bool) {
	var parts []string
	start := 0
	i, n := 0, len(s)
	for i < n {
		switch s[i] {
		case '\'':
			i++
			for i < n {
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			if i > n {
				return nil, false
			}
		case ',':
			parts = append(parts, s[start:i])
			i++
			start = i
		default:
			i++
		}
	}
	parts = append(parts, s[start:])
	return parts, true
}

// unquoteSQLStringLiteral strips the surrounding single quotes from a SQL
// string literal and unescapes doubled single quotes ('' -> '). ok=false
// when s is not a well-formed 'quoted' literal.
func unquoteSQLStringLiteral(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", false
	}
	inner := s[1 : len(s)-1]
	return strings.ReplaceAll(inner, "''", "'"), true
}

// classifyDatabaseDDL returns the kind and the database name when sql
// is a recognisable CREATE/DROP DATABASE statement. Anything else
// returns `databaseDDLNone`.
//
// The pattern matched is intentionally loose:
//
//   create database <name> [...]
//   drop   database [if exists] <name> [...]
//
// Any trailing options other than TEMPLATE (ENCODING, OWNER, …) are still
// ignored — goopg has no per-database storage to apply them to and HammerDB
// does not pass any. TEMPLATE is extracted separately by
// createDatabaseTemplateName and validated by resolveCreateDatabaseTemplate
// (M0122-0007 4e).
func classifyDatabaseDDL(sql string) (databaseDDLKind, string) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "create database "):
		return databaseDDLCreate, extractFirstIdentifier(s[len("create database "):])
	case strings.HasPrefix(lower, "drop database if exists "):
		return databaseDDLDrop, extractFirstIdentifier(s[len("drop database if exists "):])
	case strings.HasPrefix(lower, "drop database "):
		return databaseDDLDrop, extractFirstIdentifier(s[len("drop database "):])
	}
	return databaseDDLNone, ""
}

// databaseRenameFromAlter recognises the `ALTER DATABASE <name> RENAME TO
// <newname>` form and extracts both names, mirroring roleRenameFromAlter
// (role_ddl.go). ok is false for any other ALTER DATABASE shape (the
// SET/RESET config form handled by parseAlterDatabaseConfig, CONNECTION
// LIMIT, OWNER TO, IS_TEMPLATE, TABLESPACE, ...), which keep falling through
// to the pre-existing compatNoopCommandTag no-op absorption unchanged.
// M0134-0117.
func databaseRenameFromAlter(norm string) (name, newName string, ok bool) {
	const prefix = "alter database "
	if !strings.HasPrefix(norm, prefix) {
		return "", "", false
	}
	rest := strings.TrimSpace(norm[len(prefix):])
	name = extractFirstSQLIdent(norm, rest)
	if name == "" {
		return "", "", false
	}
	pos := strings.Index(rest, name)
	if pos < 0 {
		return "", "", false
	}
	tail := strings.TrimSpace(rest[pos+len(name):])
	if !strings.HasPrefix(tail, "rename to ") {
		return "", "", false
	}
	tail = strings.TrimSpace(tail[len("rename to "):])
	newName = extractFirstSQLIdent(norm, tail)
	if newName == "" {
		return "", "", false
	}
	return name, newName, true
}

// renameDatabase implements `ALTER DATABASE <name> RENAME TO <newname>`,
// mirroring PostgreSQL's RenameDatabase (postgres/src/backend/commands/
// dbcommands.c): database-exists (3D000), currently-open-database
// (0A000/FeatureNotSupported — "current database cannot be renamed", the
// check RenameDatabase runs before touching the catalog), and
// new-name-already-exists (42710) checks, then re-keys the catalog database
// registry (preserving the oid). liveDBName is the calling connection's own
// database (tryHandleDatabaseDDL's parameter of the same name), needed for
// the currently-open-database check. The shared pg_database heap row gets the
// new name too (M0149-0128). M0134-0117.
func (s *Server) renameDatabase(name, newName, liveDBName, actingRole string) error {
	im, isInMem := s.cfg.Catalog.(*catalog.InMemory)
	if !isInMem || im == nil {
		return &databaseDDLError{code: errcodes.SystemError, msg: "database rename requires an in-memory catalog"}
	}
	if !im.HasDatabase(name) {
		return &databaseDDLError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("database %q does not exist", name)}
	}
	if err := s.checkDatabaseOwner(name, actingRole); err != nil {
		return err
	}
	if !s.mayCreateDatabases(actingRole) {
		return &databaseDDLError{code: errcodes.InsufficientPrivilege, msg: "permission denied to rename database"}
	}
	if strings.EqualFold(name, liveDBName) {
		return &databaseDDLError{code: errcodes.FeatureNotSupported, msg: "current database cannot be renamed"}
	}
	if im.HasDatabase(newName) {
		return &databaseDDLError{code: errcodes.DuplicateObject, msg: fmt.Sprintf("database %q already exists", newName)}
	}
	// The pg_database row first: startup reads the name back from it.
	// M0149-0128.
	if oid := im.DatabaseOid(name); oid != 0 {
		if err := s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
			return executor.RenamePgDatabaseCatalogRow(ectx, catalog.PgDatabaseRowOid(oid), newName)
		}); err != nil {
			return err
		}
	}
	if !im.RenameDatabase(name, newName) {
		return &databaseDDLError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("database %q does not exist", name)}
	}
	return nil
}

// dropDatabaseForceRe matches the trailing `[ [ WITH ] ( FORCE ) ]` clause of
// a DROP DATABASE statement (gram.y's createdb_opt_list analog, reused for
// DROP DATABASE) — the only option this bypass recognises. Any other
// trailing option keeps falling through classifyDatabaseDDL's existing
// "trailing options are ignored" looseness (package doc comment above).
var dropDatabaseForceRe = regexp.MustCompile(`(?:with\s*)?\(\s*force\s*\)\s*$`)

// dropDatabaseHasForce reports whether sql is a DROP DATABASE statement
// carrying a WITH (FORCE) (or bare (FORCE)) option — PG's dbcommands.c
// dropdb() `force` argument, sourced from DropdbStmt.options in
// standard_ProcessUtility.
func dropDatabaseHasForce(sql string) bool {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	return dropDatabaseForceRe.MatchString(strings.ToLower(s))
}

// createDatabaseTemplateRe matches the `TEMPLATE [=] <name>` option
// (gram.y's createdb_opt_item T_TEMPLATE case) within a CREATE DATABASE
// statement's trailing option list. Applied only to the substring AFTER the
// new database's own name (see createDatabaseTemplateName) — never to the
// whole statement — so a name that happens to start with "template" (e.g.
// `CREATE DATABASE template_scratch`) is never mistaken for the option
// itself.
var createDatabaseTemplateRe = regexp.MustCompile(`(?i)\btemplate\s*=?\s*(?:"([^"]*)"|([A-Za-z_][A-Za-z0-9_$]*))`)

// createDatabaseTemplateName returns the TEMPLATE option's target database
// name for a CREATE DATABASE statement, defaulting to "template1" when the
// option is absent — mirrors dbcommands.c createdb()'s "if (!dbtemplate)
// dbtemplate = template1" default (postgres/src/backend/commands/
// dbcommands.c). sql must already be known (via classifyDatabaseDDL) to be a
// CREATE DATABASE statement.
func createDatabaseTemplateName(sql string) string {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "create database ") {
		return "template1"
	}
	rest := s[len("create database "):]
	_, end := extractFirstIdentifierSpan(rest)
	m := createDatabaseTemplateRe.FindStringSubmatch(rest[end:])
	if m == nil {
		return "template1"
	}
	if m[1] != "" {
		return m[1]
	}
	return downcaseASCII(m[2]) // M0150-0091
}

// createDatabaseStrategyRe / createDatabaseTablespaceRe match the
// `STRATEGY [=] <name>` and `TABLESPACE [=] <name>` options (gram.y's
// createdb_opt_item) in a CREATE DATABASE statement's trailing option list,
// like createDatabaseTemplateRe. M0149-0030b.
var (
	createDatabaseStrategyRe   = regexp.MustCompile(`(?i)\bstrategy\s*=?\s*(?:"([^"]*)"|'([^']*)'|([A-Za-z_][A-Za-z0-9_$]*))`)
	createDatabaseTablespaceRe = regexp.MustCompile(`(?i)\btablespace\s*=?\s*(?:"([^"]*)"|([A-Za-z_][A-Za-z0-9_$]*))`)
)

// createDatabaseOptionValue returns the value re captures in a CREATE
// DATABASE statement's options (after the new database's name), and whether
// the option is present. A bare identifier is folded to lower case.
func createDatabaseOptionValue(sql string, re *regexp.Regexp) (string, bool) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	if !strings.HasPrefix(strings.ToLower(s), "create database ") {
		return "", false
	}
	rest := s[len("create database "):]
	_, end := extractFirstIdentifierSpan(rest)
	m := re.FindStringSubmatch(rest[end:])
	if m == nil {
		return "", false
	}
	for i := 1; i < len(m)-1; i++ {
		if m[i] != "" {
			return m[i], true
		}
	}
	return strings.ToLower(m[len(m)-1]), true
}

// createDatabaseFileCopy validates the STRATEGY option as createdb does
// (dbcommands.c: "wal_log" or "file_copy", case-insensitive, WAL_LOG by
// default) and reports whether FILE_COPY was asked for.
func createDatabaseFileCopy(sql string) (bool, error) {
	v, ok := createDatabaseOptionValue(sql, createDatabaseStrategyRe)
	if !ok {
		return false, nil
	}
	switch strings.ToLower(v) {
	case "wal_log":
		return false, nil
	case "file_copy":
		return true, nil
	}
	return false, &databaseDDLError{
		code: errcodes.InvalidParameterValue,
		msg:  fmt.Sprintf("invalid create database strategy %q", v),
		hint: `Valid strategies are "wal_log" and "file_copy".`,
	}
}

// createDatabaseOptTokenRe splits a CREATE DATABASE option list into
// tokens: a quoted string, `=`, or a run of other non-blank characters.
var createDatabaseOptTokenRe = regexp.MustCompile(`'(?:[^']|'')*'|"(?:[^"]|"")*"|=|[^\s=]+`)

// createDatabaseOptToken walks a CREATE DATABASE option list the way
// gram.y's createdb_opt_list reads it — `[WITH] name [=] value ...`, the
// name CONNECTION LIMIT being two words — and returns the value given for
// the option name (case-insensitive). Walking name/value pairs keeps a
// value such as `OWNER oid` from being read as the option.
func createDatabaseOptToken(opts, name string) (string, bool) {
	toks := createDatabaseOptTokenRe.FindAllString(opts, -1)
	i := 0
	if i < len(toks) && strings.EqualFold(toks[i], "with") {
		i++
	}
	for i < len(toks) {
		opt := strings.ToLower(toks[i])
		i++
		if opt == "connection" && i < len(toks) && strings.EqualFold(toks[i], "limit") {
			i++
		}
		if i < len(toks) && toks[i] == "=" {
			i++
		}
		if i >= len(toks) {
			return "", opt == name
		}
		val := toks[i]
		i++
		if opt == name {
			return val, true
		}
	}
	return "", false
}

// createDatabaseOID is createdb's OID option (dbcommands.c): defGetObjectId
// (a number; anything else is 42601 "oid requires a numeric value"; a value
// beyond the OID range fails as oidin does), refused below
// FirstNormalObjectId unless allow_system_table_mods is on. 0 when absent.
// M0150-0087.
func createDatabaseOID(sql string, resolveCurrent currentGUCResolver) (uint32, error) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	if !strings.HasPrefix(strings.ToLower(s), "create database ") {
		return 0, nil
	}
	rest := s[len("create database "):]
	_, end := extractFirstIdentifierSpan(rest)
	v, ok := createDatabaseOptToken(rest[end:], "oid")
	if !ok {
		return 0, nil
	}
	if v == "" || strings.ContainsAny(v[:1], `'"`) || strings.Trim(v, "0123456789.eE+-") != "" {
		return 0, &databaseDDLError{code: errcodes.SyntaxError, msg: "oid requires a numeric value"}
	}
	n, perr := strconv.ParseUint(v, 10, 32)
	if perr != nil {
		if _, ferr := strconv.ParseFloat(v, 64); ferr == nil && strings.Trim(v, "0123456789") == "" {
			return 0, &databaseDDLError{code: errcodes.NumericValueOutOfRange,
				msg: fmt.Sprintf("value \"%s\" is out of range for type oid", v)}
		}
		return 0, &databaseDDLError{code: errcodes.InvalidTextRepresentation,
			msg: fmt.Sprintf("invalid input syntax for type oid: \"%s\"", v)}
	}
	if n < uint64(catalog.FirstUserOID) {
		mods := ""
		if resolveCurrent != nil {
			mods, _ = resolveCurrent("allow_system_table_mods")
		}
		if v := strings.ToLower(strings.TrimSpace(mods)); v != "on" && v != "true" && v != "yes" && v != "1" {
			return 0, &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: fmt.Sprintf("OIDs less than %d are reserved for system objects", catalog.FirstUserOID)}
		}
	}
	return uint32(n), nil
}

// createDatabaseOIDOwner names the database that has oid, if any.
func createDatabaseOIDOwner(cat catalog.Catalog, oid uint32) (string, bool) {
	if im, ok := cat.(*catalog.InMemory); ok {
		for _, n := range im.ListDatabases() {
			if im.DatabaseOid(n) == oid {
				return n, true
			}
		}
	}
	return "", false
}

// createDatabaseEncodingRe matches the `ENCODING [=] <name>` option
// (gram.y's createdb_opt_item ENCODING case) within a CREATE DATABASE
// statement's trailing option list. Applied only to the substring AFTER the
// new database's own name, like createDatabaseTemplateRe. M0122-0008.
var createDatabaseEncodingRe = regexp.MustCompile(`(?i)\bencoding\s*=?\s*(?:"([^"]*)"|'([^']*)'|([A-Za-z_][A-Za-z0-9_$]*))`)

// extractEncodingRawFromSQL returns the raw ENCODING option value from a CREATE
// DATABASE statement. sql must already be known (via classifyDatabaseDDL) to be
// a CREATE DATABASE statement. Returns ("", false) when no ENCODING [=] <name>
// option is present. The returned string is the exact name as written (unquoted
// for bare identifiers, without surrounding quotes for quoted forms) — the
// caller passes it to catalog.ValidServerEncodingName for validation and uses
// it verbatim for error messages. M0122-0008.
func extractEncodingRawFromSQL(sql string) (string, bool) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "create database ") {
		return "", false
	}
	rest := s[len("create database "):]
	_, end := extractFirstIdentifierSpan(rest)
	m := createDatabaseEncodingRe.FindStringSubmatch(rest[end:])
	if m == nil {
		return "", false
	}
	if m[1] != "" {
		return m[1], true // double-quoted
	}
	if m[2] != "" {
		return m[2], true // single-quoted (PG also accepts this)
	}
	return m[3], true // bare identifier
}

// extractFirstIdentifier reads the first SQL identifier from s,
// honouring double-quoted form. Returns "" when s is empty or
// the leading token is not an identifier.
func extractFirstIdentifier(s string) string {
	name, _ := extractFirstIdentifierSpan(s)
	return name
}

// extractFirstIdentifierSpan is extractFirstIdentifier's span-returning
// twin: it additionally reports how many bytes of the ORIGINAL (untrimmed) s
// the identifier — plus any leading whitespace and surrounding quotes —
// consumed, so a caller can slice the remainder of s (e.g. CREATE DATABASE's
// trailing option list, see createDatabaseTemplateName) without re-parsing
// the name itself. extractFirstIdentifier is a thin wrapper that discards
// end.
func extractFirstIdentifierSpan(s string) (name string, end int) {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	skipped := len(s) - len(trimmed)
	if trimmed == "" {
		return "", len(s)
	}
	if trimmed[0] == '"' {
		// scan.l's <xd> state: inside a quoted identifier "" is one
		// literal quote (xddouble) and every other byte, backslashes and
		// control characters included, is taken as is. Stopping at the
		// first quote truncated "a""b" to a, so createdb of a name holding
		// a quote made a different database (M0095-0004b3).
		var b strings.Builder
		for i := 1; i < len(trimmed); i++ {
			if trimmed[i] != '"' {
				b.WriteByte(trimmed[i])
				continue
			}
			if i+1 < len(trimmed) && trimmed[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			return b.String(), skipped + i + 1
		}
		return "", len(s)
	}
	e := 0
	for e < len(trimmed) {
		c := trimmed[e]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == ',' || c == '(' || c == ')' {
			break
		}
		e++
	}
	// An unquoted identifier is folded to lower case, as scan.l does with
	// downcase_identifier (ASCII letters only in a multibyte encoding), so
	// CREATE DATABASE FooBar makes foobar. M0150-0091.
	return downcaseASCII(trimmed[:e]), skipped + e
}

// downcaseASCII is downcase_identifier (scansup.c) for a multibyte server
// encoding: only the ASCII letters change.
func downcaseASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// databaseDDLCommandTag returns the wire-protocol CommandComplete tag
// for a CREATE/DROP/ALTER(SET/RESET) DATABASE statement. Mirrors
// upstream's tag.
func databaseDDLCommandTag(sql string) string {
	if strings.HasPrefix(normalizeCompatSQL(sql), "alter database ") {
		return "ALTER DATABASE"
	}
	kind, _ := classifyDatabaseDDL(sql)
	switch kind {
	case databaseDDLCreate:
		return "CREATE DATABASE"
	case databaseDDLDrop:
		return "DROP DATABASE"
	default:
		return ""
	}
}

// resolveActingRoleOID resolves actingRole (the connTx.NonSuperuserRole
// convention: "" means the bootstrap superuser) to a role OID, for recording
// as pg_database.datdba and for the permission checks. Falls back to
// catalog.BootstrapSuperuserOID only when the catalog has no roles.
func (s *Server) resolveActingRoleOID(actingRole string) uint32 {
	if actingRole == "" {
		return catalog.BootstrapSuperuserOID
	}
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return catalog.BootstrapSuperuserOID
	}
	// 0, no role at all, when the role was dropped under the session: it must
	// not act as the bootstrap superuser.
	oid, _ := im.RoleOID(actingRole)
	return oid
}

// resolveCreateDatabaseTemplate resolves templateName to the real dbOid
// CREATE DATABASE ... TEMPLATE should copy from, plus the sets of the
// template's own tables, sequences, plain views, and materialized views that
// this bounded slice knows how to copy (copyTemplateObjects does the rest).
// The template database must exist
// (mirrors dbcommands.c createdb()'s get_db_info ERRCODE_UNDEFINED_DATABASE
// check). Beyond that, three shapes are distinguished:
//
//   - the template has no user content:
//     returns (0, nil, nil, nil, nil) — "nothing to copy", the caller
//     proceeds exactly like a plain CREATE DATABASE (unchanged pre-existing
//     behavior, relied on by TestTryHandleDatabaseDDLCreateEmptyTemplateSucceeds).
//   - every one of the template's user relations is a plain, unindexed heap
//     table or an unindexed materialized view (!Virtual && !IsSequence &&
//     View == nil && OfTypeOID == 0 for plain tables; IsMatView && no index
//     for matviews, and the template's dbOid has zero registered indexes at
//     all — an index anywhere, including on a matview, still rules out the
//     whole database), plus any number of non-TEMPORARY sequences and plain
//     views: returns (srcOid, tables, sequences, views, matViews, nil) — the
//     caller copies each via copyTemplateTables / copyTemplateSequences /
//     copyTemplateViews / copyTemplateMatViews respectively (independent of
//     one another; a template can contain any combination of the four, or
//     none).
//   - the template contains anything else this slice does not implement
//     copying for (an index anywhere in the database, a typed table, or a
//     temporary sequence): returns a FeatureNotSupported error.
//     Index/typed-table TEMPLATE copying is deferred to a future loop (see
//     the deferral ledger) — copying just the bounded common case (plain
//     tables + sequences + views + matviews) first keeps each loop's blast
//     radius bounded, without also having to invent index-file cloning or
//     typed-table cloning in the same pass.
//
// A catalog that doesn't expose databaseTemplateRegistry (some test/embedded
// paths) skips every check.
func (s *Server) resolveCreateDatabaseTemplate(templateName string) (srcOid uint32, tables []*catalog.Table, sequences []executor.SeqInfo, views []*catalog.Table, matViews []*catalog.Table, err error) {
	tmpl, ok := s.cfg.Catalog.(databaseTemplateRegistry)
	if !ok {
		return 0, nil, nil, nil, nil, nil
	}
	oid, ok := tmpl.ResolveDatabaseOid(templateName)
	if !ok {
		return 0, nil, nil, nil, nil, &databaseDDLError{
			code: errcodes.UndefinedDatabase,
			msg:  fmt.Sprintf("template database %q does not exist", templateName),
		}
	}
	// createdb refuses a template left invalid by an interrupted DROP
	// DATABASE (dbcommands.c, database_is_invalid_oid). M0149-0005.
	if reg, ok := s.cfg.Catalog.(databaseConnLimitRegistry); ok && reg.DatabaseConnLimit(templateName) == catalog.DatconnlimitInvalidDB {
		return 0, nil, nil, nil, nil, &databaseDDLError{
			code: errcodes.ObjectNotInPrerequisiteState,
			msg:  fmt.Sprintf("cannot use invalid database \"%s\" as template", templateName),
			hint: "Use DROP DATABASE to drop invalid databases.",
		}
	}
	// Indexes on plain user tables are copied with their tables
	// (copyTemplateTables, M0149-0029a). An index on anything else — a
	// materialized view or a typed table — still rules the template out.
	unsupported := false
	var userTables []*catalog.Table
	var matViewTables []*catalog.Table
	for _, t := range tmpl.AllTables(oid) {
		if catalog.IsSystemRelation(t.OID) {
			// System/catalog relations (anything below catalog.FirstUserOID,
			// e.g. the heap-backed pg_attribute/pg_type rows every database's
			// namespace carries from bootstrap) don't represent user content
			// to copy and are never rejected for being present.
			continue
		}
		// Sequences and plain views never appear here: AllTables skips every
		// Virtual entry, and both CreateSequenceCatalogRelation and
		// CreateView always mark their pg_class row Virtual — they're
		// detected via executor.AllSequenceInfos / tmpl.AllViews below
		// instead, straight from their own respective registries.
		if t.OfTypeOID != 0 {
			unsupported = true
			continue
		}
		// Materialized views (M0122-0007 4e follow-up 43): unlike a plain
		// view, a matview's pg_class row is NOT Virtual (it owns real heap
		// storage, see execCreateMatView's CreateTable call) — it already
		// surfaces through this same AllTables loop, so it needs no separate
		// registry surface the way AllViews does for plain views. Still
		// subject to the whole-database index veto above (an unindexed
		// matview is the only shape this slice copies).
		if t.IsMatView {
			matViewTables = append(matViewTables, t)
			continue
		}
		userTables = append(userTables, t)
	}
	var seqInfos []executor.SeqInfo
	for _, si := range executor.AllSequenceInfos(oid) {
		// A TEMPORARY sequence is session-scoped and has no durable state
		// worth cloning; keep the whole template unsupported in that (rare)
		// case rather than silently dropping it.
		name := si.Name
		if si.Schema != "" && si.Schema != "public" {
			name = si.Schema + "." + si.Name
		}
		if executor.IsSequenceTemporary(name, oid) {
			unsupported = true
			continue
		}
		seqInfos = append(seqInfos, si)
	}
	// Plain views (M0122-0007 4e follow-up 42): unlike typed-tables above, a
	// view is always copyable in this slice — it is only an AST + raw SQL
	// text, no relation file and no per-database sys-btree bootstrap needed
	// (same reasoning as sequences). No unsupported check here.
	viewTables := tmpl.AllViews(oid)
	plain := make(map[uint32]bool, len(userTables))
	for _, t := range userTables {
		plain[t.OID] = true
	}
	for _, idx := range tmpl.AllIndexes(oid) {
		if idx.Table == nil || catalog.IsSystemRelation(idx.Table.OID) {
			continue
		}
		if !plain[idx.Table.OID] {
			unsupported = true
		}
	}
	if unsupported {
		return 0, nil, nil, nil, nil, &databaseDDLError{
			code: errcodes.FeatureNotSupported,
			msg: fmt.Sprintf("CREATE DATABASE ... TEMPLATE %q: copying a template database "+
				"containing typed tables, indexes on materialized views, or temporary "+
				"sequences is not yet "+
				"supported", templateName),
		}
	}
	if len(userTables) == 0 && len(seqInfos) == 0 && len(viewTables) == 0 && len(matViewTables) == 0 &&
		!s.hasTemplateObjects(oid, templateName) {
		return 0, nil, nil, nil, nil, nil
	}
	return oid, userTables, seqInfos, viewTables, matViewTables, nil
}

// createDatabasePhysicalDirectory creates base/<oid>/PG_VERSION for a
// just-allocated CREATE DATABASE oid (M0122-0007 physical-storage-isolation
// slice 2). Every relation created under this connection's own dbOid now
// physically routes its files through base/<oid> (internal/storage/smgr.go's
// relDir/sharedOrPerDBRelDir, wired by the per-database catalog-namespace
// epic, design 0122-0018) — so this scaffold is real, live storage, not a
// vestigial directory. A nil Pool (some test/embedded contexts, mirroring
// executor's ddlOp.relocateRelationPhysicalFile) or an empty DataDir is a
// silent no-op — the registry entry still stands alone, matching how other
// DDL operators skip cluster-filesystem effects in those contexts.
//
// TEMPLATE's target-existence and target-kind checks happen earlier, in
// resolveCreateDatabaseTemplate (called from tryHandleDatabaseDDL before this
// function runs) — but this function itself still only ever creates an EMPTY
// scaffold: it never copies the template's relation files into the new oid's
// directory. When resolveCreateDatabaseTemplate did find real tables to copy,
// tryHandleDatabaseDDL calls copyTemplateTables (below) separately, AFTER
// this function, to physically copy each relation file and register the
// cloned catalog.Table entries — the two-step split keeps this function's own
// contract (an empty base/<oid> scaffold) unchanged for every caller that
// still has nothing to copy (template0/template1/any other currently-empty
// database). Index/sequence/view/matview TEMPLATE copying remains
// unimplemented — see the deferral ledger.
func (s *Server) createDatabasePhysicalDirectory(oid uint32) error {
	if s.cfg.Pool == nil {
		return nil
	}
	dataDir := s.cfg.Pool.Manager().DataDir()
	if dataDir == "" {
		return nil
	}
	return initdb.CreatePerDatabaseScaffolding(dataDir, oid)
}

// createDatabaseByFileCopy is CreateDatabaseUsingFileCopy's copy step for the
// default tablespace: a checkpoint first, so every dirty buffer of the template
// is on disk, then copydir base/<srcDB> → base/<oid>. M0149-0030b.
//
// dstSpc places the copy (GetDatabasePath(oid, dstSpc)): a database created
// WITH TABLESPACE lives in pg_tblspc/<spc>/<version>/<oid>. M0149-0030a.
func (s *Server) createDatabaseByFileCopy(oid, srcDB, srcSpc, dstSpc uint32) error {
	if s.cfg.Checkpointer != nil {
		if err := s.cfg.Checkpointer.CheckpointNow(); err != nil {
			return err
		}
	}
	if err := initdb.CopyDatabaseDirectory(s.cfg.Pool.Manager().DataDir(), srcDB, srcSpc, oid, dstSpc); err != nil {
		return err
	}
	s.cfg.VM.CopyDatabase(srcDB, oid)
	s.cfg.FSM.CopyDatabase(srcDB, oid)
	return nil
}

// registerSystemCatalogsForNewDB registers pg_type/pg_attribute (M0143-0002e,
// read side of the per-database type-catalog fix,
// docs/design/0100-0149/m0143-0002d-per-database-type-catalog.md) into the
// new database's own catalog namespace, so a SeqScan against either relation
// under this database resolves to base/<oid>/1247|1249 instead of the
// process-wide default. The physical files already exist —
// createDatabasePhysicalDirectory's scaffolding (copyBootstrapCatalogImage)
// copies them from template0 for every CREATE DATABASE — so this call is
// registration-only. A nil Pool/non-InMemory catalog is a silent no-op,
// mirroring createDatabasePhysicalDirectory's own convention for
// test/embedded contexts.
func (s *Server) registerSystemCatalogsForNewDB(oid uint32) error {
	if s.cfg.Pool == nil {
		return nil
	}
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	dataDir := s.cfg.Pool.Manager().DataDir()
	if dataDir == "" {
		return nil
	}
	return initdb.RegisterSystemCatalogsForDB(dataDir, im, oid)
}

// walLogRelmapForNewDatabase emits the XLOG_RELMAP_UPDATE record for a
// just-created database's pg_filenode.map (B0.4, doc 02a §5): read the image
// the template0 copy placed in base/<oid>/ and journal it verbatim with
// tsid = pg_default (1663). Best-effort — see the call site.
func (s *Server) walLogRelmapForNewDatabase(oid uint32) {
	if s.cfg.WAL == nil || s.cfg.Pool == nil {
		return
	}
	dataDir := s.cfg.Pool.Manager().DataDir()
	if dataDir == "" {
		return
	}
	image, err := os.ReadFile(filepath.Join(dataDir, "base", strconv.FormatUint(uint64(oid), 10), "pg_filenode.map"))
	if err != nil {
		return // pre-B0.3 dir without an image — nothing to journal
	}
	const pgDefaultTablespace = 1663
	payload, err := xlog.EncodeRelmapUpdatePG(oid, pgDefaultTablespace, image)
	if err != nil {
		return
	}
	_, _, _ = s.cfg.WAL.Append(payload)
}

// walLogRelfileFPIs emits a full-page-image WAL record (XLOG_FPI) for every
// block of base/<dbOid>/<relOid>, so a real PG standby — which does not share
// goopg's disk — reconstructs the raw-copied relation file from the WAL stream.
// This is PG's WAL_LOG CREATE DATABASE strategy (log_newpage per copied block),
// completing B4.6 Stage 3a's RM_DBASE record. Best-effort: goopg's own restart
// reads the file directly from disk, so a WAL-less/embedded setup loses only
// stream parity, not the file. B4.6 Stage 3b.
func (s *Server) walLogRelfileFPIs(dbOid, relOid uint32) {
	if s.cfg.WAL == nil || s.cfg.Pool == nil {
		return
	}
	mgr := s.cfg.Pool.Manager()
	rel := storage.RelFileNode{DBOid: dbOid, RelOid: relOid, Fork: storage.MainFork}
	data, err := os.ReadFile(filepath.Join(mgr.DataDir(), mgr.RelPath(rel)))
	if err != nil {
		return
	}
	for off := 0; off+storage.BlockSize <= len(data); off += storage.BlockSize {
		blk := storage.BlockNumber(off / storage.BlockSize)
		page := storage.Page(data[off : off+storage.BlockSize])
		rec, encErr := xlog.EncodePageImagePG(rel, blk, page)
		if encErr != nil {
			return
		}
		if _, _, aerr := s.cfg.WAL.Append(rec); aerr != nil {
			return
		}
	}
}

// walLogNewDatabaseCatalogFPIs emits FPIs for every CATALOG relation file in the
// new database's directory (base/<dbOid>/<numeric>, relfilenode < FirstUserOID —
// the template0 catalog image copied by CreatePerDatabaseScaffolding). It MUST
// run before the template's user-table catalog rows are inserted (those land on
// base/<dbOid>/1259|1249 via XLOG_HEAP_INSERT), so on a standby the pristine
// template0 catalog pages are laid down first and the user rows are appended on
// top — not overwritten. pg_filenode.map / PG_VERSION are skipped (the RELMAP
// record and the RM_DBASE record respectively cover them). B4.6 Stage 3b.
func (s *Server) walLogNewDatabaseCatalogFPIs(dbOid uint32) {
	if s.cfg.WAL == nil || s.cfg.Pool == nil {
		return
	}
	dir := filepath.Join(s.cfg.Pool.Manager().DataDir(), "base", strconv.FormatUint(uint64(dbOid), 10))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		relOid, perr := strconv.ParseUint(e.Name(), 10, 32)
		if perr != nil || uint32(relOid) >= catalog.FirstUserOID {
			continue // non-relfile (pg_filenode.map, PG_VERSION) or a user table
		}
		s.walLogRelfileFPIs(dbOid, uint32(relOid))
	}
}

// activeLogicalSlotsInDB counts the logical slots of database dbOid that
// a backend holds (ReplicationSlotsCountDBSlots' nactive).
func (s *Server) activeLogicalSlotsInDB(dbOid uint32) int {
	if s.cfg.Slots == nil || dbOid == 0 {
		return 0
	}
	n := 0
	for _, sl := range s.cfg.Slots.List() {
		if sl.Kind == xlog.SlotLogical && sl.DatabaseOID == dbOid && sl.Active() {
			n++
		}
	}
	return n
}

// dropLogicalSlotsInDB is ReplicationSlotsDropDBSlots: every logical slot
// created in database dbOid is dropped with it.
func (s *Server) dropLogicalSlotsInDB(dbOid uint32) {
	if s.cfg.Slots == nil || dbOid == 0 {
		return
	}
	for _, sl := range s.cfg.Slots.List() {
		if sl.Kind == xlog.SlotLogical && sl.DatabaseOID == dbOid {
			if err := s.cfg.Slots.Drop(sl.Name); err != nil && s.cfg.Logger != nil {
				s.cfg.Logger.Warn("dropping a logical slot of a dropped database failed", "slot", sl.Name, "err", err)
			}
		}
	}
}

// removeDatabasePhysicalDirectory best-effort removes base/<oid>. Two
// callers: (1) CREATE DATABASE rollback when a later step (currently only
// the WAL append in the databaseDDLCreate branch above) fails — keeps the
// rollback symmetric with createDatabasePhysicalDirectory's creation; (2)
// DROP DATABASE's own success path (databaseDDLDrop branch, M0122-0007
// physical-storage-isolation slice 3), once the drop itself is durable. A
// failure here is non-fatal in both cases: it only leaves a harmless
// orphaned (CREATE rollback) or leaked (DROP) directory, the same "safe
// orphan" tolerance relocateRelationPhysicalFileCleanupOld documents for
// the tablespace-relocation case — DROP DATABASE has already succeeded
// from the client's point of view by the time this runs, so a filesystem
// error here must not turn into a user-visible DROP DATABASE failure.
func (s *Server) removeDatabasePhysicalDirectory(oid uint32) {
	if s.cfg.Pool == nil {
		return
	}
	dataDir := s.cfg.Pool.Manager().DataDir()
	if dataDir == "" {
		return
	}
	// dropdb: DropDatabaseBuffers before the files go, dirty pages
	// discarded unwritten. Left in the pool, a page of the dropped database
	// was read back by a later CREATE DATABASE ... OID with that oid: its
	// catalog inserts then landed on the old page, not on the copied one a
	// standby had (AI-20270102-000001-004).
	s.cfg.Pool.DropDatabaseBuffers(oid)
	_ = s.cfg.Pool.Manager().CloseDatabaseRelations(oid)
	s.cfg.VM.DropDatabase(oid) // the next checkpoint must not write forks there
	s.cfg.FSM.DropDatabase(oid)
	_ = initdb.RemovePerDatabaseScaffolding(dataDir, oid)
}

// copyTemplateTables clones each of tables (already validated by
// resolveCreateDatabaseTemplate as plain, unindexed heap tables owned by
// srcOid) into newOid: a fresh catalog.Table registration under newOid, a
// physical copy of the relation's MainFork data file, and pg_class/
// pg_attribute catalog-heap rows so a restart rediscovers the copy through
// the same per-database catalog-heap loader M0122-0007 4e follow-up 39 wired
// for an ordinary CREATE TABLE (internal/initdb/open.go's
// loadUserTablesFromHeapForDB). Mirrors real PostgreSQL's createdb(), which
// physically copies each relation's heap file page-by-page
// (copy_relation_data, postgres/src/backend/commands/dbcommands.c) rather
// than re-inserting rows one at a time — the row bytes are opaque tuples,
// self-describing only via the catalog's own TupleDesc (registered here
// separately via CreateTable), so copying the raw file brings the DATA along
// for free.
//
// On any failure partway through the loop, every table already registered
// under newOid by this call is unwound via rollbackTemplateCopy before the
// error is returned. The caller (databaseDDLCreate) additionally drops the
// whole new database registration/directory, but rollbackTemplateCopy keeps
// the in-memory catalog's per-oid namespace map from carrying a half-copied
// table set even for that brief window.
func (s *Server) copyTemplateTables(srcOid, newOid uint32, tables []*catalog.Table, objects *catalog.TemplateObjects, numbers executor.StoredNumbers) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		// No concrete InMemory catalog to clone into (some test/embedded
		// paths) — resolveCreateDatabaseTemplate already required this same
		// concrete type (via databaseTemplateRegistry) to produce a non-nil
		// tables slice, so this is unreachable in practice; defensive no-op
		// matches every other soft-typed-interface fallback in this file.
		return nil
	}
	indexesByTable := map[uint32][]*catalog.Index{}
	for _, idx := range im.AllIndexes(srcOid) {
		if idx.Table != nil {
			indexesByTable[idx.Table.OID] = append(indexesByTable[idx.Table.OID], idx)
		}
	}
	for _, srcTbl := range tables {
		// B4.6 Stage 2: PRESERVE the template's relation OID in the copy (real
		// PG semantics — CREATE DATABASE copies relations keeping their OIDs;
		// only the database OID is new). The new table shares srcTbl.OID but
		// lives in newOid's namespace (base/<newOid>/<srcOID>), so the same
		// relOid now legitimately appears in two databases — the catalog
		// namespace layer and the (dbOid,relOid)-keyed storage isolate them.
		// The whole pg_class / pg_attribute / pg_constraint picture is
		// copied, as PG copies the template's catalogs verbatim: owner,
		// NOT NULL and CHECK constraints, relfilenode, reloptions
		// (M0149-0029a; before, only the name and columns were carried).
		newTbl := cloneTemplateTable(srcTbl, newOid, objects)
		if err := numbers.Table(newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning table %q: %w", srcTbl.Name, err)
		}
		im.CopyObjectACL(catalog.ObjectACLKey(srcOid, srcTbl.OID), catalog.ObjectACLKey(newOid, newTbl.OID))
		if err := im.TryRegisterUserTable(newTbl, newOid); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning table %q: %w", srcTbl.Name, err)
		}
		oldRel := storage.RelFileNode{TblOid: srcTbl.Tablespace, DBOid: srcOid, RelOid: srcTbl.FileOID(), Fork: storage.MainFork}
		newRel := storage.RelFileNode{TblOid: newTbl.Tablespace, DBOid: newOid, RelOid: newTbl.FileOID(), Fork: storage.MainFork}
		if err := s.copyTemplateRelationFile(oldRel, newRel); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("copying relation file for table %q: %w", srcTbl.Name, err)
		}
		if err := s.copyTemplateToast(oldRel, newRel); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("copying the TOAST data of table %q: %w", srcTbl.Name, err)
		}
		if err := s.syncCopiedTableCatalogHeap(newOid, newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("syncing catalog heap for table %q: %w", srcTbl.Name, err)
		}
		// The table's indexes come with it, file and catalog rows alike:
		// PG's CREATE DATABASE copies every relation file of the template
		// (CreateDatabaseUsingWalLog / CreateDatabaseUsingFileCopy,
		// dbcommands.c), indexes included. M0149-0029a.
		for _, srcIdx := range indexesByTable[srcTbl.OID] {
			newIdx := cloneTemplateIndex(srcIdx, newTbl, newOid)
			if err := numbers.Index(newIdx); err != nil {
				s.rollbackTemplateCopy(newOid)
				return fmt.Errorf("cloning index %q: %w", srcIdx.Name, err)
			}
			if err := im.RegisterClonedIndex(newIdx, newOid); err != nil {
				s.rollbackTemplateCopy(newOid)
				return fmt.Errorf("cloning index %q: %w", srcIdx.Name, err)
			}
			oldIdxRel := storage.RelFileNode{TblOid: srcIdx.Tablespace, DBOid: srcOid, RelOid: srcIdx.FileOID(), Fork: storage.MainFork}
			newIdxRel := storage.RelFileNode{TblOid: newIdx.Tablespace, DBOid: newOid, RelOid: newIdx.FileOID(), Fork: storage.MainFork}
			if err := s.copyTemplateRelationFile(oldIdxRel, newIdxRel); err != nil {
				s.rollbackTemplateCopy(newOid)
				return fmt.Errorf("copying relation file for index %q: %w", srcIdx.Name, err)
			}
			if err := s.runCopiedCatalogHeapTxn(newOid, func(ectx *executor.Context) error {
				return executor.SyncIndexToCatalogHeap(ectx, newIdx)
			}); err != nil {
				s.rollbackTemplateCopy(newOid)
				return fmt.Errorf("syncing catalog heap for index %q: %w", srcIdx.Name, err)
			}
		}
	}
	return nil
}

// cloneTemplateTable copies a template table into database newOid: every
// field, with the slices copied so the clone shares no backing array with
// the template, and the planner statistics dropped (the new database has
// its own pg_statistic, empty until ANALYZE — PG copies pg_statistic too,
// ledgered).
func cloneTemplateTable(src *catalog.Table, newOid uint32, objects *catalog.TemplateObjects) *catalog.Table {
	t := *src
	t.DBOid = newOid
	t.Stats = nil
	t.ToastRows = catalog.ToastCatalogRows{}
	t.Columns = append([]catalog.Column(nil), src.Columns...)
	t.CheckConstraints = append([]string(nil), src.CheckConstraints...)
	t.NamedChecks = append([]catalog.NamedCheckConstraint(nil), src.NamedChecks...)
	t.NotNullConstraints = append([]catalog.NamedNotNullConstraint(nil), src.NotNullConstraints...)
	t.ForeignKeys = append([]catalog.ForeignKey(nil), src.ForeignKeys...)
	t.Triggers = cloneTemplateTriggers(src, src.OID, objects)
	t.InternalTriggers = append([]catalog.Trigger(nil), src.InternalTriggers...)
	t.Policies = append([]catalog.PolicyInfo(nil), src.Policies...)
	t.PartitionKeyExprs = append([]parser.Expr(nil), src.PartitionKeyExprs...)
	t.Rules = append([]catalog.RuleInfo(nil), src.Rules...)
	t.ForeignOptions = append([]string(nil), src.ForeignOptions...)
	t.ToastReloptions = append([]string(nil), src.ToastReloptions...)
	t.InheritsParentOIDs = append([]uint32(nil), src.InheritsParentOIDs...)
	return &t
}

func cloneTemplateTriggers(src *catalog.Table, tableOID uint32, objects *catalog.TemplateObjects) []catalog.Trigger {
	triggers := append([]catalog.Trigger(nil), src.Triggers...)
	for i := range triggers {
		trig := &triggers[i]
		trig.TableOID = tableOID
		if objects != nil && trig.FuncOID >= catalog.FirstUserOID {
			trig.FuncOID = objects.OIDs[catalog.ObjectAddress{Class: catalog.ProcedureRelationId, OID: trig.FuncOID}]
		}
		if trig.WhenExpr != nil {
			trig.StoredWhen = "" // it may call functions of the template
		}
	}
	return triggers
}

// cloneTemplateIndex copies a template index onto newTbl in database newOid,
// keeping its OID.
func cloneTemplateIndex(src *catalog.Index, newTbl *catalog.Table, newOid uint32) *catalog.Index {
	i := *src
	i.Table = newTbl
	i.DBOid = newOid
	i.Columns = append([]string(nil), src.Columns...)
	i.IncludeColumns = append([]string(nil), src.IncludeColumns...)
	i.ColDescending = append([]bool(nil), src.ColDescending...)
	i.ColNullsFirst = append([]bool(nil), src.ColNullsFirst...)
	i.ColOpClasses = append([]string(nil), src.ColOpClasses...)
	i.ColCollations = append([]string(nil), src.ColCollations...)
	i.ColExprs = append([]*parser.Expr(nil), src.ColExprs...)
	i.ColExprStrings = append([]string(nil), src.ColExprStrings...)
	return &i
}


// copyTemplateSequences clones each of the template's sequences into newOid.
// Unlike copyTemplateTables, a sequence has no relation file and no
// catalog-heap row to copy — its durable state is a process-global registry
// entry (internal/executor's seqRegistry) snapshotted/restored via
// executor.SnapshotSequenceState/RestoreSequenceFromWAL, plus the virtual
// pg_class(relkind='S') catalog table CreateSequenceCatalogRelation already
// uses for every other sequence-creation path (CREATE SEQUENCE, WAL replay).
func (s *Server) copyTemplateSequences(srcOid, newOid uint32, sequences []executor.SeqInfo) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		// No concrete InMemory catalog to clone into (some test/embedded
		// paths) — resolveCreateDatabaseTemplate already required this same
		// concrete type (via databaseTemplateRegistry) to produce a non-nil
		// sequences slice, so this is unreachable in practice; defensive
		// no-op matches copyTemplateTables' identical fallback.
		return nil
	}
	for _, si := range sequences {
		seqObjName := parser.ObjectName{Schema: si.Schema, Name: si.Name}
		name := si.Name
		if si.Schema != "" && si.Schema != "public" {
			name = si.Schema + "." + si.Name
		}
		payload, ok := executor.SnapshotSequenceState(name, srcOid)
		if !ok {
			// The source-database busy guard in tryHandleDatabaseDDL makes
			// this rare (no other backend can be connected to the template
			// mid-copy), but be defensive rather than clone a stale/missing
			// sequence: a concurrent superuser DROP SEQUENCE could still
			// race the AllSequenceInfos scan in resolveCreateDatabaseTemplate.
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning sequence %q: source sequence no longer exists", name)
		}
		payload.DBOid = newOid
		executor.RestoreSequenceFromWAL(payload)
		executor.CreateSequenceCatalogRelation(im, seqObjName, name, newOid)
		// The pg_class row, by which a restart finds the sequence. For its
		// definition see storeTemplateSequences.
		if err := s.runCopiedCatalogHeapTxn(newOid, func(ectx *executor.Context) error {
			if seqTbl, ok := im.LookupTable(seqObjName, newOid); ok {
				if srcTbl, ok := im.LookupTable(seqObjName, srcOid); ok {
					seqTbl.Unlogged = srcTbl.Unlogged
					copyRelationOwner(im, srcTbl, seqTbl)
				}
				return executor.SyncTableToCatalogHeap(ectx, seqTbl)
			}
			return nil
		}); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("syncing catalog heap for sequence %q: %w", name, err)
		}
	}
	return nil
}

// storeTemplateSequences writes the definitions of the copied sequences, and
// which column owns them: the tables must be there.
func (s *Server) storeTemplateSequences(newOid uint32, sequences []executor.SeqInfo) error {
	return s.runCopiedCatalogHeapTxn(newOid, func(ectx *executor.Context) error {
		for _, si := range sequences {
			name := si.Name
			if si.Schema != "" && si.Schema != "public" {
				name = si.Schema + "." + si.Name
			}
			executor.WALLogSequenceState(ectx, name)
		}
		return nil
	})
}

// copyTemplateViews clones each of the template's plain (non-materialized)
// views into newOid. Unlike copyTemplateTables, a view has no relation file
// and no pg_class/pg_attribute heap dependency of its own to copy up front —
// its durable state is just its parsed SELECT AST (catalog.Table.View) plus
// the raw defining SQL text (ViewDef), exactly what execCreateView stamps on
// an ordinary CREATE VIEW. CreateView is reused directly to register the
// clone (mirrors copyTemplateTables' CreateTable reuse); syncCopiedTableCatalogHeap
// then persists the pg_class/pg_attribute rows plus the RecordKindCreateView
// WAL snapshot (internal/executor/operators_ddl.go's syncTableToCatalogHeap
// already handles the View-specific WAL record generically, keyed only on
// tbl.View/tbl.IsMatView/tbl.ViewDef — no view-specific plumbing needed
// there). The view's own AST is safe to share by reference across the two
// catalog.Table entries (source and clone): once created, a view's Query is
// only ever replaced wholesale by a later CREATE OR REPLACE VIEW on that
// same name/dbOid, never mutated in place.
func (s *Server) copyTemplateViews(newOid uint32, views []*catalog.Table, objects *catalog.TemplateObjects) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		// No concrete InMemory catalog to clone into (some test/embedded
		// paths) — resolveCreateDatabaseTemplate already required this same
		// concrete type (via databaseTemplateRegistry) to produce a non-nil
		// views slice, so this is unreachable in practice; defensive no-op
		// matches copyTemplateTables' identical fallback.
		return nil
	}
	for _, srcView := range views {
		name := parser.ObjectName{Schema: srcView.Schema, Name: srcView.Name}
		cols := append([]catalog.Column(nil), srcView.Columns...)
		aliases := append([]string(nil), srcView.ViewColumnAliases...)
		newTbl, err := im.CreateView(name, cols, aliases, srcView.View, false, newOid)
		if err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning view %q: %w", srcView.Name, err)
		}
		// CreateView only sets View/ViewColumnAliases — the rest of the
		// view-specific state execCreateView stamps post-creation (mirrors
		// its own ordering, operators_ddl.go's execCreateView) must be
		// copied across explicitly.
		newTbl.ViewDef = srcView.ViewDef
		newTbl.CheckOption = srcView.CheckOption
		newTbl.SecurityBarrier = srcView.SecurityBarrier
		newTbl.SecurityBarrierSet = srcView.SecurityBarrierSet
		newTbl.SecurityInvoker = srcView.SecurityInvoker
		newTbl.SecurityInvokerSet = srcView.SecurityInvokerSet
		newTbl.Triggers = cloneTemplateTriggers(srcView, newTbl.OID, objects)
		newTbl.Rules = append([]catalog.RuleInfo(nil), srcView.Rules...)
		copyRelationOwner(im, srcView, newTbl)
	}
	return nil
}

// storeTemplateViews writes the rows of the views, once all relations of the new
// database have their OIDs.
func (s *Server) storeTemplateViews(newOid uint32, views []*catalog.Table, numbers executor.StoredNumbers) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	for _, srcView := range views {
		newTbl, ok := im.LookupTable(srcView.ExplicitName(), newOid)
		if !ok {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("the copy of view %q is lost", srcView.Name)
		}
		if err := numbers.Table(newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning view %q: %w", srcView.Name, err)
		}
		if err := s.syncCopiedTableCatalogHeap(newOid, newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("syncing catalog heap for view %q: %w", srcView.Name, err)
		}
	}
	return nil
}
// templateNumbers are the OIDs of the objects of the database dst that are copies
// of those of src, by the latter.
func (s *Server) templateNumbers(src, dst uint32, objects *catalog.TemplateObjects) executor.StoredNumbers {
	numbers := executor.StoredNumbers{}
	if objects != nil {
		for from, to := range objects.OIDs {
			if from.Class == catalog.ProcedureRelationId || from.Class == catalog.OperatorRelationId {
				numbers[from.OID] = to
			}
		}
	}
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
		for _, t := range im.UserRelations(dst) {
			if from, ok := im.LookupTable(t.ExplicitName(), src); ok {
				numbers[from.OID] = t.OID
			}
		}
		if rs := im.Routines(); rs != nil {
			for _, r := range rs.List() {
				if r.DBOid == dst {
					r.ArgDefaults = slices.Clone(r.ArgDefaults)
					for i := range r.ArgDefaults {
						r.ArgDefaults[i] = numbers.Text(r.ArgDefaults[i])
					}
				}
			}
		}
	}
	return numbers
}

// copyTemplateMatViews clones each of the template's materialized views into
// newOid. A materialized view combines both siblings above: like
// copyTemplateTables, it owns real heap storage (execCreateMatView's
// CreateTable call leaves Virtual: false) that must be physically copied via
// copyTemplateRelationFile; like copyTemplateViews, its defining query is a
// parsed SELECT AST (catalog.Table.View) plus raw SQL text (ViewDef) that
// CreateTable itself doesn't set and must be copied across explicitly.
// syncCopiedTableCatalogHeap's generic WAL handling already covers the
// RecordKindCreateMatView snapshot (syncTableToCatalogHeap, keyed on
// tbl.IsMatView/tbl.ViewDef, same funnel copyTemplateViews relies on for
// plain views) — no matview-specific plumbing needed there, and
// internal/initdb/matview_ddl_recovery.go's replay locates the reloaded
// table via LookupTableByOIDAllDBs, which is dbOid-agnostic and needs no
// changes for a copy living under a different dbOid than its source.
func (s *Server) copyTemplateMatViews(newOid uint32, matViews []*catalog.Table) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		// No concrete InMemory catalog to clone into (some test/embedded
		// paths) — resolveCreateDatabaseTemplate already required this same
		// concrete type (via databaseTemplateRegistry) to produce a non-nil
		// matViews slice, so this is unreachable in practice; defensive
		// no-op matches copyTemplateTables' identical fallback.
		return nil
	}
	for _, srcMV := range matViews {
		// As a table, it keeps its OID: the pointers to its long values have the OID
		// of its TOAST relation.
		if err := im.TryRegisterUserTable(cloneTemplateTable(srcMV, newOid, nil), newOid); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning materialized view %q: %w", srcMV.Name, err)
		}
	}
	return nil
}

// storeTemplateMatViews copies their files and writes their rows, as
// storeTemplateViews does.
func (s *Server) storeTemplateMatViews(srcOid, newOid uint32, matViews []*catalog.Table, numbers executor.StoredNumbers) error {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	for _, srcMV := range matViews {
		newTbl, ok := im.LookupTable(srcMV.ExplicitName(), newOid)
		if !ok {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("the copy of materialized view %q is lost", srcMV.Name)
		}
		if err := numbers.Table(newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("cloning materialized view %q: %w", srcMV.Name, err)
		}
		oldRel := storage.RelFileNode{TblOid: srcMV.Tablespace, DBOid: srcOid, RelOid: srcMV.FileOID(), Fork: storage.MainFork}
		newRel := storage.RelFileNode{TblOid: newTbl.Tablespace, DBOid: newOid, RelOid: newTbl.FileOID(), Fork: storage.MainFork}
		if err := s.copyTemplateRelationFile(oldRel, newRel); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("copying relation file for materialized view %q: %w", srcMV.Name, err)
		}
		if err := s.copyTemplateToast(oldRel, newRel); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("copying the TOAST data of materialized view %q: %w", srcMV.Name, err)
		}
		if err := s.syncCopiedTableCatalogHeap(newOid, newTbl); err != nil {
			s.rollbackTemplateCopy(newOid)
			return fmt.Errorf("syncing catalog heap for materialized view %q: %w", srcMV.Name, err)
		}
	}
	return nil
}


// rollbackTemplateCopy removes every table copyTemplateTables has registered
// under newOid so far, undoing a partial copy after a mid-loop failure.
// Best-effort: DropTable's own "does not exist" error can't fire here since
// every name being dropped came straight from AllTables(newOid).
func (s *Server) rollbackTemplateCopy(newOid uint32) {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return
	}
	for _, t := range im.AllTables(newOid) {
		_ = im.DropTable(parser.ObjectName{Schema: t.Schema, Name: t.Name}, newOid)
	}
	// Sequences are Virtual catalog tables (never returned by AllTables,
	// see resolveCreateDatabaseTemplate's doc comment) plus a separate
	// process-global registry entry (executor.seqRegistry) — mirror DROP
	// SEQUENCE's own pairing (operators_ddl.go) to clean up both.
	for _, si := range executor.AllSequenceInfos(newOid) {
		name := si.Name
		if si.Schema != "" && si.Schema != "public" {
			name = si.Schema + "." + si.Name
		}
		executor.DropSequence(name, newOid)
		_ = im.DropTable(parser.ObjectName{Schema: si.Schema, Name: si.Name}, newOid)
	}
	// Plain views are Virtual catalog tables too (never returned by
	// AllTables, same reason as sequences above) — clean up via AllViews +
	// DropView (mirrors DROP VIEW's own removal path, unlike the DropTable
	// pairing sequences use, since a view was registered via CreateView).
	for _, v := range im.AllViews(newOid) {
		_ = im.DropView(parser.ObjectName{Schema: v.Schema, Name: v.Name}, true, newOid)
	}
}

// copyTemplateRelationFile physically copies oldRel's MainFork data file to
// newRel's location, for CREATE DATABASE ... TEMPLATE's plain-table copy
// (copyTemplateTables). Mirrors internal/executor/operators_ddl.go's
// relocateRelationPhysicalFile copy+fsync discipline, but — unlike that
// tablespace-move helper, which retires oldRel once the move commits — never
// touches oldRel afterward: the source table must stay completely
// unaffected, since the template database keeps living (this is a COPY, not
// a move).
func (s *Server) copyTemplateRelationFile(oldRel, newRel storage.RelFileNode) error {
	if s.cfg.Pool == nil {
		// Embedded/test contexts with no cluster filesystem: nothing to copy.
		return nil
	}
	mgr := s.cfg.Pool.Manager()
	dataDir := mgr.DataDir()
	if dataDir == "" {
		return nil
	}
	if !mgr.Exists(oldRel) {
		// The template's table was never written to physically (e.g.
		// registered directly against the catalog by a test fixture that
		// bypasses the executor, or genuinely empty) — nothing to copy; the
		// new table starts with no physical file, exactly like any other
		// freshly created empty table.
		return nil
	}
	// Flush every buffered write for oldRel to disk before reading it —
	// InvalidateRel would DISCARD dirty pages instead of writing them, wrong
	// here since the copy must see the template's latest committed content.
	if err := s.cfg.Pool.FlushRel(oldRel); err != nil {
		return fmt.Errorf("flush template relation before copy: %w", err)
	}
	oldPath := filepath.Join(dataDir, mgr.RelPath(oldRel))
	newPath := filepath.Join(dataDir, mgr.RelPath(newRel))
	if err := os.MkdirAll(filepath.Dir(newPath), fileperm.Dir()); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(newPath), err)
	}
	if err := copyRelationFileFsync(oldPath, newPath); err != nil {
		return fmt.Errorf("copy %s to %s: %w", oldPath, newPath, err)
	}
	// B4.6 Stage 3b: WAL-log the copied user relation's blocks as full-page-
	// image records so a standby reconstructs the data (the catalog rows for
	// this table are journaled separately by syncCopiedTableCatalogHeap). Runs
	// after the RM_DBASE create + catalog-image FPIs emitted at CREATE time, so
	// base/<newDBOid> already exists on the standby.
	s.walLogRelfileFPIs(newRel.DBOid, newRel.RelOid)
	return nil
}

// copyRelationFileFsync copies src to dst byte-for-byte and fsyncs dst before
// returning, so the copied file is durable on disk before the CREATE
// DATABASE WAL append that makes it authoritative (mirrors
// copyTemplateRelationFile's caller-side ordering). This is database_ddl.go's
// own copy of internal/executor/operators_ddl.go's copyFileFsync (unexported
// in a different package, duplicated here rather than exported solely for
// this one caller).
func copyRelationFileFsync(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, fileperm.File())
	if err != nil {
		return err
	}
	defer func() {
		if cerr := out.Close(); err == nil {
			err = cerr
		}
	}()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	return file.Sync(out)
}

// syncCopiedTableCatalogHeap persists newTbl's pg_class/pg_attribute rows
// (plus its columns' DEFAULT-expression WAL snapshot, both via
// executor.SyncTableToCatalogHeap) into newOid's own catalog heap, exactly as
// an ordinary CREATE TABLE issued over a connection to that database would —
// see M0122-0007 4e follow-up 39. copyTemplateTables has no live
// per-connection *executor.Context to reuse here (CREATE DATABASE runs
// outside any user session's transaction), so this builds a minimal one and
// opens/commits its own short-lived internal mvcc transaction — mirroring
// internal/executor/applyworker.go's identical "build a minimal Context, no
// session/planner state" pattern for heap-writing background work that also
// has no client transaction to ride.
func (s *Server) syncCopiedTableCatalogHeap(newOid uint32, tbl *catalog.Table) error {
	return s.runCopiedCatalogHeapTxn(newOid, func(ectx *executor.Context) error {
		return executor.SyncTableToCatalogHeap(ectx, tbl)
	})
}

// runCopiedCatalogHeapTxn runs fn in a short internal transaction whose
// context writes newOid's own catalog heap (CREATE DATABASE runs outside any
// user session's transaction).
func (s *Server) runCopiedCatalogHeapTxn(newOid uint32, fn func(*executor.Context) error) error {
	if s.cfg.Pool == nil || s.cfg.TxnMgr == nil {
		// No cluster filesystem / transaction manager (some test/embedded
		// paths) — nothing to persist, matching createDatabasePhysicalDirectory's
		// own nil-Pool fallback.
		return nil
	}
	ectx := s.newExecContext()
	ectx.CurrentDatabaseOid = newOid
	if !executor.CatalogHeapSyncAvailable(ectx) {
		// pg_attribute isn't registered as a real heap-backed table in this
		// catalog (some test/embedded paths, mirrors catalogHeapSyncAvailable's
		// other callers) — nothing to persist; the in-memory catalog
		// registration from copyTemplateTables' CreateTable call already stands.
		return nil
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return fmt.Errorf("begin catalog-heap sync transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.cfg.TxnMgr.Rollback(tx)
		}
	}()
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		return fmt.Errorf("snapshot for catalog-heap sync transaction: %w", err)
	}
	ectx.Tx = tx
	ectx.Snap = snap
	if err := fn(ectx); err != nil {
		return err
	}
	if err := s.commitDatabaseDDL(tx); err != nil {
		return fmt.Errorf("commit catalog-heap sync transaction: %w", err)
	}
	committed = true
	return nil
}

// syncPgDatabaseHeapRow INSERTs the pg_database SHARED heap row (global/1262)
// for a freshly created database from its own short-lived internal transaction
// (B4.6 Stage 1). The new row's encoding/locale columns are cloned from the
// template database's heap row (templateOid); the executor writer maintains the
// 2671/2672 indexes. This is the standby's copy of the database catalog — a
// real PG18 standby replays the XLOG_HEAP_INSERT; goopg's own pg_database is
// still served from the registry VirtualRows. A nil Pool/TxnMgr (test/embedded)
// is a no-op, matching syncCopiedTableCatalogHeap.
func (s *Server) syncPgDatabaseHeapRow(newOid uint32, name string, owner, templateOid uint32, encodingOverride int32, locale catalog.DatabaseLocale, tablespace uint32) error {
	return s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
		return executor.SyncPgDatabaseCatalogRow(ectx, newOid, name, owner, templateOid, encodingOverride, locale, tablespace)
	})
}

// deletePgDatabaseHeapRow stamps the pg_database heap row for oid deleted
// (DROP DATABASE, B4.6 Stage 1) from its own short-lived transaction.
func (s *Server) deletePgDatabaseHeapRow(oid uint32) error {
	return s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
		// dropdb → pgstat_drop_database: the commit record names the
		// database's stats entry. M0149-0032b.
		executor.NoteDatabaseStatsDrop(ectx, oid)
		return executor.DeletePgDatabaseCatalogRow(ectx, oid)
	})
}

// runPgDatabaseHeapTxn opens a short-lived internal transaction wired for
// shared-catalog heap writes and runs fn against it, committing on success.
// Mirrors syncCopiedTableCatalogHeap / syncDbRoleSettingHeap scaffolding.
// CurrentDatabaseOid is DefaultDBOid so the CatalogHeapSyncAvailable guard can
// resolve pg_attribute; the write itself targets the SHARED pg_database rel
// (global/1262, DBOid 0).
func (s *Server) runPgDatabaseHeapTxn(fn func(*executor.Context) error) error {
	if s.cfg.Pool == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	ectx := s.newExecContext()
	ectx.CurrentDatabaseOid = catalog.DefaultDBOid
	if !executor.CatalogHeapSyncAvailable(ectx) {
		return nil
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return fmt.Errorf("begin pg_database sync transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.cfg.TxnMgr.Rollback(tx)
		}
	}()
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		return fmt.Errorf("snapshot for pg_database sync transaction: %w", err)
	}
	ectx.Tx = tx
	ectx.Snap = snap
	if err := fn(ectx); err != nil {
		return err
	}
	if err := s.commitDatabaseDDL(tx); err != nil {
		return fmt.Errorf("commit pg_database sync transaction: %w", err)
	}
	committed = true
	return nil
}

// syncDbRoleSettingHeap re-syncs the (setDatabase, setRole) pg_db_role_setting
// SHARED heap row (global/2964) from the current registry state — the B4.2
// replacement for the AlterDatabase/RoleSetConfig WAL records. Like
// syncCopiedTableCatalogHeap it opens its own short-lived internal transaction
// (config DDL is non-transactional in goopg — the registry mutation and record
// were always applied immediately, never rolled back). A nil Pool/TxnMgr
// (test/embedded) is a no-op, matching the old records' nil-WAL fallback.
func (s *Server) syncDbRoleSettingHeap(setDatabase, setRole uint32, entries []string) error {
	if s.cfg.Pool == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	ectx := s.newExecContext()
	ectx.CurrentDatabaseOid = catalog.DefaultDBOid // resolve pg_attribute for the heap-sync guard
	if !executor.CatalogHeapSyncAvailable(ectx) {
		return nil
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return fmt.Errorf("begin pg_db_role_setting sync transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.cfg.TxnMgr.Rollback(tx)
		}
	}()
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		return fmt.Errorf("snapshot for pg_db_role_setting sync transaction: %w", err)
	}
	ectx.Tx = tx
	ectx.Snap = snap
	if err := executor.SyncDbRoleSettingRow(ectx, setDatabase, setRole, entries); err != nil {
		return err
	}
	if err := s.commitDatabaseDDL(tx); err != nil {
		return fmt.Errorf("commit pg_db_role_setting sync transaction: %w", err)
	}
	committed = true
	return nil
}

// tryHandleDatabaseDDL returns (handled, notice, err). When handled is true
// the dispatch path should NOT fall through to compatNoopCommandTag.
//
//   - handled=true,  err=nil   → CommandComplete should be written
//   - handled=true,  err!=nil  → an ErrorResponse should be written
//   - handled=false, err=nil   → not a database DDL; continue dispatch
//
// The catalog mutation happens BEFORE the WAL append; if the WAL
// append fails the catalog mutation is rolled back so the on-disk
// state and in-memory state stay consistent.
//
// liveDBName is the calling connection's own database (connTx.DBName) —
// needed only for the ALTER DATABASE ... SET/RESET branch, which (mirroring
// execDatabaseACLChange's datacl v0-scope restriction) only takes real
// effect when the named database is the connection's own live database;
// naming any OTHER database is a silent no-op, matching goopg v0's
// single-live-database-storage scope (see the package doc comment above).
//
// actingRole is the session's current effective role (connTx.NonSuperuserRole,
// or "" for the bootstrap superuser — the same convention aclApplyGrant
// uses, see Context.ActingRole): CREATE DATABASE records it as the new database's
// datdba, and DROP DATABASE requires it to either own the target database or
// be a superuser (mirrors dbcommands.c dropdb()'s object_ownercheck call).
func (s *Server) tryHandleDatabaseDDL(sql string, liveDBName string, actingRole string, resolveCurrent currentGUCResolver) (bool, string, error) {
	return s.tryHandleDatabaseDDLWith(nil, sql, liveDBName, actingRole, resolveCurrent)
}

// tryHandleDatabaseDDLWith is tryHandleDatabaseDDL with the calling
// session's statement context and lock identity (st may be nil).
func (s *Server) tryHandleDatabaseDDLWith(st *ddlCallState, sql string, liveDBName string, actingRole string, resolveCurrent currentGUCResolver) (bool, string, error) {
	before := s.databaseDDLEnd.Load()
	handled, notice, err := s.databaseDDL(st, sql, liveDBName, actingRole, resolveCurrent)
	if handled && err == nil && st != nil && st.syncRep != nil && s.databaseDDLEnd.Load() != before {
		st.syncRep()
	}
	return handled, notice, err
}

func (s *Server) databaseDDL(st *ddlCallState, sql string, liveDBName string, actingRole string, resolveCurrent currentGUCResolver) (bool, string, error) {
	// CREATE / ALTER / DROP DATABASE are not read-only commands
	// (ClassifyUtilityCommandAsReadOnly): a standby refuses them.
	// M0149-0009a.
	if tag := databaseDDLCommandTag(sql); tag != "" && s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		return true, "", &databaseDDLError{code: errcodes.ReadOnlySQLTransaction, msg: "cannot execute " + tag + " in a read-only transaction"}
	}
	if err := s.refuseAlterInvalidDatabase(sql); err != nil {
		return true, "", err
	}
	if db, spc, ok := parseAlterDatabaseTablespace(sql); ok {
		return true, "", s.alterDatabaseSetTablespace(db, spc, liveDBName, actingRole)
	}
	if op, ok := parseAlterDatabaseConfig(sql); ok {
		if err := s.checkDatabaseOwner(s.settingDatabaseName(op.dbName), actingRole); err != nil {
			return true, "", err
		}
		return s.applyAlterDatabaseConfig(st, op, resolveCurrent)
	}
	if oldName, newName, ok := databaseRenameFromAlter(normalizeCompatSQL(sql)); ok {
		return true, "", s.renameDatabase(oldName, newName, liveDBName, actingRole)
	}
	if db, owner, ok := parseAlterDatabaseOwner(sql); ok {
		return true, "", s.alterDatabaseOwner(db, owner, roleActor{acting: actingRole, session: st.sessionUser()})
	}
	if m := alterDatabaseNameRe.FindStringSubmatch(sql); m != nil {
		// The option list and REFRESH COLLATION VERSION, which the
		// compatibility tier accepts without effect.
		err := s.checkDatabaseOwner(sqlIdentName(m[1]), actingRole)
		return err != nil, "", err
	}
	kind, name := classifyDatabaseDDL(sql)
	if kind == databaseDDLNone {
		return false, "", nil
	}
	if st != nil && st.inBlock {
		return true, "", &databaseDDLError{code: errcodes.ActiveSQLTransaction,
			msg: databaseDDLCommandTag(sql) + " cannot run inside a transaction block"}
	}
	if name == "" {
		return true, "", &databaseDDLError{code: errcodes.SyntaxError, msg: "missing database name"}
	}
	if s.cfg.Catalog == nil {
		// No catalog plumbed (some test/embedded paths). Fall back to
		// the legacy no-op so behaviour is unchanged.
		return false, "", nil
	}
	cat, ok := s.cfg.Catalog.(databaseRegistry)
	if !ok {
		// Catalog implementation does not expose the database
		// registry surface yet — preserve legacy no-op behaviour.
		return false, "", nil
	}
	switch kind {
	case databaseDDLCreate:
		templateName := createDatabaseTemplateName(sql)
		// createdb parses LOCALE_PROVIDER with the other options, before it
		// looks the template up. M0095-0004m2.
		locProvider, err := createDatabaseLocaleProvider(sql)
		if err != nil {
			return true, "", err
		}
		dboid, err := createDatabaseOID(sql, resolveCurrent)
		if err != nil {
			return true, "", err
		}
		owner, err := s.checkCreateDatabase(sql, actingRole)
		if err != nil {
			return true, "", err
		}
		srcOid, tmplTables, tmplSequences, tmplViews, tmplMatViews, err := s.resolveCreateDatabaseTemplate(templateName)
		if err != nil {
			return true, "", err
		}
		if err := s.checkCopyDatabase(templateName, actingRole); err != nil {
			return true, "", err
		}
		if err := s.checkTemplateObjects(templateName); err != nil {
			return true, "", err
		}
		// M0122-0008: validate ENCODING option before creating the
		// database. An invalid or client-only encoding name is rejected
		// early (mirrors PG's createdb in dbcommands.c). The resolved
		// pg_enc ID replaces the template's encoding in the heap row.
		var dbEncodingID int32 = -1
		if rawEnc, ok := extractEncodingRawFromSQL(sql); ok {
			dbEncodingID = catalog.ValidServerEncodingName(rawEnc)
			if dbEncodingID < 0 {
				return true, "", &databaseDDLError{
					code: errcodes.InvalidParameterValue,
					msg:  fmt.Sprintf("encoding %q does not exist", rawEnc),
				}
			}
		}
		// createdb resolves the TABLESPACE option (get_tablespace_oid, 42704
		// for an unknown name) and validates STRATEGY before it copies
		// anything. dstSpc is dst_deftablespace: the FILE_COPY path places
		// the database there (M0149-0030a); the WAL_LOG-style build still
		// lays it out under pg_default (ledgered).
		dstSpc := catalog.DefaultTablespaceOID
		if spc, ok := createDatabaseOptionValue(sql, createDatabaseTablespaceRe); ok && !strings.EqualFold(spc, "pg_default") {
			if lk, isLk := s.cfg.Catalog.(interface {
				LookupTablespaceOID(string) (uint32, bool)
			}); isLk {
				spcOid, found := lk.LookupTablespaceOID(spc)
				if !found {
					return true, "", &databaseDDLError{
						code: errcodes.UndefinedObject,
						msg:  fmt.Sprintf("tablespace %q does not exist", spc),
					}
				}
				// createdb: "pg_global cannot be used as default tablespace".
				if spcOid == catalog.GlobalTablespaceOID {
					return true, "", &databaseDDLError{
						code: errcodes.InvalidParameterValue,
						msg:  "pg_global cannot be used as default tablespace",
					}
				}
				dstSpc = spcOid
			}
		}
		fileCopy, err := createDatabaseFileCopy(sql)
		if err != nil {
			return true, "", err
		}
		// The provider-specific locale checks follow the strategy check in
		// createdb. M0095-0004m2.
		template := catalog.DefaultLocale
		if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
			template, _ = im.DatabaseLocale(im.DatabaseOid(cmp.Or(templateName, "template1")))
		}
		dbLocale, err := checkCreateDatabaseLocale(sql, templateName, template, locProvider, databaseEncodingName(s.cfg.Catalog, templateName, dbEncodingID))
		if err != nil {
			return true, "", err
		}
		// STRATEGY=FILE_COPY copies the template's directory as
		// CreateDatabaseUsingFileCopy does. Taken when the template holds no
		// user relations or schemas (srcOid == 0 from
		// resolveCreateDatabaseTemplate): its files are then the whole
		// database, and the catalog needs only the system-catalog
		// registration every new database gets. A template with user objects
		// keeps the WAL_LOG-style build (ledgered). M0149-0030b.
		fileCopySrc := uint32(0)
		if fileCopy && srcOid == 0 && s.cfg.Pool != nil && s.cfg.Pool.Manager().DataDir() != "" {
			if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
				if t := im.DatabaseOid(templateName); t != 0 && len(im.UserSchemasInDB(t)) == 0 {
					fileCopySrc = t
				}
			}
		}
		// createdb: CountOtherDBBackends(src_dboid), ERRCODE_OBJECT_IN_USE.
		if s.cfg.Activity != nil && templateName != "" {
			if n := s.otherBackendsStay(templateName, liveDBName); n > 0 {
				return true, "", &databaseDDLError{
					code:   errcodes.ObjectInUse,
					msg:    fmt.Sprintf("source database \"%s\" is being accessed by other users", templateName),
					detail: busyDatabaseDetail(n),
				}
			}
		}
		// createdb: with an OID option, the name is checked, then the OID
		// (another database has it), then the data directory (base/<oid>
		// exists already). M0150-0087.
		if dboid != 0 && !cat.HasDatabase(name) && s.cfg.Pool != nil && s.cfg.Pool.Manager().DataDir() != "" {
			if _, statErr := os.Stat(filepath.Join(s.cfg.Pool.Manager().DataDir(), "base", strconv.FormatUint(uint64(dboid), 10))); statErr == nil {
				if _, inUse := createDatabaseOIDOwner(s.cfg.Catalog, dboid); !inUse {
					return true, "", &databaseDDLError{code: errcodes.InvalidParameterValue,
						msg: fmt.Sprintf("data directory with the specified OID %d already exists", dboid)}
				}
			}
		}
		var oid uint32
		if wo, ok := s.cfg.Catalog.(interface {
			CreateDatabaseWithOID(string, uint32, uint32) (uint32, error)
		}); ok {
			oid, err = wo.CreateDatabaseWithOID(name, owner, dboid)
		} else {
			oid, err = cat.CreateDatabase(name, owner)
		}
		var inUse *catalog.DatabaseOIDInUseError
		if errors.As(err, &inUse) {
			return true, "", &databaseDDLError{code: errcodes.InvalidParameterValue,
				msg: fmt.Sprintf("database OID %d is already in use by database \"%s\"", inUse.OID, inUse.Name)}
		}
		if err != nil {
			if errors.Is(err, catalog.ErrDatabaseExists) {
				// PG: dbcommands.c createdb(), ERRCODE_DUPLICATE_DATABASE.
				return true, "", &databaseDDLError{
					code: errcodes.DuplicateDatabase,
					msg:  fmt.Sprintf("database %q already exists", name),
				}
			}
			return true, "", err
		}
		// M0122-0008: persist the ENCODING choice in the catalog registry.
		if dbEncodingID >= 0 {
			if encReg, ok := s.cfg.Catalog.(databaseEncodingRegistry); ok {
				encReg.SetDatabaseEncoding(name, dbEncodingID)
			}
		}
		// M0122-0007 physical-storage-isolation slice 2: create base/<oid>
		// (+ PG_VERSION) BEFORE the WAL append that makes the CREATE durable —
		// mirrors relocateRelationPhysicalFile's crash-safety ordering (the
		// physical artifact must exist before the operation that commits to
		// it). A failure here rolls back the catalog allocation exactly like
		// a WAL-append failure does below.
		if fileCopySrc == 0 {
			dstSpc = catalog.DefaultTablespaceOID
		}
		srcSpc := storage.DatabaseTablespace(fileCopySrc)
		if fileCopySrc != 0 {
			// MyDatabaseTableSpace of the new database: relations with
			// reltablespace 0 resolve into dstSpc from here on (and the
			// rollback below removes the right directory).
			storage.SetDatabaseTablespace(oid, dstSpc)
			if err := s.createDatabaseByFileCopy(oid, fileCopySrc, srcSpc, dstSpc); err != nil {
				_ = cat.DropDatabase(name)
				s.removeDatabasePhysicalDirectory(oid)
				storage.SetDatabaseTablespace(oid, 0)
				return true, "", err
			}
		} else if err := s.createDatabasePhysicalDirectory(oid); err != nil {
			_ = cat.DropDatabase(name)
			return true, "", err
		}
		// M0143-0002e step 3: register pg_type/pg_attribute into the new
		// database's own catalog namespace right after its scaffolding
		// exists (createDatabasePhysicalDirectory above already copied
		// base/<oid>/1247|1249 from template0 — copyBootstrapCatalogImage —
		// so this is registration-only). Unconditional on tmplTables: every
		// database gets its own pg_type/pg_attribute files regardless of
		// whether the CREATE has a template with user tables to copy.
		if err := s.registerSystemCatalogsForNewDB(oid); err != nil {
			_ = cat.DropDatabase(name)
			s.removeDatabasePhysicalDirectory(oid)
			return true, "", err
		}
		// B4.6 Stage 3: journal the RM_DBASE XLOG_DBASE_CREATE_WAL_LOG record
		// FIRST (a standby creates base/<oid> from it before any block is
		// written into it), then Stage 3b lays down the template0 catalog image
		// as full-page-image records — BEFORE copyTemplateTables' user-table
		// catalog INSERTs below, so on a standby the pristine catalog pages come
		// first and the user rows append on top. Best-effort stream parity (the
		// files already exist locally via the image copy above).
		if fileCopySrc != 0 {
			// The copied directory is the whole database: PG logs one
			// CREATE_FILE_COPY per tablespace and no catalog images or relmap
			// record, then checkpoints so replay never needs the copy's WAL.
			if s.cfg.WAL != nil {
				if rec, encErr := xlog.EncodeDbaseCreateFileCopyPG(oid, dstSpc, fileCopySrc, srcSpc, 0); encErr == nil {
					_, _, _ = s.cfg.WAL.Append(rec)
				}
			}
			if s.cfg.Checkpointer != nil {
				_ = s.cfg.Checkpointer.CheckpointNow()
			}
		} else if s.cfg.WAL != nil {
			if rec, encErr := xlog.EncodeDbaseCreateWalLogPG(oid, catalog.DefaultTablespaceOID, 0); encErr == nil {
				_, _, _ = s.cfg.WAL.Append(rec)
			}
		}
		if fileCopySrc == 0 {
			s.walLogNewDatabaseCatalogFPIs(oid)
		}
		// B0.4: journal the new database's pg_filenode.map as a real
		// XLOG_RELMAP_UPDATE record (upstream WAL_LOG createdb's
		// RelationMapCopy analog) so the map is reconstructible from WAL —
		// goopg replay and a real PG standby both rewrite the file from the
		// record. Best-effort: the FILE already exists via the image copy
		// (FILE_COPY semantics), so a WAL-less/embedded setup loses only the
		// stream-parity record, not the file.
		if fileCopySrc == 0 {
			s.walLogRelmapForNewDatabase(oid)
		}
		// pg_namespace is per-database: the new database starts with the
		// template's user schemas (createdb copies the template's catalogs),
		// journalled as rows of its own pg_namespace heap the way CREATE
		// SCHEMA writes them — before the relation copy, whose tables may
		// live in those schemas. M0119-0006.
		//
		// srcOid 0 is a template without user objects.
		if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok && srcOid != 0 {
			schemas := im.CopyUserSchemas(srcOid, oid)
			// The template's dropped, renamed or re-owned bootstrap schemas
			// (DROP SCHEMA public ...): the new database's copies of those
			// rows are changed the same way, before the user schemas' rows
			// are written. M0150-0108.
			if changes := im.CopyBootstrapSchemaChanges(srcOid, oid); len(changes) > 0 {
				if serr := s.runCopiedCatalogHeapTxn(oid, func(ctx *executor.Context) error {
					return executor.ApplyTemplateBootstrapSchemaRows(ctx, im, changes)
				}); serr != nil {
					s.rollbackTemplateCopy(oid)
					_ = cat.DropDatabase(name)
					s.removeDatabasePhysicalDirectory(oid)
					return true, "", &databaseDDLError{code: errcodes.InternalError, msg: fmt.Sprintf("CREATE DATABASE: copy the bootstrap schemas: %v", serr)}
				}
			}
			for _, schema := range schemas {
				if s.cfg.Pool == nil {
					continue
				}
				if im.SchemaOID(schema, catalog.NamespaceDBOid(oid)) < catalog.FirstUserOID {
					// A renamed bootstrap schema: its row was updated above.
					continue
				}
				if serr := executor.SyncCompatSchemaToCatalogHeap(s.cfg.Pool, im, oid, schema); serr != nil {
					s.rollbackTemplateCopy(oid)
					_ = cat.DropDatabase(name)
					s.removeDatabasePhysicalDirectory(oid)
					return true, "", &databaseDDLError{code: errcodes.InternalError, msg: fmt.Sprintf("CREATE DATABASE: copy schema %q: %v", schema, serr)}
				}
			}
		}
		// Before the relations: a foreign table's row names its server.
		tmplObjects, cerr := s.copyTemplateObjects(srcOid, oid, templateName, name)
		if cerr != nil {
			s.rollbackTemplateCopy(oid)
			_ = cat.DropDatabase(name)
			s.removeDatabasePhysicalDirectory(oid)
			return true, "", cerr
		}
		// The relations with an OID of their own come first: the expressions of
		// the tables and views hold the OIDs of what they name.
		cerr = s.copyTemplateSequences(srcOid, oid, tmplSequences)
		if cerr == nil {
			cerr = s.copyTemplateViews(oid, tmplViews, tmplObjects)
		}
		if cerr == nil {
			cerr = s.copyTemplateMatViews(oid, tmplMatViews)
		}
		numbers := s.templateNumbers(srcOid, oid, tmplObjects)
		// M0122-0007 4e (last item): copy the template's relation files +
		// register fresh catalog.Table entries under the new dbOid BEFORE
		// the WAL append below makes the CREATE durable — same physical-
		// artifact-before-commit ordering as createDatabasePhysicalDirectory.
		if cerr == nil {
			cerr = s.copyTemplateTables(srcOid, oid, tmplTables, tmplObjects, numbers)
		}
		if cerr == nil && len(tmplSequences) > 0 {
			cerr = s.storeTemplateSequences(oid, tmplSequences)
		}
		if cerr == nil {
			cerr = s.storeTemplateViews(oid, tmplViews, numbers)
		}
		if cerr == nil {
			cerr = s.storeTemplateMatViews(srcOid, oid, tmplMatViews, numbers)
		}
		if cerr != nil {
			s.rollbackTemplateCopy(oid)
			_ = cat.DropDatabase(name)
			s.removeDatabasePhysicalDirectory(oid)
			return true, "", cerr
		}
		if cerr := s.storeTemplateObjects(srcOid, oid, name, tmplObjects); cerr != nil {
			s.rollbackTemplateCopy(oid)
			_ = cat.DropDatabase(name)
			s.removeDatabasePhysicalDirectory(oid)
			return true, "", cerr
		}
		// B4.6 Stage 1: journal the new database's pg_database SHARED heap row
		// (global/1262) so a real PG18 standby sees the catalog row. Written
		// AFTER the template copy (so a copy failure rolls back before any row
		// is written) and BEFORE the goopg-private CREATE-DATABASE record. Best-
		// effort: a failure here must not fail the CREATE — goopg's own
		// pg_database is served from the registry, and the standby copy is a
		// stream-parity artifact, so it degrades to "standby missing the row"
		// rather than aborting a locally-consistent CREATE (matches
		// walLogRelmapForNewDatabase's best-effort stance).
		//
		// resolveCreateDatabaseTemplate collapses srcOid to 0 for an empty /
		// DefaultDBOid template; re-resolve the template's real oid so the clone
		// inherits its encoding/locale (every bootstrap DB shares the cluster
		// locale, so template1/oid-1 is the faithful default source).
		cloneTemplateOid := srcOid
		if cloneTemplateOid == 0 {
			if reg, ok := s.cfg.Catalog.(databaseTemplateRegistry); ok {
				if o, ok := reg.ResolveDatabaseOid(templateName); ok {
					cloneTemplateOid = o
				}
			}
		}
		// The template's pg_database ROW oid, not its namespace oid: they
		// differ for template1 (catalog.PgDatabaseRowOid).
		if err := s.syncPgDatabaseHeapRow(oid, name, owner, catalog.PgDatabaseRowOid(cloneTemplateOid), dbEncodingID, dbLocale, storage.DatabaseTablespace(oid)); err != nil && s.cfg.Logger != nil {
			s.cfg.Logger.Warn("pg_database heap row sync failed", "database", name, "err", err)
		}
		// The RM_DBASE XLOG_DBASE_CREATE_WAL_LOG record + the template0 catalog
		// image FPIs were emitted early (right after createDatabasePhysicalDirectory)
		// so the standby lays the catalog down before the user rows; the pg_database
		// heap row was synced just above.
		return true, "", nil
	case databaseDDLDrop:
		// PG's dropdb() (dbcommands.c) runs its guard checks — ownership,
		// template, currently-open, other-backends — AFTER the existence
		// lookup but BEFORE actually removing the pg_database row. goopg's
		// HasDatabase pre-check mirrors that ordering; cat.DropDatabase
		// itself only ever mutates once every guard below has passed.
		if !cat.HasDatabase(name) {
			// IF EXISTS branch was already accepted by the prefix
			// match; the executor must not surface "not found"
			// when the user said IF EXISTS. Inspect the SQL again.
			lower := strings.ToLower(strings.TrimSpace(sql))
			if strings.HasPrefix(lower, "drop database if exists ") {
				notice := fmt.Sprintf("database %q does not exist, skipping", name)
				return true, notice, nil
			}
			// Non-IF-EXISTS: PG: dbcommands.c dropdb(), ERRCODE_UNDEFINED_DATABASE.
			return true, "", &databaseDDLError{
				code: errcodes.UndefinedDatabase,
				msg:  fmt.Sprintf("database %q does not exist", name),
			}
		}
		// PG: dropdb(), object_ownercheck (ERRCODE_INSUFFICIENT_PRIVILEGE,
		// aclchk.c's "must be owner of database %s"). Checked immediately
		// after the existence lookup, before every other guard below —
		// matches dbcommands.c's real ordering.
		if err := s.checkDatabaseOwner(name, actingRole); err != nil {
			return true, "", err
		}
		// PG: dropdb(), "Disallow dropping a DB that is marked istemplate"
		// (ERRCODE_WRONG_OBJECT_TYPE). goopg has no ALTER DATABASE ...
		// IS_TEMPLATE, so template0/template1 are permanently templates
		// (mirrors pg_database's own hardcoded datistemplate rendering,
		// catalog.go's pgDatabase.VirtualRows).
		if name == "template0" || name == "template1" {
			return true, "", &databaseDDLError{
				code: errcodes.WrongObjectType,
				msg:  "cannot drop a template database",
			}
		}
		// PG: dropdb(), "Obviously can't drop my own database"
		// (ERRCODE_OBJECT_IN_USE). Checked before the other-backends
		// count below: once this passes, name != liveDBName is
		// guaranteed, so any backend CountByDatName(name) finds below is
		// necessarily a connection other than this one — no separate
		// self-exclusion bookkeeping needed.
		if name == liveDBName {
			return true, "", &databaseDDLError{
				code: errcodes.ObjectInUse,
				msg:  "cannot drop the currently open database",
			}
		}
		// dropdb: ReplicationSlotsCountDBSlots — an active logical slot of
		// the database refuses the drop. M0149-0035a.
		if n := s.activeLogicalSlotsInDB(cat.DatabaseOid(name)); n > 0 {
			detail := "There is 1 active slot."
			if n > 1 {
				detail = fmt.Sprintf("There are %d active slots.", n)
			}
			return true, "", &databaseDDLError{
				code:   errcodes.ObjectInUse,
				msg:    fmt.Sprintf("database \"%s\" is used by an active logical replication slot", name),
				detail: detail,
			}
		}
		// PG: dropdb(), "Attempt to terminate all existing connections to
		// the target database if the user has requested to do so"
		// (dbcommands.c, `if (force) TerminateOtherDBBackends(db_id)`).
		if dropDatabaseHasForce(sql) {
			s.terminateOtherDBBackends(name)
		}
		// PG: dropdb(), CountOtherDBBackends() (ERRCODE_OBJECT_IN_USE).
		if s.cfg.Activity != nil {
			if n := s.otherBackendsStay(name, liveDBName); n > 0 {
				return true, "", &databaseDDLError{
					code:   errcodes.ObjectInUse,
					msg:    fmt.Sprintf("database \"%s\" is being accessed by other users", name),
					detail: busyDatabaseDetail(n),
				}
			}
		}
		droppedOwner := cat.DatabaseOwner(name)
		// Captured before DropDatabase below, which deletes the catalog's
		// name->oid mapping along with the rest of the entry.
		droppedOid := cat.DatabaseOid(name)
		// dropdb (dbcommands.c): before anything irreversible, mark the
		// database invalid (datconnlimit = DATCONNLIMIT_INVALID_DB, an
		// in-place update that is durable at once), then take
		// remove_dbtablespaces' AccessShareLock on pg_tablespace. A DROP
		// cancelled while waiting for it leaves the database in place but
		// invalid: no one can connect, and only DROP DATABASE works on it.
		// M0149-0005.
		s.markDatabaseInvalid(name, droppedOid)
		releaseTblspc, lerr := executor.LockSharedCatalogForDDL(st.context(), st.backend(), pgTablespaceRelOID, lmgr.AccessShareLock)
		if lerr != nil {
			if ee, ok := lerr.(*executor.ExecError); ok {
				return true, "", &databaseDDLError{code: errcodes.Code(ee.Code), msg: ee.Message}
			}
			return true, "", lerr
		}
		defer releaseTblspc()
		// Its pg_db_role_setting rows go with it (dropdb's DropSetting).
		settingOid, hasSettingOid := s.settingDatabaseOid(name)
		// Its relations go with it too: with CREATE DATABASE ... OID the
		// same oid can come back, and a relation left registered under it
		// made the next copy of the template fail "relation already
		// exists" (AI-20270102-000001-004, 032_relfilenode_reuse).
		if cat.HasDatabase(name) && droppedOid != 0 {
			s.rollbackTemplateCopy(droppedOid)
		}
		if err := cat.DropDatabase(name); err != nil {
			if errors.Is(err, catalog.ErrDatabaseNotFound) {
				// Unreachable in practice (HasDatabase above already
				// confirmed existence under the same catalog mutex
				// discipline every other DDL site here uses), kept only
				// as a defensive fallback consistent with the pre-existing
				// error shape.
				return true, "", &databaseDDLError{
					code: errcodes.UndefinedDatabase,
					msg:  fmt.Sprintf("database %q does not exist", name),
				}
			}
			return true, "", err
		}
		if hasSettingOid {
			if err := s.dropDatabaseSettings(settingOid); err != nil {
				return true, "", err
			}
		}
		if s.cfg.WAL != nil {
			// B4.6 Stage 3: journal a real RM_DBASE XLOG_DBASE_DROP record
			// (removes base/<oid> on a standby) instead of the retired goopg-
			// private RecordKindDropDatabase(19). remove_dbtablespaces lists
			// the tablespace the database lives in (dattablespace,
			// M0149-0030a). The pg_database heap row is stamped deleted just
			// below.
			rec, encErr := xlog.EncodeDbaseDropPG(droppedOid, []uint32{storage.DatabaseTablespace(droppedOid)}, 0)
			if encErr == nil {
				if _, _, werr := s.cfg.WAL.Append(rec); werr != nil {
					// Re-create the catalog entry (with its original owner) so
					// the abort is consistent. A fresh oid gets allocated here
					// rather than restoring the dropped one — acceptable for
					// this exceedingly rare double-failure edge case (the
					// DROP's own WAL append failing) since no drop record was
					// ever durably written either. removeDatabasePhysicalDirectory
					// is only reached below, past this early return.
					_, _ = cat.CreateDatabase(name, droppedOwner)
					return true, "", werr
				}
			}
		}
		// B4.6 Stage 1: stamp the pg_database SHARED heap row (global/1262)
		// deleted now that the drop is durable — a real PG18 standby replays
		// the XLOG_HEAP_DELETE. Best-effort, same rationale as the CREATE side.
		if err := s.deletePgDatabaseHeapRow(droppedOid); err != nil && s.cfg.Logger != nil {
			s.cfg.Logger.Warn("pg_database heap row delete failed", "database", name, "err", err)
		}
		// M0122-0007 physical-storage-isolation slice 3: remove base/<oid>
		// now that the drop is durable (WAL-committed above, or no WAL
		// configured at all) — mirrors createDatabasePhysicalDirectory's
		// crash-safety ordering (the physical artifact is only cleaned up
		// once nothing can roll the operation back anymore). A nil Pool/
		// empty DataDir is a silent no-op, same as the CREATE-side helper.
		s.removeDatabasePhysicalDirectory(droppedOid)
		storage.SetDatabaseTablespace(droppedOid, 0)
		// ReplicationSlotsDropDBSlots: the database's logical slots go
		// with it. M0149-0035a.
		s.dropLogicalSlotsInDB(droppedOid)
		return true, "", nil
	}
	return false, "", nil
}

// terminateOtherDBBackends signals every backend currently connected to
// database name to terminate — PG's TerminateOtherDBBackends (procarray.c),
// the mechanism behind DROP DATABASE ... WITH (FORCE). Reuses the exact
// process-wide cancelReg.terminateByPID path a peer pg_terminate_backend(pid)
// call goes through (cancel.go), which fires the target connection's root
// context cancel so its serve loop tears the connection down. A backend
// whose PID no longer resolves in cancelReg (already exited) is silently
// skipped, matching upstream's tolerance for a connection racing its own
// disconnect. Unlike upstream, this applies no extra permission check beyond
// the DROP DATABASE ownership/superuser guard already gating the caller —
// the same simplification goopg's pg_terminate_backend already makes
// (expr.go), so a non-superuser DB owner can force-terminate another role's
// backend here exactly as pg_terminate_backend already lets them.
func (s *Server) terminateOtherDBBackends(name string) {
	if s.cfg.Activity == nil || s.cancelReg == nil {
		return
	}
	for _, b := range s.cfg.Activity.Snapshot() {
		if b.DatName != name {
			continue
		}
		pid, err := strconv.ParseUint(b.PID, 10, 32)
		if err != nil {
			continue
		}
		s.cancelReg.terminateByPID(uint32(pid))
	}
}

// handleDatabaseDDLBypass runs tryHandleDatabaseDDL against sql and, when it
// applies, writes the resulting NoticeResponse/CommandComplete/ReadyForQuery
// sequence (or the mapped ErrorResponse) directly to w — the simple-query
// wire-response shape shared by both of dispatchSimpleQueryViaExecutor's two
// call sites (the DROP DATABASE pre-parse check and the CREATE/ALTER
// DATABASE parse-failure fallback). Returns handled=false when sql isn't a
// database-DDL bypass form (or the bypass degrades to legacy no-op, e.g. no
// catalog plumbed), so the caller continues its normal dispatch path.
func (s *Server) handleDatabaseDDLBypass(st *ddlCallState, sql, liveDBName, actingRole string, resolveCurrent currentGUCResolver, w *libpq.FrameWriter) (handled bool, err error) {
	handled, notice, herr := s.tryHandleDatabaseDDLWith(st, sql, liveDBName, actingRole, resolveCurrent)
	if !handled {
		return false, nil
	}
	if herr != nil {
		if de, ok := herr.(*databaseDDLError); ok && (de.fatal || de.hint != "" || de.detail != "") {
			if de.fatal {
				s.writeFatalHint(w, de.code, de.msg, de.hint)
				return true, errDatabaseDDLFatal
			}
			var fields []libpq.ErrorField
			if de.detail != "" {
				fields = append(fields, libpq.ErrorField{Code: libpq.FieldDetail, Value: de.detail})
			}
			if de.hint != "" {
				fields = append(fields, libpq.ErrorField{Code: libpq.FieldHint, Value: de.hint})
			}
			return true, s.writeQueryError(w, de.code, de.msg, fields...)
		}
		return true, s.writeQueryError(w, databaseDDLErrorSQLState(herr), herr.Error())
	}
	if notice != "" {
		if err := w.WriteNoticeResponse([]libpq.ErrorField{
			{Code: libpq.FieldSeverity, Value: "NOTICE"},
			{Code: libpq.FieldSeverityNonLocal, Value: "NOTICE"},
			{Code: libpq.FieldSQLState, Value: "00000"},
			{Code: libpq.FieldMessage, Value: notice},
		}); err != nil {
			return true, err
		}
	}
	tag := databaseDDLCommandTag(sql)
	if err := w.WriteCommandComplete(tag); err != nil {
		return true, err
	}
	return true, w.ReadyForQuery()
}

// databaseRegistry is the subset of catalog.Catalog the database-DDL
// handler needs. catalog.InMemory satisfies this interface; alternate
// implementations (e.g. tests) opt in by exposing the same methods.
type databaseRegistry interface {
	CreateDatabase(name string, owner uint32) (uint32, error)
	DropDatabase(name string) error
	HasDatabase(name string) bool
	DatabaseOwner(name string) uint32
	DatabaseOid(name string) uint32
}

// databaseConfigRegistry is the subset of catalog.Catalog the ALTER
// DATABASE ... SET/RESET handler needs. catalog.InMemory satisfies this
// interface. M0119-0004-ACLHEAP (ALTER DATABASE ... SET follow-up).
type databaseConfigRegistry interface {
	SetDatabaseConfig(dbOid uint32, name, value string)
	ResetDatabaseConfig(dbOid uint32, name string)
	ResetAllDatabaseConfig(dbOid uint32)
	// DatabaseConfigEntries returns dbOid's current setconfig list, read
	// after a mutation to re-sync the pg_db_role_setting heap row (B4.2).
	DatabaseConfigEntries(dbOid uint32) []string
}

// databaseConnLimitRegistry is the subset of catalog.Catalog the
// connection-startup `datconnlimit = -2` (invalid database) check needs.
// catalog.InMemory satisfies this interface. A separate interface from
// databaseRegistry (rather than adding this method there) keeps any
// catalog fake that implements CreateDatabase/DropDatabase/HasDatabase but
// not DatabaseConnLimit from silently losing the unrelated role/database-
// existence checks that also gate on a databaseRegistry type assertion.
// M0119-0006 (AC-002 residual #1).
type databaseConnLimitRegistry interface {
	DatabaseConnLimit(name string) int32
}

// databaseAllowConnRegistry is the subset of catalog.Catalog the connect-time
// datallowconn gate needs. Optional, like every registry interface here, so an
// embedded or test catalog that does not implement it keeps the prior
// behaviour rather than failing closed on every connection.
type databaseAllowConnRegistry interface {
	DatabaseAllowsConnections(name string) bool
}

// databaseEncodingRegistry is the subset of catalog.Catalog the CREATE
// DATABASE ... ENCODING handler needs to persist the encoding choice.
// catalog.InMemory satisfies this interface. Separate from databaseRegistry
// for the same reason databaseConnLimitRegistry is (see its doc comment).
// M0122-0008.
type databaseEncodingRegistry interface {
	SetDatabaseEncoding(name string, encoding int32) bool
}

// databaseTemplateRegistry is the subset of catalog.Catalog CREATE
// DATABASE's TEMPLATE handling needs to resolve and inspect the source
// database. A separate interface from databaseRegistry for the same reason
// databaseConnLimitRegistry is separate (see its own doc comment): a catalog
// fake implementing CreateDatabase/DropDatabase/HasDatabase but not these
// two methods must not silently lose the TEMPLATE checks.
type databaseTemplateRegistry interface {
	ResolveDatabaseOid(name string) (uint32, bool)
	AllTables(dbOid ...uint32) []*catalog.Table
	// AllIndexes reports every index registered under dbOid, so
	// resolveCreateDatabaseTemplate can reject a template containing ANY
	// index outright (this bounded slice implements no index-file cloning).
	AllIndexes(dbOid ...uint32) []*catalog.Index
	// AllViews reports every plain (non-materialized) view registered under
	// dbOid — AllTables can never see one (its pg_class row is always
	// Virtual), so resolveCreateDatabaseTemplate needs this separate surface
	// to detect and collect them for copyTemplateViews (M0122-0007 4e
	// follow-up 42, sibling of AllSequenceInfos' role for sequences).
	AllViews(dbOid ...uint32) []*catalog.Table
}

// applyAlterDatabaseConfig applies a parsed ALTER DATABASE ... SET/RESET
// operation, mirroring tryHandleDatabaseDDL's (handled, notice, err) shape.
func (s *Server) applyAlterDatabaseConfig(st *ddlCallState, op alterDatabaseConfigOp, resolveCurrent currentGUCResolver) (bool, string, error) {
	if s.cfg.Catalog == nil {
		return false, "", nil
	}
	cat, ok := s.cfg.Catalog.(databaseConfigRegistry)
	if !ok {
		return false, "", nil
	}
	// The setting is stored under the named database's own pg_database oid,
	// whichever database the session is connected to (AlterDatabaseSet,
	// commands/dbcommands.c). M0122-0008a.
	dbOid, found := s.settingDatabaseOid(op.dbName)
	if !found {
		return true, "", &databaseDDLError{code: errcodes.UndefinedDatabase,
			msg: fmt.Sprintf("database %q does not exist", strings.Trim(op.dbName, `"`))}
	}
	if op.fromCurrent {
		// Resolve the live session's CURRENT effective value now (mirrors
		// PG's GetConfigOptionByName call at parse-to-apply time) — only
		// once we know this ALTER DATABASE targets the caller's own live
		// database, so an "other database" no-op never has to resolve
		// anything or surface a bogus "unrecognized parameter" error.
		if resolveCurrent == nil {
			return true, "", &databaseDDLError{
				code: errcodes.UndefinedObject,
				msg:  fmt.Sprintf("unrecognized configuration parameter %q", op.configName),
			}
		}
		val, ok := resolveCurrent(op.configName)
		if !ok {
			return true, "", &databaseDDLError{
				code: errcodes.UndefinedObject,
				msg:  fmt.Sprintf("unrecognized configuration parameter %q", op.configName),
			}
		}
		op.configValue = val
	}
	// PostgresDBOid (5) is the oid pg_database displays for the "postgres"
	// row (M0149-0001a1 S2; it was the legacy 16384 placeholder). pg_dump's
	// dumpDatabaseConfig cross-references setdatabase against the oid it
	// already read from pg_database, so the two must agree.
	if op.valueErr != nil {
		return true, "", &databaseDDLError{code: errcodes.InvalidParameterValue, msg: op.valueErr.Error()}
	}
	if err := alterSetting(cat.DatabaseConfigEntries(dbOid), op.configName, op.configValue, op.reset, op.resetAll, st.settingChecks(), settingStore{
		set:      func(name, value string) { cat.SetDatabaseConfig(dbOid, name, value) },
		reset:    func(name string) { cat.ResetDatabaseConfig(dbOid, name) },
		resetAll: func() { cat.ResetAllDatabaseConfig(dbOid) },
	}); err != nil {
		return true, "", &databaseDDLError{code: err.Code, msg: err.Message, detail: err.Detail, hint: err.Hint}
	}
	// B4.2: re-sync the (dbOid, setrole=0) pg_db_role_setting heap row from the
	// current registry state — replaces RecordKindAlterDatabaseSetConfig(73)/
	// ResetConfig(74)/ResetAllConfig(75).
	if err := s.syncDbRoleSettingHeap(uint32(dbOid), 0, cat.DatabaseConfigEntries(dbOid)); err != nil {
		return true, "", err
	}
	return true, "", nil
}

// alterDatabaseOptionRe matches AlterDatabaseStmt (gram.y: ALTER DATABASE
// name [WITH] createdb_opt_list), whose options are the ones AlterDatabase
// (dbcommands.c) handles: CONNECTION LIMIT, ALLOW_CONNECTIONS, IS_TEMPLATE
// and TABLESPACE. SET / RESET / RENAME / OWNER are other statements.
var alterDatabaseOptionRe = regexp.MustCompile(`(?is)^\s*alter\s+database\s+("(?:[^"]|"")+"|[^\s;]+)\s+(?:with\s+)?(connection\s+limit|allow_connections|is_template|tablespace)\b`)

// refuseAlterInvalidDatabase is AlterDatabase's invalid-database check: a
// database marked datconnlimit = -2 by an interrupted DROP DATABASE cannot
// be altered, and PG ends the session (ereport FATAL). M0149-0005.
func (s *Server) refuseAlterInvalidDatabase(sql string) error {
	m := alterDatabaseOptionRe.FindStringSubmatch(sql)
	if m == nil {
		return nil
	}
	name := m[1]
	if strings.HasPrefix(name, `"`) {
		name = strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	} else {
		name = strings.ToLower(name)
	}
	reg, ok := s.cfg.Catalog.(databaseConnLimitRegistry)
	if !ok || reg.DatabaseConnLimit(name) != catalog.DatconnlimitInvalidDB {
		return nil
	}
	return &databaseDDLError{
		code:  errcodes.ObjectNotInPrerequisiteState,
		msg:   fmt.Sprintf("cannot alter invalid database \"%s\"", name),
		hint:  "Use DROP DATABASE to drop invalid databases.",
		fatal: true,
	}
}

// errDatabaseDDLFatal ends the session after a FATAL database-DDL error has
// been written to the client.
var errDatabaseDDLFatal = fmt.Errorf("session terminated by FATAL")

// pgTablespaceRelOID is pg_tablespace's relation OID (TableSpaceRelationId).
const pgTablespaceRelOID = 1213

// markDatabaseInvalid is dropdb's in-place datconnlimit = -2 update: the
// in-memory registry and the pg_database heap row, committed on its own so
// it survives a cancelled or crashed DROP. Reports whether the heap row was
// written.
func (s *Server) markDatabaseInvalid(name string, oid uint32) bool {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return false
	}
	im.SetDatabaseConnLimit(name, catalog.DatconnlimitInvalidDB)
	if oid == 0 {
		return false
	}
	return s.runPgDatabaseHeapTxn(func(ectx *executor.Context) error {
		return executor.PersistDatConnLimit(ectx, catalog.PgDatabaseRowOid(oid), catalog.DatconnlimitInvalidDB)
	}) == nil
}

// ddlCallState carries what a database DDL statement needs from its
// session: the statement context (cancelled by pg_cancel_backend) and the
// connection's lock identity.
type ddlCallState struct {
	ctx         context.Context
	lockBackend lmgr.BackendID
	session     string // session user
	inBlock     bool   // inside a transaction block
	checks      settingChecks
	// syncRep waits for the synchronous standbys: this DDL commits its catalog
	// rows in transactions of the server's own.
	syncRep func()
}

func (st *ddlCallState) settingChecks() settingChecks {
	if st == nil {
		return settingChecks{}
	}
	return st.checks
}

func (st *ddlCallState) sessionUser() string {
	if st == nil {
		return ""
	}
	return st.session
}

func (st *ddlCallState) context() context.Context {
	if st == nil || st.ctx == nil {
		return context.Background()
	}
	return st.ctx
}

func (st *ddlCallState) backend() lmgr.BackendID {
	if st == nil {
		return 0
	}
	return st.lockBackend
}
