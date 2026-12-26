package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/pl/plpgsql"
)

// chooseCase is exec_stmt_case up to the statements to execute.
func (f *plpgsqlFrame) chooseCase(s *plpgsql.CaseStmt, ctx *Context) ([]plpgsql.Stmt, error) {
	if s.Test != nil {
		v, pe, typ, err := evalPLpgSQLTyped(s.Test, f, ctx)
		if err != nil {
			return nil, err
		}
		if pe != nil {
			typ = optimizer.ExprType(pe)
		}
		if typ.Name == "" || typ.Name == optimizer.UnknownTypeName {
			typ = catalog.Type{Name: "text"}
		}
		f.openScope("")
		f.show(s.Var, f.local(s, typ, v))
		defer f.closeScope()
	}
	for _, w := range s.Whens {
		cond, err := evalPLpgSQLCond(w.Cond, f, ctx)
		if err != nil {
			return nil, err
		}
		if !cond.IsNull() && cond.BoolValue() {
			return w.Then, nil
		}
	}
	if !s.HasElse {
		return nil, &ExecError{Code: "20000", Message: "case not found", Hint: "CASE statement is missing ELSE part."}
	}
	return s.Else, nil
}

// assert is exec_stmt_assert.
func (f *plpgsqlFrame) assert(s *plpgsql.AssertStmt, ctx *Context) error {
	if !settingBool(ctx, "plpgsql.check_asserts", true) {
		return nil
	}
	cond, err := evalPLpgSQLCond(s.Cond, f, ctx)
	if err != nil || !cond.IsNull() && cond.BoolValue() {
		return err
	}
	msg := "assertion failed"
	if s.Message != nil {
		text := catalog.Type{Name: "text"}
		v, err := evalPLpgSQLAssigned(s.Message, text, f, ctx, false)
		if err == nil {
			v, err = plpgsqlAssignCoerce(v, text, 0, "message", ctx)
		}
		if err != nil {
			return err
		}
		if !v.IsNull() {
			msg = v.StringValue()
		}
	}
	return &ExecError{Code: "P0004", Message: msg}
}
