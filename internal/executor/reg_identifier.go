package executor

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/analyzer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// Fixed-width 4-byte "object identifier" storage family.
//
// PG stores every member of the object-identifier family — oid, the reg* types,
// and cid — as a 4-byte unsigned integer (typbyval, no varlena) and prints them
// with the UNSIGNED %u conversion (`oidout`/`cidout`). goopg's heap codec only
// recognised `oid` and `regproc`; the rest fell through `encodeValuePG`'s
// default and were stored as varlena TEXT, so a `regclass`/`regtype`/
// `regprocedure`/`cid` column shipped its value as text where a hosted PG 18.3
// reads a 4-byte identifier (the same feedback_pg_faithful_binary_over_text
// inversion the serial-spelling and unsigned-identifier slices already fixed for
// their own families). This file closes that gap (M0119-0006, ledger row
// 2026-08-13 — 54th slice deferral):
//
//	oid         (btoidcmp/oidin,    uint32in_subr)      — numeric input only
//	regproc     (regprocin,  regproc.c)                 — function name → OID
//	regprocedure(regprocedurein)                        — function name → OID
//	regclass    (regclassin, regproc.c)                 — relation/index name → OID
//	regtype     (regtypein,  regproc.c)                 — type name → OID
//	regrole     (regrolein,  regproc.c)                 — role name → OID
//	regcollation(regcollationin, regproc.c)             — collation name → OID
//	cid         (cidin/cidout, oid.c/command.c)         — numeric input only
//
// The name→OID half is the reg* family's INPUT function, distinct from the
// bidirectional `::reg*` cast in expr.go (which also renders OID→name). A
// numeric `KindInt` datum is already an OID and passes through; a `KindString`
// is resolved as a NAME (matching upstream `reg*in`, which does a catalog lookup
// and never a numeric parse) and raises the type's own undefined-object error on
// a miss. `regrole`/`regcollation` resolve against pg_roles/pg_collation via
// InMemory.RoleOID / CollationOIDByName (the 67th slice). regoper/
// regoperator/regnamespace/regconfig/regdictionary are deliberately NOT in this
// file: they have no name-resolution seam yet, so keeping them on the varlena
// default is less wrong than storing a numeric parse of a name (see the ledger
// row's deferred column).

// regIdentifierInput resolves a Datum to the 32-bit OID a reg* column stores —
// the input half of the reg* family's name↔OID contract, used by
// coerceRowForConstraintChecks so a bare quoted name literal
// (`INSERT INTO t(r regclass) VALUES ('mytable')`) reaches encodeValuePG as a
// KindInt OID instead of a KindString that the numeric oid arm would misparse.
//
// A KindInt datum is already an OID and returns unchanged (the heap arm's
// pgUnsignedIDFromDatum range-checks it). A KindString is resolved as a NAME:
// regclass against tables+indexes, regtype against builtin+user types,
// regproc/regprocedure against routines+builtin procs, regrole against roles,
// and regcollation against builtin+user collations, each with the undefined-
// object error upstream's reg*in raises. `oid` and `cid` are numeric and need no
// name resolution — they are not routed here.

// ── reg* name parsing (M0119-0006, 72nd slice) ─────────────────────────────
//
// Upstream feeds every reg* INPUT string through stringToQualifiedNameList →
// SplitIdentifierString (varlena.c:3581): a `"…"` segment keeps its exact case
// with adjacent `""` collapsed to a literal `"`, an unquoted segment is
// downcased, whitespace around segments is skipped, and `.` separates segments
// but is not special inside quotes. A syntax error (empty string, empty
// segment, mismatched quotes) returns false → the caller raises 42602
// "invalid name syntax". The 71st slice made RegOut quote names
// PG-faithfully; this is the input half of the same contract — without it,
// `'"MyFunc"'::regproc` reaches LookupByName with the literal quotes and fails
// 42883 (deferral ledger row 1341).

// isRegIdentSpace is C isspace() restricted to single-byte chars — the
// scanner_isspace macro SplitIdentifierString uses.
func isRegIdentSpace(c byte) bool {
	switch c {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// splitRegIdentifiers ports SplitIdentifierString into a list of parsed
// segments. ok=false on any syntax error (empty input, an empty segment,
// mismatched quotes, or two segments run together without a separator).
func splitRegIdentifiers(s string) ([]string, bool) {
	var segs []string
	i := 0
	// Skip leading whitespace (SplitIdentifierString returns false on an
	// empty/all-whitespace string).
	for i < len(s) && isRegIdentSpace(s[i]) {
		i++
	}
	if i >= len(s) {
		return nil, false
	}
	for {
		var seg string
		if s[i] == '"' {
			// Quoted segment: preserve case, collapse "" → ", end at the first
			// closing quote not followed by another quote.
			i++ // opening quote
			var b strings.Builder
			closed := false
			for i < len(s) {
				if s[i] != '"' {
					b.WriteByte(s[i])
					i++
					continue
				}
				if i+1 < len(s) && s[i+1] == '"' {
					// Adjacent quote pair collapses to a literal quote.
					b.WriteByte('"')
					i += 2
					continue
				}
				i++ // closing quote
				closed = true
				break
			}
			if !closed {
				return nil, false // mismatched quotes
			}
			seg = b.String()
		} else {
			// Unquoted segment: extends to the separator or whitespace, then
			// downcased (the truncate_identifier NAMEDATALEN cap is irrelevant
			// in goopg).
			start := i
			for i < len(s) && s[i] != '.' && !isRegIdentSpace(s[i]) {
				i++
			}
			seg = strings.ToLower(s[start:i])
		}
		if seg == "" {
			return nil, false // empty segment — stringToQualifiedNameList rejects
		}
		segs = append(segs, seg)
		// Drop whitespace before the separator (or the end of input).
		for i < len(s) && isRegIdentSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			break
		}
		if s[i] != '.' {
			return nil, false // expected separator, got garbage
		}
		i++ // the separator
		// Skip whitespace after the separator; a trailing separator leaves an
		// empty segment.
		for i < len(s) && isRegIdentSpace(s[i]) {
			i++
		}
		if i >= len(s) {
			return nil, false
		}
	}
	return segs, true
}

// splitRegQualifiedName reduces splitRegIdentifiers to the 2-level
// (schema, name) contract every goopg catalog lookup uses: the first segment
// is the schema and the rest are joined with '.', so a quoted schema holding a
// dot (`"my.schema".fn`) and a 3-part regclass name (`pg_catalog.pg_class`)
// both stay resolvable (the latter measures 1259 on PG 18.3). ok=false on any
// syntax error.
func splitRegQualifiedName(s string) (schema, name string, ok bool) {
	segs, ok := splitRegIdentifiers(s)
	if !ok {
		return "", "", false
	}
	if len(segs) == 1 {
		return "", segs[0], true
	}
	return segs[0], strings.Join(segs[1:], "."), true
}

// regDisplayName renders the parsed (schema, name) pair the way upstream
// NameListToString joins the parsed segments — the form reg*in miss messages
// print with the quotes stripped (`relation "No Such Table" does not exist`,
// not the raw `"\"No Such Table\""`). regprocin/regprocedurein are the
// exception: their 42883 keeps the RAW input (errmsg "function \"%s\" does
// not exist", regproc.c:112).
func regDisplayName(schema, name string) string {
	if schema == "" {
		return name
	}
	return schema + "." + name
}

// regprocedureNamePart strips the argument list off a regprocedurein input,
// mirroring parseNameAndArgTypes' leading scan (regproc.c:1899): everything
// before the first LEFT PAREN that is not inside double quotes. The arg list
// itself is NOT parsed — goopg resolves regprocedure names by NAME only (a
// recorded gap, see the design doc's scope exclusions) — so the `(…)` group
// is simply dropped and the name part resolves like regproc. A bare name with
// no left paren is returned unchanged: upstream raises "expected a left
// parenthesis" (22P02) there, but goopg has never enforced it and a bare name
// resolving is a pre-existing leniency, not a regression.
func regprocedureNamePart(s string) string {
	inQuote := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"':
			inQuote = !inQuote
		case '(':
			if !inQuote {
				return s[:i]
			}
		}
	}
	return s
}

