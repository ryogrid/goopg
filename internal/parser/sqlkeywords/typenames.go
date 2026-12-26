package sqlkeywords

import "strings"

// QualifyTypeName keeps the schema of a type of the user that has the name of a
// built-in one, as "schema.name": goopg's types are known by name, and the name
// alone is the built-in type. It returns the other names as they are.
func QualifyTypeName(schema, name string) (string, string) {
	if schema == "" || schema == "pg_catalog" || !IsBuiltinTypeName(name) {
		return schema, name
	}
	return "", schema + "." + name
}

// IsBuiltinTypeName reports a name of pg_catalog's types, or one that goopg uses
// for such a type. The brackets of an array can follow.
func IsBuiltinTypeName(name string) bool {
	for strings.HasSuffix(name, "[]") {
		name = name[:len(name)-2]
	}
	_, ok := builtinTypeNames[name]
	return ok
}

// IsCatalogTypeName reports a name in pg_type of pg_catalog, but not those of its
// tables.
func IsCatalogTypeName(name string) bool { return builtinTypeNames[name] }

// builtinTypeNames has true for the names in pg_type.
var builtinTypeNames = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range strings.Fields(`
		aclitem any anyarray anycompatible anycompatiblearray anycompatiblemultirange
		anycompatiblenonarray anycompatiblerange anyelement anyenum anymultirange anynonarray
		anyrange bit bool box bpchar bytea char cid cidr circle cstring date datemultirange
		daterange event_trigger fdw_handler float4 float8 gtsvector index_am_handler inet int2
		int2vector int4 int4multirange int4range int8 int8multirange int8range internal interval
		json jsonb jsonpath language_handler line lseg macaddr macaddr8 money name numeric
		nummultirange numrange oid oidvector path point polygon record refcursor regclass
		regcollation regconfig regdictionary regnamespace regoper regoperator regproc
		regprocedure regrole regtype table_am_handler text tid time timestamp timestamptz timetz
		trigger tsm_handler tsmultirange tsquery tsrange tstzmultirange tstzrange tsvector
		pg_brin_bloom_summary pg_brin_minmax_multi_summary pg_ddl_command pg_dependencies pg_lsn
		pg_mcv_list pg_ndistinct pg_node_tree pg_snapshot
		txid_snapshot unknown uuid varbit varchar void xid xid8 xml`) {
		m[n] = true
	}
	for _, n := range strings.Fields(`
		bigint bigserial boolean character dec decimal float int integer nchar real serial
		serial2 serial4 serial8 smallint smallserial`) {
		m[n] = false
	}
	return m
}()
