package executor

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Shell and base types: DefineType (typecmds.c) and TypeShellMake (pg_type.c).
// goopg does not call the type's functions and stores a value as its text; the
// definition is kept for the catalogs.

const (
	shellInOID                      = 2398
	shellOutOID                     = 2399
	rawArraySubscriptHandler        = 6180
	arraySubscriptHandler           = 6179
	pgTypeColLen                    = 4
	pgTypeColByVal                  = 5
	pgTypeColAlign                  = 22
	pgTypeColStorage                = 23
	oidInternal              uint32 = 2281
	oidCString               uint32 = 2275
	oidCStringArray          uint32 = 1263
)

// makeShellType is TypeShellMake.
func (o *ddlOp) makeShellType(name parser.ObjectName) error {
	ns, err := o.typeCreationNamespace(name)
	if err != nil {
		return err
	}
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return nil
	}
	ct := im.RegisterBaseTypeIn(name.Name, ns, o.ctx.CurrentDatabaseOid)
	ct.Owner, ct.Base = o.currentDDLOwnerOID(), &catalog.BaseType{}
	ct.RelOID, ct.ArrayOID = 0, 0
	return writeBaseTypeRows(o.ctx, ct, "", "")
}

func (o *ddlOp) typeCreationNamespace(name parser.ObjectName) (uint32, error) {
	schema := name.Schema
	if schema == "" {
		schema = currentWritableSchema(o.ctx)
	}
	ns := o.ctx.Catalog.SchemaOID(cmpSchema(schema), catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid))
	if ns == 0 {
		return 0, &ExecError{Code: "3F000", Message: fmt.Sprintf("schema \"%s\" does not exist", schema)}
	}
	return ns, nil
}

// typeTaken says whether a type of that name exists, and gives the shell.
func (o *ddlOp) typeTaken(im *catalog.InMemory, name string) (shell *catalog.CompositeType, taken bool) {
	im = im.ByBareTypeName()
	if ct := im.LookupCompositeType(name, o.ctx.CurrentDatabaseOid); ct != nil {
		if ct.Base != nil && !ct.Base.Defined {
			return ct, true
		}
		return nil, true
	}
	db := o.ctx.CurrentDatabaseOid
	_, enum := im.LookupEnum(name, db)
	_, rng := im.LookupRangeType(name, db)
	_, dom := im.LookupDomain(name, db)
	return nil, enum || rng || dom
}

// execCreateBaseType is DefineType: CREATE TYPE name and CREATE TYPE name (...).
func (o *ddlOp) execCreateBaseType(im *catalog.InMemory, s *parser.CreateTypeStmt) error {
	if o.ctx.NonSuperuserRole != "" {
		return insufficientPrivilege("", "must be superuser to create a base type")
	}
	shell, taken := o.typeTaken(im, s.Name)
	if taken && (shell == nil || !s.HasOptions) {
		return &ExecError{Code: "42710", Pos: s.Pos(), Message: fmt.Sprintf("type %q already exists", s.Name)}
	}
	if ns := o.ctx.Catalog.SchemaOID(cmp.Or(s.Schema, "public"), catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)); !taken && ns != 0 {
		if err := takeTypeName(o.ctx, s.Name, ns); err != nil {
			return err
		}
	}
	if !s.HasOptions {
		return o.makeShellType(parser.ObjectName{Schema: s.Schema, Name: s.Name})
	}
	if shell == nil {
		return &ExecError{Code: "42710", Pos: s.Pos(), Message: fmt.Sprintf("type %q does not exist", s.Name),
			Hint: "Create the type as a shell type, then create its I/O functions, then do a full CREATE TYPE."}
	}
	base, err := o.baseTypeFromOptions(im, shell, s.Options)
	if err != nil {
		return err
	}
	prevBase := shell.Name
	o.deleteTypeRows(shell)
	catalog.Track(im, shell)
	array, owner := shell.ArrayOID, o.currentDDLOwnerOID()
	if array == 0 {
		array = im.AllocOID()
	}
	im.Assign(func() { shell.ArrayOID, shell.Owner, shell.Base = array, owner, base })
	if err := applyTypeDefaultACL(o.ctx, shell.OID, shell.Owner, shell.NamespaceOID); err != nil {
		return err
	}
	return writeBaseTypeRows(o.ctx, shell, prevBase, "")
}

