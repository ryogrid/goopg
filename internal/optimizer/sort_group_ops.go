package optimizer

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// Types without a default btree operator class, so ORDER BY cannot sort
// them, and the subset that has no hash operator class either, so DISTINCT,
// GROUP BY and UNION / INTERSECT / EXCEPT cannot compare them for equality.
// Read off PG 18.3's pg_opclass, excluding types that are binary-coercible
// to one that has a class (varchar, cidr, the reg* types): GetDefaultOpClass
// accepts those. An array takes its element's capability (array_ops needs
// the element's btree / hash support). M0149-0001h1a41.
var (
	noEqualityTypes = map[string]bool{
		"void": true, "point": true, "box": true, "circle": true, "line": true,
		"lseg": true, "path": true, "polygon": true, "json": true,
		"jsonpath": true, "xml": true, "pg_snapshot": true, "txid_snapshot": true,
	}
	hashOnlyTypes = map[string]bool{"xid": true, "cid": true, "aclitem": true}
)

// sortGroupElemName is t's element type name, lower case, for the sets above.
func sortGroupElemName(t catalog.Type) string {
	name := strings.ToLower(strings.TrimSpace(t.Name))
	name = strings.TrimPrefix(name, "pg_catalog.")
	name, _ = strings.CutSuffix(name, "[]")
	return name
}

// TypeLacksEquality says that t has no operator class at all.
func TypeLacksEquality(t catalog.Type) bool { return noEqualityTypes[sortGroupElemName(t)] }

// TypeLacksOrdering says that t has no btree operator class.
func TypeLacksOrdering(t catalog.Type) bool {
	return TypeLacksEquality(t) || hashOnlyTypes[sortGroupElemName(t)]
}

// checkOrderingType is get_sort_group_operators' ordering-operator check
// (parse_oper.c): an ORDER BY key without USING must have a default btree
// operator class. M0149-0001h1a41.
func checkOrderingType(e Expr, pos int) error {
	t := exprType(e)
	name := sortGroupElemName(t)
	if !noEqualityTypes[name] && !hashOnlyTypes[name] {
		return nil
	}
	return &PlanError{Pos: pos, Code: "42883",
		Message: fmt.Sprintf("could not identify an ordering operator for type %s", pgTypeofDisplayName(t)),
		Hint:    "Use an explicit ordering operator or modify the query."}
}

// checkEqualityType is get_sort_group_operators' equality-operator check:
// a DISTINCT, GROUP BY or set-operation key needs an equality operator from
// a btree or hash operator class. M0149-0001h1a41.
func checkEqualityType(e Expr, pos int) error {
	t := exprType(e)
	if !noEqualityTypes[sortGroupElemName(t)] {
		return nil
	}
	return &PlanError{Pos: pos, Code: "42883",
		Message: fmt.Sprintf("could not identify an equality operator for type %s", pgTypeofDisplayName(t))}
}

// checkDistinctEquality checks every user-visible column of a SELECT
// DISTINCT's output. The error points at the column's target expression,
// as transformDistinctClause's does.
func checkDistinctEquality(out Schema, s *parser.SelectStmt) error {
	return checkOutputEquality(out, s.Targets, s.Pos())
}

// checkSetOpEquality checks the columns of a deduplicating UNION /
// INTERSECT / EXCEPT (transformSetOperationTree). PG reports the position
// of the leftmost arm's target. M0149-0001h1a41.
func checkSetOpEquality(out Schema, s *parser.SelectStmt) error {
	left := s
	for left.SetOpOperand != nil {
		left = left.SetOpOperand
	}
	return checkOutputEquality(out, left.Targets, s.Pos())
}

// checkOutputEquality reports the first user-visible output column whose
// type has no equality operator, at its target expression when the target
// list maps one for one onto the output (no `*`), else at fallback.
func checkOutputEquality(out Schema, targets []parser.ResTarget, fallback int) error {
	var visible []int
	for i, sc := range out {
		if !sc.Resjunk {
			visible = append(visible, i)
		}
	}
	aligned := len(visible) == len(targets)
	for _, t := range targets {
		if _, star := t.Expr.(*parser.StarExpr); star {
			aligned = false
		}
	}
	for k, i := range visible {
		pos := fallback
		if aligned {
			pos = targets[k].Expr.Pos()
		}
		ref := &ColumnRef{pos: pos, Index: i, Name: out[i].Name, Type: out[i].Type}
		if err := checkEqualityType(ref, pos); err != nil {
			return err
		}
	}
	return nil
}
