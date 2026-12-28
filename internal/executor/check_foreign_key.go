package executor

import (
	"fmt"
	"slices"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// checkForeignKey has the checks of ATAddForeignKeyConstraint for the constraint fk, not
// yet added, of tbl on the table that ref names.
func (o *ddlOp) checkForeignKey(tbl *catalog.Table, ref parser.ObjectName, fk catalog.ForeignKey) error {
	dbOid := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	pk, ok := lookupTableOnSearchPath(o.ctx, ref, dbOid)
	if !ok {
		if ref.Schema != "" && !o.isOwnTempSchema(ref.Schema) && !o.ctx.Catalog.SchemaExists(ref.Schema, dbOid) {
			return &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", ref.Schema)}
		}
		return &ExecError{Code: "42P01", Message: fmt.Sprintf("relation \"%s\" does not exist", ref.String())}
	}
	if kind := catalog.TableRelkind(pk); kind != "r" && kind != "p" {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("referenced relation \"%s\" is not a table", pk.Name)}
	}
	if err := checkForeignReferenced(o.ctx, ref); err != nil {
		return err
	}
	if catalog.IsSystemRelation(pk.OID) {
		return &ExecError{Code: "42501", Message: fmt.Sprintf("permission denied: \"%s\" is a system catalog", pk.Name)}
	}
	if err := checkReferencedPersistence(tbl.Temp, tbl.Unlogged, pk); err != nil {
		return err
	}
	cols, err := foreignKeyColumns(tbl, fk.Columns)
	if err != nil {
		return err
	}
	if _, err := foreignKeyColumns(tbl, fk.OnDeleteSetCols); err != nil {
		return err
	}
	for _, c := range fk.OnDeleteSetCols {
		if !slices.Contains(fk.Columns, c) {
			return &ExecError{Code: "42P10", Message: fmt.Sprintf("column \"%s\" referenced in ON DELETE SET action must be part of foreign key", c)}
		}
	}
	pkNames := fk.RefColumns
	if len(pkNames) == 0 {
		if pkNames, err = o.referencedPrimaryKey(pk, dbOid); err != nil {
			return err
		}
	}
	pkCols, err := foreignKeyColumns(pk, pkNames)
	if err != nil {
		return err
	}
	if len(fk.RefColumns) > 0 {
		if err := o.checkReferencedColumns(pk, pkNames, dbOid); err != nil {
			return err
		}
	}
	if err := checkFkeyPermissions(o.ctx, fk); err != nil {
		return err
	}
	for _, c := range cols {
		if err := checkGeneratedForeignKey(c, fk); err != nil {
			return err
		}
	}
	if len(cols) != len(pkCols) {
		return &ExecError{Code: "42830", Message: "number of referencing and referenced columns for foreign key disagree"}
	}
	c := functionCatalog(o.ctx)
	for i := range cols {
		pkType, fkType := c.TypeOID(pkCols[i].Type), c.TypeOID(cols[i].Type)
		if pkType != 0 && fkType != 0 && !comparableKeys(c, pkType, fkType) {
			return &ExecError{Code: "42804", Message: fmt.Sprintf("foreign key constraint \"%s\" cannot be implemented", fk.Name),
				Detail: fmt.Sprintf("Key columns \"%s\" of the referencing table and \"%s\" of the referenced table are of incompatible types: %s and %s.",
					cols[i].Name, pkCols[i].Name, c.FormatTypeBE(fkType), c.FormatTypeBE(pkType))}
		}
	}
	return nil
}

// foreignKeyColumns is transformColumnNameList.
func foreignKeyColumns(tbl *catalog.Table, names []string) ([]*catalog.Column, error) {
	out := make([]*catalog.Column, 0, len(names))
	for _, name := range names {
		i := slices.IndexFunc(tbl.Columns, func(c catalog.Column) bool { return c.Name == name && !c.Dropped })
		switch {
		case i >= 0:
			out = append(out, &tbl.Columns[i])
		case isSystemColumn(name):
			return nil, &ExecError{Code: "0A000", Message: "system columns cannot be used in foreign keys"}
		default:
			return nil, &ExecError{Code: "42703", Message: fmt.Sprintf("column \"%s\" referenced in foreign key constraint does not exist", name)}
		}
	}
	if len(names) > maxIndexKeys {
		return nil, &ExecError{Code: "54011", Message: fmt.Sprintf("cannot have more than %d keys in a foreign key", maxIndexKeys)}
	}
	return out, nil
}