func (o *ddlOp) baseTypeFromOptions(im *catalog.InMemory, shell *catalog.CompositeType, options []parser.TypeOption) (*catalog.BaseType, error) {
	opt := map[string]*parser.TypeOption{}
	for i := range options {
		p := &options[i]
		name := p.Name
		switch name {
		case "analyse":
			name = "analyze"
		case "like", "internallength", "input", "output", "receive", "send", "typmod_in", "typmod_out", "analyze",
			"subscript", "category", "preferred", "delimiter", "element", "default", "passedbyvalue", "alignment",
			"storage", "collatable":
		default:
			o.ctx.AddWarningFields("42601", fmt.Sprintf("type attribute \"%s\" not recognized", name), "", "", "")
			continue
		}
		if opt[name] != nil {
			return nil, &ExecError{Code: "42601", Pos: p.Pos, Message: "conflicting or redundant options"}
		}
		if p.Kind == 0 && name != "passedbyvalue" && name != "preferred" && name != "collatable" {
			return nil, &ExecError{Code: "42601", Message: fmt.Sprintf("%s requires a parameter", p.Name)}
		}
		opt[name] = p
	}

	b := &catalog.BaseType{Defined: true, Len: -1, Align: 'i', Storage: 'p', Category: 'U', Delim: ','}
	if p := opt["like"]; p != nil {
		row, err := o.typeRowByName(p)
		if err != nil {
			return nil, err
		}
		b.Len, b.ByVal = int16(row[pgTypeColLen].Int), row[pgTypeColByVal].BoolValue()
		b.Align, b.Storage = row[pgTypeColAlign].StringValue()[0], row[pgTypeColStorage].StringValue()[0]
	}
	if p := opt["internallength"]; p != nil {
		switch {
		case p.Kind == 'i':
			n, _ := strconv.ParseInt(p.Value, 10, 64)
			b.Len = int16(n)
		case p.Kind == 'f':
			return nil, &ExecError{Code: "42601", Message: "internallength requires an integer value"}
		case strings.EqualFold(p.Value, "variable"):
			b.Len = -1
		default:
			return nil, &ExecError{Code: "42601", Message: fmt.Sprintf("invalid argument for internallength: \"%s\"", p.Value)}
		}
	}
	if p := opt["category"]; p != nil {
		if p.Value == "" || p.Value[0] < 32 || p.Value[0] > 126 {
			return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("invalid type category \"%s\": must be simple ASCII", p.Value)}
		}
		b.Category = p.Value[0]
	}
	var err error
	if b.Preferred, err = typeOptionBool(opt["preferred"]); err != nil {
		return nil, err
	}
	if p := opt["delimiter"]; p != nil && p.Value != "" {
		b.Delim = p.Value[0]
	}
	elemLen := int64(0)
	if p := opt["element"]; p != nil {
		row, err := o.typeRowByName(p)
		if err != nil {
			return nil, err
		}
		b.Elem, elemLen = uint32(row[0].Int), row[pgTypeColLen].Int
	}
	if p := opt["default"]; p != nil {
		b.HasDefault, b.Default = true, p.Value
	}
	if p := opt["passedbyvalue"]; p != nil {
		if b.ByVal, err = typeOptionBool(p); err != nil {
			return nil, err
		}
	}
	if p := opt["alignment"]; p != nil {
		switch strings.ToLower(p.Value) {
		case "double", "double precision", "float8":
			b.Align = 'd'
		case "int4", "integer", "int":
			b.Align = 'i'
		case "int2", "smallint":
			b.Align = 's'
		case "char", "character", "bpchar":
			b.Align = 'c'
		default:
			return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("alignment \"%s\" not recognized", p.Value)}
		}
	}
	if p := opt["storage"]; p != nil {
		switch strings.ToLower(p.Value) {
		case "plain":
			b.Storage = 'p'
		case "external":
			b.Storage = 'e'
		case "extended":
			b.Storage = 'x'
		case "main":
			b.Storage = 'm'
		default:
			return nil, &ExecError{Code: "22023", Message: fmt.Sprintf("storage \"%s\" not recognized", p.Value)}
		}
	}
	if collatable, err := typeOptionBool(opt["collatable"]); err != nil {
		return nil, err
	} else if collatable {
		b.Collation = defaultCollationOID
	}
	switch {
	case opt["input"] == nil:
		return nil, &ExecError{Code: "42P17", Message: "type input function must be specified"}
	case opt["output"] == nil:
		return nil, &ExecError{Code: "42P17", Message: "type output function must be specified"}
	case opt["typmod_in"] == nil && opt["typmod_out"] != nil:
		return nil, &ExecError{Code: "42P17", Message: "type modifier output function is useless without a type modifier input function"}
	}
	// TypeCreate's checks.
	if err := checkBaseTypeStorage(b); err != nil {
		return nil, err
	}
	for _, name := range []string{"input", "output", "receive", "send", "typmod_in", "typmod_out", "analyze", "subscript"} {
		p := opt[name]
		if p == nil {
			continue
		}
		if err := o.setTypeFunction(shell, b, name, parser.ObjectName{Schema: p.Schema, Name: p.Value}); err != nil {
			return nil, err
		}
	}
	if b.Subscript == 0 && b.Elem != 0 {
		if b.Len <= 0 || b.ByVal || elemLen <= 0 {
			return nil, &ExecError{Code: "22023", Message: "element type cannot be specified without a subscripting function"}
		}
		b.Subscript = rawArraySubscriptHandler
	}
	return b, nil
}