// schemaExistsForReg reports whether a schema name is registered, so the reg*
// input functions can raise PG's 3F000 for a qualifier that names nothing. A
// catalog that is not the in-memory one cannot be asked, and answers "yes" so
// the resolution below is reached rather than a spurious error raised.
func schemaExistsForReg(ctx *Context, schema string) bool {
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return true
	}
	return im.SchemaExists(schema, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
}

func regIdentifierInput(v Datum, typeName string, ctx *Context, pos int) (Datum, error) {
	if v.Kind != KindString {
		// numeric literal / already-OID datum — the heap arm range-checks.
		return v, nil
	}
	name := strings.TrimSpace(v.StringValue())
	// regoperin / regoperatorin take digits as an OID but no "-" shorthand
	// (parseNumericOid). M0149-0001h1a14.
	if lt := typeName; lt == "regoper" || lt == "regoperator" {
		if ctx == nil || ctx.Catalog == nil {
			return v, nil
		}
		if lt == "regoper" {
			return regoperIn(name, ctx, pos)
		}
		return regoperatorIn(name, ctx, pos)
	}
	// parseDashOrOid first, for every reg* type — upstream reg*in (regproc.c)
	// runs it before ANY name resolution: a literal "-" is OID 0 (InvalidOid)
	// and a pure-digit string is a numeric OID via oidin (IsOidString), never a
	// name to resolve. This closes the family-wide latent gap the 66th slice
	// left (its four types went straight to name resolution on a KindString).
	// M0119-0006 (67th slice).
	if oid, ok, err := parseRegDashOrOid(name); ok {
		if err != nil {
			return NullDatum, withPos(err, pos)
		}
		return NewIntDatum(int64(oid)), nil
	}
	if ctx == nil || ctx.Catalog == nil {
		return v, nil
	}
	switch typeName {
	case "regconfig", "regdictionary":
		return textSearchIn(ctx, typeName, name, pos)
	case "regclass":
		connDBOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
		segs, nameOK := splitRegIdentifiers(name)
		if !nameOK {
			return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
		}
		// regclassin feeds the parsed name list through makeRangeVarFromNameList
		// (namespace.c:3556-3580), which accepts at most three segments —
		// catalog.schema.relation — and raises a 42601 SYNTAX_ERROR beyond that.
		// Every other reg* type resolves a one- or two-segment name and never
		// reaches this rule, so it lives in the regclass arm only. M0134-0168.
		if len(segs) > 3 {
			return NullDatum, &ExecError{Code: "42601", Pos: pos,
				Message: "improper relation name (too many dotted names): " + strings.Join(segs, ".")}
		}
		// A three-segment name names a catalog explicitly; RangeVarGetRelidExtended
		// (namespace.c:455-462) rejects it unless the catalog is the current
		// database, since PG has no cross-database references. The message quotes
		// the WHOLE dotted name, unlike the miss message below.
		if len(segs) == 3 {
			if segs[0] != ctx.CurrentDatabase {
				return NullDatum, &ExecError{Code: "0A000", Pos: pos,
					Message: fmt.Sprintf("cross-database references are not implemented: %q", strings.Join(segs, "."))}
			}
			segs = segs[1:]
		}
		var schema, rel string
		if len(segs) == 1 {
			rel = segs[0]
		} else {
			schema, rel = segs[0], segs[1]
		}
		if err := checkSchemaUsage(ctx, schema, pos); err != nil {
			return NullDatum, err
		}
		objName := parser.ObjectName{Schema: schema, Name: rel}
		// An unqualified name walks the session's search_path
		// (RangeVarGetRelid), not just the bare-name default. M0149-0001h1a30.
		if tbl, found := lookupTableOnSearchPath(ctx, objName, connDBOid); found && tbl != nil {
			return NewIntDatum(int64(tbl.OID)), nil
		}
		if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
			if idx, found := im.LookupIndex(objName, connDBOid); found && idx != nil {
				return NewIntDatum(int64(idx.OID)), nil
			}
			// An unqualified index name walks search_path too
			// (RangeVarGetRelid covers every relkind). M0149-0001h1a30.
			if schema == "" {
				for _, sc := range searchPathSchemas(ctx) {
					if idx, found := im.LookupIndex(parser.ObjectName{Schema: sc, Name: rel}, connDBOid); found && idx != nil {
						return NewIntDatum(int64(idx.OID)), nil
					}
				}
			}
		}
		// A system catalog's index or TOAST relation, or an
		// information_schema relation, from the seeded pg_class rows; an
		// unqualified name is looked up in pg_catalog, which is always
		// searched. M0095-0004n2a.
		{
			sc := schema
			if sc == "" {
				sc = "pg_catalog"
			}
			if oid, found := catalog.SystemRelOIDByName(sc, rel); found {
				return NewIntDatum(int64(oid)), nil
			}
		}
		// A TOAST relation or its index (pg_toast.pg_toast_<parent>[_index]):
		// goopg keeps them as synthetic OIDs outside the table / index maps,
		// so regclassout renders them (ToastRelName) and regclassin must
		// resolve the same names back. M0095-0004n1.
		if im, ok := ctx.Catalog.(*catalog.InMemory); ok && schema != "" {
			if oid, _, found := im.LookupToastRel(schema, rel, connDBOid); found {
				return NewIntDatum(int64(oid)), nil
			}
		}
		// Miss message uses the STRIPPED parsed name — regclassin's
		// `relation "%s" does not exist` takes NameListToString(names), so a
		// quoted miss renders `relation "No Such Table"` not the raw quotes.
		return NullDatum, &ExecError{Code: "42P01", Pos: pos,
			Message: fmt.Sprintf("relation %q does not exist", regDisplayName(schema, rel))}
	case "regtype":
		// TypeNameToOID falls back to OIDText for any name it does not know, so
		// `oid != 0` never fires on a miss — an unknown name would resolve to
		// text's OID and the 42704 miss-path below would be dead. The established
		// idiom (castKeyTypeName, pgTypeofOIDForName) treats the fallback as a
		// miss unless the name really is `text`.
		//
		// parseTypeString accepts a type modifier and ignores it for regtypein
		// (`'varchar(32)'::regtype` is character varying); drop a trailing
		// parenthesised clause, keeping what follows it (`timestamp(4) with
		// time zone`). M0149-0001h1a13.
		if open := strings.IndexByte(name, '('); open > 0 && !strings.ContainsRune(name[:open], '"') {
			if close := strings.IndexByte(name[open:], ')'); close > 0 {
				name = strings.TrimSpace(strings.TrimSpace(name[:open]) + " " + strings.TrimSpace(name[open+close+1:]))
			}
		}
		// parseTypeString parses a full SQL type name: the multi-word
		// spellings (double precision, timestamp with time zone[]) are
		// pg_catalog types. M0149-0001h1a32.
		if oid, ok := regtypeMultiWordBuiltin(name); ok {
			return NewIntDatum(int64(oid)), nil
		}
		// A quoted keyword typname names the pg_catalog type format_type
		// prints quoted: '"char"' is char (18), unlike bare char (bpchar);
		// '"char"[]' its array. M0149-0001h1a32.
		if oid, ok := regtypeQuotedBuiltin(name); ok {
			return NewIntDatum(int64(oid)), nil
		}
		suffix := ""
		if elem, ok := strings.CutSuffix(name, "[]"); ok && strings.HasSuffix(strings.TrimSpace(elem), `"`) {
			name, suffix = strings.TrimSpace(elem), "[]"
		}
		schema, typeName, nameOK := splitRegQualifiedName(name)
		if !nameOK {
			return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
		}
		typeName += suffix
		schema = realTempSchema(ctx, schema)
		// regtypein (regproc.c:1176) runs parseTypeString on the raw text, so a
		// double-quoted name must be unquoted first; splitting also hands
		// userTypeOIDForName a bare name, letting a schema-qualified user type
		// resolve instead of dying as `schema.type` in a bare-name lookup.
		// A schema qualifier is not decoration: regtypein runs the parsed name
		// through parseTypeString -> LookupTypeName, which resolves the schema
		// first and raises 3F000 when it does not exist, then looks for the type
		// in THAT schema only. goopg used to drop the qualifier on the floor, so
		// `public.int4`, `nosuchschema.int4` and `nosuchschema.ct` all resolved
		// as if written bare (review/260831-2 ES-8).
		//
		// Built-in types live in pg_catalog, and that is the only schema they
		// answer to. User types are the one case goopg cannot check: its
		// catalog stores them without a namespace (a second `CREATE TYPE
		// s2.ct` is refused as a duplicate), so a qualified user type is
		// resolved by bare name once its schema is known to exist — no worse
		// than before, and PG-correct for every schema-less spelling. The
		// residual is the missing per-schema type namespace, not this arm.
		if err := checkSchemaUsage(ctx, schema, pos); err != nil {
			return NullDatum, err
		}
		if schema != "" && !schemaExistsForReg(ctx, schema) {
			return NullDatum, &ExecError{Code: "3F000", Pos: pos,
				Message: fmt.Sprintf("schema %q does not exist", schema)}
		}
		builtinVisible := schema == "" || schema == "pg_catalog"
		if oid := catalog.TypeNameToOID(typeName); builtinVisible &&
			(oid != catalog.OIDText || typeName == "text") {
			return NewIntDatum(int64(oid)), nil
		}
		// Every other pg_catalog type by its format_type spelling (cstring,
		// anyelement, int4range — TypeNameToOID knows only a subset).
		// M0149-0001h1a22.
		if builtinVisible {
			if oid, ok := catalog.BuiltinTypeOIDByFormatName(typeName); ok {
				return NewIntDatum(int64(oid)), nil
			}
			// A typname: "_aclitem" (aclitem[]), a quoted keyword "any".
			// M0149-0001h1a32.
			if oid, ok := catalog.BuiltinTypnameOID(typeName); ok {
				return NewIntDatum(int64(oid)), nil
			}
		}
		// The information_schema domains (sql_identifier, cardinal_number…)
		// answer to their schema, or bare when it is on search_path.
		// M0149-0001h1a85a.
		if oid, ok := catalog.InformationSchemaTypeOID(typeName); ok &&
			(schema == "information_schema" || schema == "" && informationSchemaOnPath(ctx)) {
			return NewIntDatum(int64(oid)), nil
		}
		if schema != "pg_catalog" {
			if oid, ok := userTypeOIDForName(ctx.Catalog, typeName); ok &&
				userTypeOnPath(ctx, oid, schema) {
				return NewIntDatum(int64(oid)), nil
			}
			if elem, isArray := strings.CutSuffix(typeName, "[]"); isArray {
				elem = strings.TrimSpace(elem)
				if oid, ok := userTypeOIDForName(ctx.Catalog, elem); ok && userTypeOnPath(ctx, oid, schema) {
					if oid = parsefunc.NewCatalog(ctx.Catalog).TypeOID(catalog.Type{Name: elem, IsArray: true}); oid != 0 {
						return NewIntDatum(int64(oid)), nil
					}
				}
			}
			if oid, ok := relationRowtypeForName(ctx, schema, typeName); ok {
				return NewIntDatum(int64(oid)), nil
			}
		}
		return NullDatum, &ExecError{Code: "42704", Pos: pos,
			Message: fmt.Sprintf("type %q does not exist", regDisplayName(schema, typeName))}
	case "regproc", "regprocedure":
		// regprocin resolves the WHOLE input as a name; regprocedurein first
		// splits off the arg list (parseNameAndArgTypes, regproc.c:1899) and
		// resolves only the name part. Both feed the name through
		// stringToQualifiedNameList, so a quoted routine name must be unquoted
		// before the lookups. The 42883 keeps the RAW input — regprocin/
		// regprocedurein's errmsg is `function "%s" does not exist` with the
		// original string, parens and quotes included (regproc.c:112, regproc.c
		// :279) — so the message below uses `raw`, not the parsed form.
		raw := name
		if typeName == "regprocedure" {
			// parseNameAndArgTypes' syntax errors (22P02: a missing paren, an
			// empty or unbalanced type name) come before any lookup.
			if _, _, _, perr := regParseNameAndArgTypes(raw, false, ctx, pos); perr != nil {
				if ee, ok := perr.(*ExecError); ok && ee.Code == "22P02" {
					return NullDatum, ee
				}
			}
			name = regprocedureNamePart(name)
		}
		schema, fn, nameOK := splitRegQualifiedName(name)
		if !nameOK {
			return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
		}
		schema = realTempSchema(ctx, schema)
		if err := checkSchemaUsage(ctx, schema, pos); err != nil {
			return NullDatum, err
		}
		// Thread the connection's dbOid into the routine lookup — the 4e-series
		// routine registry keys routines by (dbOid, schema, name), so an
		// unscoped LookupByName resolves DefaultDBOid and a LIVE-created routine
		// (registered under its real dbOid) either misses or — worse — resolves
		// the same-named routine of ANOTHER database (cross-dbOid leak; deferral
		// row 1348). Mirrors the regclass arm's connDBOid threading directly
		// above. Builtins resolve through the global pg_proc index below, which
		// is not dbOid-scoped (pg_catalog is implicitly visible everywhere).
		connDBOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
		// The user routine is found through search_path and, for
		// regprocedure, by its argument types (M0149-0001h1a32).
		if rs := routineRegistry(ctx); rs != nil {
			oid, found, err := resolveUserRoutineOnPath(rs, schema, fn, raw,
				typeName == "regprocedure", ctx, connDBOid, pos)
			if err != nil {
				return NullDatum, err
			}
			if found {
				return NewIntDatum(int64(oid)), nil
			}
		}
		// regprocedurein matches the exact signature before any name-only
		// shortcut: LookupBuiltinProc answers one overload per name, so
		// 'exp(double precision)' must not resolve to exp(numeric)
		// (FunctionIsVisible's round trip relies on it). M0149-0001h1a32.
		if typeName == "regprocedure" &&
			(schema == "" || schema == "pg_catalog") {
			if args, ok := regprocedureArgTypes(raw, ctx); ok {
				if oid, found := builtinProcByArgs(fn, args); found {
					return NewIntDatum(int64(oid)), nil
				}
			}
		}
		if bp, found := catalog.LookupBuiltinProc(fn); found {
			return NewIntDatum(int64(bp.OID)), nil
		}
		// The full pg_proc.dat seed (M0149-0001h1a13): regprocedurein matches
		// the exact signature (LookupFuncWithArgs over the parsed arg types);
		// regprocin needs a unique name (42725 "more than one function named").
		if schema == "" || schema == "pg_catalog" {
			if typeName == "regprocedure" {
				if args, ok := regprocedureArgTypes(raw, ctx); ok {
					if oid, found := catalog.LookupProcForNode(strings.ToLower(fn), args); found {
						return NewIntDatum(int64(oid)), nil
					}
				}
			} else if oid, found := catalog.LookupBuiltinProcByProname(fn); found {
				if len(catalog.BuiltinProcSignatures(fn)) > 1 {
					return NullDatum, &ExecError{Code: "42725", Pos: pos,
						Message: fmt.Sprintf("more than one function named %q", raw)}
				}
				return NewIntDatum(int64(oid)), nil
			}
		}
		// CREATE AGGREGATE routines never land in the Routines() registry
		// (they live in their own userAggregates map — see
		// InMemory.RegisterUserAggregate) even though writeAggregateCatalogRows
		// gives them a real pg_proc heap row with prokind='a'. Without this
		// fallback, `'myavg'::regproc` (and any pg_aggregate query keyed off
		// it, per create_aggregate.sql) misses despite the pg_proc row being
		// visible to a plain SELECT. M0134-0108.
		if agg, ok := ctx.Catalog.LookupUserAggregateByName(catalog.AggregateLookupName(parser.ObjectName{Schema: schema, Name: fn})); ok {
			return NewIntDatum(int64(agg.OID)), nil
		}
		return NullDatum, &ExecError{Code: "42883", Pos: pos,
			Message: fmt.Sprintf("function %q does not exist", raw)}
	case "regrole":
		// regrolein (regproc.c:1541): a role name is a single identifier — a
		// qualified name (stringToQualifiedNameList list_length != 1) is 42602
		// "invalid name syntax", roles are never schema-qualified. The check is
		// on the PARSED segment count, not the raw string: a quoted role like
		// `"Alice.Bob"` keeps its dot (inside quotes it is not a separator) and
		// is a valid single-identifier role name.
		segs, nameOK := splitRegIdentifiers(name)
		if !nameOK || len(segs) != 1 {
			return NullDatum, &ExecError{Code: "42602", Pos: pos,
				Message: "invalid name syntax"}
		}
		roleName := segs[0]
		if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
			if oid, found := im.RoleOID(roleName); found {
				return NewIntDatum(int64(oid)), nil
			}
		}
		return NullDatum, &ExecError{Code: "42704", Pos: pos,
			Message: fmt.Sprintf("role %q does not exist", roleName)}
	case "regnamespace":
		// regnamespacein (regproc.c): a single identifier, then
		// get_namespace_oid(name, false) — 3F000 "schema \"%s\" does not exist"
		// with the parsed (case-folded or quoted) name. M0149-0001h1a13.
		segs, nameOK := splitRegIdentifiers(name)
		if !nameOK || len(segs) != 1 {
			return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
		}
		if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
			if oid := im.SchemaOID(segs[0], catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)); oid != 0 {
				return NewIntDatum(int64(oid)), nil
			}
		}
		return NullDatum, &ExecError{Code: "3F000", Pos: pos,
			Message: fmt.Sprintf("schema \"%s\" does not exist", segs[0])}
	case "regcollation":
		// regcollationin (regproc.c:1026): possibly schema-qualified; a bare
		// name resolves builtin-then-user through the search path
		// (CollationOIDByName), a qualified name against FindCollation in that
		// schema. Miss → 42704 with the encoding name — goopg is UTF-8 only, so
		// GetDatabaseEncodingName() is the constant "UTF8". The name is parsed
		// through the shared SplitIdentifierString port, so a collation like
		// `"My Coll"` unquotes before the lookups and the miss message shows the
		// STRIPPED form (regcollationin uses NameListToString).
		schema, coll, nameOK := splitRegQualifiedName(name)
		if !nameOK {
			return NullDatum, &ExecError{Code: "42602", Pos: pos, Message: "invalid name syntax"}
		}
		if err := checkSchemaUsage(ctx, schema, pos); err != nil {
			return NullDatum, err
		}
		var oid uint32
		if schema != "" {
			if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
				if uc := im.FindCollation(coll, schema, ctx.CurrentDatabaseOid); uc != nil {
					oid = uc.OID
				}
			}
			// The seeded collations live in pg_catalog.
			if oid == 0 && schema == "pg_catalog" {
				oid, _ = catalog.BuiltinCollationOIDByName(coll)
			}
		} else if im, ok := ctx.Catalog.(*catalog.InMemory); ok {
			oid = im.CollationOIDByName(coll)
		}
		if oid != 0 {
			return NewIntDatum(int64(oid)), nil
		}
		return NullDatum, &ExecError{Code: "42704", Pos: pos,
			Message: fmt.Sprintf("collation %q for encoding %q does not exist", regDisplayName(schema, coll), "UTF8")}
	}
	return v, nil
}

