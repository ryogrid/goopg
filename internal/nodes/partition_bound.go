package nodes

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// PartitionBoundSpec mirrors _outPartitionBoundSpec: the value of
// pg_class.relpartbound.
type PartitionBoundSpec struct {
	Strategy    byte // 'l', 'r', 'h'
	IsDefault   bool
	Modulus     int32
	Remainder   int32
	ListDatums  []Node // of Const
	LowerDatums []Node // of PartitionRangeDatum
	UpperDatums []Node
	Location    int32
}

func (*PartitionBoundSpec) nodeTag() string { return "PARTITIONBOUNDSPEC" }

// PartitionRangeDatum mirrors _outPartitionRangeDatum. Kind is -1 for MINVALUE,
// 0 for a value, 1 for MAXVALUE.
type PartitionRangeDatum struct {
	Kind     int32
	Value    Node // a Const, nil for MINVALUE and MAXVALUE
	Location int32
}

func (*PartitionRangeDatum) nodeTag() string { return "PARTITIONRANGEDATUM" }

func outPartitionBoundSpec(sb *strings.Builder, s *PartitionBoundSpec) {
	sb.WriteString("PARTITIONBOUNDSPEC :strategy ")
	sb.WriteByte(s.Strategy)
	wBool(sb, "is_default", s.IsDefault)
	wInt(sb, "modulus", s.Modulus)
	wInt(sb, "remainder", s.Remainder)
	wNodeList(sb, "listdatums", s.ListDatums)
	wNodeList(sb, "lowerdatums", s.LowerDatums)
	wNodeList(sb, "upperdatums", s.UpperDatums)
	wLoc(sb, "location", s.Location)
}

func outPartitionRangeDatum(sb *strings.Builder, d *PartitionRangeDatum) {
	sb.WriteString("PARTITIONRANGEDATUM")
	wInt(sb, "kind", d.Kind)
	wNode(sb, "value", d.Value)
	wLoc(sb, "location", d.Location)
}

func readPartitionBoundSpec(t *tokenizer) (*PartitionBoundSpec, error) {
	s := &PartitionBoundSpec{}
	t.skipField()
	tok, ok := t.next()
	if !ok || len(tok) != 1 {
		return nil, fmt.Errorf("pgnodes: bad partition strategy %q", tok)
	}
	s.Strategy = tok[0]
	var err error
	if s.IsDefault, err = readBool(t); err != nil {
		return nil, err
	}
	if s.Modulus, err = readInt32(t); err != nil {
		return nil, err
	}
	if s.Remainder, err = readInt32(t); err != nil {
		return nil, err
	}
	if s.ListDatums, err = readNodeListField(t); err != nil {
		return nil, err
	}
	if s.LowerDatums, err = readNodeListField(t); err != nil {
		return nil, err
	}
	if s.UpperDatums, err = readNodeListField(t); err != nil {
		return nil, err
	}
	s.Location, err = readInt32(t)
	return s, err
}

func readPartitionRangeDatum(t *tokenizer) (*PartitionRangeDatum, error) {
	d := &PartitionRangeDatum{}
	var err error
	if d.Kind, err = readInt32(t); err != nil {
		return nil, err
	}
	if d.Value, err = readNodeField(t); err != nil {
		return nil, err
	}
	d.Location, err = readInt32(t)
	return d, err
}

// EncodeKeyExprs returns the expressions of a key over rel as PostgreSQL stores
// them, false when goopg cannot write one of them and read it back unchanged.
// colnames are the names of the relation's columns by attribute number.
func EncodeKeyExprs(exprs []parser.Expr, rel *RelationInfo, colnames []string) (string, bool) {
	list := make([]Node, len(exprs))
	for i, e := range exprs {
		n, _, err := newQueryScope(rel).resolveExpr(e, 0)
		if err != nil {
			return "", false
		}
		list[i] = n
	}
	out := OutList(list)
	back, err := DecodeKeyExprs(out, colnames)
	if err != nil || len(back) != len(exprs) {
		return "", false
	}
	for i, e := range exprs {
		if !sameExpr(back[i], e) {
			return "", false
		}
	}
	return out, true
}

// sameExpr ignores the schema of built-in functions, which expressions of older
// versions of goopg do not name.
func sameExpr(a, b parser.Expr) bool {
	text := func(e parser.Expr) string {
		return strings.ReplaceAll(catalog.FormatExprForAttrdef(e), "pg_catalog.", "")
	}
	return text(a) == text(b)
}

// DecodeKeyExprs reads a list of expressions such as pg_partitioned_table.partexprs.
func DecodeKeyExprs(s string, colnames []string) ([]parser.Expr, error) {
	t := &tokenizer{s: "x " + s} // the name that a field has
	list, err := readNodeListField(t)
	if err != nil {
		return nil, err
	}
	out := make([]parser.Expr, len(list))
	for i, n := range list {
		if out[i], err = (&viewRebuildScope{colnames: colnames}).rebuildExpr(n); err != nil {
			return nil, err
		}
	}
	return out, nil
}