// checkBaseTypeStorage are the checks of TypeCreate (pg_type.c).
func checkBaseTypeStorage(b *catalog.BaseType) error {
	invalid := func(format string, args ...any) error {
		return &ExecError{Code: "42P17", Message: fmt.Sprintf(format, args...)}
	}
	if b.Len <= 0 && b.Len != -1 && b.Len != -2 {
		return invalid("invalid type internal size %d", b.Len)
	}
	if b.ByVal {
		want, ok := map[int16]byte{1: 'c', 2: 's', 4: 'i', 8: 'd'}[b.Len]
		if !ok {
			return invalid("internal size %d is invalid for passed-by-value type", b.Len)
		}
		if b.Align != want {
			return invalid("alignment \"%c\" is invalid for passed-by-value type of size %d", b.Align, b.Len)
		}
	} else if b.Len == -1 && b.Align != 'i' && b.Align != 'd' || b.Len == -2 && b.Align != 'c' {
		return invalid("alignment \"%c\" is invalid for variable-length type", b.Align)
	}
	if b.Storage != 'p' && b.Len != -1 {
		return invalid("fixed-size types must have storage PLAIN")
	}
	return nil
}

// typeOptionBool is defGetBoolean.
func typeOptionBool(p *parser.TypeOption) (bool, error) {
	if p == nil {
		return false, nil
	}
	if p.Kind == 0 {
		return true, nil
	}
	switch strings.ToLower(p.Value) {
	case "true", "on", "1":
		return true, nil
	case "false", "off", "0":
		return false, nil
	}
	return false, &ExecError{Code: "42601", Message: fmt.Sprintf("%s requires a Boolean value", p.Name)}
}

// typeRowByName is typenameType: the pg_type row of the type an option names.
func (o *ddlOp) typeRowByName(p *parser.TypeOption) (Row, error) {
	name := p.Value
	if p.Schema != "" {
		name = p.Schema + "." + name
	}
	if oid := regTypeOIDOf(o.ctx, name); oid != 0 {
		if row := pgTypeRowByOID(o.ctx, oid); row != nil {
			return row, nil
		}
	}
	return nil, &ExecError{Code: "42704", Pos: p.Pos, Message: fmt.Sprintf("type \"%s\" does not exist", name)}
}

