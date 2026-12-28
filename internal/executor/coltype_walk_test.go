package executor

import (
	"testing"

	"github.com/goopg/goopg/internal/catalog"
)

// Every type has a length by which attrWalk can pass over a value.
func TestColTypeInfoHasLength(t *testing.T) {
	names := []string{"bool", "\"char\"", "char", "int2", "int4", "int8", "integer", "bigint", "smallint", "float4", "float8", "real",
		"numeric", "text", "varchar", "bpchar", "bytea", "name", "date", "timestamp", "timestamptz", "time", "timetz", "interval", "uuid",
		"json", "jsonb", "jsonpath", "xml", "bit", "varbit", "inet", "cidr", "macaddr", "macaddr8", "money", "point", "line", "lseg", "box",
		"path", "polygon", "circle", "tsvector", "tsquery", "oid", "xid", "xid8", "cid", "tid", "regclass", "regproc", "regprocedure",
		"regoper", "regoperator", "regtype", "regrole", "regnamespace", "regconfig", "regdictionary", "regcollation", "pg_lsn",
		"txid_snapshot", "pg_snapshot", "refcursor", "aclitem", "int4range", "int4multirange", "oidvector", "int2vector"}
	for _, n := range names {
		ci := resolveColTypeInfo([]catalog.Column{{Type: catalog.Type{Name: n}}})[0]
		if !ci.isVarlena && ci.attLen <= 0 {
			t.Errorf("%s: length %d of a type that is no varlena", n, ci.attLen)
		}
	}
}
