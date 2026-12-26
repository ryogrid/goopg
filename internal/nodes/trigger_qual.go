package nodes

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/parser"
)

// pg_trigger.tgqual is an expression over two relations: OLD is varno 1 and NEW
// varno 2 (CreateTriggerFiringOn, trigger.c), both with the columns of the
// trigger's table.

// triggerQualText marks a condition that is stored as text, because goopg has
// no node tree for it. It is a cast of that text to boolean: a PostgreSQL node
// can show it, and firing the trigger there raises an error with the text in
// it, where leaving the condition out would do the wrong thing in silence.
const triggerQualText = "condition stored by goopg: "

// EncodeTriggerQual returns e as pg_node_tree text, or false when there is no
// tree for it. rel is the trigger's table.
func EncodeTriggerQual(e parser.Expr, rel *RelationInfo) (string, bool) {
	s := newQueryScope(rel)
	s.oldNew = true
	n, typ, err := s.resolveExpr(e, OidBool)
	if err != nil || typ != OidBool {
		return "", false
	}
	return Out(n), true
}

// EncodeTriggerQualText is the form for the others.
func EncodeTriggerQualText(src string) string {
	return Out(&CoerceViaIO{Arg: NewTextConst(triggerQualText + src), Resulttype: OidBool, Coerceformat: 1, Location: -1})
}

// DecodeTriggerQual is the inverse of both. colnames are the names of the
// table's columns by attribute number. src is the text of the second form.
func DecodeTriggerQual(s string, colnames []string) (e parser.Expr, src string, err error) {
	if !strings.HasPrefix(s, "{") {
		return nil, "", fmt.Errorf("pgnodes: not a node tree: %.40q", s)
	}
	n, err := Read(s)
	if err != nil {
		return nil, "", err
	}
	if io, ok := n.(*CoerceViaIO); ok {
		if c, ok := io.Arg.(*Const); ok && c.ConstType == OidText && !c.ConstIsNull {
			if e, err := rebuildConst(c); err == nil {
				if sc, ok := e.(*parser.StringConst); ok {
					if src, ok := strings.CutPrefix(sc.Value, triggerQualText); ok {
						e, err := parser.ParseExpr(src)
						return e, src, err
					}
				}
			}
		}
	}
	e, err = (&viewRebuildScope{colnames: colnames, oldNew: true}).rebuildExpr(n)
	return e, "", err
}
