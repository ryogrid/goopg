package executor

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/nodes"
	"github.com/goopg/goopg/internal/partition"
	"github.com/goopg/goopg/internal/utils/adt/array"
)

// The form of pg_class.relpartbound that PostgreSQL has: a node tree whose
// constants hold the values as they are in a heap tuple.

// partitionBoundNode is nodeToString of the bound of a partition of parent.
func partitionBoundNode(ctx *Context, im *catalog.InMemory, parent *catalog.Table, key *partition.Key, b *partition.Bound) (string, error) {
	spec := &nodes.PartitionBoundSpec{Strategy: byte(key.Strategy), IsDefault: b.Default,
		Modulus: int32(b.Modulus), Remainder: int32(b.Remainder), Location: -1}
	types := make([]partitionKeyType, len(key.Cols))
	for i := range types {
		var err error
		if types[i], err = partitionKeyTypeOf(im, parent, key, i); err != nil {
			return "", err
		}
	}
	for _, v := range b.Values {
		c, err := partitionConstNode(ctx, im, types[0], key.Cols[0].Type, v)
		if err != nil {
			return "", err
		}
		spec.ListDatums = append(spec.ListDatums, c)
	}
	datums := func(vals []partition.Value) ([]nodes.Node, error) {
		var out []nodes.Node
		for i, v := range vals {
			d := &nodes.PartitionRangeDatum{Location: -1}
			switch v.Kind {
			case partition.MinValue:
				d.Kind = -1
			case partition.MaxValue:
				d.Kind = 1
			default:
				c, err := partitionConstNode(ctx, im, types[i], key.Cols[i].Type, v)
				if err != nil {
					return nil, err
				}
				d.Value = c
			}
			out = append(out, d)
		}
		return out, nil
	}
	var err error
	if spec.LowerDatums, err = datums(b.Lower); err != nil {
		return "", err
	}
	if spec.UpperDatums, err = datums(b.Upper); err != nil {
		return "", err
	}
	return nodes.Out(spec), nil
}

func partitionConstNode(ctx *Context, im *catalog.InMemory, t partitionKeyType, typ catalog.Type, v partition.Value) (*nodes.Const, error) {
	c := &nodes.Const{ConstType: t.oid, ConstTypmod: int32(t.typmod), ConstCollid: t.collation,
		ConstLen: int32(t.typlen), ConstByval: t.byval, Location: -1}
	if v.Kind == partition.Null {
		c.ConstIsNull = true
		return c, nil
	}
	if et := partitionEnumType(im, t, typ); et != nil {
		c.ConstLen, c.ConstByval = 4, true
		for _, ev := range et.Values {
			if ev.Label == v.Text {
				c.Datum = binary.LittleEndian.AppendUint64(nil, uint64(ev.OID))
				return c, nil
			}
		}
		return nil, fmt.Errorf("enum %s has no label %q", et.Name, v.Text)
	}
	if encode, _ := pgBinaryForm(typ); encode != nil {
		b, err := encode(v.Text)
		if err != nil {
			return nil, err
		}
		if t.typlen < 0 {
			b = append(binary.LittleEndian.AppendUint32(nil, uint32(4+len(b))<<2), b...)
		}
		c.Datum = b
		return c, nil
	}
	d, err := typedFieldInput(ctx, typ, v.Text, 0)
	if err != nil {
		return nil, err
	}
	raw, err := encodeValuePGCtx(typ, d, ctx, 0)
	if err != nil {
		return nil, err
	}
	switch {
	case t.byval:
		n := uint64(0)
		for i, b := range raw {
			n |= uint64(b) << (8 * i)
		}
		if len(raw) < 8 && int8(raw[len(raw)-1]) < 0 && !unsignedDatum(typ) {
			n |= ^uint64(0) << (8 * len(raw))
		}
		raw = binary.LittleEndian.AppendUint64(nil, n)
	case t.typlen < 0:
		payload, _, err := decodePhysicalPGVarlena(raw)
		if err != nil {
			return nil, err
		}
		raw = append(binary.LittleEndian.AppendUint32(nil, uint32(4+len(payload))<<2), payload...)
	}
	c.Datum = raw
	return c, nil
}

// unsignedDatum reports whether the Datum of a type is zero-extended.
func unsignedDatum(typ catalog.Type) bool {
	switch name := typ.Name; name {
	case "bool", "boolean", "oid", "xid", "cid":
		return true
	default:
		return strings.HasPrefix(name, "reg")
	}
}

// partitionEnumType is the enum type of a key column. PostgreSQL stores its
// values as the OIDs of the labels.
func partitionEnumType(im *catalog.InMemory, t partitionKeyType, typ catalog.Type) *catalog.EnumType {
	if typ.IsArray {
		return nil
	}
	oid := t.oid
	if t.opcintype != 0 {
		oid = t.opcintype // of a domain
	}
	et, _ := im.LookupEnumByOID(oid)
	return et
}