// withPos adds the position of a literal to the error of its input function.
func withPos(err error, pos int) error {
	if ee, ok := err.(*ExecError); ok && ee.Pos == 0 {
		ee.Pos = pos
	}
	return err
}

// parseRegDashOrOid mirrors upstream parseDashOrOid (regproc.c:1865-1882): a
// literal "-" is OID 0 (InvalidOid), and a pure-digit string is a numeric OID
// parsed like oidin (IsOidString). ok=false means the string is neither — the
// caller falls through to NAME resolution. A pure-digit string that overflows
// uint32 returns ok=true with the 22003 error oidin raises, so it never falls
// through to name resolution (and the message names "oid" exactly as PG's
// oidin_cstr does, even for a regrole/regcollation column).
func parseRegDashOrOid(s string) (uint32, bool, error) {
	if s == "-" {
		return 0, true, nil
	}
	if s == "" {
		return 0, false, nil
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false, nil
		}
	}
	n, err := strconv.ParseUint(s, 10, 32)
	if err != nil {
		return 0, true, &ExecError{Code: "22003",
			Message: fmt.Sprintf("value %q is out of range for type oid", s)}
	}
	return uint32(n), true, nil
}

// regIdentifierOIDFromDatum mirrors pgUnsignedIDFromDatum but is scoped to the
// reg*/cid family's shared 4-byte layout and passes the actual type name into
// the 22003 range message (so a `cid` overflow says "cid", not "oid"). Used by
// the heap encode arm so `oid`/`regproc`/`regprocedure`/`regclass`/`regtype`/
// `cid` all store through one path.
func regIdentifierOIDFromDatum(d Datum, typeName string) (uint32, error) {
	var v int64
	switch d.Kind {
	case KindInt:
		v = d.Int
	case KindString:
		parsed, err := coerceStringToInt64(d.StringValue(), typeName)
		if err != nil {
			return 0, err
		}
		v = parsed
	default:
		return 0, fmt.Errorf("expected int for %s, got kind %d", typeName, d.Kind)
	}
	if v < math.MinInt32 || v > math.MaxUint32 {
		return 0, &ExecError{Code: "22003",
			Message: fmt.Sprintf("value %q is out of range for type %s", strings.TrimSpace(d.Format()), typeName)}
	}
	return uint32(v), nil
}

