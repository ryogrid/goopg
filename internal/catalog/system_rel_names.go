package catalog

import (
	"strconv"
	"sync"
)

// System relations by OID and name, from the seeded PG 18.3 pg_class rows
// (seedPgClassRows): the catalogs, their indexes, their TOAST tables and
// indexes, and information_schema's relations. goopg registers the catalogs
// themselves as virtual tables, but not their indexes or TOAST relations, so
// regclassout / regclassin fall back to these rows for them. M0095-0004n2a.

var (
	systemRelOnce   sync.Once
	systemRelByOID  map[uint32]systemRel
	systemRelByName map[string]uint32 // "schema.name"
)

type systemRel struct{ schema, name string }

// seedNamespaceName maps the namespaces seedPgClassRows uses.
func seedNamespaceName(nsp string) string {
	switch nsp {
	case "11":
		return "pg_catalog"
	case "99":
		return "pg_toast"
	case "13273":
		return "information_schema"
	}
	return ""
}

func loadSystemRels() {
	systemRelOnce.Do(func() {
		systemRelByOID = make(map[uint32]systemRel, len(seedPgClassRows))
		systemRelByName = make(map[string]uint32, len(seedPgClassRows))
		for _, r := range seedPgClassRows {
			if len(r) < 3 {
				continue
			}
			schema := seedNamespaceName(r[2])
			oid, err := strconv.ParseUint(r[0], 10, 32)
			if schema == "" || err != nil {
				continue
			}
			systemRelByOID[uint32(oid)] = systemRel{schema, r[1]}
			systemRelByName[schema+"."+r[1]] = uint32(oid)
		}
	})
}

// SystemRelNameByOID returns the schema and name of a system relation (OID
// below FirstNormalObjectId) from the seeded pg_class rows.
func SystemRelNameByOID(oid uint32) (schema, name string, ok bool) {
	loadSystemRels()
	r, ok := systemRelByOID[oid]
	return r.schema, r.name, ok
}

// SystemRelOIDByName returns the OID of the system relation schema.name from
// the seeded pg_class rows.
func SystemRelOIDByName(schema, name string) (uint32, bool) {
	loadSystemRels()
	oid, ok := systemRelByName[schema+"."+name]
	return oid, ok
}

// SystemToastIndex returns the TOAST relation and TOAST index of the system
// relation relOID from the seeded pg_class rows (reltoastrelid, and the
// index pg_toast.pg_toast_<relOID>_index initdb creates on it). ok is false
// for a system relation without a TOAST table. M0095-0004n2e3.
func SystemToastIndex(relOID uint32) (toastOID, indexOID uint32, ok bool) {
	for _, r := range seedPgClassRows {
		if len(r) <= 13 || r[0] != strconv.FormatUint(uint64(relOID), 10) {
			continue
		}
		t, err := strconv.ParseUint(r[13], 10, 32)
		if err != nil || t == 0 {
			return 0, 0, false
		}
		idx, found := SystemRelOIDByName("pg_toast", "pg_toast_"+r[0]+"_index")
		if !found {
			return 0, 0, false
		}
		return uint32(t), idx, true
	}
	return 0, 0, false
}
