package executor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/partition"
)

// partitionConstraint is get_partition_qual_relid as pg_get_partition_constraintdef
// prints it, "" for a table that is no partition or has no constraint. With stored it
// is as a CHECK constraint keeps it.
func partitionConstraint(ctx *Context, tbl *catalog.Table, stored bool) (string, error) {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return "", nil
	}
	var quals []string
	for {
		oid, ok := im.PartitionParentOf(tbl.OID)
		if !ok {
			break
		}
		parent, ok := im.LookupTableByOID(oid, catalog.NamespaceDBOid(tbl.DBOid))
		if !ok {
			break
		}
		d, err := describePartitions(ctx, parent)
		if err != nil {
			return "", err
		}
		i := d.Index(tbl.OID)
		if i < 0 {
			break // being detached
		}
		if d.Spec(i) == nil {
			_, err := d.Accepts(ctx, i, nil)
			return "", partitionError(err)
		}
		q, err := newPartitionQual(ctx, im, d)
		if err != nil {
			return "", err
		}
		q.stored = stored
		own, err := q.bound(d.Spec(i))
		if err != nil {
			return "", err
		}
		quals = append(own, quals...)
		tbl = parent
	}
	return sqlAnd(quals), nil
}

// partitionQual writes the constraints of the partitions of a table
// (get_qual_from_partbound, partbounds.c).
type partitionQual struct {
	ctx  *Context
	desc *partition.Desc
	cols []partitionQualCol
	// stored: constants do not depend on the settings of the session, and lists of them
	// are folded.
	stored bool
}

type partitionQualCol struct {
	key     string // the operand of a NULL test
	operand string // the operand of a comparison
	isNull  string
	notNull string
	label   string // of a constant, with its "::"
	collate string
}

func newPartitionQual(ctx *Context, im *catalog.InMemory, d *partition.Desc) (*partitionQual, error) {
	q := &partitionQual{ctx: ctx, desc: d}
	for i := range d.Key.Cols {
		t, err := partitionKeyTypeOf(im, d.Parent, d.Key, i)
		if err != nil {
			return nil, err
		}
		c := partitionQualCol{key: d.Key.Cols[i].Name, isNull: " IS NULL", notNull: " IS NOT NULL"}
		if d.Key.Cols[i].Expr == nil {
			c.key = pgQuoteIdent(c.key)
		} else if text, _, ok := tableExprPrinter(ctx, d.Parent, false).print(d.Key.Cols[i].Expr); ok {
			c.key = displayOperators(ctx, text)
		}
		c.operand = c.key
		c.label = "::" + formatTypeWithTypmod(ctx, t.oid, t.typmod)
		if t.collation != t.typeCollation {
			c.collate = " COLLATE " + collationSQLName(ctx, t.collation)
		}
		// The operator class of these types is that of another one, so the key,
		// but not the constant, is relabeled (make_partition_op_expr).
		if as := t.opcintype; as != 0 && as != t.oid || t.collation != t.columnCollation {
			if as == 0 {
				as = t.oid
			}
			c.operand = "(" + c.key + ")::" + formatTypeWithTypmod(ctx, as, -1)
		}
		if t.composite {
			c.isNull, c.notNull = " IS NOT DISTINCT FROM NULL", " IS DISTINCT FROM NULL"
		}
		q.cols = append(q.cols, c)
	}
	return q, nil
}

func (q *partitionQual) bound(b *partition.Bound) ([]string, error) {
	switch q.desc.Key.Strategy {
	case partition.Hash:
		args := []string{fmt.Sprintf("'%d'::oid", q.desc.Parent.OID), fmt.Sprint(b.Modulus), fmt.Sprint(b.Remainder)}
		for _, c := range q.cols {
			args = append(args, c.key)
		}
		return []string{"satisfies_hash_partition(" + strings.Join(args, ", ") + ")"}, nil
	case partition.List:
		return q.list(b)
	}
	return q.rangeOf(b, false)
}