// RegOut renders a reg* OID as its object's name — the OUTPUT half of the reg*
// family's name↔OID contract, one switch implementing every reg*out in
// postgres/src/backend/utils/adt/regproc.c. It is the SINGLE OID→name renderer
// shared by the SELECT wire path (internal/server.appendTypedCellText) and the
// COPY TEXT/CSV TO path (datumToCopyText), so the two cannot drift apart again
// (Hard-won Rule #2, pattern_sibling_paths_must_agree). M0119-0006 (68th slice).
//
// Every reg*out has the same three-verdict shape: OID 0 (InvalidOid) renders
// "-"; a catalog hit renders the object's name — ALWAYS quote_identifier'd, and
// schema-qualified (quote_qualified_identifier, ruleutils.c) when qualify is
// set, i.e. the object's schema is not on the session's effective search_path
// (pg_catalog objects are implicitly visible and so never qualify; regtype keeps
// its own RegtypeName/format_type_be path, regprocedure the format_procedure
// path); anything else renders the numeric OID. A nil cat (or a failed
// *InMemory assertion) skips the lookups and falls through to the numeric form,
// preserving the no-catalog behavior of every call site that predates the
// catalog threading. M0119-0006 (69th slice) added the quoting + qualification
// to the regclass/regproc/regrole/regcollation arms. dbOid scopes the
// database-local relation lookups (pg_class) to a specific database namespace;
// empty keeps the DefaultDBOid default. The reg* cast path (evalCastTyped's
// M0119-0006 guard) passes the connection's real database OID so an OID that
// belongs to another database never renders that database's relation name — the
// same connDBOid scoping the `oid::regclass` CastExpr arm threads (expr.go,
// M0122-0007 4e follow-up 33).
func RegOut(typeName string, oid uint32, cat catalog.Catalog, qualify bool, dbOid ...uint32) string {
	return regOutShared(typeName, oid, cat, func(s string) bool { return qualify }, nil, dbOid...)
}