var errPartitionNode = errors.New("it does not fit the partition key")

// readPartitionBoundNode is the inverse of partitionBoundNode.
func readPartitionBoundNode(ctx *Context, im *catalog.InMemory, parent *catalog.Table, key *partition.Key, text string) (*partition.Bound, error) {
	n, err := nodes.Read(text)
	if err != nil {
		return nil, err
	}
	spec, ok := n.(*nodes.PartitionBoundSpec)
	if !ok || spec.Strategy != byte(key.Strategy) {
		return nil, errPartitionNode
	}
	b := &partition.Bound{Default: spec.IsDefault, Modulus: int64(spec.Modulus), Remainder: int64(spec.Remainder)}
	if spec.IsDefault {
		if key.Strategy == partition.Hash {
			return nil, errPartitionNode
		}
		return b, nil
	}
	read := func(i int, n nodes.Node) (partition.Value, error) {
		c, ok := n.(*nodes.Const)
		if !ok {
			return partition.Value{}, errPartitionNode
		}
		t, err := partitionKeyTypeOf(im, parent, key, i)
		if err != nil {
			return partition.Value{}, err
		}
		return readPartitionConst(ctx, im, key, i, t, c)
	}
	switch key.Strategy {
	case partition.Hash:
		if b.Modulus <= 0 || b.Remainder < 0 || b.Remainder >= b.Modulus {
			return nil, errPartitionNode
		}
	case partition.List:
		if len(spec.ListDatums) == 0 {
			return nil, errPartitionNode
		}
		for _, n := range spec.ListDatums {
			v, err := read(0, n)
			if err != nil {
				return nil, err
			}
			b.Values = append(b.Values, v)
		}
	default:
		datums := func(list []nodes.Node) ([]partition.Value, error) {
			if len(list) != len(key.Cols) {
				return nil, errPartitionNode
			}
			var out []partition.Value
			for i, n := range list {
				d, ok := n.(*nodes.PartitionRangeDatum)
				if !ok {
					return nil, errPartitionNode
				}
				v := partition.Value{Kind: partition.MinValue}
				if d.Kind > 0 {
					v.Kind = partition.MaxValue
				} else if d.Kind == 0 {
					var err error
					if v, err = read(i, d.Value); err != nil {
						return nil, err
					}
					if v.Kind != partition.Finite {
						return nil, errPartitionNode
					}
				}
				out = append(out, v)
			}
			return out, nil
		}
		if b.Lower, err = datums(spec.LowerDatums); err != nil {
			return nil, err
		}
		if b.Upper, err = datums(spec.UpperDatums); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func readPartitionConst(ctx *Context, im *catalog.InMemory, key *partition.Key, i int, t partitionKeyType, c *nodes.Const) (partition.Value, error) {
	if c.ConstIsNull {
		return partition.Value{Kind: partition.Null}, nil
	}
	typ := key.Cols[i].Type
	et := partitionEnumType(im, t, typ)
	if et != nil {
		t.typlen, t.byval = 4, true
	}
	if c.ConstType != t.oid || c.ConstByval != t.byval || c.ConstLen != int32(t.typlen) || t.typlen < 0 && len(c.Datum) < 4 || len(c.Datum) == 0 {
		return partition.Value{}, errPartitionNode
	}
	if et != nil {
		oid := uint32(binary.LittleEndian.Uint64(c.Datum))
		for _, ev := range et.Values {
			if ev.OID == oid {
				return partitionBoundValue(ctx, key, i, NewStringDatum(ev.Label))
			}
		}
		return partition.Value{}, fmt.Errorf("enum %s has no value %d", et.Name, oid)
	}
	raw := c.Datum
	if t.byval {
		raw = raw[:t.typlen]
	}
	if _, decode := pgBinaryForm(typ); decode != nil {
		if t.typlen < 0 {
			raw = raw[4:]
		}
		text, err := decode(raw)
		if err != nil {
			return partition.Value{}, err
		}
		d, err := typedFieldInput(ctx, typ, text, 0)
		if err != nil {
			return partition.Value{}, err
		}
		return partitionBoundValue(ctx, key, i, d)
	}
	d, err := ctx.decodeValue(typ, raw, array.DefaultOutputStyle())
	if err != nil {
		return partition.Value{}, err
	}
	// What a type without a binary form here reads must be its text.
	text, err := partitionValueText(ctx, typ, d)
	if err != nil {
		return partition.Value{}, err
	}
	if d, err = typedFieldInput(ctx, typ, text, 0); err != nil {
		return partition.Value{}, err
	}
	return partitionBoundValue(ctx, key, i, d)
}

// storedPartitionBoundText is what pg_get_expr prints, with the settings of the
// session, for stored, the relpartbound of table relOID.
func storedPartitionBoundText(ctx *Context, relOID uint32, stored string) (string, bool) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return "", false
	}
	tbl, ok := im.LookupTableByOID(relOID, catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if ok && strings.HasPrefix(stored, "({") {
		exprs, err := nodes.DecodeKeyExprs(stored, attributeNames(tbl))
		s := make([]string, len(exprs))
		for i, e := range exprs {
			s[i] = defaultExprToSQL(e)
		}
		return strings.Join(s, ", "), err == nil
	}
	if ok && tbl.PartitionMethod != "" && stored == PartitionKeyDef(tbl) {
		var s []string
		for _, e := range tbl.PartitionKeyExprs {
			if e != nil {
				s = append(s, defaultExprToSQL(e))
			}
		}
		return strings.Join(s, ", "), true
	}
	if !ok || partition.OwnBound(tbl) == nil || partition.OwnBound(tbl).Text() != stored {
		return "", false
	}
	oid, ok := im.PartitionParentOf(tbl.OID)
	if !ok {
		return "", false
	}
	parent, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(tbl.DBOid))
	if !ok {
		return "", false
	}
	d, err := describePartitions(ctx, parent)
	if err != nil {
		return "", false
	}
	i := d.Index(tbl.OID)
	if i < 0 || d.Spec(i) == nil {
		return "", false
	}
	b := *d.Spec(i)
	for _, vals := range []*[]partition.Value{&b.Values, &b.Lower, &b.Upper} {
		shown := make([]partition.Value, len(*vals))
		for j, v := range *vals {
			if v.Kind == partition.Finite {
				col := j
				if d.Key.Strategy == partition.List {
					col = 0
				}
				if v.Text, err = partitionSessionText(ctx, d.Key.Cols[col].Type, v.Text); err != nil {
					return "", false
				}
			}
			shown[j] = v
		}
		*vals = shown
	}
	return d.Key.Format(&b), true
}