// list is get_qual_for_list.
func (q *partitionQual) list(b *partition.Bound) ([]string, error) {
	vals := b.Values
	if b.Default {
		vals = nil
		for i := range q.desc.Parts {
			if s := q.desc.Spec(i); s != nil {
				vals = append(vals, s.Values...)
			}
		}
		if len(vals) == 0 {
			return nil, nil
		}
		if err := q.desc.Key.SortValues(q.ctx, vals); err != nil {
			return nil, err
		}
	}
	c := q.cols[0]
	hasNull := false
	var elems, texts []string
	for _, v := range vals {
		if v.Kind == partition.Null {
			hasNull = true
			continue
		}
		s, err := q.literal(0, v)
		if err != nil {
			return nil, err
		}
		elems, texts = append(elems, s), append(texts, quoteArrayTextElem(v.Text))
	}
	op := ""
	switch {
	case len(elems) == 1:
		op = "(" + c.operand + " = " + elems[0] + ")"
	case len(elems) > 1 && q.desc.Key.Cols[0].Type.IsArray:
		for i := range elems {
			elems[i] = "(" + c.operand + " = " + elems[i] + ")"
		}
		op = sqlOr(elems)
	case len(elems) > 1 && q.stored:
		op = "(" + c.operand + " = ANY (" + pgQuoteLiteral("{"+strings.Join(texts, ",")+"}") + c.label + "[]" + c.collate + "))"
	case len(elems) > 1:
		op = "(" + c.operand + " = ANY (ARRAY[" + strings.Join(elems, ", ") + "]))"
	}
	var result []string
	if hasNull {
		result = append(result, "("+c.key+c.isNull+")")
		if op != "" {
			result = []string{sqlOr(append(result, op))}
		}
	} else {
		result = append(result, "("+c.key+c.notNull+")")
		if op != "" {
			result = append(result, op)
		}
	}
	if b.Default {
		return []string{"(NOT " + sqlAnd(result) + ")"}, nil
	}
	return result, nil
}

func (q *partitionQual) notNulls() []string {
	var out []string
	for _, c := range q.cols {
		out = append(out, "("+c.key+c.notNull+")")
	}
	return out
}

// rangeOf is get_qual_for_range.
func (q *partitionQual) rangeOf(b *partition.Bound, forDefault bool) ([]string, error) {
	if b.Default {
		var arms []string
		for i := range q.desc.Parts {
			s := q.desc.Spec(i)
			if s == nil || s.Default {
				continue
			}
			qual, err := q.rangeOf(s, true)
			if err != nil {
				return nil, err
			}
			arms = append(arms, sqlAnd(qual))
		}
		if arms == nil {
			return nil, nil
		}
		return []string{"(NOT " + sqlAnd(append(q.notNulls(), sqlOr(arms))) + ")"}, nil
	}
	var result []string
	if !forDefault {
		result = q.notNulls()
	}
	compare := func(i int, op string, v partition.Value) (string, error) {
		s, err := q.literal(i, v)
		return "(" + q.cols[i].operand + " " + op + " " + s + ")", err
	}

	// The columns in which both ends have the same value.
	n, i := len(q.cols), 0
	for ; i < n; i++ {
		if b.Lower[i].Kind != partition.Finite || b.Upper[i].Kind != partition.Finite {
			break
		}
		same, err := q.desc.Key.SameValue(q.ctx, i, b.Lower[i], b.Upper[i])
		if err != nil {
			return nil, err
		}
		if !same {
			break
		}
		if i == n-1 {
			// PostgreSQL has no such range; a cluster of an old goopg can.
			return []string{"false"}, nil
		}
		s, err := compare(i, "=", b.Lower[i])
		if err != nil {
			return nil, err
		}
		result = append(result, s)
	}

	// One arm for each column left: equal in the columns before it, and beyond
	// the bound in this one.
	arms := func(bound []partition.Value, strict, orEqual string, open partition.Kind, last bool) error {
		var out []string
		for arm := i; arm < n && bound[arm].Kind == partition.Finite; arm++ {
			var terms []string
			for j := i; j <= arm; j++ {
				op := "="
				if j == arm {
					op = strict
					if j == n-1 && last || j < n-1 && bound[j+1].Kind == open {
						op = orEqual
					}
				}
				s, err := compare(j, op, bound[j])
				if err != nil {
					return err
				}
				terms = append(terms, s)
			}
			out = append(out, sqlAnd(terms))
		}
		if out != nil {
			result = append(result, sqlOr(out))
		}
		return nil
	}
	if err := arms(b.Lower, ">", ">=", partition.MinValue, true); err != nil {
		return nil, err
	}
	if err := arms(b.Upper, "<", "<=", partition.MaxValue, false); err != nil {
		return nil, err
	}
	if result == nil {
		if forDefault {
			return q.notNulls(), nil
		}
		return []string{"true"}, nil
	}
	return result, nil
}

