package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// qualifyNames puts the schema into the names of collations, conversions,
// statistics objects and text search objects that a statement changes. Their
// registries do not know the search path and take a name without a schema for one in
// public, while the owner check looked in all schemas: it could allow the change
// of one object for the sake of another. Now both see the same schema.
//
// It returns a nil statement if nothing is left to do.
func (o *ddlOp) qualifyNames(stmt parser.Stmt) (parser.Stmt, error) {
	one := func(kind string, name parser.ObjectName, ifExists bool) (parser.ObjectName, bool, error) {
		qualified, found := o.qualifyName(kind, name)
		if found {
			return qualified, true, nil
		}
		if kind == "statistics" {
			kind = "statistics object"
		}
		msg := fmt.Sprintf("%s \"%s\" does not exist", kind, name.Name)
		if ifExists {
			o.ctx.AddNotice(msg + ", skipping")
			return name, false, nil
		}
		if kind == "collation" {
			return name, false, noSuchCollation(name)
		}
		return name, false, &ExecError{Code: "42704", Message: msg}
	}
	var ok bool
	var err error
	switch s := stmt.(type) {
	case *parser.AlterCollationStmt:
		c := *s
		c.Name, ok, err = one("collation", s.Name, s.IfExists)
		stmt = &c
	case *parser.AlterConversionStmt:
		c := *s
		c.Name, ok, err = one("conversion", s.Name, s.IfExists)
		stmt = &c
	case *parser.AlterStatisticsStmt:
		c := *s
		c.Name, ok, err = one("statistics", s.Name, s.IfExists)
		stmt = &c
	case *parser.AlterTSDictStmt:
		c := *s
		c.DictName, ok, err = one("text search dictionary", s.DictName, false)
		stmt = &c
	case *parser.AlterTSConfigStmt:
		c := *s
		c.ConfigName, ok, err = one("text search configuration", s.ConfigName, false)
		stmt = &c
	case *parser.CommentOnStmt:
		c := *s
		c.ObjName, ok, err = one(s.ObjKind, s.ObjName, false)
		stmt = &c
	case *parser.DropCompatStmt:
		c := *s
		c.Names = nil
		for _, n := range s.Names {
			q, found, err := one(strings.ToLower(s.ObjType), n, s.IfExists)
			if err != nil {
				return nil, err
			}
			if found {
				c.Names = append(c.Names, q)
			}
		}
		stmt, ok = &c, len(c.Names) > 0 || len(s.Names) == 0
	default:
		return stmt, nil
	}
	if err != nil || !ok {
		return nil, err
	}
	return stmt, nil
}

// qualifyName reports false for an object that is not on the search path. A name
// that public could have, but has not, is left to the statement, which reports it.
func (o *ddlOp) qualifyName(kind string, name parser.ObjectName) (parser.ObjectName, bool) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || name.Schema != "" {
		return name, true
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	var exists func(schema string) bool
	switch kind {
	case "collation":
		exists = func(schema string) bool { return im.FindCollation(name.Name, schema, db) != nil }
	case "conversion":
		exists = func(schema string) bool { return im.FindConversion(name.Name, schema, db) != nil }
	case "statistics":
		exists = func(schema string) bool { _, ok := im.LookupStatistics(schema+"."+name.Name, db); return ok }
	case "text search dictionary":
		exists = func(schema string) bool { return im.FindTSDict(name.Name, schema, db) != nil }
	case "text search configuration":
		exists = func(schema string) bool { return im.FindTSConfig(name.Name, schema, db) != nil }
	default:
		return name, true
	}
	path := searchPathSchemas(o.ctx)
	if kind == tsDictKind || kind == tsConfigKind {
		path = textSearchPath(o.ctx)
	}
	if i := slices.IndexFunc(path, exists); i >= 0 {
		name.Schema = path[i]
		if o.addedSchema == nil {
			o.addedSchema = map[string]bool{}
		}
		o.addedSchema[name.String()] = true
		return name, true
	}
	return name, slices.Contains(path, "public")
}
