package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// rangeDefinition is the part of DefineRange (typecmds.c) that reads the options of
// CREATE TYPE ... AS RANGE.
func rangeDefinition(ctx *Context, im *catalog.InMemory, s *parser.CreateTypeStmt, ns uint32) (def catalog.RangeType, err error) {
	if s.RangeUnknownOption != "" {
		return def, &ExecError{Code: "42601", Message: fmt.Sprintf("type attribute \"%s\" not recognized", s.RangeUnknownOption)}
	}
	if s.RangeSubtype == "" {
		return def, &ExecError{Code: "42601", Message: `type attribute "subtype" is required`}
	}
	if err := attributeTypeName(ctx, s.RangeSubtype, 0); err != nil {
		return def, err
	}
	t := compositeFieldColumnType(s.RangeSubtype)
	types := functionCatalog(ctx)
	name := t.Name
	if t.IsArray {
		name += "[]"
	}
	sub := types.StoredTypeOID(name)
	if sub == 0 {
		return def, &ExecError{Code: "42704", Message: fmt.Sprintf("type \"%s\" does not exist", typeNameText(splitTypeName(t)))}
	}
	if sub < catalog.FirstUserOID {
		name = types.GoopgTypeName(sub)
	}
	def = catalog.RangeType{Name: s.Name, SubtypeName: name, SubtypeOID: sub, MultirangeName: s.RangeMultirangeName, Align: 'i'}
	if types.TypType(sub) == 'p' {
		return def, &ExecError{Code: "42804", Message: "range subtype cannot be " + types.FormatTypeBE(sub)}
	}
	if def.OpclassOID, err = types.BtreeOpclass(s.RangeOpclassName, sub); err != nil {
		return def, rangeOptionError(err)
	}
	def.CollationOID = types.TypCollation(sub)
	switch {
	case s.RangeCollationName == "":
	case def.CollationOID == 0:
		return def, &ExecError{Code: "42809", Message: "range collation specified but subtype does not support collation"}
	default:
		oid, rerr := im.RangeCollationOID(s.RangeCollationName)
		if rerr != nil {
			return def, &ExecError{Code: rerr.Code, Message: rerr.Message}
		}
		def.CollationOID = oid
	}
	if s.RangeCanonical.Name != "" {
		if t, ok := pgTypeByName(ctx, s.Name, ns); ok && !t.defined {
			return def, unsupported("canonical functions of range types are not supported")
		}
		return def, &ExecError{Code: "42P17", Message: "cannot specify a canonical function without a pre-created shell type",
			Hint: "Create the type as a shell type, then create its canonicalization function, then do a full CREATE TYPE."}
	}
	if diff := s.RangeSubtypeDiff; diff.Name != "" {
		var signature string // also if the schema does not exist (missing_ok)
		if def.SubtypeDiffOID, signature, _ = types.LookupFuncOIDs(diff, []uint32{sub, sub}); def.SubtypeDiffOID == 0 {
			return def, &ExecError{Code: "42883", Message: fmt.Sprintf("function %s does not exist", signature)}
		}
		f := types.Proc(def.SubtypeDiffOID)
		text := diff.Name
		if diff.Schema != "" {
			text = diff.Schema + "." + text
		}
		text = types.FunctionSignature(f.OID, text)
		if f.RetType != catalog.OIDFloat8 {
			return def, &ExecError{Code: "42P17", Message: "range subtype diff function " + text + " must return type double precision"}
		}
		if f.Volatile != 'i' {
			return def, &ExecError{Code: "42P17", Message: "range subtype diff function " + text + " must be immutable"}
		}
	}
	if typeAlign(ctx, types.GoopgTypeName(types.GetBaseType(sub))) == "d" {
		def.Align = 'd'
	}
	return def, nil
}

func rangeOptionError(err error) error {
	if e, ok := err.(*parsefunc.Error); ok {
		return &ExecError{Code: e.Code, Message: e.Message, Hint: e.Hint}
	}
	return err
}

// typeAlign is the typalign of the type that a name means.
func typeAlign(ctx *Context, name string) string {
	t := splitTypeName(compositeFieldColumnType(name))
	if t.Schema != "" {
		t.Name = t.Schema + "." + t.Name
	}
	for i, c := range pgAttributeColumnsPG18() {
		if c.Name == "attalign" {
			row := buildUserPGAttributeRow(ctx.Catalog, &catalog.Table{DBOid: ctx.CurrentDatabaseOid}, catalog.Column{Type: catalog.Type{Name: t.Name, IsArray: t.IsArray}})
			return row[i].StringValue()
		}
	}
	return ""
}
