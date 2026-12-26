package parser

import (
	"reflect"
	"strings"
)

// goopg stores the query of a view as text, with its *. Before P16-7 it put the
// merged columns of all joins of the query first; PostgreSQL puts those of a
// join in front of that join's other columns. A text with this mark has
// PostgreSQL's order; one without it that has a * over JOIN USING or NATURAL
// JOIN keeps the order that its view was created with.
const joinOrderMark = "/*join columns in place*/ "

// StoreViewQuery is the text to store for a view.
func StoreViewQuery(text string, s *SelectStmt) string {
	stars, merges := joinStars(s)
	if !merges || len(stars) == 0 || stars[0].oldJoinOrder {
		return text
	}
	return joinOrderMark + text
}

// ReadViewQuery takes the mark from a stored text.
func ReadViewQuery(stored string) (text string, marked bool) {
	return strings.CutPrefix(stored, joinOrderMark)
}

// KeepOldJoinOrder gives every * in s, whose text has no mark, the old order.
func KeepOldJoinOrder(s *SelectStmt) {
	if stars, merges := joinStars(s); merges {
		for _, star := range stars {
			star.oldJoinOrder = true
		}
	}
}

// OldJoinOrder reports a * of a stored view with the old order.
func (e *StarExpr) OldJoinOrder() bool { return e.oldJoinOrder }

// joinStars collects the * without a table in s, and whether a join in s merges
// columns.
func joinStars(s *SelectStmt) (stars []*StarExpr, merges bool) {
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer, reflect.Interface:
			if v.IsNil() {
				return
			}
			if v.CanInterface() {
				if star, ok := v.Interface().(*StarExpr); ok {
					if star.Table == "" && star.Schema == "" {
						stars = append(stars, star)
					}
					return
				}
			}
			walk(v.Elem())
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Struct:
			if j, ok := v.Interface().(JoinExpr); ok && (j.Natural || len(j.Using) > 0) {
				merges = true
			}
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					walk(v.Field(i))
				}
			}
		}
	}
	walk(reflect.ValueOf(s))
	return stars, merges
}