func pgTypeRowByOID(ctx *Context, oid uint32) Row {
	rows := livePgTypeRows(ctx, func(r pgTypeHeapRow) bool { return r.oid == oid })
	if len(rows) == 0 {
		return nil
	}
	row := make(Row, len(pgTypeColumnsPG18()))
	if err := DecodeHeapTupleRowInto(row, pgTypeColumnsPG18(), rows[0].tuple, nil); err != nil {
		return nil
	}
	return row
}

// typeFunctions are the find...Function functions of typecmds.c: the arguments
// each may have, 0 for the type itself, and its result.
var typeFunctions = map[string]struct {
	kind, volatileKind string
	args               [][]uint32
	result             uint32
	field              func(*catalog.BaseType) *uint32
}{
	"input": {"type input", "type input", [][]uint32{{oidCString}, {oidCString, catalog.OIDOID, catalog.OIDInt4}}, 0,
		func(b *catalog.BaseType) *uint32 { return &b.Input }},
	"output": {"type output", "type output", [][]uint32{{0}}, oidCString, func(b *catalog.BaseType) *uint32 { return &b.Output }},
	"receive": {"type receive", "type receive", [][]uint32{{oidInternal}, {oidInternal, catalog.OIDOID, catalog.OIDInt4}}, 0,
		func(b *catalog.BaseType) *uint32 { return &b.Receive }},
	"send": {"type send", "type send", [][]uint32{{0}}, catalog.OIDBytea, func(b *catalog.BaseType) *uint32 { return &b.Send }},
	"typmod_in": {"typmod_in", "type modifier input", [][]uint32{{oidCStringArray}}, catalog.OIDInt4,
		func(b *catalog.BaseType) *uint32 { return &b.TypmodIn }},
	"typmod_out": {"typmod_out", "type modifier output", [][]uint32{{catalog.OIDInt4}}, oidCString,
		func(b *catalog.BaseType) *uint32 { return &b.TypmodOut }},
	"analyze":   {"type analyze", "", [][]uint32{{oidInternal}}, catalog.OIDBool, func(b *catalog.BaseType) *uint32 { return &b.Analyze }},
	"subscript": {"type subscripting", "", [][]uint32{{oidInternal}}, oidInternal, func(b *catalog.BaseType) *uint32 { return &b.Subscript }},
}

func (o *ddlOp) setTypeFunction(ct *catalog.CompositeType, b *catalog.BaseType, option string, name parser.ObjectName) error {
	f := typeFunctions[option]
	invalid := func(format string, args ...any) error {
		return &ExecError{Code: "42P17", Message: fmt.Sprintf(format, args...)}
	}
	var found, result uint32
	for _, args := range f.args {
		oids := make([]uint32, len(args))
		for i, a := range args {
			if oids[i] = a; a == 0 {
				oids[i] = ct.OID
			}
		}
		oid, res := lookupOperatorFunc(o.ctx, name, oids)
		if oid == 0 {
			continue
		}
		if found != 0 {
			return &ExecError{Code: "42725", Message: fmt.Sprintf("%s function %s has multiple matches", f.kind, name.String())}
		}
		found, result = oid, res
	}
	typeName := func(oid uint32) string {
		if oid == 0 || oid == ct.OID {
			im, _ := underlyingInMemory(o.ctx.Catalog)
			return dropCascadeObjectName(catalog.ExplicitName(im.SchemaNameForOID(ct.NamespaceOID), ct.Name), o.ctx)
		}
		switch oid {
		case oidCString:
			return "cstring"
		case oidCStringArray:
			return "cstring[]"
		case oidInternal:
			return "internal"
		}
		return formatTypeOID(int64(oid), -1)
	}
	if found == 0 {
		return &ExecError{Code: "42883", Message: fmt.Sprintf("function %s(%s) does not exist", name.String(), typeName(f.args[0][0]))}
	}
	want := f.result
	if want == 0 {
		want = ct.OID
	}
	if result != want {
		return invalid("%s function %s must return type %s", f.kind, name.String(), typeName(f.result))
	}
	if option == "subscript" && found == arraySubscriptHandler {
		return invalid("user-defined types cannot use subscripting function %s", name.String())
	}
	if rs := routineRegistry(o.ctx); rs != nil && f.volatileKind != "" {
		if r := rs.LookupByOID(found); r != nil && r.Volatile == "v" {
			o.ctx.AddWarningFields("42P17", fmt.Sprintf("%s function %s should not be volatile", f.volatileKind, name.String()), "", "", "")
		}
	}
	*f.field(b) = found
	return nil
}

