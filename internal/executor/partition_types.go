package executor

import (
	"encoding/binary"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/collate"

	"github.com/goopg/goopg/internal/access/nbtree"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

// The type functions of package partition: how a Datum becomes a value of a
// partition key, and how two of them compare. A value of an integer-like type
// keeps its integer. Any other type is turned into the bytes of a btree key,
// whose order is that of the type's default operator class; ranges and types
// with a user's operator class are compared by function.

func init() {
	partition.ResolveKey = resolvePartitionKey
	partition.ReadBound = readPartitionBound
}

// partKeyCol is what the executor keeps for a column of a key beside
// partition.KeyCol.
type partKeyCol struct {
	value func(ctx *Context, d Datum) (partition.Value, error)
}

type partKeyCols []partKeyCol

// partitionKeyOf returns the executor's half of a key.
func partitionKeyOf(k *partition.Key) partKeyCols { return k.Ext.(partKeyCols) }

// resolvePartitionKey is RelationBuildPartitionKey (partcache.c).
func resolvePartitionKey(im *catalog.InMemory, parent *catalog.Table, oldHash bool) (*partition.Key, error) {
	key, err := partitionKeyColumns(im, parent)
	if err != nil {
		return nil, err
	}
	ext := make(partKeyCols, len(key.Cols))
	for i := range key.Cols {
		col := &key.Cols[i]
		typ, opclass := col.Type, sliceItem(parent.PartitionKeyOpClasses, i)
		opclass = opclass[strings.LastIndexByte(opclass, '.')+1:]
		switch {
		case key.Strategy != partition.Hash:
			if err := setPartitionCompare(im, parent, col, &ext[i], opclass); err != nil {
				return nil, err
			}
		default:
			ext[i].value = func(_ *Context, d Datum) (partition.Value, error) { return partition.Value{V: d}, nil }
			if oldHash {
				key.OldHash = oldPartitionHash(im, parent)
			}
			setPartitionHash(im, parent, col, opclass)
		}
		if !typ.IsArray && isTextTypeName(typ.Name) && nondeterministicCollators(&Context{Catalog: im}, []catalog.Column{{Collation: col.Collation}}) != nil {
			key.OwnOrder = true
		}
		value := ext[i].value
		col.Input = func(env partition.Env, text string) (partition.Value, error) {
			ctx := partitionEnv(env, im)
			d, err := typedFieldInput(ctx, typ, text, 0)
			if err != nil {
				return partition.Value{}, err
			}
			return value(ctx, d)
		}
	}
	key.Ext = ext
	return key, nil
}

// partitionCatalog resolves the names in a partition key, which is kept as text:
// the descriptor serves all sessions, so not by the path of one of them.
func partitionCatalog(im *catalog.InMemory, parent *catalog.Table) catalog.Catalog {
	path := []string{"public"}
	if parent.Schema != "" && parent.Schema != "public" {
		path = []string{parent.Schema, "public"}
	}
	return &catalog.SearchPathCatalog{Catalog: im, DBOid: parent.DBOid, GetSchemas: func() []string { return path }}
}

// partitionKeyColumns resolves what the columns of a key are, without the
// functions of their types.
func partitionKeyColumns(im *catalog.InMemory, parent *catalog.Table) (*partition.Key, error) {
	key := &partition.Key{}
	switch strings.ToUpper(parent.PartitionMethod) {
	case "LIST":
		key.Strategy = partition.List
	case "RANGE":
		key.Strategy = partition.Range
	case "HASH":
		key.Strategy = partition.Hash
	default:
		return nil, partition.KeyError(parent)
	}
	natts := max(len(parent.PartitionKey), len(parent.PartitionKeyExprs))
	if natts == 0 || key.Strategy == partition.List && natts != 1 {
		return nil, partition.KeyError(parent)
	}
	for i := range natts {
		col, domain := partition.KeyCol{AttNum: -1}, false
		if i < len(parent.PartitionKeyExprs) && parent.PartitionKeyExprs[i] != nil {
			col.Expr = parent.PartitionKeyExprs[i]
			e, err := optimizer.ResolveExprOver(col.Expr, partitionCatalog(im, parent), "", []*catalog.Table{parent}, []string{""})
			if err != nil || e == nil {
				return nil, partition.KeyError(parent)
			}
			col.Type = partitionExprType(im, parent, col.Expr, e)
			col.Name = strings.TrimSpace(defaultExprToSQL(col.Expr))
		} else {
			col.AttNum = slices.IndexFunc(parent.Columns, func(c catalog.Column) bool {
				return !c.Dropped && strings.EqualFold(c.Name, parent.PartitionKey[i])
			})
			if col.AttNum < 0 {
				return nil, partition.KeyError(parent)
			}
			c := parent.Columns[col.AttNum]
			col.Type, col.Collation, col.Name = c.Type, c.Collation, c.Name
			domain = c.DeclaredTypeName != ""
		}
		if !col.Type.IsArray {
			if base, ok := im.DomainBaseType(col.Type.Name, catalog.NamespaceDBOid(parent.DBOid)); ok {
				col.Type, domain = base, true
			}
		}
		typ := col.Type
		col.Literal = func(v partition.Value) string { return partitionLiteral(typ, v.Text) }
		if domain {
			col.Literal = func(v partition.Value) string { return quoteLiteral(v.Text) }
		}
		if i < len(parent.PartitionKeyCollations) && parent.PartitionKeyCollations[i] != "" {
			col.Collation = parent.PartitionKeyCollations[i]
		}
		key.Cols = append(key.Cols, col)
	}
	return key, nil
}

// partitionExprType is the type of a key expression that is resolved to e.
func partitionExprType(im *catalog.InMemory, parent *catalog.Table, expr parser.Expr, e optimizer.Expr) catalog.Type {
	if t, ok := optimizer.ExprResultType(e); ok {
		return t
	}
	// Functions take a varchar or char(n) as text.
	asText := *parent
	asText.Columns = slices.Clone(parent.Columns)
	for i := range asText.Columns {
		if t := &asText.Columns[i].Type; !t.IsArray && isTextTypeName(t.Name) {
			*t = catalog.Type{Name: "text"}
		}
	}
	if te, err := optimizer.ResolveExprOver(expr, partitionCatalog(im, parent), "", []*catalog.Table{&asText}, []string{""}); err == nil && te != nil {
		if t, ok := optimizer.ExprResultType(te); ok {
			return t
		}
	}
	return optimizer.ExprType(e)
}

// oldPartitionHash is the hash function of tables in the old form.
func oldPartitionHash(im *catalog.InMemory, parent *catalog.Table) func(partition.Env, []partition.Value) (uint64, error) {
	return func(env partition.Env, vals []partition.Value) (uint64, error) {
		ctx := partitionEnv(env, im)
		return computeHashPartitionRowHash(parent, im, ctx, 0, func(i int) (Datum, error) {
			if vals[i].Kind == partition.Null {
				return NullDatum, nil
			}
			return vals[i].V.(Datum), nil
		})
	}
}

// partitionEnv is the Context the type functions run with. The planner and the
// start of the server have none.
func partitionEnv(env partition.Env, im *catalog.InMemory) *Context {
	if ctx, _ := env.(*Context); ctx != nil {
		return ctx
	}
	ctx := NewContext()
	ctx.Catalog = im
	return ctx
}

// setPartitionCompare chooses how the values of a RANGE or LIST key compare.
func setPartitionCompare(im *catalog.InMemory, parent *catalog.Table, col *partition.KeyCol, ext *partKeyCol, opclass string) error {
	if opclass != "" {
		if oid, ok := im.LookupOpClassSupportProcOID(opclass, 403, 1); ok {
			ext.value = func(_ *Context, d Datum) (partition.Value, error) { return partition.Value{V: d}, nil }
			col.Compare = func(env partition.Env, a, b any) (int, error) {
				n, err := callPartitionSupport(partitionEnv(env, im), parent, oid, a.(Datum), b.(Datum))
				return int(n), err
			}
			return nil
		}
	}
	typ := col.Type
	if partitionValueInInt(typ) {
		ext.value = func(ctx *Context, d Datum) (partition.Value, error) {
			if d.Kind != KindInt && d.Kind != KindTime && d.Kind != KindBool {
				c, err := typedFieldInput(partitionEnv(ctx, im), typ, d.StringValue(), 0)
				if err != nil {
					return partition.Value{}, err
				}
				d = c
			}
			return partition.Value{Int: d.Int}, nil
		}
		return nil
	}
	name := strings.ToLower(typ.Name)
	if !typ.IsArray && name == "jsonb" {
		ext.value = func(_ *Context, d Datum) (partition.Value, error) {
			return partition.Value{V: strings.Clone(d.StringValue())}, nil
		}
		col.Compare = func(_ partition.Env, a, b any) (int, error) { return jsonbCompare(a.(string), b.(string)) }
		return nil
	}
	if !typ.IsArray && rangeColumnType(&Context{Catalog: im}, name) {
		ext.value = func(_ *Context, d Datum) (partition.Value, error) {
			return partition.Value{V: strings.Clone(d.StringValue())}, nil
		}
		col.Compare = func(env partition.Env, a, b any) (int, error) {
			ctx := partitionEnv(env, im)
			x, err := rangeDeserialize(typ.Name, a.(string), 0, ctx)
			if err != nil {
				return 0, err
			}
			y, err := rangeDeserialize(typ.Name, b.(string), 0, ctx)
			if err != nil {
				return 0, err
			}
			return rangeCmp(x, y, 0)
		}
		return nil
	}
	encode := partitionKeyEncoder(im, *col)
	if encode == nil {
		return &partition.Error{Code: "0A000", Message: fmt.Sprintf("partitioning by columns of type %s is not supported", pgFormatTypeName(typ.Name))}
	}
	ext.value = func(ctx *Context, d Datum) (partition.Value, error) {
		b, err := encode(partitionEnv(ctx, im), d)
		return partition.Value{V: string(b)}, err
	}
	col.Compare = func(_ partition.Env, a, b any) (int, error) { return strings.Compare(a.(string), b.(string)), nil }
	return nil
}

// partitionValueInInt reports whether Datum.Int orders the values of a type.
func partitionValueInInt(t catalog.Type) bool {
	if t.IsArray {
		return false
	}
	switch strings.ToLower(t.Name) {
	case "int2", "smallint", "smallserial", "serial2", "int4", "int", "integer", "serial", "serial4",
		"int8", "bigint", "bigserial", "serial8", "oid", "bool", "boolean",
		"date", "timestamp", "timestamp without time zone",
		"timestamptz", "timestamp with time zone":
		return true
	}
	return false
}

// partitionKeyEncoder returns the function that turns a value into bytes in the
// order of its type, or nil for a type goopg cannot order.
func partitionKeyEncoder(im *catalog.InMemory, col partition.KeyCol) func(ctx *Context, d Datum) ([]byte, error) {
	name := strings.ToLower(col.Type.Name)
	column := &catalog.Column{Name: col.Name, Type: col.Type}
	btree := func(ctx *Context, d Datum) ([]byte, error) {
		b, err := encodeBTreeKeyForColumn(ctx, d, column, 0)
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	if col.Type.IsArray {
		return btree
	}
	switch name {
	case "text", "varchar", "character varying", "bpchar", "character", "char", "name":
		// Two strings that a nondeterministic collation calls equal have one key.
		coll := nondeterministicCollators(&Context{Catalog: im}, []catalog.Column{{Collation: col.Collation}})
		if coll == nil {
			return btree
		}
		return func(ctx *Context, d Datum) ([]byte, error) {
			s := d.StringValue()
			if isCharType(name) {
				s = strings.TrimRight(s, " ")
			}
			return coll[0].KeyFromString(&collate.Buffer{}, s), nil
		}
	case "numeric", "decimal":
		return func(ctx *Context, d Datum) ([]byte, error) {
			// The key of an index has no room for these; -Infinity < numbers <
			// Infinity < NaN.
			if d.Kind == KindString {
				switch strings.ToLower(d.StringValue()) {
				case "-infinity":
					return []byte{0}, nil
				case "infinity":
					return []byte{2}, nil
				case "nan":
					return []byte{3}, nil
				}
			}
			b, err := btree(ctx, d)
			return append([]byte{1}, b...), err
		}
	case "float4", "real", "float8", "double precision", "float":
		return func(ctx *Context, d Datum) ([]byte, error) {
			f, _, ok := datumToFloat64ForKey(d)
			if !ok {
				return btree(ctx, d) // for its error
			}
			if f == 0 {
				f = 0 // -0 equals 0
			}
			return nbtree.EncodeFloat8(f), nil
		}
	case "bit", "varbit", "bit varying", "macaddr", "macaddr8":
		// The output form is as long as the value and has its order.
		return func(ctx *Context, d Datum) ([]byte, error) {
			c, err := typedFieldInput(ctx, col.Type, d.StringValue(), 0)
			if err != nil {
				return nil, err
			}
			return []byte(outputTextStyled(ctx, col.Type, c, &storedOutputStyle)), nil
		}
	case "time", "time without time zone":
		return func(ctx *Context, d Datum) ([]byte, error) {
			if d.Kind == KindString {
				c, err := typedFieldInput(ctx, col.Type, d.StringValue(), 0)
				if err != nil {
					return nil, err
				}
				d = c
			}
			return btree(ctx, d)
		}
	case "tid":
		return func(ctx *Context, d Datum) ([]byte, error) {
			tid, err := ParseTID(d.StringValue())
			return binary.BigEndian.AppendUint16(binary.BigEndian.AppendUint32(nil, uint32(tid.Block)), uint16(tid.Offset)), err
		}
	case "pg_lsn":
		return func(ctx *Context, d Datum) ([]byte, error) {
			v, err := parsePgLSN(d.StringValue())
			return binary.BigEndian.AppendUint64(nil, v), err
		}
	}
	if isSupportedBTreeKeyType(name) {
		return btree
	}
	ctx := &Context{Catalog: im}
	if _, ok := compositeKeyFields(ctx, col.Type.Name); ok {
		return btree
	}
	if _, ok := enumInputType(ctx, col.Type.Name); ok {
		return btree
	}
	return nil
}

// partitionValue turns a Datum into a value of column i of the key.
func partitionValue(ctx *Context, key *partition.Key, i int, d Datum) (partition.Value, error) {
	if d.IsNull() {
		return partition.Value{Kind: partition.Null}, nil
	}
	return partitionKeyOf(key)[i].value(ctx, d)
}

// partitionBoundValue is partitionValue for a bound. It keeps the text, in the
// form every session and every start of the server reads the same way.
func partitionBoundValue(ctx *Context, key *partition.Key, i int, d Datum) (partition.Value, error) {
	v, err := partitionValue(ctx, key, i, d)
	if err != nil || v.Kind == partition.Null {
		return v, err
	}
	if s, ok := v.V.(Datum); ok {
		v.V = s.MaterializeArena()
	}
	v.Text, err = partitionValueText(ctx, key.Cols[i].Type, d)
	return v, err
}

// partitionValueText is the output of the type's output function, independent
// of the settings of the session.
func partitionValueText(ctx *Context, typ catalog.Type, d Datum) (string, error) {
	d, err := inputOfText(ctx, typ, d)
	if err != nil {
		return "", err
	}
	return strings.Clone(outputTextStyled(ctx, typ, d, &storedOutputStyle)), nil
}

// storedOutputStyle is the style of values kept as text in the catalogs.
var storedOutputStyle = func() OutputStyle {
	st := CanonicalOutputStyle
	st.QualifyNames = true
	return st
}()

// partitionLiteral prints a value of the type as get_const_expr (ruleutils.c)
// does without a type label.
func partitionLiteral(typ catalog.Type, text string) string {
	if !typ.IsArray {
		switch strings.ToLower(typ.Name) {
		case "int4", "int", "integer", "serial", "serial4":
			if text != "" && text[0] != '-' {
				return text
			}
		case "numeric", "decimal":
			if text != "" && text[0] >= '0' && text[0] <= '9' && strings.ContainsAny(text, "eE.") {
				return text
			}
		case "bool", "boolean":
			if text == "t" {
				return "true"
			}
			return "false"
		}
	}
	return quoteLiteral(text)
}