// maxIndexKeys is INDEX_MAX_KEYS.
const maxIndexKeys = 32

// referencedPrimaryKey is transformFkeyGetPrimaryKey.
func (o *ddlOp) referencedPrimaryKey(pk *catalog.Table, dbOid uint32) ([]string, error) {
	for _, idx := range o.ctx.Catalog.IndexesOnTable(pk, dbOid) {
		if !idx.Primary || idx.Invalid {
			continue
		}
		if idx.Deferrable {
			return nil, &ExecError{Code: "55000", Message: fmt.Sprintf("cannot use a deferrable primary key for referenced table \"%s\"", pk.Name)}
		}
		return idx.Columns, nil
	}
	return nil, &ExecError{Code: "42704", Message: fmt.Sprintf("there is no primary key for referenced table \"%s\"", pk.Name)}
}

// checkReferencedColumns is transformFkeyCheckAttrs.
func (o *ddlOp) checkReferencedColumns(pk *catalog.Table, names []string, dbOid uint32) error {
	for i, name := range names {
		if slices.Contains(names[:i], name) {
			return &ExecError{Code: "42830", Message: "foreign key referenced-columns list must not contain duplicates"}
		}
	}
	deferrable := false
	for _, idx := range o.ctx.Catalog.IndexesOnTable(pk, dbOid) {
		if !idx.Unique || idx.Invalid || idx.HasPredicate || len(idx.Columns) != len(names) ||
			slices.ContainsFunc(idx.ColExprs, func(e *parser.Expr) bool { return e != nil }) ||
			slices.ContainsFunc(names, func(n string) bool { return !slices.Contains(idx.Columns, n) }) {
			continue
		}
		if !idx.Deferrable {
			return nil
		}
		deferrable = true
	}
	if deferrable {
		return &ExecError{Code: "55000", Message: fmt.Sprintf("cannot use a deferrable unique constraint for referenced table \"%s\"", pk.Name)}
	}
	return &ExecError{Code: "42830", Message: fmt.Sprintf("there is no unique constraint matching given keys for referenced table \"%s\"", pk.Name)}
}

func checkGeneratedForeignKey(c *catalog.Column, fk catalog.ForeignKey) error {
	if c.GeneratedExpr == "" {
		return nil
	}
	action := ""
	switch {
	case fk.OnUpdate == parser.FKActionSetNull || fk.OnUpdate == parser.FKActionSetDefault || fk.OnUpdate == parser.FKActionCascade:
		action = "ON UPDATE"
	case fk.OnDelete == parser.FKActionSetNull || fk.OnDelete == parser.FKActionSetDefault:
		action = "ON DELETE"
	case c.GeneratedVirtual:
		return &ExecError{Code: "0A000", Message: "foreign key constraints on virtual generated columns are not supported"}
	default:
		return nil
	}
	return &ExecError{Code: "42601", Message: "invalid " + action + " action for foreign key constraint containing generated column"}
}

// keyFamilies are the types that the default btree operator families compare with each
// other.
var keyFamilies = [][]uint32{
	{parsefunc.Int2OID, parsefunc.Int4OID, parsefunc.Int8OID},
	{catalog.OIDFloat4, catalog.OIDFloat8},
	{catalog.OIDDate, catalog.OIDTimestamp, catalog.OIDTimestampTZ},
	{catalog.OIDText, catalog.OIDName},
}

// comparableKeys looks for the operators of a foreign key: the referenced column has the
// default operator class of its type.
func comparableKeys(c *parsefunc.Catalog, pk, fk uint32) bool {
	input, base := c.GetBaseType(pk), c.GetBaseType(fk)
	switch t := c.Type(input); {
	case input == catalog.OIDVarChar:
		input = catalog.OIDText
	case input == catalog.OIDCidr:
		input = catalog.OIDInet
	case t == nil:
		return true
	case t.TypType == 'e':
		input = parsefunc.AnyEnumOID
	case t.TypType == 'r':
		input = parsefunc.AnyRangeOID
	case t.TypType == 'm':
		input = parsefunc.AnyMultirangeOID
	case t.TypType == 'c':
		input = parsefunc.RecordOID
	case c.GetElementType(input) != 0 && t.Name[0] == '_':
		input = parsefunc.AnyArrayOID
	}
	if input == base {
		return true
	}
	for _, f := range keyFamilies {
		if slices.Contains(f, input) && slices.Contains(f, base) {
			return true
		}
	}
	return c.CanCoerceType([]uint32{pk, fk}, []uint32{input, input}, parsefunc.CoerceImplicit)
}