// shellResultType is compute_return_type for a type that is not defined yet:
// CREATE FUNCTION makes the shell.
func (o *ddlOp) shellResultType(t parser.ColumnType, lang string) error {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok || t.IsArray || lang != "c" && lang != "internal" {
		return nil
	}
	// The shell goes to the schema the name is qualified with
	// (QualifiedNameGetCreationNamespace), and the notices print the name as
	// written (TypeNameToString): `RETURNS dump_test.int42` makes
	// dump_test.int42, not public.int42.
	name := parser.ObjectName{Schema: t.Schema, Name: t.Name}
	if i := strings.LastIndexByte(t.Name, '.'); name.Schema == "" && i >= 0 {
		name = parser.ObjectName{Schema: t.Name[:i], Name: t.Name[i+1:]}
	}
	written := qualifiedTypeName(name)
	if ct := im.LookupCompositeType(typeLookupName(name), o.ctx.CurrentDatabaseOid); ct != nil {
		if ct.Base != nil && !ct.Base.Defined {
			o.ctx.AddNoticeFields("42809", fmt.Sprintf("return type %s is only a shell", written), "", "")
		}
		return nil
	}
	if isBuiltinTypeName(name.Name) && name.Schema == "" || regTypeOIDOf(o.ctx, written) != 0 {
		return nil
	}
	o.ctx.AddNoticeFields("42704", fmt.Sprintf("type \"%s\" is not yet defined", written), "Creating a shell type definition.", "")
	return o.createMemberType(name.Name, o.makeShellType(name))
}

func (o *ddlOp) noticeShellArguments(args []parser.FunctionArg) {
	im, ok := underlyingInMemory(o.ctx.Catalog)
	if !ok {
		return
	}
	for _, a := range args {
		written := typeNameText(a.Type) // TypeNameToString
		if ct := im.LookupCompositeType(depTypeBaseName(written), o.ctx.CurrentDatabaseOid); ct != nil && ct.Base != nil && !ct.Base.Defined {
			o.ctx.AddNoticeFields("42809", fmt.Sprintf("argument type %s is only a shell", written), "", "")
		}
	}
}

// writeBaseTypeRows writes the pg_type rows of a shell or base type; the
// caller has deleted the old ones.
func writeBaseTypeRows(ctx *Context, ct *catalog.CompositeType, prevBase, prevArray string) error {
	if ct.TempOwner != "" || !catalogHeapSyncAvailable(ctx) {
		return nil
	}
	row := buildUserPGTypeRowForBase(ct)
	var err error
	if ct.Base.Defined {
		err = writeUserTypeRows(ctx, row, buildUserPGTypeRowForBaseArray(ct), false, prevBase, prevArray)
	} else if err = moveArrayHoldingName(ctx, ct.Name, typeNamespace(ct.NamespaceOID), ct.OID); err == nil {
		err = writeTypeHeapRowWithIndexes(ctx, row)
	}
	if err != nil {
		return err
	}
	mirrorTypeCatalogFiles(ctx)
	return nil
}

func (o *ddlOp) deleteTypeRows(ct *catalog.CompositeType) {
	if !catalogHeapSyncAvailable(o.ctx) || o.ctx.MaterializeWriterXID() != nil {
		return
	}
	db, xid := tableCatalogHeapDBOid(o.ctx), o.ctx.Tx.XID
	deleteTypeFromCatalogHeap(o.ctx, db, ct.OID, xid)
	if ct.ArrayOID != 0 {
		deleteTypeFromCatalogHeap(o.ctx, db, ct.ArrayOID, xid)
	}
}