// RegOutArgVisible is RegOut with an extra per-arg-type visibility predicate
// for the regprocedure ARGLIST (deferral row 1342). The production SELECT/COPY/
// cast paths pass a closure over the session's search_path
// (executor.RegObjectSchemaVisible); nil keeps RegOut's bare-arglist behavior.
// Name qualification is unchanged — the `qualify` flag still decides whether
// the routine NAME is schema-qualified (quote_qualified_identifier), exactly
// as format_procedure's FunctionIsVisible arm.
func RegOutArgVisible(typeName string, oid uint32, cat catalog.Catalog, qualify bool, argVisible func(schema string) bool, dbOid ...uint32) string {
	return regOutShared(typeName, oid, cat, func(s string) bool { return qualify }, argVisible, dbOid...)
}

// RegOutVisible renders a reg* OID with regclassout / regprocout /
// regprocedureout's PER-OBJECT rule: the name is schema-qualified iff its
// schema is not visible on the session's search_path, and a regprocedure
// argument type likewise. The SELECT and COPY TO paths use it whenever they
// hold the session predicate; RegOutArgVisible's single qualify flag (all
// names qualified once "public" is off the path) remains for callers
// without one. M0149-0001h1a32.
func RegOutVisible(typeName string, oid uint32, cat catalog.Catalog, visible func(schema string) bool, dbOid ...uint32) string {
	return regOutShared(typeName, oid, cat, func(s string) bool { return !visible(s) }, visible, dbOid...)
}

