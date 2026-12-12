package postmaster

// grant_ddl.go — minimal in-process GRANT recorder for object (table)
// privileges (M0118-0008, design 0118-0039).
//
// goopg parses GRANT/REVOKE as a no-op CompatNoopStmt, which is sufficient for
// the many tests that only need GRANT to *succeed*. The *-conflict isolation
// specs (truncate-conflict, …) additionally need GRANT to actually take effect
// so that a role impersonated via SET ROLE either is or is not allowed to run a
// privileged command (e.g. TRUNCATE). tryRecordTableGrant intercepts an
// autocommit, single-statement, table-level GRANT and records the granted
// privileges in the catalog ACL store (Catalog.GrantTablePrivilege); the
// executor's per-command privilege checks consult it.
//
// The changed ACLs are also written to the objects' catalog rows
// (grant_apply.go, M0146-0161). Tables, sequences, views, schemas, functions,
// foreign servers and foreign-data wrappers are covered here; types, domains,
// columns, databases, parameters and large objects go through the executor.
// Any other form (ON ALL TABLES IN SCHEMA, REVOKE GRANT OPTION FOR) and any
// GRANT inside a transaction block still reports success and records nothing
// (M0146-0161a).

import (
	"errors"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// tableObjectKeywords are the first words after ON that denote a non-table
// object class we do not model; such grants are left to the no-op path.
// `sequence` is NOT here: a sequence GRANT is recorded (DU-002 slice 333) so it
// round-trips through pg_dump, sharing the relation ACL store keyed by OID.
var nonTableGrantObjects = map[string]struct{}{
	"schema": {}, "database": {}, "function": {},
	"procedure": {}, "routine": {}, "domain": {}, "type": {},
	"tablespace": {}, "language": {}, "foreign": {}, "large": {},
	"all": {}, "parameter": {},
}

// allTablePrivileges is the expansion of GRANT ALL [PRIVILEGES] ON a table.
var allTablePrivileges = []string{
	"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE",
	"REFERENCES", "TRIGGER", "MAINTAIN",
}

// allSequencePrivileges is the expansion of GRANT ALL [PRIVILEGES] ON a
// sequence (USAGE/SELECT/UPDATE — pg_dump renders these as "rwU"). DU-002
// slice 333.
var allSequencePrivileges = []string{"USAGE", "SELECT", "UPDATE"}

// allSchemaPrivileges is the expansion of GRANT ALL [PRIVILEGES] ON a schema
// (USAGE/CREATE — pg_dump renders these as "UC"). DU-002 slice 335.
var allSchemaPrivileges = []string{"USAGE", "CREATE"}

// allFunctionPrivileges is the expansion of GRANT ALL [PRIVILEGES] ON a
// function/procedure/routine. EXECUTE is the only function privilege, which
// pg_dump renders as the aclitem letter "X". DU-002 slice 345.
var allFunctionPrivileges = []string{"EXECUTE"}

// allForeignServerPrivileges is the expansion of GRANT ALL [PRIVILEGES] ON a
// FOREIGN SERVER. USAGE is the only foreign-server privilege, which pg_dump
// renders as the aclitem letter "U". DU-002 slice 427.
var allForeignServerPrivileges = []string{"USAGE"}

// allForeignDataWrapperPrivileges is the expansion of GRANT ALL [PRIVILEGES]
// ON a FOREIGN DATA WRAPPER. USAGE is the only FDW privilege (ACL_ALL_RIGHTS_FDW
// == ACL_USAGE), which pg_dump renders as the aclitem letter "U". DU-002
// slice 428.
var allForeignDataWrapperPrivileges = []string{"USAGE"}

// aclOwnerRole is the object owner in goopg's single bootstrap-superuser model.
// A REVOKE whose grantee is the owner is an owner-side revoke-of-default, which
// must first materialize the owner's implicit default ACL. DU-002 slice 340.
const aclOwnerRole = "postgres"

// effectiveRelOwner is a relation's owner for the owner-side GRANT / REVOKE
// check: a relation created by the bootstrap superuser carries no Owner (the
// empty string means "owned by postgres"), so `REVOKE … FROM postgres` on it
// is the owner-side revoke-of-default. Comparing against the raw empty Owner
// (M0134-0069) dropped every such REVOKE. M0122-0015c follow-up.
func effectiveRelOwner(owner string) string {
	if owner == "" {
		return aclOwnerRole
	}
	return owner
}

// errGrantorMustBeCurrentUser mirrors PostgreSQL's aclchk.c ExecuteGrantStmt
// check on an object-privilege GRANT/REVOKE's optional GRANTED BY clause: the
// clause exists only for SQL-standard compatibility and is rejected unless it
// names the role that is actually executing the statement.
var errGrantorMustBeCurrentUser = errors.New("grantor must be current user")

// errGrantOptionToPublic is PostgreSQL's 0LP01 refusal of GRANT … TO PUBLIC
// WITH GRANT OPTION (merge_acl_with_grant, aclchk.c:208), raised before any
// ACL entry is recorded. query.go maps it to errcodes.InvalidGrantOperation.
var errGrantOptionToPublic = errors.New(catalog.GrantOptionToPublicMessage)

// tryRecordTableGrant parses a table-level GRANT and records its privileges in
// the catalog ACL store. It is a best-effort side effect: on any form it does
// not recognise it simply returns nil, leaving the statement as a successful
// no-op. actingRole is the session's current effective role (connTx.
// NonSuperuserRole, or "" for the bootstrap superuser) — the role attributed
// as the aclitem's grantor, and the only role an explicit GRANTED BY clause
// may legally name (see errGrantorMustBeCurrentUser). Only a non-nil error
// return (a GRANTED BY mismatch) should abort the statement; every other early
// return is an intentional silent no-op. searchPath is the session's effective
// search_path (searchPathSchemas(sess)), used to resolve an unqualified object
// name — see grantTableLookup.
func (s *Server) tryRecordTableGrant(stmt string, actingRole string, searchPath []string, changes ...*aclChange) error {
	if s.cfg.Catalog == nil {
		return nil
	}
	ch := aclChangeOf(changes)
	lower := strings.ToLower(stmt)
	if !strings.HasPrefix(lower, "grant ") {
		return nil
	}
	// A column-level grant carries a parenthesised column list before ON; we do
	// not model column privileges, so bail.
	onIdx := strings.Index(lower, " on ")
	toIdx := strings.LastIndex(lower, " to ")
	if onIdx < 0 || toIdx < 0 || toIdx <= onIdx {
		return nil
	}
	privPart := strings.TrimSpace(stmt[len("grant "):onIdx])
	objPart := strings.TrimSpace(stmt[onIdx+len(" on ") : toIdx])
	rolePart := strings.TrimSpace(stmt[toIdx+len(" to "):])
	if strings.ContainsRune(privPart, '(') {
		return nil // column-level grant
	}

	grantor := strings.ToLower(strings.TrimSpace(actingRole))
	if grantor == "" {
		grantor = aclOwnerRole
	}

	// Strip a trailing WITH GRANT OPTION / GRANTED BY clause from the role list,
	// remembering whether WITH GRANT OPTION was present so the recorded ACL can
	// render the privilege letter with a trailing `*` (DU-002 slice 332).
	withGrantOption := false
	if i := strings.Index(strings.ToLower(rolePart), " with "); i >= 0 {
		tail := strings.ToLower(strings.TrimSpace(rolePart[i+len(" with "):]))
		if tail == "grant option" {
			withGrantOption = true
		}
		rolePart = strings.TrimSpace(rolePart[:i])
	}
	if i := strings.Index(strings.ToLower(rolePart), " granted by "); i >= 0 {
		named := strings.ToLower(strings.Trim(strings.TrimSpace(rolePart[i+len(" granted by "):]), `"`))
		rolePart = strings.TrimSpace(rolePart[:i])
		if named != "" && named != grantor {
			return errGrantorMustBeCurrentUser
		}
	}
	if catalog.GrantOptionToPublic(withGrantOption, splitRoleGrantList(rolePart)) {
		return errGrantOptionToPublic
	}

	// Optional leading TABLE / SEQUENCE keyword on the object list, or a required
	// SCHEMA keyword for a namespace grant. A SEQUENCE grant is recorded too
	// (DU-002 slice 333) and a SCHEMA grant (DU-002 slice 335) so each
	// round-trips through pg_dump; their ALL expansions and rendered privilege
	// letters differ.
	isSequence := false
	if rest, ok := cutLeadingKeyword(objPart, "table"); ok {
		objPart = rest
	} else if rest, ok := cutLeadingKeyword(objPart, "sequence"); ok {
		objPart = rest
		isSequence = true
	} else if rest, ok := cutLeadingKeyword(objPart, "schema"); ok {
		// GRANT … ON SCHEMA <names> TO <roles>. Schemas live in pg_namespace and
		// share the OID-keyed ACL store with relations; record under each schema's
		// OID so pg_dump's getNamespaces/dumpACL re-emits the GRANT from nspacl.
		ch.privs(rolePart, privPart, false, withGrantOption, grantor).onSchemas(s, rest)
		return nil
	} else if rest, ok := cutLeadingKeyword(objPart, "function"); ok {
		// GRANT EXECUTE ON FUNCTION <signature> TO <roles>. Functions live in
		// pg_proc and share the OID-keyed ACL store; record under each routine's
		// OID so pg_dump's getFuncs/dumpACL re-emits the GRANT from proacl.
		ch.privs(rolePart, privPart, false, withGrantOption, grantor).onFunctions(s, rest)
		return nil
	} else if rest, ok := cutLeadingKeyword(objPart, "procedure"); ok {
		// GRANT EXECUTE ON PROCEDURE … shares the routine ACL path with FUNCTION.
		ch.privs(rolePart, privPart, false, withGrantOption, grantor).onFunctions(s, rest)
		return nil
	} else if rest, ok := cutLeadingKeyword(objPart, "routine"); ok {
		// GRANT EXECUTE ON ROUTINE … shares the routine ACL path with FUNCTION.
		ch.privs(rolePart, privPart, false, withGrantOption, grantor).onFunctions(s, rest)
		return nil
	} else if rest, ok := cutLeadingKeyword(objPart, "foreign"); ok {
		if rest2, ok2 := cutLeadingKeyword(rest, "server"); ok2 {
			// GRANT USAGE ON FOREIGN SERVER <name> TO <roles>. Foreign servers live
			// in pg_foreign_server and share the OID-keyed ACL store; record under
			// each server's OID so pg_dump's getForeignServers/dumpACL re-emits the
			// GRANT from srvacl.
			ch.privs(rolePart, privPart, false, withGrantOption, grantor).onForeignServers(s, rest2)
			return nil
		}
		if rest2, ok2 := cutLeadingKeyword(rest, "data"); ok2 {
			if rest3, ok3 := cutLeadingKeyword(rest2, "wrapper"); ok3 {
				// GRANT USAGE ON FOREIGN DATA WRAPPER <name> TO <roles>. FDWs live in
				// pg_foreign_data_wrapper and share the OID-keyed ACL store; record
				// under each FDW's OID so pg_dump's getForeignDataWrappers/dumpACL
				// re-emits the GRANT from fdwacl. DU-002 slice 428.
				ch.privs(rolePart, privPart, false, withGrantOption, grantor).onForeignDataWrappers(s, rest3)
				return nil
			}
		}
	}
	// Bail on non-table object classes (ON DATABASE …, etc.).
	if _, isNonTable := nonTableGrantObjects[firstWordLower(objPart)]; isNonTable {
		return nil
	}

	ch.privs(rolePart, privPart, false, withGrantOption, grantor).onTables(s, objPart, isSequence, s.grantTableLookup(searchPath))
	return nil
}

// tryRecordTableRevoke parses an autocommit table/sequence-level REVOKE and
// removes the named privileges from the catalog ACL store, mirroring
// tryRecordTableGrant. Like the grant recorder it is best-effort: any form it
// does not recognise (column-level, ON SCHEMA/DATABASE/FUNCTION/…, role
// membership, REVOKE GRANT OPTION FOR) simply returns, leaving the statement as
// a successful no-op. Recording the revoke keeps the materialized relacl in
// sync so pg_dump re-emits only the privileges that actually remain. DU-002
// slice 338. searchPath mirrors tryRecordTableGrant's (see grantTableLookup):
// a REVOKE must resolve the same relation the matching GRANT did, or the two
// recorders disagree about which table the ACL belongs to.
func (s *Server) tryRecordTableRevoke(stmt string, searchPath []string, changes ...*aclChange) {
	if s.cfg.Catalog == nil {
		return
	}
	ch := aclChangeOf(changes)
	lower := strings.ToLower(stmt)
	if !strings.HasPrefix(lower, "revoke ") {
		return
	}
	onIdx := strings.Index(lower, " on ")
	fromIdx := strings.LastIndex(lower, " from ")
	if onIdx < 0 || fromIdx < 0 || fromIdx <= onIdx {
		return
	}
	privPart := strings.TrimSpace(stmt[len("revoke "):onIdx])
	objPart := strings.TrimSpace(stmt[onIdx+len(" on ") : fromIdx])
	rolePart := strings.TrimSpace(stmt[fromIdx+len(" from "):])
	if strings.ContainsRune(privPart, '(') {
		return // column-level revoke
	}
	// We do not model REVOKE GRANT OPTION FOR (it only clears the grant-option
	// flag, not the privilege); leave such a form to the no-op path.
	if strings.HasPrefix(strings.ToLower(privPart), "grant option for") {
		return
	}
	// Strip a trailing CASCADE / RESTRICT drop-behaviour keyword from the role
	// list (REVOKE … FROM <roles> [CASCADE|RESTRICT]).
	if i := strings.LastIndex(strings.ToLower(rolePart), " cascade"); i >= 0 {
		rolePart = strings.TrimSpace(rolePart[:i])
	} else if i := strings.LastIndex(strings.ToLower(rolePart), " restrict"); i >= 0 {
		rolePart = strings.TrimSpace(rolePart[:i])
	}

	isSequence := false
	if rest, ok := cutLeadingKeyword(objPart, "table"); ok {
		objPart = rest
	} else if rest, ok := cutLeadingKeyword(objPart, "sequence"); ok {
		objPart = rest
		isSequence = true
	} else if rest, ok := cutLeadingKeyword(objPart, "schema"); ok {
		// REVOKE … ON SCHEMA <names> FROM <roles>. Mirror the grant recorder's
		// SCHEMA branch: schemas share the OID-keyed ACL store with relations, so
		// remove the named privileges from each schema's nspacl. DU-002 slice 339.
		ch.privs(rolePart, privPart, true, false, "").onSchemas(s, rest)
		return
	} else if rest, ok := cutLeadingKeyword(objPart, "function"); ok {
		// REVOKE EXECUTE ON FUNCTION <signature> FROM <roles>. Mirror the grant
		// recorder's FUNCTION branch: routines share the OID-keyed ACL store, so
		// remove the named privileges from each routine's proacl. DU-002 slice 346.
		ch.privs(rolePart, privPart, true, false, "").onFunctions(s, rest)
		return
	} else if rest, ok := cutLeadingKeyword(objPart, "procedure"); ok {
		// REVOKE EXECUTE ON PROCEDURE … shares the routine ACL path with FUNCTION.
		ch.privs(rolePart, privPart, true, false, "").onFunctions(s, rest)
		return
	} else if rest, ok := cutLeadingKeyword(objPart, "routine"); ok {
		// REVOKE EXECUTE ON ROUTINE … shares the routine ACL path with FUNCTION.
		ch.privs(rolePart, privPart, true, false, "").onFunctions(s, rest)
		return
	} else if rest, ok := cutLeadingKeyword(objPart, "foreign"); ok {
		if rest2, ok2 := cutLeadingKeyword(rest, "server"); ok2 {
			// REVOKE USAGE ON FOREIGN SERVER <name> FROM <roles>. Mirror the grant
			// recorder's FOREIGN SERVER branch: servers share the OID-keyed ACL
			// store, so remove the named privileges from each server's srvacl.
			// DU-002 slice 427.
			ch.privs(rolePart, privPart, true, false, "").onForeignServers(s, rest2)
			return
		}
		if rest2, ok2 := cutLeadingKeyword(rest, "data"); ok2 {
			if rest3, ok3 := cutLeadingKeyword(rest2, "wrapper"); ok3 {
				// REVOKE USAGE ON FOREIGN DATA WRAPPER <name> FROM <roles>. Mirror the
				// grant recorder's FOREIGN DATA WRAPPER branch: FDWs share the
				// OID-keyed ACL store, so remove the named privileges from each FDW's
				// fdwacl. DU-002 slice 428.
				ch.privs(rolePart, privPart, true, false, "").onForeignDataWrappers(s, rest3)
				return
			}
		}
	}
	// Only table/sequence relacl is modelled here; bail on every other object
	// class (ON DATABASE/FUNCTION/…), matching the grant recorder's scope.
	if _, isNonTable := nonTableGrantObjects[firstWordLower(objPart)]; isNonTable {
		return
	}

	ch.privs(rolePart, privPart, true, false, "").onTables(s, objPart, isSequence, s.grantTableLookup(searchPath))
}

// lookupFunction resolves a routine signature token such as
// "public.grantfn(integer)" in dbOid's database, returning nil when it does not
// resolve. It first tries an exact name+argument-type match (mirroring
// COMMENT ON / DROP FUNCTION resolution); when the parenthesised arg-type
// spelling differs from the stored canonical name it falls back to a unique
// by-name match. DU-002 slice 345.
func (s *Server) lookupFunction(sig string, dbOid uint32) *catalog.Routine {
	rs := s.cfg.Catalog.Routines()
	if rs == nil {
		return nil
	}
	name := strings.TrimSpace(sig)
	var argTypes []catalog.Type
	if lp := strings.IndexByte(name, '('); lp >= 0 {
		argList := name[lp+1:]
		name = strings.TrimSpace(name[:lp])
		if rp := strings.LastIndexByte(argList, ')'); rp >= 0 {
			argList = argList[:rp]
		}
		for _, a := range strings.Split(argList, ",") {
			a = strings.TrimSpace(a)
			if a == "" {
				continue
			}
			argTypes = append(argTypes, catalog.Type{Name: strings.ToLower(a)})
		}
	}
	on := objectNameFromIdent(name)
	if r, ok := rs.Lookup(on, argTypes, dbOid); ok && r != nil {
		return r
	}
	if cands := rs.LookupByName(on, dbOid); len(cands) == 1 {
		return cands[0]
	}
	return nil
}

// parseGrantPrivileges splits a comma-separated privilege list into upper-cased
// keywords, expanding ALL [PRIVILEGES] to allPrivs (the full privilege set for
// the object class being granted — table or sequence).
func parseGrantPrivileges(privPart string, allPrivs []string) []string {
	out := make([]string, 0, 4)
	for _, raw := range strings.Split(privPart, ",") {
		p := strings.ToUpper(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "ALL" || p == "ALL PRIVILEGES" {
			return append([]string(nil), allPrivs...)
		}
		out = append(out, p)
	}
	return out
}

// splitGrantList splits a comma-separated identifier list, trimming whitespace
// and surrounding quotes from each element.
func splitGrantList(list string) []string {
	out := make([]string, 0, 2)
	for _, raw := range strings.Split(list, ",") {
		v := strings.TrimSpace(raw)
		v = strings.Trim(v, `"`)
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// splitRoleGrantList is splitGrantList for a GRANT/REVOKE role_specification
// list, additionally stripping gram.y's legacy per-item `GROUP` keyword
// (RoleSpec: `[GROUP] role_name` — a no-op PostgreSQL keeps for backward
// compatibility, e.g. `GRANT … TO GROUP some_role`). Without this, `TO GROUP
// regress_dep_group` records a grant under the literal role name "group
// regress_dep_group" instead of "regress_dep_group", so a later `REVOKE …
// FROM GROUP regress_dep_group` or `DROP GROUP regress_dep_group` dependency
// check never finds it. M0134-0118.
func splitRoleGrantList(list string) []string {
	items := splitGrantList(list)
	for i, v := range items {
		if rest, ok := cutLeadingKeyword(v, "group"); ok {
			items[i] = strings.TrimSpace(rest)
		}
	}
	return items
}

// splitFunctionList splits a comma-separated list of routine signatures while
// respecting parentheses, so a multi-argument signature such as
// `f(integer, text)` is kept intact instead of being torn at the inner comma.
// Each element is trimmed of surrounding whitespace; empty elements are dropped.
// DU-002 slice 345.
func splitFunctionList(list string) []string {
	out := make([]string, 0, 2)
	depth := 0
	start := 0
	for i := 0; i < len(list); i++ {
		switch list[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				if v := strings.TrimSpace(list[start:i]); v != "" {
					out = append(out, v)
				}
				start = i + 1
			}
		}
	}
	if v := strings.TrimSpace(list[start:]); v != "" {
		out = append(out, v)
	}
	return out
}

// grantTableLookup resolves a GRANT/REVOKE object name to a relation the way
// the rest of the engine resolves an unqualified name: through the session's
// search_path.
//
// The recorders are hand-written token scanners that run BEFORE the executor
// (query.go's autocommit fast path), so they never see an executor.Context and
// used to call Catalog.LookupTable directly. That bare lookup only tries the
// exact key, then "public.<name>", then "pg_catalog.<name>" — so a GRANT naming
// an unqualified table in any OTHER schema resolved to nothing and the recorder
// silently no-oped, reporting "GRANT" while recording no aclitem at all. Every
// upstream regress case that does `SET search_path = <schema>` and then grants
// unqualified (rowsecurity.sql:35-36 is the canonical one) therefore ran its
// whole body with an empty relacl. Wrapping the catalog in the same
// SearchPathCatalog the planner uses fixes the resolution without duplicating
// the fallback order. M0134-0163.
func (s *Server) grantTableLookup(searchPath []string) catalog.Catalog {
	if len(searchPath) == 0 {
		return s.cfg.Catalog
	}
	return catalog.WithSearchPath(s.cfg.Catalog, func() []string { return searchPath })
}

// objectNameFromIdent builds an ObjectName from a possibly schema-qualified
// identifier token (e.g. "public.t" or "t").
func objectNameFromIdent(ident string) parser.ObjectName {
	ident = strings.TrimSpace(ident)
	if dot := strings.IndexByte(ident, '.'); dot >= 0 {
		return parser.ObjectName{Schema: strings.Trim(ident[:dot], `"`), Name: strings.Trim(ident[dot+1:], `"`)}
	}
	return parser.ObjectName{Name: strings.Trim(ident, `"`)}
}

// firstWordLower returns the first whitespace-delimited token of s, lower-cased.
func firstWordLower(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " \t\n\r"); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(s)
}

// cutLeadingKeyword strips a leading whole-word keyword (case-insensitive) plus
// the following whitespace, returning (rest, true) when present.
func cutLeadingKeyword(s, kw string) (string, bool) {
	if len(s) <= len(kw) {
		return s, false
	}
	if strings.EqualFold(s[:len(kw)], kw) && (s[len(kw)] == ' ' || s[len(kw)] == '\t') {
		return strings.TrimSpace(s[len(kw):]), true
	}
	return s, false
}