func buildUserPGTypeRowForBase(ct *catalog.CompositeType) Row {
	b, typtype, array := ct.Base, "b", ct.ArrayOID
	if !b.Defined {
		b = &catalog.BaseType{Len: 4, ByVal: true, Align: 'i', Storage: 'p', Category: 'P', Delim: ',', Input: shellInOID, Output: shellOutOID}
		typtype, array = "p", 0
	}
	def := NullDatum
	if b.HasDefault {
		def = NewStringDatum(b.Default)
	}
	return Row{
		NewIntDatum(int64(ct.OID)),                         // oid
		NewStringDatum(ct.Name),                            // typname
		NewIntDatum(int64(typeNamespace(ct.NamespaceOID))), // typnamespace
		NewIntDatum(int64(ct.OwnerOrDefault())),            // typowner
		NewIntDatum(int64(b.Len)),                          // typlen
		NewBoolDatum(b.ByVal),                              // typbyval
		NewStringDatum(typtype),                            // typtype
		NewStringDatum(string(rune(b.Category))),           // typcategory
		NewBoolDatum(b.Preferred),                          // typispreferred
		NewBoolDatum(ct.Base.Defined),                      // typisdefined
		NewStringDatum(string(rune(b.Delim))),              // typdelim
		NewIntDatum(0),                                     // typrelid
		NewIntDatum(int64(b.Subscript)),                    // typsubscript
		NewIntDatum(int64(b.Elem)),                         // typelem
		NewIntDatum(int64(array)),                          // typarray
		NewIntDatum(int64(b.Input)),                        // typinput
		NewIntDatum(int64(b.Output)),                       // typoutput
		NewIntDatum(int64(b.Receive)),                      // typreceive
		NewIntDatum(int64(b.Send)),                         // typsend
		NewIntDatum(int64(b.TypmodIn)),                     // typmodin
		NewIntDatum(int64(b.TypmodOut)),                    // typmodout
		NewIntDatum(int64(b.Analyze)),                      // typanalyze
		NewStringDatum(string(rune(b.Align))),              // typalign
		NewStringDatum(string(rune(b.Storage))),            // typstorage
		NewBoolDatum(false),                                // typnotnull
		NewIntDatum(0),                                     // typbasetype
		NewIntDatum(-1),                                    // typtypmod
		NewIntDatum(0),                                     // typndims
		NewIntDatum(int64(b.Collation)),                    // typcollation
		NullDatum,                                          // typdefaultbin
		def,                                                // typdefault
		NullDatum,                                          // typacl
	}
}

// buildUserPGTypeRowForBaseArray is the array type of DefineType's second
// TypeCreate.
func buildUserPGTypeRowForBaseArray(ct *catalog.CompositeType) Row {
	row := buildUserPGTypeRowForCompositeArray(ct)
	row[10] = NewStringDatum(string(rune(ct.Base.Delim)))
	row[19], row[20] = NewIntDatum(int64(ct.Base.TypmodIn)), NewIntDatum(int64(ct.Base.TypmodOut))
	align := "i"
	if ct.Base.Align == 'd' {
		align = "d"
	}
	row[pgTypeColAlign] = NewStringDatum(align)
	row[28] = NewIntDatum(int64(ct.Base.Collation))
	return row
}

