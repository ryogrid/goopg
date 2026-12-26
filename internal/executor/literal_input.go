package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/partition"
)

func init() { optimizer.InputLiteral = inputLiteral }

// inputLiteral is optimizer.InputLiteral. The text is in the ISO style, which
// reads the same under every DateStyle.
func inputLiteral(env partition.Env, typ string, typmod int64, text string, pos int) (out string, ok bool, err error) {
	defer func() {
		if recover() != nil {
			out, ok, err = "", false, nil // the plan evaluates the literal
		}
	}()
	elem, isArray := strings.CutSuffix(typ, "[]")
	if trimmed := strings.TrimSpace(text); isArray && !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return "", false, &optimizer.PlanError{Pos: pos, Code: "22P02", Message: fmt.Sprintf("malformed array literal: %q", text),
			Detail: `Array value must start with "{" or dimension information.`}
	}
	if typ == "inet" || typ == "cidr" {
		out, e := normalizeInetCidrText(text, typ == "cidr")
		if e != nil {
			return "", false, &optimizer.PlanError{Pos: pos, Code: e.Code, Message: e.Message, Detail: e.Detail}
		}
		return out, true, nil
	}
	var d Datum
	if typmod != 0 {
		d, err = applyIntervalCastTypmod(env.(*Context), NewStringDatum(text), typmod, pos)
	} else {
		d, err = typedFieldInput(env.(*Context), catalog.Type{Name: elem, IsArray: isArray}, text, pos)
	}
	if e, isExec := err.(*ExecError); isExec {
		switch {
		case strings.HasPrefix(e.Code, "0A"), strings.HasPrefix(e.Code, "XX"), e.Code == "":
			return "", false, nil
		}
		return "", false, &optimizer.PlanError{Pos: pos, Code: e.Code, Message: e.Message, Detail: e.Detail, Hint: e.Hint, Context: e.Context}
	} else if err != nil {
		return "", false, nil
	}
	if d.Kind == KindBytes { // the bytes themselves would be read a second time
		return byteaOutMode(d.BytesValue(), "hex"), true, nil
	}
	if d.Kind == KindBool {
		if d.BoolValue() {
			return "t", true, nil
		}
		return "f", true, nil
	}
	return d.Format(), true, nil
}

// checkLiterals refuses a condition kept as text that has a literal which is not
// valid for its type.
func checkLiterals(ctx *Context, sql, name string, cols []catalog.Column) error {
	if !strings.Contains(sql, "'") {
		return nil
	}
	e, err := parser.ParseExpr(sql)
	if err != nil {
		return nil
	}
	s := tableScope("CHECK", name, cols)
	_, err = optimizer.ResolveExprOver(e, ctxPlanCatalog(ctx), s.construct, s.tables, s.aliases)
	var pe *optimizer.PlanError
	if optimizer.IsLiteralError(err) && errors.As(err, &pe) {
		// The position is in this text, not in the statement.
		return &ExecError{Code: pe.Code, Message: pe.Message, Detail: pe.Detail, Hint: pe.Hint}
	}
	return nil
}
