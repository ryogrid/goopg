package executor

import (
	"cmp"
	"fmt"

	"github.com/goopg/goopg/internal/parser"
)

// execAlterOpClass is ALTER OPERATOR CLASS and FAMILY ... RENAME TO, OWNER TO
// and SET SCHEMA (AlterObjectRename_internal and its relatives).
func (o *ddlOp) execAlterOpClass(s *parser.AlterOpClassStmt) error {
	d, err := o.foreignDDL()
	if err != nil {
		return err
	}
	m, err := o.namedMember(d, s.Kind, s.Name, s.ArgTypes, s.Method)
	if err != nil {
		return err
	}
	owner := uint32(0)
	if s.NewOwner != "" {
		if owner, err = o.resolveNewOwnerOID(s.NewOwner, s.Pos()); err != nil {
			return err
		}
	}
	if s.NewSchema != "" && d.im.SchemaOID(s.NewSchema, d.dbOid) == 0 {
		return &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", s.NewSchema)}
	}
	if s.Kind == "operator" {
		return o.alterOperator(d, m, s.NewSchema, owner)
	}
	if s.NewName == m.name || s.NewSchema == m.schema {
		if s.NewSchema != "" { // nothing to do
			return nil
		}
		return o.opClassExists(s, m)
	}
	var write func() error
	if s.Kind == "operator family" {
		f := d.im.AlterUserOperatorFamily(d.im.LookupUserOperatorFamilyByOID(m.addr.OID), s.NewName, s.NewSchema, owner)
		if f == nil {
			return o.opClassExists(s, m)
		}
		write = func() error { return writeOpFamilyCatalogRow(o.ctx, f) }
	} else {
		for _, c := range d.im.ListUserOperatorClasses() {
			if c.OID != m.addr.OID {
				continue
			}
			n := d.im.AlterUserOperatorClass(c, s.NewName, s.NewSchema, owner)
			if n == nil {
				return o.opClassExists(s, m)
			}
			write = func() error { return writeOpClassCatalogRow(o.ctx, n) }
		}
	}
	deleteOpclassFamilyRowByOID(o.ctx, m.addr.Class, m.addr.OID)
	return write()
}

// alterOperator changes the schema or the owner of an operator.
func (o *ddlOp) alterOperator(d *foreignDDL, m *memberObject, schema string, owner uint32) error {
	op := d.im.AlterUserOperator(d.im.LookupUserOperatorByOID(m.addr.OID), schema, owner)
	if op == nil {
		old := d.im.LookupUserOperatorByOID(m.addr.OID)
		left, right := old.OperandOIDs()
		return &ExecError{Code: "23505", Message: "duplicate key value violates unique constraint \"pg_operator_oprname_l_r_n_index\"",
			Detail: fmt.Sprintf("Key (oprname, oprleft, oprright, oprnamespace)=(%s, %d, %d, %d) already exists.", m.name, left, right, d.im.SchemaOID(schema, d.dbOid))}
	}
	return upsertOperatorCatalogRow(o.ctx, op)
}

func (o *ddlOp) opClassExists(s *parser.AlterOpClassStmt, m *memberObject) error {
	return &ExecError{Code: "42710", Message: fmt.Sprintf("%s \"%s\" for access method \"%s\" already exists in schema \"%s\"",
		s.Kind, cmp.Or(s.NewName, m.name), s.Method, cmp.Or(s.NewSchema, m.schema))}
}
