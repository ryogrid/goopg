package executor

import (
	"fmt"
	"strconv"

	"github.com/goopg/goopg/internal/catalog"
)

// pg_class OIDs of the catalogs pg_describe_object knows (the *RelationId
// macros of the catalog headers).
const (
	describeClassRelation  = 1259 // pg_class
	describeClassAuthID    = 1260 // pg_authid
	describeClassNamespace = 2615 // pg_namespace
	describeClassDatabase  = 1262 // pg_database
	describeClassPolicy    = 3256 // pg_policy
)

// describeObject is objectaddress.c getObjectDescription for the object
// classes goopg can name: relations (with getRelationDescription's kind word,
// and "column … of …" for a column), roles, policies, schemas, databases,
// extensions and what can belong to one.
// ok is false for any other class and for a missing object — pg_describe_object
// then returns NULL, as PG does for an object that does not exist (missing_ok).
// M0095-0004m3a.
func describeObject(ctx *Context, classID, objID uint32, objSubID int32) (string, bool) {
	if ctx == nil || ctx.Catalog == nil {
		return "", false
	}
	im, ok := ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return "", false
	}
	switch classID {
	case describeClassRelation:
		rel, ok := describeRelation(ctx, im, objID)
		if !ok {
			return "", false
		}
		if objSubID != 0 {
			if ct, found := im.LookupCompositeTypeByRelOID(objID); found {
				if int(objSubID) > len(ct.Fields) {
					return "", false
				}
				return fmt.Sprintf("column %s of %s", ct.Fields[objSubID-1].Name, rel), true
			}
			t, found := im.LookupTableByOID(objID, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
			if !found {
				return "", false
			}
			for _, c := range t.Columns {
				if int32(c.Ordinal)+1 == objSubID {
					return fmt.Sprintf("column %s of %s", c.Name, rel), true
				}
			}
			return "", false
		}
		return rel, true
	case describeClassAuthID:
		name := im.RoleNameForOID(objID)
		if name == "" {
			return "", false
		}
		return "role " + name, true
	case describeClassPolicy:
		for _, t := range im.AllTables(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			for _, p := range t.Policies {
				if p.OID == objID {
					rel, ok := describeRelation(ctx, im, t.OID)
					if !ok {
						return "", false
					}
					return fmt.Sprintf("policy %s on %s", p.Name, rel), true
				}
			}
		}
		return "", false
	case describeClassNamespace:
		name := im.SchemaNameForOID(objID)
		if name == "" {
			return "", false
		}
		return "schema " + name, true
	case describeClassDatabase:
		name, ok := im.DatabaseNameByDisplayOID(objID)
		if !ok {
			return "", false
		}
		return "database " + name, true
	case pgProcRelOID:
		schema, name, args, ok := catalog.RegprocedureNameParts(objID, routineRegistry(ctx))
		if _, isAgg := im.LookupUserAggregateByOID(objID); isAgg {
			return "function " + RegOutSession(ctx, "regprocedure", objID), true
		}
		if !ok {
			break
		}
		visible := func(schema string) bool { return RegObjectSchemaVisible(ctx, schema) }
		return "function " + regOutQualified(schema, name, !visible(schema)) + "(" + regprocedureArglist(args, visible) + ")", true
	case pgTypeRelOID:
		if objID == 0 {
			break
		}
		name := RegtypeName(ctx.Catalog, objID, func(schema string) bool { return !RegObjectSchemaVisible(ctx, schema) })
		return "type " + name, name != strconv.FormatUint(uint64(objID), 10)
	case pgCastRelOID:
		for _, c := range im.ListCasts(catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)) {
			if c.OID == objID && c.SourceOID != 0 && c.TargetOID != 0 {
				return "cast from " + RegOutSession(ctx, "regtype", c.SourceOID) + " to " + RegOutSession(ctx, "regtype", c.TargetOID), true
			}
		}
		return "", false
	case pgExtensionRelOID:
		e, ok := im.ExtensionByOID(objID, ctx.CurrentDatabase)
		return "extension " + e.Name, ok
	}
	d := &foreignDDL{ctx: ctx, im: im, dbOid: catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)}
	if m := d.memberByAddress(catalog.ObjectAddress{Class: classID, OID: objID}); m != nil {
		return m.desc, true
	}
	return "", false
}

// describeRelation is objectaddress.c getRelationDescription: the relkind's
// word and the relation's name, schema-qualified when the schema is not on the
// search_path (the regclass rendering).
func describeRelation(ctx *Context, im *catalog.InMemory, oid uint32) (string, bool) {
	dbOid := catalog.NamespaceDBOid(ctx.CurrentDatabaseOid)
	if t, ok := im.LookupTableByOID(oid, dbOid); ok {
		kind := "table"
		switch {
		case t.IsSequence:
			kind = "sequence"
		case t.IsMatView:
			kind = "materialized view"
		case t.View != nil:
			kind = "view"
		case t.ForeignServerName != "":
			kind = "foreign table"
		}
		return kind + " " + regclassOIDToName(ctx, dbOid, oid), true
	}
	if ct, ok := im.LookupCompositeTypeByRelOID(oid); ok {
		return "composite type " + RegOutSession(ctx, "regtype", ct.OID), true
	}
	if _, ok := im.LookupIndexByOID(oid, dbOid); ok {
		return "index " + regclassOIDToName(ctx, dbOid, oid), true
	}
	return "", false
}
