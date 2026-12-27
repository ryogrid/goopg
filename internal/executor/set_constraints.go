package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// constraintKey is a constraint of a table. Names are unique in a table only.
type constraintKey struct {
	table uint32
	name  string
}

// findDeferrable is the first half of AfterTriggerSetState: the deferrable
// constraints that the statement names, and those of partitions made from them.
// All constraints of the name count in the first schema of the search path that
// has one.
func findDeferrable(ctx *Context, s *parser.SetConstraintsStmt) (map[constraintKey]bool, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, nil
	}
	db := ctxSeqDBOid(ctx)
	tables, indexes := im.UserTableHandles(db), im.AllIndexes(db)
	out := map[constraintKey]bool{}
	for _, n := range s.Names {
		path := fetchSearchPath(ctx, true)
		if n.Schema != "" {
			schema := n.Schema
			if schema == "pg_temp" {
				schema = ownTempSchema(ctx)
			}
			if !im.SchemaExists(schema, db) {
				return nil, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema %q does not exist", n.Schema)}
			}
			if err := checkSchemaUsage(ctx, schema, 0); err != nil {
				return nil, err
			}
			path = []string{schema}
		}
		found := false
		for _, schema := range path {
			add := func(t *catalog.Table, deferrable bool) bool {
				found = true
				if deferrable {
					out[constraintKey{t.OID, n.Name}] = true
				}
				return deferrable || !s.Deferred
			}
			ok := true
			for _, t := range tables {
				if !inSchema(t, schema) {
					continue
				}
				if t.HasPlainConstraint(n.Name) {
					i := slices.IndexFunc(t.ForeignKeys, func(fk catalog.ForeignKey) bool { return fk.Name == n.Name })
					ok = add(t, i >= 0 && t.ForeignKeys[i].Deferrable) && ok
					if i >= 0 && t.ForeignKeys[i].Deferrable {
						addPartitionKeys(im, out, t, &t.ForeignKeys[i], db)
					}
				}
				for i := range t.Triggers {
					if tr := &t.Triggers[i]; tr.IsConstraint && tr.Name == n.Name {
						ok = add(t, tr.Deferrable) && ok
					}
				}
			}
			for _, idx := range indexes {
				if idx.Name != n.Name || idx.Table == nil || !inSchema(idx.Table, schema) ||
					!(idx.Primary || idx.IsConstraint || idx.IsExclusion) {
					continue
				}
				ok = add(idx.Table, idx.Deferrable) && ok
				if idx.Deferrable {
					addPartitionIndexes(out, indexes, idx.OID)
				}
			}
			for _, d := range im.AllDomains() {
				if d.HasConstraint(n.Name) && im.SchemaNameForOID(d.EffectiveTypeNamespace()) == schema {
					found, ok = true, ok && !s.Deferred
				}
			}
			if !ok {
				return nil, &ExecError{Code: "42809", Message: fmt.Sprintf("constraint %q is not deferrable", n.Name)}
			}
			if found {
				break
			}
		}
		if !found {
			return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("constraint %q does not exist", n.Name)}
		}
	}
	return out, nil
}

func inSchema(t *catalog.Table, schema string) bool {
	return t.Schema == schema || t.Schema == "" && schema == "public"
}

// addPartitionKeys adds of, a foreign key of t, for the partitions of t: a check
// of a row written to a partition is made for the partition and the key of t
// (parentForeignKeys), or for a copy that an attached partition has.
func addPartitionKeys(im *catalog.InMemory, out map[constraintKey]bool, t *catalog.Table, of *catalog.ForeignKey, db uint32) {
	for _, child := range im.PartitionChildren(t.OID, db) {
		out[constraintKey{child.OID, of.Name}] = true
		for i := range child.ForeignKeys {
			fk := &child.ForeignKeys[i]
			if fk.RefOID == of.RefOID && fk.RefTable == of.RefTable && slices.Equal(fk.Columns, of.Columns) {
				out[constraintKey{child.OID, fk.Name}] = true
			}
		}
		addPartitionKeys(im, out, child, of, db)
	}
}

func addPartitionIndexes(out map[constraintKey]bool, indexes []*catalog.Index, parent uint32) {
	for _, idx := range indexes {
		if idx.PartitionParentOID == parent && idx.Table != nil {
			out[constraintKey{idx.Table.OID, idx.Name}] = true
			addPartitionIndexes(out, indexes, idx.OID)
		}
	}
}