// pgBinaryForm converts between the text of a value and PostgreSQL's datum, the
// varlena header excluded, for the types whose values goopg keeps as text in
// heap tuples. nil means that the type is not one of them. Values of jsonb,
// range and composite types stay text: PostgreSQL cannot read a heap of goopg
// with such a column either.
func pgBinaryForm(typ catalog.Type) (encode func(text string) ([]byte, error), decode func(b []byte) (string, error)) {
	if typ.IsArray {
		return nil, nil
	}
	switch name := typ.Name; name {
	case "inet", "cidr":
		return func(text string) ([]byte, error) {
				family, addr, bits, err := parseInetKeyText(text, name == "cidr")
				if err != nil {
					return nil, err
				}
				n := 4
				if len(addr) > 4 {
					n, family = 16, 3
				} else {
					family = 2
				}
				return append([]byte{family, byte(bits)}, addr[:n]...), nil
			}, func(b []byte) (string, error) {
				if len(b) != 6 && len(b) != 18 || b[0] != 2 && b[0] != 3 {
					return "", errPartitionNode
				}
				return formatInetKeyText(b[0], b[2:], int(b[1]), name == "cidr"), nil
			}
	case "money":
		// Text only in clusters without fixed_length_money, but there too.
		return func(text string) ([]byte, error) {
				c, err := moneyCents(NewStringDatum(text))
				return binary.LittleEndian.AppendUint64(nil, uint64(c)), err
			}, func(b []byte) (string, error) {
				if len(b) != 8 {
					return "", errPartitionNode
				}
				return MoneyText(moneyDatum(int64(binary.LittleEndian.Uint64(b)))), nil
			}
	case "macaddr", "macaddr8":
		return func(text string) ([]byte, error) {
				return hex.DecodeString(strings.ReplaceAll(text, ":", ""))
			}, func(b []byte) (string, error) {
				s := make([]string, len(b))
				for i, c := range b {
					s[i] = hex.EncodeToString([]byte{c})
				}
				return strings.Join(s, ":"), nil
			}
	case "bit", "varbit", "bit varying":
		return func(text string) ([]byte, error) {
				b := binary.LittleEndian.AppendUint32(nil, uint32(len(text)))
				for i, c := range text {
					if i%8 == 0 {
						b = append(b, 0)
					}
					if c == '1' {
						b[len(b)-1] |= 0x80 >> (i % 8)
					}
				}
				return b, nil
			}, func(b []byte) (string, error) {
				if len(b) < 4 {
					return "", errPartitionNode
				}
				n := int(binary.LittleEndian.Uint32(b))
				if len(b)-4 != (n+7)/8 {
					return "", errPartitionNode
				}
				var sb strings.Builder
				for i := range n {
					sb.WriteByte('0' + b[4+i/8]>>(7-i%8)&1)
				}
				return sb.String(), nil
			}
	}
	return nil, nil
}
