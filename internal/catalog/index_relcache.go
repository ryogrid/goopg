package catalog

import (
	"strconv"
	"strings"
	"sync/atomic"
)

// IndexRelcache keeps what the executor made of the expressions of an index, as
// rd_indexprs and rd_indpred do in the relation cache.
type IndexRelcache struct {
	// Owner is the catalog that made the index, for callers without one.
	Owner *InMemory
	// Exprs belongs to the executor.
	Exprs atomic.Value
}

// IndexKeyClasses is pg_index.indclass and indcollation. The executor sets it.
var IndexKeyClasses func(cat Catalog, idx *Index) (classes, collations []uint32)

func oidVectorText(oids []uint32) string {
	parts := make([]string, len(oids))
	for i, oid := range oids {
		parts[i] = strconv.FormatUint(uint64(oid), 10)
	}
	return strings.Join(parts, " ")
}