// BaseTypeFromRow reads a shell or base type back from its pg_type row; nil for
// a row of another kind.
func BaseTypeFromRow(d Row) *catalog.CompositeType {
	oid := func(i int) uint32 { return uint32(d[i].Int) }
	char := func(i int) byte {
		if s := d[i].StringValue(); s != "" {
			return s[0]
		}
		return 0
	}
	defined := d[9].BoolValue()
	if defined && (char(6) != 'b' || oid(12) == arraySubscriptHandler) || !defined && char(6) != 'p' {
		return nil
	}
	ct := &catalog.CompositeType{OID: oid(0), Name: d[1].StringValue(), NamespaceOID: oid(2), Owner: oid(3), ArrayOID: oid(14),
		Base: &catalog.BaseType{}}
	if !defined {
		return ct
	}
	*ct.Base = catalog.BaseType{Defined: true, Len: int16(d[pgTypeColLen].Int), ByVal: d[pgTypeColByVal].BoolValue(),
		Category: char(7), Preferred: d[8].BoolValue(), Delim: char(10), Subscript: oid(12), Elem: oid(13),
		Input: oid(15), Output: oid(16), Receive: oid(17), Send: oid(18), TypmodIn: oid(19), TypmodOut: oid(20), Analyze: oid(21),
		Align: char(pgTypeColAlign), Storage: char(pgTypeColStorage), Collation: oid(28)}
	if !d[30].IsNull() {
		ct.Base.HasDefault, ct.Base.Default = true, d[30].StringValue()
	}
	return ct
}

// alterBaseType is AlterType: ALTER TYPE name SET (option = value, ...).
func (o *ddlOp) alterBaseType(im *catalog.InMemory, ct *catalog.CompositeType, s *parser.AlterTypeStmt) error {
	b := catalog.BaseType{Len: -1, Storage: 'x'}
	if ct.Base != nil {
		b = *ct.Base
	}
	super := false
	for _, name := range slices.Sorted(maps.Keys(s.SetOptions)) {
		value := s.SetOptions[name]
		switch name {
		case "storage":
			storage, ok := map[string]byte{"plain": 'p', "external": 'e', "extended": 'x', "main": 'm'}[strings.ToLower(value)]
			switch {
			case !ok:
				return &ExecError{Code: "22023", Message: fmt.Sprintf("storage \"%s\" not recognized", value)}
			case storage != 'p' && b.Len != -1:
				return &ExecError{Code: "42P17", Message: "fixed-size types must have storage PLAIN"}
			case storage == 'p' && b.Storage != 'p':
				return &ExecError{Code: "42P17", Message: "cannot change type's storage to PLAIN"}
			}
			super = super || storage != 'p' && b.Storage == 'p'
			b.Storage = storage
		case "receive", "send", "typmod_in", "typmod_out", "analyze", "subscript":
			super = true
			if strings.EqualFold(value, "none") {
				*typeFunctions[name].field(&b) = 0
				continue
			}
			fn := parser.ObjectName{Name: value}
			if schema, bare, ok := strings.Cut(value, "."); ok {
				fn = parser.ObjectName{Schema: schema, Name: bare}
			}
			if err := o.setTypeFunction(ct, &b, name, fn); err != nil {
				return err
			}
		case "input", "output", "internallength", "passedbyvalue", "alignment", "like", "category", "preferred", "default",
			"element", "delimiter", "collatable":
			return &ExecError{Code: "42601", Message: fmt.Sprintf("type attribute \"%s\" cannot be changed", name)}
		default:
			return &ExecError{Code: "42601", Message: fmt.Sprintf("type attribute \"%s\" not recognized", name)}
		}
	}
	if super && o.ctx.NonSuperuserRole != "" {
		return insufficientPrivilege("", "must be superuser to alter a type")
	}
	if ct.Base == nil || !ct.Base.Defined {
		return &ExecError{Code: "42809", Message: fmt.Sprintf("%s is not a base type", ct.Name)}
	}
	prevBase, prevArray := pgTypeStoredName(o.ctx, ct.OID), pgTypeStoredName(o.ctx, ct.ArrayOID)
	o.deleteTypeRows(ct)
	catalog.Track(im, ct)
	im.Assign(func() { ct.Base = &b })
	return writeBaseTypeRows(o.ctx, ct, prevBase, prevArray)
}

// baseTypesUsing are the types that have the function as one of theirs.
func (d *foreignDDL) baseTypesUsing(o *ddlOp, fn uint32) (out []*dropObject) {
	for _, t := range d.userTypes() {
		if t.base == nil {
			continue
		}
		for _, f := range typeFunctions {
			if *f.field(t.base) == fn {
				out = append(out, d.dropTypeObject(o, t))
				break
			}
		}
	}
	return out
}
