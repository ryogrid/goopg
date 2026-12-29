package executor

import (
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
)

// renameType calls rename, which gives a type a new name, and follows the name
// into everything of the database that uses the type. goopg keeps the types of
// columns, functions and expressions by name, PostgreSQL by OID.
func (o *ddlOp) renameType(im *catalog.InMemory, r typeRenamer, rename func() error) error {
	if r.refs != nil && len(r.refs.was) == 0 {
		return rename()
	}
	db := catalog.NamespaceDBOid(o.ctx.CurrentDatabaseOid)
	// The text of a view is turned into a tree while the old name has a meaning.
	trees := map[uint32]string{}
	for _, t := range im.UserRelations(db) {
		if t.View != nil && anyTypeName(reflect.ValueOf(t.View), r.names) {
			if tree, ok := canonicalViewEvAction(o.ctx, t, t.ViewDef); ok {
				trees[t.OID] = tree
			}
		}
	}
	if err := rename(); err != nil {
		return err
	}
	for _, t := range im.UserRelations(db) {
		if err := r.table(o.ctx, im, t); err != nil {
			return err
		}
		if t.View == nil {
			continue
		}
		def := trees[t.OID]
		if def == "" {
			def = r.viewText(t.ViewDef)
		}
		if def != t.ViewDef {
			catalog.Track(im, t)
			t.ViewDef = def
			if err := rewriteTableCatalogRows(o.ctx, t); err != nil {
				return err
			}
		}
	}
	for _, ct := range im.AllCompositeTypes() {
		if im.ByBareTypeName().LookupCompositeType(ct.Name, db) != ct {
			continue
		}
		for i := range ct.Attrs {
			if spelled := r.spelling(ct.Attrs[i].ColType); spelled != ct.Attrs[i].ColType {
				catalog.Track(im, ct)
				attrs := slices.Clone(ct.Attrs)
				attrs[i].ColType = spelled
				im.Assign(func() { ct.Attrs = attrs })
			}
		}
	}
	for _, d := range im.AllDomains() {
		if ld, ok := im.LookupDomain(im.DomainQualifiedName(d), db); !ok || ld != d {
			continue
		}
		base, inDefault := r.spelling(d.Base.Name), anyTypeName(reflect.ValueOf(&d.Default).Elem(), r.names)
		if base == d.Base.Name && !inDefault && !slices.ContainsFunc(d.Checks, func(ck catalog.DomainCheck) bool { return r.text(ck.Expr) != ck.Expr }) {
			continue // others may change it now
		}
		catalog.Track(im, d)
		im.Assign(func() { d.Base.Name = base })
		if inDefault {
			def := r.expr(d.Default)
			im.Assign(func() { d.Default = def })
			o.resyncDomainHeapAfterAlter(im, im.DomainQualifiedName(d), db)
		}
		was, checks := d.Checks, slices.Clone(d.Checks)
		for i := range checks {
			checks[i].Expr = r.text(checks[i].Expr)
		}
		im.Assign(func() { d.Checks = checks })
		for i, ck := range was {
			if checks[i].Expr != ck.Expr {
				o.resyncDomainConstraintRow(im, im.DomainQualifiedName(d), ck.Name, db)
			}
		}
	}
	for _, rt := range im.ListRangeTypes() {
		if have, ok := im.ByBareTypeName().LookupRangeType(rt.Name, db); ok && have == rt {
			if name := r.spelling(rt.SubtypeName); name != rt.SubtypeName {
				catalog.Track(im, rt)
				im.Assign(func() { rt.SubtypeName = name })
			}
		}
	}
	for _, op := range im.ListUserOperators(db) {
		if left, right := r.spelling(op.LeftType), r.spelling(op.RightType); left != op.LeftType || right != op.RightType {
			catalog.Track(im, op)
			im.Assign(func() { op.LeftType, op.RightType = left, right })
		}
	}
	for _, c := range im.ListCasts(db) {
		if source, target := r.spelling(c.SourceType), r.spelling(c.TargetType); source != c.SourceType || target != c.TargetType {
			catalog.Track(im, c)
			im.Assign(func() { c.SourceType, c.TargetType = source, target })
		}
	}
	for _, t := range im.ListTransforms() {
		if name := r.spelling(t.TypeName); name != t.TypeName {
			catalog.Track(im, t)
			im.Assign(func() { t.TypeName = name })
		}
	}
	im.RekeyTypeNames()
	for _, a := range (&foreignDDL{ctx: o.ctx, im: im, dbOid: db}).aggregates() {
		args := slices.Clone(a.ArgTypes)
		for i := range args {
			args[i] = r.spelling(args[i])
		}
		stype, mstype, result := r.spelling(a.SType), r.spelling(a.MSType), r.spelling(a.ResultType)
		if stype == a.SType && mstype == a.MSType && result == a.ResultType && slices.Equal(args, a.ArgTypes) {
			continue
		}
		catalog.Track(im, a)
		im.Assign(func() { a.SType, a.MSType, a.ResultType, a.ArgTypes = stype, mstype, result, args })
		updateAggregateProcRow(o.ctx, a)
	}
	if rs := routineRegistry(o.ctx); rs != nil {
		types := parsefunc.NewCatalog(im)
		nameOf := func(spelled string, oid uint32) (name, schema string) {
			t := types.Type(oid)
			if oid < catalog.FirstUserOID || t == nil {
				return r.spelling(spelled), ""
			}
			if elem := types.Type(t.Elem); elem != nil {
				return elem.Name + "[]", t.Schema
			}
			return t.Name, t.Schema
		}
		for _, fn := range rs.List() {
			if fn.DBOid != db {
				continue
			}
			args, schemas, ret := slices.Clone(fn.ArgTypes), slices.Clone(fn.ArgTypeSchemas), fn.ReturnType
			for i := range args {
				oid := uint32(0)
				if i < len(fn.ArgTypeOIDs) {
					oid = fn.ArgTypeOIDs[i]
				}
				schema := ""
				args[i].Name, schema = nameOf(args[i].Name, oid)
				if i < len(schemas) && schema != "" {
					schemas[i] = schema
				}
			}
			ret.Name, _ = nameOf(ret.Name, fn.ReturnTypeOID)
			defaults := slices.Clone(fn.ArgDefaults)
			for i := range defaults {
				defaults[i] = r.text(defaults[i])
			}
			if ret.Name == fn.ReturnType.Name && slices.Equal(schemas, fn.ArgTypeSchemas) && slices.Equal(defaults, fn.ArgDefaults) && slices.EqualFunc(args, fn.ArgTypes, func(a, b catalog.Type) bool { return a.Name == b.Name }) {
				continue
			}
			wasArgs, wasSchemas, wasDefaults, wasRet := fn.ArgTypes, fn.ArgTypeSchemas, fn.ArgDefaults, fn.ReturnType
			recordCatalogUndo(o.ctx, func() { rs.Retype(fn, wasArgs, wasSchemas, wasDefaults, wasRet) })
			rs.Retype(fn, args, schemas, defaults, ret)
			// The stored row has the names of the types besides their OIDs.
			if err := syncRoutineToCatalogHeap(o.ctx, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// ownsRowType reports whether the name of the relation, used as a type, can only
// mean its row type.
func ownsRowType(im *catalog.InMemory, tbl *catalog.Table, dbOid uint32) bool {
	if tbl.IsSequence {
		return false
	}
	for _, t := range im.UserRelations(dbOid) {
		if t != tbl && t.Name == tbl.Name && !t.IsSequence {
			return false
		}
	}
	return true
}

// typeRenamer renames a type. row is that of a relation's row type, which the
// catalog knows by OID too; byName is whether the bare name can only mean this
// type. With refs it follows the types noted there instead, which may change
// their schema too.
type typeRenamer struct {
	old, new string
	schema   string // of new
	row      uint32
	byName   bool
	refs     *typeReferences
}

// names reports whether a node with this type name, and OID if it is known to be
// a row type, means the type.
func (r typeRenamer) names(name string, row uint32) bool {
	if row != 0 {
		return row == r.row
	}
	if r.refs != nil {
		_, oid := r.refs.find(name)
		return oid != 0
	}
	return r.byName && r.is(name)
}

func (r typeRenamer) table(ctx *Context, im *catalog.InMemory, t *catalog.Table) error {
	used := anyTypeName(reflect.ValueOf(t.Columns), r.names) || anyTypeName(reflect.ValueOf(t.View), r.names) ||
		anyTypeName(reflect.ValueOf(t.PartitionKeyExprs), r.names)
	text := false
	checks, named, columns := slices.Clone(t.CheckConstraints), slices.Clone(t.NamedChecks), slices.Clone(t.Columns)
	for i, c := range checks {
		checks[i] = r.text(c)
		text = text || checks[i] != c
	}
	for i, c := range named {
		named[i].Expr = r.text(c.Expr)
		text = text || named[i].Expr != c.Expr
	}
	for i, c := range columns {
		columns[i].DeclaredTypeName, columns[i].GeneratedExpr = r.spelling(c.DeclaredTypeName), r.text(c.GeneratedExpr)
		used = used || columns[i].DeclaredTypeName != c.DeclaredTypeName
		text = text || anyTypeName(reflect.ValueOf(&c.DefaultExpr).Elem(), r.names)
		text = text || columns[i].GeneratedExpr != c.GeneratedExpr
	}
	for _, idx := range im.IndexesToRead(t, catalog.NamespaceDBOid(t.DBOid)) {
		if r.index(im, idx) {
			if err := rewriteIndexCatalogRows(ctx, idx); err != nil {
				return err
			}
		}
	}
	for i, pol := range t.Policies {
		if !anyTypeName(reflect.ValueOf(&pol.Using).Elem(), r.names) && !anyTypeName(reflect.ValueOf(&pol.WithCheck).Elem(), r.names) {
			continue
		}
		catalog.Track(im, t)
		t.Policies = slices.Clone(t.Policies)
		p := &t.Policies[i]
		p.Using, p.WithCheck = r.expr(pol.Using), r.expr(pol.WithCheck)
		p.UsingSQL, p.WithCheckSQL = "", ""
		if err := stampPolicyRow(ctx, pol.OID); err != nil {
			return err
		}
		if err := writePolicyRow(ctx, t, &t.Policies[i]); err != nil {
			return err
		}
	}
	if anyTypeName(reflect.ValueOf(t.Triggers), r.names) {
		catalog.Track(im, t)
		t.Triggers = r.rename(reflect.ValueOf(t.Triggers)).Interface().([]catalog.Trigger)
		for i := range t.Triggers {
			if t.Triggers[i].WhenExpr != nil {
				t.Triggers[i].WhenSQL, t.Triggers[i].StoredWhen = "", "" // they hold the old name
			}
		}
		if err := replaceTriggerRows(ctx, t); err != nil {
			return err
		}
	}
	if !used && !text {
		return nil
	}
	catalog.Track(im, t)
	t.Columns = r.rename(reflect.ValueOf(columns)).Interface().([]catalog.Column)
	t.CheckConstraints, t.NamedChecks = checks, named
	t.View = r.rename(reflect.ValueOf(t.View)).Interface().(*parser.SelectStmt)
	t.PartitionKeyExprs = r.rename(reflect.ValueOf(t.PartitionKeyExprs)).Interface().([]parser.Expr)
	if text {
		return rewriteTableCatalogRows(ctx, t)
	}
	return nil
}

func (r typeRenamer) index(im *catalog.InMemory, idx *catalog.Index) bool {
	if !anyTypeName(reflect.ValueOf(idx.ColExprs), r.names) && !anyTypeName(reflect.ValueOf(&idx.Predicate).Elem(), r.names) {
		return false
	}
	catalog.Track(im, idx)
	idx.ColExprs = r.rename(reflect.ValueOf(idx.ColExprs)).Interface().([]*parser.Expr)
	for i, e := range idx.ColExprs {
		if e != nil && i < len(idx.ColExprStrings) {
			idx.ColExprStrings[i] = defaultExprToSQL(*e)
		}
	}
	if idx.Predicate != nil {
		idx.Predicate = r.expr(idx.Predicate)
		idx.PredicateString = defaultExprToSQL(idx.Predicate)
	}
	return true
}

func (r typeRenamer) is(name string) bool {
	base, _ := depTypeRef(name)
	if i := strings.LastIndexByte(base, '.'); i >= 0 {
		base = base[i+1:]
	} else if sqlkeywords.IsBuiltinTypeName(base) {
		return false
	}
	return base == r.old || base == "_"+r.old
}

// spelling replaces the name in a type as it was written, which may have a
// schema, modifiers and brackets.
func (r typeRenamer) spelling(name string) string {
	if r.refs != nil {
		return r.refs.name(name)
	}
	if name == "" || !r.byName || !r.is(name) {
		return name
	}
	end := len(name)
	if i := strings.IndexAny(name, "[("); i >= 0 {
		end = i
	}
	at := strings.LastIndex(name[:end], r.old)
	if at < 0 {
		return name
	}
	return name[:at] + r.newName(at > 0) + name[at+len(r.old):]
}

// newName has the schema if it is not written before the name and the name alone
// is another type.
func (r typeRenamer) newName(qualified bool) string {
	if qualified {
		return r.new
	}
	return typeLookupName(parser.ObjectName{Schema: r.schema, Name: r.new})
}

func (r typeRenamer) expr(e parser.Expr) parser.Expr {
	if e == nil {
		return nil
	}
	return r.rename(reflect.ValueOf(&e).Elem()).Interface().(parser.Expr)
}

func (r typeRenamer) text(text string) string {
	if !r.mayName(text) {
		return text
	}
	e, err := parser.ParseExpr(text)
	if err != nil || !anyTypeName(reflect.ValueOf(&e).Elem(), r.names) {
		return text
	}
	out := catalog.FormatExprForAttrdef(r.expr(e))
	if strings.HasPrefix(text, "(") && !strings.HasPrefix(out, "(") {
		out = "(" + out + ")"
	}
	return out
}

// mayName is a quick check for a type name in a lower-case text.
func (r typeRenamer) mayName(text string) bool {
	if r.refs == nil {
		return strings.Contains(text, r.old)
	}
	for sp := range r.refs.was {
		if strings.Contains(text, sp[strings.LastIndexByte(sp, '.')+1:]) {
			return true
		}
	}
	return false
}

// viewText is for a view that has no tree. CAST(x AS name) stays as it is.
func (r typeRenamer) viewText(text string) string {
	if strings.HasPrefix(text, "({") {
		return text
	}
	if r.refs != nil {
		return r.refs.viewText(text)
	}
	if !r.byName {
		return text
	}
	cast := regexp.MustCompile(`(?i)(::\s*(?:"?[a-z_][\w$]*"?\s*\.\s*)?"?)` + regexp.QuoteMeta(r.old) + `\b`)
	return cast.ReplaceAllString(text, "${1}"+strings.ReplaceAll(r.new, "$", "$$"))
}

// rename copies v with the type renamed; see renameColumnRefs.
func (r typeRenamer) rename(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type()).Elem()
		out.Set(r.rename(v.Elem()))
		return out
	case reflect.Pointer:
		if v.IsNil() {
			return v
		}
		out := reflect.New(v.Type().Elem())
		out.Elem().Set(r.rename(v.Elem()))
		return out
	case reflect.Slice:
		if v.IsNil() {
			return v
		}
		out := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		for i := 0; i < v.Len(); i++ {
			out.Index(i).Set(r.rename(v.Index(i)))
		}
		return out
	case reflect.Struct:
		out := reflect.New(v.Type()).Elem()
		out.Set(v)
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				out.Field(i).Set(r.rename(v.Field(i)))
			}
		}
		switch n := typeNameOf(out); {
		case !n.name.IsValid():
		case n.row != 0 && n.row == r.row:
			n.name.SetString(r.newName(false))
		case n.row == 0:
			n.set(r.spelling(n.String()))
		}
		return out
	}
	return v
}

