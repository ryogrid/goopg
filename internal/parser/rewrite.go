package parser

import "reflect"

var exprInterfaceType = reflect.TypeOf((*Expr)(nil)).Elem()


func RewriteExprValue(v reflect.Value, repl func(Expr) (Expr, bool), depth int) (reflect.Value, bool) {
	if depth > MaxWalkDepth || !v.IsValid() {
		return v, false
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return v, false
		}
		if v.Type() == exprInterfaceType {
			if lit, ok := repl(v.Interface().(Expr)); ok {
				nv := reflect.New(v.Type()).Elem()
				nv.Set(reflect.ValueOf(lit))
				return nv, true
			}
		}
		inner, changed := RewriteExprValue(v.Elem(), repl, depth+1)
		if !changed {
			return v, false
		}
		nv := reflect.New(v.Type()).Elem()
		nv.Set(inner)
		return nv, true
	case reflect.Ptr:
		if v.IsNil() {
			return v, false
		}
		inner, changed := RewriteExprValue(v.Elem(), repl, depth+1)
		if !changed {
			return v, false
		}
		np := reflect.New(v.Type().Elem())
		np.Elem().Set(inner)
		return np, true
	case reflect.Struct:
		var cp reflect.Value
		changed := false
		for i := 0; i < v.NumField(); i++ {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			nf, ch := RewriteExprValue(v.Field(i), repl, depth+1)
			if !ch {
				continue
			}
			if !changed {
				cp = reflect.New(v.Type()).Elem()
				cp.Set(v)
				changed = true
			}
			cp.Field(i).Set(nf)
		}
		if !changed {
			return v, false
		}
		return cp, true
	case reflect.Slice:
		if v.IsNil() {
			return v, false
		}
		var ns reflect.Value
		changed := false
		for i := 0; i < v.Len(); i++ {
			ne, ch := RewriteExprValue(v.Index(i), repl, depth+1)
			if !ch {
				continue
			}
			if !changed {
				ns = reflect.MakeSlice(v.Type(), v.Len(), v.Len())
				reflect.Copy(ns, v)
				changed = true
			}
			ns.Index(i).Set(ne)
		}
		if !changed {
			return v, false
		}
		return ns, true
	}
	return v, false
}
