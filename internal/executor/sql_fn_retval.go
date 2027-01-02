package executor

import (
	"fmt"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// checkSQLFunctionResultOf runs checkSQLFunctionResult on the final
// statement of s's body — quoted or BEGIN ATOMIC — after ProcedureCreate's
// own checks (a changed result type of a replaced function is reported
// first), as fmgr_sql_validator runs. M0150-0160.
func (o *ddlOp) checkSQLFunctionResultOf(s *parser.CreateFunctionStmt) error {
	if !checkFunctionBodies(o.ctx) || s.Body == "" {
		return nil
	}
	stmts, err := parser.Parse(s.Body)
	if err != nil || len(stmts) == 0 {
		return nil
	}
	last := stmts[len(stmts)-1]
	if _, isSelect := last.(*parser.SelectStmt); !isSelect && !returningStmt(last) {
		return nil
	}
	return o.checkSQLFunctionResult(s, last)
}

// checkSQLFunctionResult is functions.c check_sql_stmt_retval at CREATE
// FUNCTION (fmgr_sql_validator, check_function_bodies on) for the final
// statement last of a SQL function: its target list — the output of the
// statement as planned with the input parameters' types, unknown columns
// resolved to text — must be assignable to the declared result: one column
// to a scalar type, the columns of a composite type or of the OUT / TABLE
// parameters one by one (or one column assignable to the composite itself).
// A body that cannot be planned here (it names objects an earlier statement
// creates, or an argument by name) and polymorphic signatures are left to
// execution, as before. M0150-0160.
func (o *ddlOp) checkSQLFunctionResult(s *parser.CreateFunctionStmt, last parser.Stmt) error {
	if o.ctx == nil || o.ctx.Catalog == nil || isPolymorphicTypeName(s.ReturnType.Name) {
		return nil
	}
	var params, outs []catalog.Type
	for _, a := range s.Args {
		if isPolymorphicTypeName(a.Type.Name) {
			return nil
		}
		t := catalogTypeFromColumnType(a.Type)
		if a.Mode != parser.FuncArgOut {
			params = append(params, t)
		}
		if a.Mode == parser.FuncArgOut || a.Mode == parser.FuncArgInout {
			outs = append(outs, t)
		}
	}
	retType := catalogTypeFromColumnType(s.ReturnType)
	if len(outs) == 1 {
		retType = outs[0] // a single OUT / TABLE column is the result type
		outs = nil
	}
	if retType.Name == "void" && len(outs) == 0 {
		return nil
	}
	cat := ctxPlanCatalog(o.ctx)
	if len(params) > 0 {
		if sp, ok := cat.(*catalog.SearchPathCatalog); ok {
			cp := *sp
			cp.ParamTypes, cp.ParamValueOf = params, nil
			cat = &cp
		} else {
			w := catalog.WithSearchPath(cat, nil)
			w.DBOid = o.ctx.CurrentDatabaseOid
			w.ParamTypes = params
			cat = w
		}
	}
	node, err := optimizer.Plan(last, optimizer.WithoutWrappers(cat))
	if err != nil || node == nil {
		return nil
	}
	pc := parsefunc.NewCatalog(ctxPlanCatalogBase(o.ctx))
	var cols []uint32
	for _, c := range node.Output() {
		if c.Resjunk {
			continue
		}
		oid := pc.TypeOID(c.Type)
		if oid == 0 {
			return nil // a type this check cannot name
		}
		if oid == parsefunc.UnknownOID {
			oid = parsefunc.TextOID // resolveTargetListUnknowns
		}
		cols = append(cols, oid)
	}
	mismatch := func(declared, detail string) error {
		return &ExecError{Code: "42P13", Pos: s.Pos(),
			Message: fmt.Sprintf("return type mismatch in function declared to return %s", declared),
			Detail:  detail,
			Context: fmt.Sprintf("SQL function %q", s.Name.Name)}
	}
	// The row the result is: OUT / TABLE parameters, or a composite type.
	var row []uint32
	rowName := "record"
	// coerce_fn_result_column first tries one column as the whole result.
	if len(cols) == 1 && cols[0] == parsefunc.RecordOID {
		return nil
	}
	if len(outs) > 0 {
		for _, t := range outs {
			if row = append(row, pc.TypeOID(t)); row[len(row)-1] == 0 {
				return nil
			}
		}
	} else {
		retOID := pc.TypeOID(retType)
		if retOID == 0 || retOID == parsefunc.RecordOID {
			return nil // an anonymous record: nothing to check against
		}
		rowName = pc.FormatTypeBE(retOID)
		fields, composite := catalog.OwnCompositeColumns(ctxPlanCatalogBase(o.ctx), retType)
		if !composite {
			if len(cols) != 1 {
				return nil // "exactly one column" is checked on the parse tree
			}
			if !pc.CanCoerceType([]uint32{cols[0]}, []uint32{retOID}, parsefunc.CoerceAssignment) {
				return mismatch(rowName, fmt.Sprintf("Actual return type is %s.", pc.FormatTypeBE(cols[0])))
			}
			return nil
		}
		// One column assignable to the composite type itself.
		if len(cols) == 1 && pc.CanCoerceType([]uint32{cols[0]}, []uint32{retOID}, parsefunc.CoerceAssignment) {
			return nil
		}
		for _, f := range fields {
			if f.Dropped {
				continue
			}
			oid := pc.TypeOID(f.Type)
			if oid == 0 {
				return nil
			}
			row = append(row, oid)
		}
	}
	for i, c := range cols {
		if i >= len(row) {
			return mismatch(rowName, "Final statement returns too many columns.")
		}
		if !pc.CanCoerceType([]uint32{c}, []uint32{row[i]}, parsefunc.CoerceAssignment) {
			return mismatch(rowName, fmt.Sprintf("Final statement returns %s instead of %s at column %d.", pc.FormatTypeBE(c), pc.FormatTypeBE(row[i]), i+1))
		}
	}
	if len(cols) < len(row) {
		return mismatch(rowName, "Final statement returns too few columns.")
	}
	return nil
}
