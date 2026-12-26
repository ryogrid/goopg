package optimizer

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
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
	// The types of the arguments are not known yet.
	rc := funcCallAsWritten(fc)
	name := parsefunc.FuncName{Schema: rc.name.Schema, Name: rc.name.Name, NArgs: len(rc.args), ArgNames: rc.argNames, Variadic: rc.variadic}
	return slices.ContainsFunc(parsefunc.NewCatalog(cat).RoutinesByArity(name), expandsAsUserSRF)
}

// alwaysReturnsSet reports that all functions fc can mean return sets, as the
// types of its arguments are not known.
func alwaysReturnsSet(fc *parser.FuncCall, cat catalog.Catalog) bool {
	if !isSetCall(fc, cat) {
		return false
	}
	rc := funcCallAsWritten(fc)
	name := parsefunc.FuncName{Schema: rc.name.Schema, Name: rc.name.Name, NArgs: len(rc.args), ArgNames: rc.argNames, Variadic: rc.variadic}
	return !slices.ContainsFunc(parsefunc.NewCatalog(cat).RoutinesByArity(name), func(r *catalog.Routine) bool { return !r.ReturnsSet })
}

// withSetKeys adds the set-returning ORDER BY items that are not in the select
// list to its end, as findTargetlistEntrySQL92 does: they make rows, too. items
// has the ORDER BY of s with names and positions replaced. The caller drops the
// targets from len(result)-hidden on again. The stars of s are expanded
// (expandStars).
func withSetKeys(s, items *parser.SelectStmt, written int, cat catalog.Catalog) (_ *parser.SelectStmt, hidden int) {
	if s.Distinct && len(s.DistinctOn) == 0 {
		return s, 0
	}
	var keys []parser.ResTarget
	for _, sb := range items.OrderBy[:written] {
		if returnsSet(sb.Expr, cat) && targetNumber(sb.Expr, s.Targets) < 0 && targetNumber(sb.Expr, keys) < 0 {
			// No ORDER BY item can have this name.
			keys = append(keys, parser.ResTarget{Alias: "\x00", Expr: sb.Expr})
		}
	}
	if len(keys) == 0 {
		return s, 0
	}
	c := *s
	c.Targets = append(s.Targets[:len(s.Targets):len(s.Targets)], keys...)
	return &c, len(keys)
}

// setBelow refuses a set-returning function that PostgreSQL expands before it
// groups or computes window functions: the ProjectSet here is above both, and
// the rows would be too few.
func setBelow(pos int, clause string) error {
	return &PlanError{Pos: pos, Code: "0A000",
		Message: fmt.Sprintf("set-returning functions in %s are not supported", clause)}
}