// typeNameNode is the type name that a node holds itself, with the OID of a row
// type if the node has it.
type typeNameNode struct {
	schema, name reflect.Value
	row          uint32
}

func typeNameOf(v reflect.Value) typeNameNode {
	switch v.Type() {
	case reflect.TypeFor[catalog.Type]():
		return typeNameNode{name: v.FieldByName("Name"), row: uint32(v.FieldByName("RowTypeOID").Uint())}
	case reflect.TypeFor[parser.ColumnType]():
		return typeNameNode{name: v.FieldByName("Name")}
	case reflect.TypeFor[parser.CastExpr]():
		t := v.FieldByName("Type")
		return typeNameNode{schema: t.FieldByName("Schema"), name: t.FieldByName("Name")}
	}
	return typeNameNode{}
}

func (n typeNameNode) String() string {
	if n.schema.IsValid() && n.schema.String() != "" {
		return n.schema.String() + "." + n.name.String()
	}
	return n.name.String()
}

func (n typeNameNode) set(spelled string) {
	if spelled == n.String() {
		return
	}
	if n.schema.IsValid() {
		schema := ""
		if i := strings.LastIndexByte(spelled, '.'); i >= 0 {
			schema, spelled = spelled[:i], spelled[i+1:]
		}
		n.schema.SetString(schema)
	}
	n.name.SetString(spelled)
}

func anyTypeName(v reflect.Value, test func(name string, row uint32) bool) bool {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		return !v.IsNil() && anyTypeName(v.Elem(), test)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if anyTypeName(v.Index(i), test) {
				return true
			}
		}
	case reflect.Struct:
		if n := typeNameOf(v); n.name.IsValid() && test(n.String(), n.row) {
			return true
		}
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() && anyTypeName(v.Field(i), test) {
				return true
			}
		}
	}
	return false
}