// RegOutSession is RegOutVisible for the search_path and the database of a
// session.
func RegOutSession(ctx *Context, typeName string, oid uint32) string {
	switch typeName {
	case "regoper": // looks for the operator on the search_path itself
		return regoperOut(oid, ctx)
	case "regoperator":
		return regoperatorOut(oid, ctx)
	}
	return RegOutVisible(typeName, oid, ctx.Catalog, func(s string) bool { return RegObjectSchemaVisible(ctx, s) },
		catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
}

// RegOutRenderer returns a closure over RegOut bound to a fixed catalog and
// qualification flag, so a caller that has no catalog/qualify at hand (the
// logical-replication pgoutput decoder in internal/wal) can still render a reg*
// value's NAME. This mirrors upstream's text-mode pgoutput column serialization:
// logicalrep_write_typ calls OidOutputFunctionCall(typclass->typoutput, ...)
// (postgres/src/backend/replication/logical/proto.c:848) and a reg* type's
// typoutput is regclassout/regprocout/... which converts the OID to a name
// (regproc.c:940) — the 4-byte-OID form belongs to BINARY mode's typsend. The
// closure keeps RegOut the single source of truth for the name resolution.
// M0119-0006 (deferral row 1353).
func RegOutRenderer(cat catalog.Catalog, qualify bool, dbOid ...uint32) func(typeName string, oid uint32) string {
	return func(typeName string, oid uint32) string {
		return RegOut(typeName, oid, cat, qualify, dbOid...)
	}
}

// RegOutRendererVisible is RegOutRenderer with a per-schema VISIBILITY
// predicate in place of the fixed qualify flag: a resolved regclass/regproc/
// regprocedure/regcollation name is schema-qualified iff its schema is NOT
// visible per `visible`, exactly as regclassout/regprocout/regcollationout
// qualify via RelationIsVisible & friends (regproc.c:973-981,
// postgres/src/backend/catalog/namespace.c) — the object's schema off the
// session's effective search_path. The logical-replication walsender binds this
// with the default-search_path predicate `{"", pg_catalog, public}` since the
// publisher side never SETs search_path; pg_catalog is implicitly visible to
// every path and regOutQualified force-disables its qualification anyway. The
// regtype arm uses the same per-schema `qualify` predicate: RegtypeName
// resolves the type's ACTUAL schema from its NamespaceOID (slice A) and
// schema-qualifies when it is off the search_path (deferral row 1355).
// M0119-0006 (84th slice).
func RegOutRendererVisible(cat catalog.Catalog, visible func(schema string) bool, dbOid ...uint32) func(typeName string, oid uint32) string {
	return func(typeName string, oid uint32) string {
		return regOutShared(typeName, oid, cat, func(s string) bool { return !visible(s) }, nil, dbOid...)
	}
}

// regOutShared is the shared RegOut/RegOutArgVisible/RegOutRendererVisible
// body. qualify is a PER-OBJECT predicate "should this object's schema be
// schema-qualified?" — regclassout/regprocout/regprocedure/regcollationout
// qualify iff the schema is NOT on the session's effective search_path
// (RelationIsVisible & friends, postgres/src/backend/catalog/namespace.c). The
// RegOut/RegOutArgVisible wrappers pass the constant predicate
// `func(string) bool { return qualify }` (the fixed flag those callers
// precompute), RegOutRendererVisible passes `func(s string) bool {
// return !visible(s) }`. The regtype arm uses the same `qualify` predicate —
// RegtypeName resolves the type's ACTUAL schema from its NamespaceOID (slice A)
// and renders via regOutQualified, so an off-search_path user type is qualified
// with its real schema (deferral row 1355; the slice-A NamespaceOID field
// removed the need for a separate regtypeQualify flag). argVisible threads
// the per-arg visibility predicate to the regprocedure arm only (nil ⇒ bare
// arglist, the base-RegOut behavior). dbOid scopes the database-local relation
// lookups (see RegOut).
func regOutShared(typeName string, oid uint32, cat catalog.Catalog, qualify func(schema string) bool, argVisible func(schema string) bool, dbOid ...uint32) string {
	switch typeName {
	case "regoper":
		return regoperOut(oid, &Context{Catalog: cat})
	case "regoperator":
		return regoperatorOut(oid, &Context{Catalog: cat})
	}
	if oid == 0 {
		return "-"
	}
	im, hasIM := cat.(*catalog.InMemory)
	qualifySchema := qualify
	qualify = func(schema string) bool {
		if schema == "" { // the objects of public do not name it
			schema = "public"
		}
		return qualifySchema(schema)
	}
	switch typeName {
	case "regclass":
		if hasIM {
			// dbOid-scope the pg_class lookup so a relation owned by ANOTHER
			// database's namespace never renders its name from this connection
			// (TestRegclassCastScopedToConnectionDBOid; mirror of the
			// `oid::regclass` CastExpr arm's connDBOid, M0122-0007 4e follow-up
			// 33). Empty dbOid keeps the DefaultDBOid default for the SELECT/COPY
			// siblings, whose callers predate the scoping.
			if tbl, ok := im.LookupTableByOID(oid, dbOid...); ok {
				own, hidden := im.TempVisibility(tbl.Schema, tbl.Name, dbOid...)
				return regOutQualified(cmp.Or(tbl.Schema, "public"), tbl.Name, !own && (hidden || qualify(tbl.Schema)))
			}
			if idx, ok := im.LookupIndexByOID(oid, dbOid...); ok {
				own, hidden := im.TempVisibility(idx.Schema, idx.Name, dbOid...)
				return regOutQualified(cmp.Or(idx.Schema, "public"), idx.Name, !own && (hidden || qualify(idx.Schema)))
			}
			// A synthetic TOAST relation OID (parent OID + 100M) or TOAST index
			// OID (+200M) lives only in the virtual pg_class builder, not
			// c.tables/c.indexes, so resolve it like the `oid::regclass` CastExpr
			// arm does (expr.go:826-828): ToastRelName returns the already
			// schema-qualified pg_toast.pg_toast_<oid>[_index] name, which we
			// return verbatim (never routed through regOutQualified) to keep the
			// two paths byte-identical. M0119-0006 (deferral row L1305).
			if name, found := im.ToastRelName(oid, dbOid...); found {
				return name
			}
		}
		// A system catalog's index or TOAST relation, or an
		// information_schema relation: not in the table / index maps, so
		// render it from the seeded pg_class rows. M0095-0004n2a.
		if schema, name, found := catalog.SystemRelNameByOID(oid); found {
			return regOutQualified(schema, name, qualify(schema))
		}
	case "regproc":
		if name, ok := catalog.RegprocName(oid); ok {
			// regprocout qualifies unless regprocin would find exactly this
			// function: an overloaded builtin name (jsonb_delete) renders as
			// pg_catalog.jsonb_delete, a unique one bare. M0149-0001h1a19.
			if len(catalog.BuiltinProcSignatures(name)) > 1 {
				return "pg_catalog." + pgQuoteIdent(name)
			}
			return pgQuoteIdent(name)
		}
		if cat != nil {
			if rs := cat.Routines(); rs != nil {
				if r := rs.LookupByOID(oid); r != nil {
					return regOutQualified(r.Schema, r.Name, qualify(r.Schema))
				}
			}
			// CREATE AGGREGATE routines live in their own userAggregates map,
			// not Routines() — sibling of regIdentifierInput's/CastExpr's
			// input-side fallback just above (Hard-won Rule #2). Without this,
			// an aggfnoid::regproc render (create_aggregate.sql's catalog
			// SELECTs) falls through to the raw-OID pass-through below instead
			// of PG's resolved name. M0134-0108.
			if agg, ok := cat.LookupUserAggregateByOID(oid); ok {
				schema := aggregateSchemaName(cat, agg)
				return regOutQualified(schema, agg.Name, qualify(schema))
			}
		}
	case "regprocedure":
		// format_procedure (regproc.c:326): the routine NAME is ALWAYS
		// quote_identifier'd, and schema-qualified via
		// quote_qualified_identifier when the routine is NOT visible on the
		// session's effective search_path (FunctionIsVisible) — the `qualify`
		// flag the COPY/SELECT paths compute. The argument list (format_type_be)
		// is appended UNQUOTED — qualifying only the NAME, never the parens
		// (the 69th slice left them unquoted deliberately; pgQuoteIdent on
		// "int4out(integer)" would wrongly quote them). A builtin resolves in
		// pg_catalog, which every search_path searches implicitly, so it is
		// never qualified — only the bare quoted name. M0119-0006 (71st slice,
		// deferral row 1338).
		var routines *catalog.Routines
		if cat != nil {
			routines = cat.Routines()
		}
		if schema, name, argTypes, ok := catalog.RegprocedureNameParts(oid, routines); ok {
			// format_procedure_extended appends each input arg type through
			// format_type_be (regproc.c:326), which schema-qualifies a type
			// whose namespace is off the session's effective search_path —
			// regprocedureArglist implements that per-arg rule (deferral row
			// 1342). Base RegOut passes a nil predicate (bare arglist).
			return regOutQualified(schema, name, qualify(schema)) + "(" + regprocedureArglist(argTypes, argVisible) + ")"
		}
		if cat != nil {
			if agg, ok := cat.LookupUserAggregateByOID(oid); ok {
				args, schema := make([]string, len(agg.ArgTypes)), aggregateSchemaName(cat, agg)
				for i, t := range agg.ArgTypes {
					args[i] = RegtypeName(cat, RoutineTypeOID(cat, t), func(s string) bool { return argVisible != nil && !argVisible(s) })
				}
				return regOutQualified(schema, agg.Name, qualify(schema)) + "(" + strings.Join(args, ",") + ")"
			}
		}
	case "regtype":
		return RegtypeName(cat, oid, qualify)
	case "regconfig", "regdictionary":
		db := uint32(catalog.DefaultDBOid)
		if len(dbOid) > 0 {
			db = dbOid[0]
		}
		if name, ok := textSearchName(im, typeName, oid, qualify, db); ok {
			return name
		}
	case "regnamespace":
		// regnamespaceout (regproc.c): quote_identifier(schema name), the
		// OID itself for a dangling one. M0149-0001h1a13.
		if hasIM {
			if n := im.SchemaNameForOID(oid); n != "" {
				return pgQuoteIdent(n)
			}
		}
	case "regrole":
		if hasIM {
			// regroleout (regproc.c:1609) quote_identifiers the REAL role name
			// (roles are never schema-qualified) but emits a dangling OID as the
			// unquoted %u fallback — RoleNameAtOID distinguishes the two, since
			// RoleNameForOID renders a dangling role numerically too.
			if n, ok := im.RoleNameAtOID(oid); ok {
				return pgQuoteIdent(n)
			}
		}
	case "regcollation":
		if hasIM {
			if n := im.ResolveIndexColumnCollationName(oid); n != "" {
				for _, uc := range im.ListUserCollations() {
					if uc.OID == oid {
						// A user collation: upstream regcollationout qualifies
						// with the collation's ACTUAL namespace
						// (regproc.c:1123 get_namespace_name(collnamespace)) when
						// the search path does not show it. The 69th slice
						// hardcoded "public" — right for a default-session
						// creation schema, wrong for any non-public CREATE
						// COLLATION schema (deferral row 1339). regOutQualified
						// also keeps the pg_catalog-never-qualifies arm for a
						// collation created in pg_catalog.
						collSchema := im.SchemaNameForOID(uc.NamespaceOID)
						return regOutQualified(collSchema, n, qualify(collSchema))
					}
				}
				// A builtin collation resolves in pg_catalog, which every search
				// path searches implicitly — never qualified, only the
				// quote_identifier'd bare name.
				return pgQuoteIdent(n)
			}
		}
	}
	return strconv.FormatUint(uint64(oid), 10)
}

// regOutQualified applies the reg*out family's schema-qualification and quoting
// rule to a resolved object name. Every reg*out runs the name through
// quote_qualified_identifier (regproc.c: regclassout→989, regprocout→184), so
// the name is ALWAYS quote_identifier'd even when it is not schema-qualified;
// quoteQualifiedIdentifier does exactly that (bare identifier when the qualifier
// is empty). qualify is true when the object's schema is NOT on the session's
// effective search_path — the flag the COPY/SELECT paths compute from the
// search_path GUC (regObjectSchemaVisible / publicSchemaVisible). pg_catalog is
// implicitly searched by every search_path, so an object there is never
// qualified (mirroring RelationIsVisible/CollationIsVisible's implicit
// pg_catalog arm). An empty schema (a catalog that never set it) defaults to
// "public", matching userTypeNameForOID's hardcoded prefix. M0119-0006 (69th
// slice).
func regOutQualified(schema, name string, qualify bool) string {
	if schema == "" {
		schema = "public"
	}
	if schema == "pg_catalog" {
		qualify = false
	}
	if !qualify {
		return pgQuoteIdent(name)
	}
	return quoteQualifiedIdentifier(schema, name)
}

// regprocedureArglist renders format_type_be for each INPUT arg type
// (regproc.c format_procedure_extended), schema-qualifying per-arg via the
// session's search_path (deferral row 1342). pg_catalog (builtin) and
// unknown-"" arg types render the bare SQL alias (format_type_be's builtin
// switch — ArgTypeDisplayAlias); a user type whose schema is NOT visible
// renders quote_qualified_identifier(schema, name), the same quote rule the
// family's name path uses (regOutQualified). nil visible ⇒ every schema is
// treated as visible (bare arglist), preserving the base RegOut callers. The
// array suffix is split off BEFORE aliasing/quoting and re-appended after, so
// `offpath."mytype[]"` never happens — the ELEMENT is quoted, `[]` follows
// unquoted, exactly like format_type_be's array arm.
func regprocedureArglist(argTypes []catalog.RegprocArg, visible func(schema string) bool) string {
	args := make([]string, len(argTypes))
	for i, a := range argTypes {
		base, isArray := splitArraySuffix(a.Name)
		// Deferral row 1351: a BARE `char` arg (stored OIDBpChar 1042 at CREATE)
		// renders `character` (format_type_be's BPCHAROID switch case); OIDChar 18
		// (quoted `"char"`) or 0 (builtin / pre-change routine) falls through to
		// ArgTypeDisplayAlias's `"char"`. Row 1364 adds the array forms: the
		// CREATE-time capture now stores the ARRAY OIDs (char[] → OIDArrayBpChar
		// 1014, "char"[] → OIDArrayChar 1002), so the bare-char arm must accept
		// both scalar and array bpchar OIDs to keep `char[]` rendering
		// `character[]`. Mirrors the catalog argListTypeDisplay arm.
		if base == "char" && (a.OID == catalog.OIDBpChar || a.OID == catalog.OIDArrayBpChar) {
			base = "character"
		}
		name := base
		if a.Schema == "" || a.Schema == "pg_catalog" {
			name = catalog.ArgTypeDisplayAlias(base)
		}
		// A pg_proc.dat typname renders as format_type_be prints it: an
		// "_elem" array typname is "elem[]", a keyword typname quotes
		// ("any"). M0149-0001h1a32.
		if a.Schema == "pg_catalog" && !isArray && name == base {
			if oid, ok := catalog.BuiltinTypnameOID(base); ok {
				if f, ok := catalog.BuiltinFormatTypeName(oid); ok {
					name = f
				}
			}
		}
		if a.Schema != "" && a.Schema != "pg_catalog" && visible != nil && !visible(a.Schema) {
			name = quoteQualifiedIdentifier(a.Schema, name)
		}
		// Deferral row 1344: a user type whose schema is ON the effective
		// search_path renders through quote_identifier — mixed-case and keyword
		// names quote, lowercase safe names stay bare — mirroring
		// format_type_be's default path (format_type.c:303-326 → quote_identifier).
		// A nil visible predicate (base RegOut, bare arglist) keeps name = base.
		if a.Schema != "" && a.Schema != "pg_catalog" && visible != nil && visible(a.Schema) {
			name = pgQuoteIdent(base)
		}
		if isArray {
			name += "[]"
		}
		args[i] = name
	}
	return strings.Join(args, ",")
}

// splitArraySuffix reports whether name carries the baked-in array suffix
// routineArgTypeName appends ("mytype[]") and returns the element name without
// it. Only ONE trailing "[]" is ever present (the parser stores a single
// IsArray; the suffix is appended once), so a plain HasSuffix check suffices.
func splitArraySuffix(name string) (base string, isArray bool) {
	if strings.HasSuffix(name, "[]") {
		return name[:len(name)-2], true
	}
	return name, false
}

// IsRegIdentifierTypeName is isRegIdentifierTypeName for other packages.
func IsRegIdentifierTypeName(name string) bool { return isRegIdentifierTypeName(name) }

// isRegIdentifierTypeName reports whether name is one of the reg* types. `oid` and `cid` are numeric-only and deliberately excluded.
// Shared by the COPY FROM coerce filter and the COPY TO renderer guard so the
// two COPY directions agree on the family; the encode/align arms (codec.go)
// keep their own WIDER list because they also cover oid/cid. M0119-0006 (68th
// slice).
func isRegIdentifierTypeName(name string) bool {
	if len(name) < 7 || name[0]|0x20 != 'r' {
		return false // most names, and this runs for every value
	}
	switch name {
	case "regproc", "regprocedure", "regclass", "regtype", "regrole", "regcollation",
		"regnamespace", "regoper", "regoperator", "regconfig", "regdictionary":
		return true
	}
	return false
}

// regprocedureArgTypes parses the "(type, ...)" part of a regprocedure input
// and resolves each argument through regtypein; ok is false when the list is
// absent or a type does not resolve.
func regprocedureArgTypes(s string, ctx *Context) ([]uint32, bool) {
	open := strings.IndexByte(s, '(')
	if open < 0 || !strings.HasSuffix(strings.TrimSpace(s), ")") {
		return nil, false
	}
	inner := strings.TrimSpace(strings.TrimSpace(s)[open+1 : len(strings.TrimSpace(s))-1])
	if inner == "" {
		return []uint32{}, true
	}
	var out []uint32
	for _, a := range splitTopLevelCommas(inner) {
		d, err := regIdentifierInput(NewStringDatum(strings.TrimSpace(a)), "regtype", ctx, 0)
		if err != nil || d.Kind != KindInt {
			return nil, false
		}
		out = append(out, uint32(d.Int))
	}
	return out, true
}

// lookupTableOnSearchPath is RangeVarGetRelid for executor-time lookups: an
// unqualified name is resolved through the session's search_path (temp and
// pg_catalog first, then the listed schemas), via the same
// catalog.SearchPathCatalog the planner uses. A qualified name, or a context
// without a catalog, falls back to the plain lookup. M0149-0001h1a30.
func lookupTableOnSearchPath(ctx *Context, name parser.ObjectName, dbOid uint32) (*catalog.Table, bool) {
	if ctx == nil || ctx.Catalog == nil {
		return nil, false
	}
	if name.Schema != "" {
		return ctx.Catalog.LookupTable(name, dbOid)
	}
	wrapped := catalog.WithSearchPath(ctx.Catalog, func() []string { return searchPathSchemas(ctx) })
	return wrapped.LookupTable(name, dbOid)
}

func init() {
	// typenameType for the analyzer's typed-literal check: the regtype input
	// resolver, which knows built-in, user, array and qualified names.
	// M0149-0001h1a85.
	//
	// The check refuses a name that is no type at all, and a bare domain
	// name found only off the session's search_path (M0110-0001e2d); other
	// unqualified user types of that name in any schema are still accepted
	// (the cast itself resolves them).
	// Array spellings check their element type; float and dec are the SQL
	// aliases gram.y rewrites. M0149-0001h1a85a.
	analyzer.ResolveColumnDefinition = resolveColumnDefinition
	analyzer.TypeNameExists = func(cat catalog.Catalog, schema, name string) bool {
		for strings.HasSuffix(name, "[]") {
			name = strings.TrimSuffix(name, "[]")
		}
		if name == "" {
			return true
		}
		if schema == "" {
			switch strings.ToLower(name) {
			case "float", "dec":
				return true
			}
		}
		// A bare domain name resolves along the session's search_path
		// (TypenameGetTypid): one only in schemas off the path does not
		// exist. The planner catalog's search-path layer carries the path;
		// without one (no session) the check is skipped. M0110-0001e2d.
		if schema == "" {
			if im, sp := sessionTypeScope(cat); im != nil && sp != nil {
				if domainOffSearchPath(im, sp.TablePath(), sp.DBOid, name) {
					return false
				}
			}
		}
		if schema == "pg_temp" {
			if im, _ := sessionTypeScope(cat); im != nil {
				schema = im.RealSchemaName(schema)
			}
		}
		full := quoteRegIdentPart(name)
		if schema != "" {
			full = quoteRegIdentPart(schema) + "." + full
		}
		if d, err := regIdentifierInput(NewStringDatum(full), "regtype", &Context{Catalog: cat}, 0); err == nil && d.Kind == KindInt {
			return true
		}
		if schema == "" {
			if oid, ok := userTypeOIDForName(cat, name); ok {
				_, sp := sessionTypeScope(cat)
				return sp == nil || !sp.Hides(userTypeSchema(cat, oid), name)
			}
			if _, ok := cat.LookupTable(parser.ObjectName{Name: name}); ok {
				return true // a table's row type
			}
		}
		return false
	}
}

// sessionTypeScope peels catalog wrappers down to the in-memory catalog and
// returns it with the outermost search-path layer that carries a path (nil
// when there is none).
func sessionTypeScope(cat catalog.Catalog) (*catalog.InMemory, *catalog.SearchPathCatalog) {
	var sp *catalog.SearchPathCatalog
	for cur := cat; cur != nil; {
		switch x := cur.(type) {
		case *catalog.InMemory:
			return x, sp
		case *catalog.SearchPathCatalog:
			if sp == nil && x.GetSchemas != nil {
				sp = x
			}
		}
		u, ok := cur.(interface{ Unwrap() catalog.Catalog })
		if !ok {
			return nil, sp
		}
		cur = u.Unwrap()
	}
	return nil, sp
}

// quoteRegIdentPart double-quotes a name part that is not a plain lower-case
// identifier, so regtype input reads it as written.
func quoteRegIdentPart(s string) string {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
		}
	}
	return s
}

// informationSchemaOnPath reports whether the session's search_path names
// information_schema.
func informationSchemaOnPath(ctx *Context) bool {
	if ctx == nil {
		return false
	}
	for _, sch := range searchPathSchemas(ctx) {
		if sch == "information_schema" {
			return true
		}
	}
	return false
}
