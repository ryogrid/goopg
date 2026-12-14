package nodes

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// A catalog column that holds a boolean expression over one relation, such as
// pg_policy.polqual, must always be a pg_node_tree: a PostgreSQL node parses a
// table's policies whenever it opens the table, so plain SQL text there would
// make the table unusable on a PG standby.
//
// EncodeTableQual stores the expression as PG does when goopg can write it and
// read it back unchanged. Anything else becomes
//
//	false AND '<the SQL text>' IS NOT NULL
//
// which PG can parse, which lets no row through, and which keeps the text for
// goopg's own reload. M0149-0122.

// EncodeTableQual returns e as pg_node_tree text. src is e as written, "" when
// unknown. rel is nil when the relation's columns cannot be described
// (RelationInfo).
func EncodeTableQual(e parser.Expr, src string, rel *RelationInfo) string {
	want := catalog.FormatExprForAttrdef(e)
	if rel != nil {
		n, typ, err := newQueryScope(rel).resolveExpr(e, OidBool)
		if err == nil && typ == OidBool {
			out := Out(n)
			names := make([]string, len(rel.Columns))
			for i, c := range rel.Columns {
				names[i] = c.Name
			}
			if back, _, err := DecodeTableQual(out, names); err == nil && catalog.FormatExprForAttrdef(back) == want {
				return out
			}
		}
	}
	if src == "" {
		src = want
	}
	return Out(&BoolExpr{Boolop: BoolExprAnd, Location: -1, Args: []Node{
		NewBoolConst(false),
		&NullTest{Arg: NewTextConst(src), NullTestType: IsNotNull, Location: -1},
	}})
}

// DecodeTableQual is the inverse of EncodeTableQual. colnames are the
// relation's column names by attribute number. src is the text as written, ""
// when the expression was stored as PG does.
func DecodeTableQual(s string, colnames []string) (e parser.Expr, src string, err error) {
	if !strings.HasPrefix(s, "{") {
		return nil, "", fmt.Errorf("pgnodes: not a node tree: %.40q", s)
	}
	n, err := Read(s)
	if err != nil {
		return nil, "", err
	}
	if text, ok := tableQualText(n); ok {
		e, err = parser.ParseExpr(text)
		return e, text, err
	}
	e, err = (&viewRebuildScope{colnames: colnames}).rebuildExpr(n)
	return e, "", err
}

// tableQualText reports the SQL text of EncodeTableQual's second form.
func tableQualText(n Node) (string, bool) {
	b, ok := n.(*BoolExpr)
	if !ok || b.Boolop != BoolExprAnd || len(b.Args) != 2 {
		return "", false
	}
	c, ok := b.Args[0].(*Const)
	if !ok || Out(c) != Out(NewBoolConst(false)) {
		return "", false
	}
	nt, ok := b.Args[1].(*NullTest)
	if !ok || nt.NullTestType != IsNotNull {
		return "", false
	}
	tc, ok := nt.Arg.(*Const)
	if !ok || tc.ConstType != OidText || tc.ConstIsNull {
		return "", false
	}
	e, err := rebuildConst(tc)
	if err != nil {
		return "", false
	}
	sc, ok := e.(*parser.StringConst)
	if !ok {
		return "", false
	}
	return sc.Value, true
}
