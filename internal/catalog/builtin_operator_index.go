package catalog

import (
	"strconv"
	"strings"
	"sync"
)

// Name- and OID-keyed indexes over the full pg_operator.dat seed
// (PGOperatorAllEntries), for the regoper / regoperator input and output
// functions (regproc.c regoperin / regoperatorin / regoperout /
// regoperatorout). The hand-curated builtinOperatorsByKey covers only the
// operators goopg's DDL surface names; these cover every seeded row.
// M0149-0001h1a14.

var (
	seedOperatorsOnce   sync.Once
	seedOperatorsByName map[string][]OperatorEntry
	seedOperatorsByOID  map[uint32]OperatorEntry
)

func buildSeedOperatorIndexes() {
	all := PGOperatorAllEntries()
	seedOperatorsByName = make(map[string][]OperatorEntry, len(all))
	seedOperatorsByOID = make(map[uint32]OperatorEntry, len(all))
	for _, e := range all {
		seedOperatorsByName[e.Name] = append(seedOperatorsByName[e.Name], e)
		seedOperatorsByOID[e.OID] = e
	}
}

// BuiltinOperatorsByName returns every seeded pg_catalog operator spelled
// name (operator names are case-sensitive), in seed order.
func BuiltinOperatorsByName(name string) []OperatorEntry {
	seedOperatorsOnce.Do(buildSeedOperatorIndexes)
	return seedOperatorsByName[name]
}

// BuiltinOperatorEntryByOID returns the seeded pg_operator row for oid.
func BuiltinOperatorEntryByOID(oid uint32) (OperatorEntry, bool) {
	seedOperatorsOnce.Do(buildSeedOperatorIndexes)
	e, ok := seedOperatorsByOID[oid]
	return e, ok
}

