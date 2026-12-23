package optimizer

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// returnsSet reports whether e, as written, calls a set-returning function at
// its own query level.
func returnsSet(e parser.Expr, cat catalog.Catalog) bool {
	return e != nil && findsSetCall(reflect.ValueOf(e), cat)
}

func findsSetCall(v reflect.Value, cat catalog.Catalog) bool {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() || !v.CanInterface() {
			return false
		}
		switch x := v.Interface().(type) {
		case *parser.ColumnRef, *parser.IntegerConst, *parser.StringConst, *parser.SelectStmt:
			return false
		case *parser.FuncCall:
			if isSetCall(x, cat) {
				return true
			}
		}
		return findsSetCall(v.Elem(), cat)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() && findsSetCall(v.Field(i), cat) {
				return true
			}
		}
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if findsSetCall(v.Index(i), cat) {
				return true
			}
		}
	}
	return false
}

func isSetCall(fc *parser.FuncCall, cat catalog.Catalog) bool {
	if isNestedSRFName(fc.Name.Name) || strings.EqualFold(fc.Name.Name, "regexp_matches") || builtinSRFRoutine(fc) != nil {
		return true
	}
	if rs := cat.Routines(); rs != nil {
		args, err := withDefaultArgs(rs, fc.Name, fc.Args)
		if err != nil {
			return false
		}
		for _, r := range rs.LookupByName(fc.Name) {
			if expandsAsUserSRF(r) && r.NumInputArgs() == len(args) {
				return true
			}
		}
	}
	return false
}

// withSetKeys adds the set-returning ORDER BY items that are not in the select
// list to its end, as findTargetlistEntrySQL92 does: they make rows, too. A `*`
// next to a set-returning function is replaced by its columns, which
// buildSelectSrfProjectSet needs one by one. items has the ORDER BY of s with
// names and positions replaced. The caller drops the targets from
// len(result)-hidden on again.
func withSetKeys(s, items *parser.SelectStmt, written int, cat catalog.Catalog, names selectListNames) (_ *parser.SelectStmt, hidden int, err error) {
	var keys []parser.ResTarget
	if !s.Distinct || len(s.DistinctOn) > 0 {
		for _, sb := range items.OrderBy[:written] {
			if returnsSet(sb.Expr, cat) && targetNumber(sb.Expr, s.Targets) < 0 && targetNumber(sb.Expr, keys) < 0 {
				// No ORDER BY item can have this name.
				keys = append(keys, parser.ResTarget{Alias: "\x00", Expr: sb.Expr})
			}
		}
	}
	star, set := false, len(keys) > 0
	for _, t := range s.Targets {
		star = star || isStarTarget(t)
		set = set || returnsSet(t.Expr, cat)
	}
	if len(keys) == 0 && !(star && set) {
		return s, 0, nil
	}
	c := *s
	c.Targets = nil
	for i, t := range s.Targets {
		if !isStarTarget(t) {
			c.Targets = append(c.Targets, t)
			continue
		}
		cols, schema, err := names.resolve(s.Targets[i : i+1])
		if err != nil {
			return nil, 0, err
		}
		for k, col := range cols {
			c.Targets = append(c.Targets, parser.ResTarget{Alias: schema[k].Name, Expr: &starColumn{t.Expr, col}})
		}
	}
	c.Targets = append(c.Targets, keys...)
	return &c, len(keys), nil
}

// setBelow refuses a set-returning function that PostgreSQL expands before it
// groups or computes window functions: the ProjectSet here is above both, and
// the rows would be too few.
func setBelow(pos int, clause string) error {
	return &PlanError{Pos: pos, Code: "0A000",
		Message: fmt.Sprintf("set-returning functions in %s are not supported", clause)}
}