// literal is get_const_expr with a type label.
func (q *partitionQual) literal(i int, v partition.Value) (string, error) {
	text := v.Text
	if !q.stored {
		var err error
		if text, err = partitionSessionText(q.ctx, q.desc.Key.Cols[i].Type, text); err != nil {
			return "", err
		}
	}
	s := q.desc.Key.Cols[i].Literal(partition.Value{Text: text})
	bare := !strings.HasPrefix(s, "'")
	if !bare || strings.HasSuffix(q.cols[i].label, ")") {
		s += q.cols[i].label
	}
	return s + q.cols[i].collate, nil
}

func sqlAnd(terms []string) string { return sqlJoin(terms, " AND ") }
func sqlOr(terms []string) string  { return sqlJoin(terms, " OR ") }

func sqlJoin(terms []string, op string) string {
	switch len(terms) {
	case 0:
		return ""
	case 1:
		return terms[0]
	}
	return "(" + strings.Join(terms, op) + ")"
}

// partitionSessionText turns the stored text of a value into what the output
// function prints under the settings of the session.
func partitionSessionText(ctx *Context, typ catalog.Type, text string) (string, error) {
	if ctx.GetSetting == nil {
		return text, nil
	}
	utc := *ctx
	utc.GetSetting = func(name string) (string, bool) {
		switch strings.ToLower(name) {
		case "timezone":
			return "UTC", true
		case "datestyle":
			return "ISO, YMD", true
		case "intervalstyle":
			return "postgres", true
		}
		return ctx.GetSetting(name)
	}
	d, err := typedFieldInput(&utc, typ, text, 0)
	if err != nil {
		return "", err
	}
	return OutputText(ctx, typ, d), nil
}

// partitionKeyType is what the catalogs of PostgreSQL say about a column of a
// partition key.
type partitionKeyType struct {
	oid             uint32
	typmod          int64
	typeCollation   uint32 // of the type
	columnCollation uint32 // parttypcoll
	collation       uint32 // partcollation
	opcintype       uint32 // 0 for the type itself or a pseudo-type
	composite       bool
	typlen          int
	byval           bool
}

func partitionKeyTypeOf(im *catalog.InMemory, parent *catalog.Table, key *partition.Key, i int) (partitionKeyType, error) {
	k := &key.Cols[i]
	col := catalog.Column{Name: "k", Type: k.Type}
	if k.Expr == nil {
		col = parent.Columns[k.AttNum]
	}
	row := buildUserPGAttributeRow(im, parent, col)
	at := func(name string) Datum {
		return row[slices.IndexFunc(PGAttributeColumnsPG18(), func(c catalog.Column) bool { return c.Name == name })]
	}
	t := partitionKeyType{oid: uint32(at("atttypid").Int), typmod: at("atttypmod").Int,
		columnCollation: uint32(at("attcollation").Int), typlen: int(at("attlen").Int), byval: at("attbyval").BoolValue()}
	plain := col
	plain.Collation = ""
	row = buildUserPGAttributeRow(im, parent, plain)
	t.typeCollation, t.collation = uint32(at("attcollation").Int), t.columnCollation
	if i < len(parent.PartitionKeyCollations) && parent.PartitionKeyCollations[i] != "" {
		plain.Collation = parent.PartitionKeyCollations[i]
		row = buildUserPGAttributeRow(im, parent, plain)
		t.collation = uint32(at("attcollation").Int)
	}
	base := k.Type
	switch strings.ToLower(base.Name) {
	case "varchar", "character varying":
		t.opcintype = catalog.OIDText
	case "cidr":
		t.opcintype = 869
	default:
		if _, isDomain := im.LookupDomainByOID(t.oid); isDomain {
			row = buildUserPGAttributeRow(im, parent, catalog.Column{Name: "k", Type: base})
			t.opcintype = uint32(at("atttypid").Int)
		}
		_, t.composite = im.LookupCompositeTypeByOID(t.oid)
	}
	if base.IsArray {
		t.opcintype, t.composite = 0, false
	}
	return t, nil
}

// collationSQLName is generate_collation_name.
func collationSQLName(ctx *Context, oid uint32) string {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return ""
	}
	name := pgQuoteIdent(im.ResolveIndexColumnCollationName(oid))
	for _, uc := range im.ListUserCollations() {
		if schema := im.SchemaNameForOID(uc.NamespaceOID); uc.OID == oid && !RegObjectSchemaVisible(ctx, schema) {
			name = pgQuoteIdent(schema) + "." + name
		}
	}
	return name
}