// UserOperatorsByName returns the defined (non-shell) user operators of a
// database spelled name, in OID order.
func (c *InMemory) UserOperatorsByName(name string, dbOid ...uint32) []*UserOperator {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*UserOperator
	for _, op := range c.userOperators {
		if op.FuncOID != 0 && op.Name == name && op.DBOid == schemaDBOid(dbOid) {
			out = append(out, op)
		}
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].OID < out[j-1].OID; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

var (
	seedOperatorViewOnce sync.Once
	seedOperatorView     [][]string
)

// seedOperatorViewRows renders PGOperatorAllEntries as the virtual
// pg_operator view's text cells (oid, oprname, oprnamespace, oprowner,
// oprkind, oprcanmerge, oprcanhash, oprleft, oprright, oprresult, oprcom,
// oprnegate, oprcode, oprrest, oprjoin). Built once; the rows are shared
// and read-only. M0149-0001h1a19.
func seedOperatorViewRows() [][]string {
	seedOperatorViewOnce.Do(func() {
		u := func(v uint32) string { return strconv.FormatUint(uint64(v), 10) }
		for _, e := range PGOperatorAllEntries() {
			seedOperatorView = append(seedOperatorView, []string{
				u(e.OID), e.Name, u(e.Namespace), u(e.Owner), string(e.Kind),
				boolToPGChar(e.CanMerge), boolToPGChar(e.CanHash),
				u(e.LeftType), u(e.RightType), u(e.ResultType),
				u(e.Commutator), u(e.Negator), u(e.Code), u(e.Restrict), u(e.Join),
			})
		}
	})
	return seedOperatorView
}

// Seed row counts of the generated built-in catalog rows
// (pg_catalog_seed_rows_generated.go), for callers that need to skip past
// them to the user rows. M0149-0001h1a20.
func SeedPgOpfamilyRowCount() int { return len(seedPgOpfamilyRows) }
func SeedPgOpclassRowCount() int  { return len(seedPgOpclassRows) }
func SeedPgAmopRowCount() int     { return len(seedPgAmopRows) }
func SeedPgAmprocRowCount() int   { return len(seedPgAmprocRows) }
func SeedPgCastRowCount() int     { return len(seedPgCastRows) }

// BuiltinFormatTypeName is format_type(oid, NULL) for a pg_catalog type, as a
// PG 18.3 initdb prints it (regtypeout / format_type_be). M0149-0001h1a21.
func BuiltinFormatTypeName(oid uint32) (string, bool) {
	n, ok := builtinFormatTypeNames[oid]
	return n, ok
}
func SeedPgConversionRowCount() int { return len(seedPgConversionRows) }
func SeedPgRangeRowCount() int      { return len(seedPgRangeRows) }

var (
	builtinFormatTypeOIDsOnce sync.Once
	builtinFormatTypeOIDs     map[string]uint32
)

// BuiltinTypeOIDByFormatName is the reverse of BuiltinFormatTypeName: the
// pg_catalog type whose format_type spelling is name (cstring, anyelement,
// int4range, character varying, integer[]). M0149-0001h1a22.
func BuiltinTypeOIDByFormatName(name string) (uint32, bool) {
	builtinFormatTypeOIDsOnce.Do(func() {
		builtinFormatTypeOIDs = make(map[string]uint32, len(builtinFormatTypeNames))
		for oid, n := range builtinFormatTypeNames {
			builtinFormatTypeOIDs[n] = oid
		}
	})
	oid, ok := builtinFormatTypeOIDs[name]
	return oid, ok
}

// BuiltinFunctionSignature is what PG 18.3's pg_get_function_result,
// pg_get_function_arguments and pg_get_function_identity_arguments print for
// a built-in function. M0149-0001h1a23.
type BuiltinFunctionSignature struct {
	Result    string
	HasResult bool // false: pg_get_function_result is NULL (a procedure)
	Arguments string
	Identity  string
}

// LookupBuiltinFunctionSignature returns the captured signature texts of a
// built-in function OID.
func LookupBuiltinFunctionSignature(oid uint32) (BuiltinFunctionSignature, bool) {
	s, ok := builtinFunctionSignatures[oid]
	return s, ok
}

// LookupBuiltinFunctionDef is pg_get_functiondef's PG 18.3 text for a
// built-in non-aggregate function. M0149-0001h1a24.
func LookupBuiltinFunctionDef(oid uint32) (string, bool) {
	d, ok := builtinFunctionDefs[oid]
	return d, ok
}

// IsBuiltinInternalFunctionSymbol reports whether name is the prosrc of a
// LANGUAGE internal built-in — the set fmgr_internal_function searches
// (utils/fmgr/fmgr.c), e.g. "dsin" for sin(float8). M0149-0001h1a24.
func IsBuiltinInternalFunctionSymbol(name string) bool {
	return builtinInternalFunctionSymbols[name]
}

// BuiltinTypnameOID resolves a pg_catalog typname as pg_proc.dat spells
// argument types ("float8", "_aclitem", "any", "char") to its OID, through
// the format_type spelling: ArgTypeDisplayAlias renames (float8 → double
// precision), a quoted keyword ("any", "char"), or the name itself; an
// "_elem" typname is elem's array. M0149-0001h1a32.
func BuiltinTypnameOID(tn string) (uint32, bool) {
	if strings.HasPrefix(tn, "_") {
		if elem, ok := BuiltinTypnameOID(tn[1:]); ok {
			if f, ok := builtinFormatTypeNames[elem]; ok {
				if oid, ok := BuiltinTypeOIDByFormatName(f + "[]"); ok {
					return oid, true
				}
			}
		}
	}
	if oid, ok := BuiltinTypeOIDByFormatName(ArgTypeDisplayAlias(tn)); ok {
		return oid, true
	}
	if oid, ok := BuiltinTypeOIDByFormatName(`"` + tn + `"`); ok {
		return oid, true
	}
	return BuiltinTypeOIDByFormatName(tn)
}

// BuiltinCastContext is pg_cast.castcontext of a built-in cast: 'i', 'a' or
// 'e'. It is 'e' as well when there is no such cast.
func BuiltinCastContext(source, target uint32) byte {
	s, t := strconv.FormatUint(uint64(source), 10), strconv.FormatUint(uint64(target), 10)
	for _, r := range seedPgCastRows {
		if r[1] == s && r[2] == t {
			return r[4][0]
		}
	}
	return 'e'
}

func seedRowOID(rows [][]string, match func(r []string) bool) uint32 {
	for _, r := range rows {
		if match(r) {
			oid, _ := strconv.ParseUint(r[0], 10, 32)
			return uint32(oid)
		}
	}
	return 0
}

// BuiltinCastOID is the pg_cast.oid of a built-in cast, or 0.
func BuiltinCastOID(source, target uint32) uint32 {
	s, t := strconv.FormatUint(uint64(source), 10), strconv.FormatUint(uint64(target), 10)
	return seedRowOID(seedPgCastRows, func(r []string) bool { return r[1] == s && r[2] == t })
}

// BuiltinOpclassOID is the pg_opclass.oid of a built-in operator class, or 0.
func BuiltinOpclassOID(name string, am uint32) uint32 {
	m := strconv.FormatUint(uint64(am), 10)
	return seedRowOID(seedPgOpclassRows, func(r []string) bool { return r[1] == m && r[2] == name })
}

// BuiltinOpfamilyOID is the pg_opfamily.oid of a built-in family, or 0.
func BuiltinOpfamilyOID(name string, am uint32) uint32 {
	m := strconv.FormatUint(uint64(am), 10)
	return seedRowOID(seedPgOpfamilyRows, func(r []string) bool { return r[1] == m && r[2] == name })
}
