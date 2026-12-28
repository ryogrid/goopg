package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/parser"
)

// execPLpgSQLCall is exec_stmt_call: the output parameters of the procedure go to the
// variables that are its arguments.
func execPLpgSQLCall(sql string, frame *plpgsqlFrame, ctx *Context) error {
	var op *callOp
	var targets []string
	var row Row
	var refused error
	err := ctx.inErrContext(sqlStatementContext(sql), func() error {
		stmts, err := frame.parse(sql)
		if err != nil {
			return syntaxError(err)
		}
		call, ok := stmts[0].(*parser.CallStmt)
		if !ok {
			return &ExecError{Code: "XX000", Message: "query for CALL statement is not a CallStmt"}
		}
		bound, err := frame.bindStatement(ctx, call)
		if err != nil {
			return err
		}
		plan, err := planNested(ctx, bound)
		if err != nil {
			return err
		}
		built, err := buildStatementScoped(plan)
		if err != nil {
			return err
		}
		defer built.Close()
		if err := built.Open(ctx); err != nil {
			return err
		}
		inner := built
		if scope, scoped := built.(*stmtCTEScopeOp); scoped {
			inner = scope.Operator
		}
		if op, ok = inner.(*callOp); !ok {
			return &ExecError{Code: "XX000", Message: "query for CALL statement is not a CallStmt"}
		}
		if targets, refused = frame.callTargets(op, call); refused != nil {
			return nil
		}
		slot, err := built.Next()
		if err != nil && err != EOF {
			return err
		}
		if slot != nil {
			row = cloneRowOwned(slotRow(slot))
		}
		return built.Close()
	})
	if err != nil || refused != nil || len(targets) == 0 {
		return firstError(err, refused)
	}
	for i, name := range targets {
		idx, _ := frame.lookup(name)
		v, err := assignQueryValue(ctx, row[i], op.Schema()[i].Type, frame.types[idx], name)
		if err == nil {
			err = frame.setVariable(ctx, idx, name, v)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// callTargets is make_callstmt_target.
func (f *plpgsqlFrame) callTargets(op *callOp, call *parser.CallStmt) ([]string, error) {
	r := op.routine
	var out []string
	for i, mode := range r.ArgModes {
		if mode != "o" && mode != "b" {
			continue
		}
		param := fmt.Sprintf("%d", i+1)
		if i < len(r.ArgNames) && r.ArgNames[i] != "" {
			param = fmt.Sprintf("\"%s\"", r.ArgNames[i])
		}
		var arg parser.Expr
		for j, e := range call.Args {
			named := j < len(call.ArgNames) && call.ArgNames[j] != ""
			if named && call.ArgNames[j] == r.ArgNames[i] || !named && j == i {
				arg = e
			}
		}
		if ref, ok := arg.(*parser.ColumnRef); ok {
			if name, field, ok := f.resolveColumn(ref); ok {
				if v := f.variable(name); v.constant {
					return nil, &ExecError{Code: "22005", Message: fmt.Sprintf("variable \"%s\" is declared CONSTANT", ref.Column)}
				}
				if field != "" {
					name += "." + field
				}
				out = append(out, name)
				continue
			}
		}
		return nil, &ExecError{Code: "42601", Message: "procedure parameter " + param + " is an output parameter but corresponding argument is not writable"}
	}
	return out, nil
}
