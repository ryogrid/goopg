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
	name := strings.TrimSpace(t.Name)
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
func checkOrderingType(cat catalog.Catalog, e Expr, pos int) error {
	t := exprType(e)
	if !typeLacksSortGroupOp(cat, t, true) {
		return nil
	}
	return &PlanError{Pos: pos, Code: "42883",
		Message: fmt.Sprintf("could not identify an ordering operator for type %s", sortGroupTypeName(cat, e, t)),
		Hint:    "Use an explicit ordering operator or modify the query."}
}

// checkEqualityType is get_sort_group_operators' equality-operator check:
// a DISTINCT, GROUP BY or set-operation key needs an equality operator from
// a btree or hash operator class. M0149-0001h1a41.
func checkEqualityType(cat catalog.Catalog, e Expr, pos int) error {
	t := exprType(e)
	if !typeLacksSortGroupOp(cat, t, false) {
		return nil
	}
	return &PlanError{Pos: pos, Code: "42883",
		Message: fmt.Sprintf("could not identify an equality operator for type %s", sortGroupTypeName(cat, e, t))}
}

// checkDistinctEquality checks every user-visible column of a SELECT
// DISTINCT's output. The error points at the column's target expression,
// as transformDistinctClause's does.
func checkDistinctEquality(cat catalog.Catalog, out Schema, s *parser.SelectStmt) error {
	return checkOutputEquality(cat, out, s.Targets, s.Pos())
}

// checkSetOpEquality checks the columns of a deduplicating UNION /
// INTERSECT / EXCEPT (transformSetOperationTree). PG reports the position
// of the leftmost arm's target. M0149-0001h1a41.
func checkSetOpEquality(cat catalog.Catalog, out Schema, s *parser.SelectStmt) error {
	left := s
	for left.SetOpOperand != nil {
		left = left.SetOpOperand
	}
	return checkOutputEquality(cat, out, left.Targets, s.Pos())
}

// checkOutputEquality reports the first user-visible output column whose
// type has no equality operator, at the target it comes from: a column
// that a `*` expands reports the star's position, as the Vars expandRTE
// makes carry the star's location.
func checkOutputEquality(cat catalog.Catalog, out Schema, targets []parser.ResTarget, fallback int) error {
	var visible []int
	for i, sc := range out {
		if !sc.Resjunk {
			visible = append(visible, i)
		}
	}
	// Each target stands for one output column but a star, which stands for
	// the columns left over once the other targets have one each.
	stars := 0
	for _, t := range targets {
		if _, star := t.Expr.(*parser.StarExpr); star {
			stars++
		}
	}
	var pos []int
	if stars <= 1 {
		extra := len(visible) - (len(targets) - stars)
		for _, t := range targets {
			if _, star := t.Expr.(*parser.StarExpr); star {
				for range max(extra, 0) {
					pos = append(pos, t.Expr.Pos())
				}
				continue
			}
			pos = append(pos, t.Expr.Pos())
		}
	}
	aligned := len(pos) == len(visible)
	for k, i := range visible {
		at := fallback
		if aligned {
			at = pos[k]
		}
		ref := &ColumnRef{pos: at, Index: i, Name: out[i].Name, Type: out[i].Type,
			DomainTypeOID: out[i].Domain.Type, DomainElemOID: out[i].Domain.Elem}
		if err := checkEqualityType(cat, ref, at); err != nil {
			return err
		}
	}
	return nil
}

// sortGroupTypeName is format_type of the key's type: a column declared over
// a domain keeps the domain's name (get_sort_group_operators reports the
// expression's type, which is the domain).
func sortGroupTypeName(cat catalog.Catalog, e Expr, t catalog.Type) string {
	if c, ok := e.(*ColumnRef); ok && c.DomainTypeOID != 0 && c.DomainElemOID == 0 && cat != nil {
		if d, ok := cat.LookupDomainByOID(c.DomainTypeOID); ok && d != nil {
			return d.Name
		}
	}
	return pgTypeofDisplayName(t)
}

// typeLacksSortGroupOp says that t has no equality operator (ordering
// false) or no ordering operator (ordering true) for a sort or group key.
// A domain has its base type's operators. A composite type has record_ops'
// record_eq / record_cmp only when every column type has the operator
// (typcache.c cache_record_field_properties), so a composite over point
// has neither. An array has its element's.
func typeLacksSortGroupOp(cat catalog.Catalog, t catalog.Type, ordering bool) bool {
	return lacksSortGroupOp(cat, sortGroupElemName(t), ordering, 0)
}

func lacksSortGroupOp(cat catalog.Catalog, name string, ordering bool, depth int) bool {
	if noEqualityTypes[name] || ordering && hashOnlyTypes[name] {
		return true
	}
	if cat == nil || depth > 32 || name == "" || name == "record" {
		return false
	}
	if _, builtin := catalog.BuiltinTypeOID(name); builtin {
		return false
	}
	if d, ok := cat.LookupDomain(name); ok && d != nil {
		return lacksSortGroupOp(cat, sortGroupElemName(d.Base), ordering, depth+1)
	}
	if fields := cat.LookupCompositeTypeFields(name); fields != nil {
		for _, f := range fields {
			if !f.Dropped && lacksSortGroupOp(cat, compositeFieldTypeName(f.ColType), ordering, depth+1) {
				return true
			}
		}
		return false
	}
	if tbl, ok := cat.LookupTable(parser.ObjectName{Name: name}); ok && tbl != nil {
		for _, c := range tbl.Columns {
			if !c.Dropped && lacksSortGroupOp(cat, sortGroupElemName(c.Type), ordering, depth+1) {
				return true
			}
		}
	}
	return false
}

// compositeFieldTypeName is the type name in a composite field's ColType,
// which keeps the parser's tokens joined by spaces ("point [ ]", "numeric (
// 10 , 2 )", "double precision"): array bounds and typmod dropped, the
// words of the name single-spaced, a qualification joined with its dot.
func compositeFieldTypeName(colType string) string {
	s := strings.ToLower(strings.TrimSpace(colType))
	if i := strings.IndexAny(s, "[("); i >= 0 {
		s = s[:i]
	}
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, " . ", ".")
	return sortGroupElemName(catalog.Type{Name: s})
}
