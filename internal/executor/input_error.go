package executor

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// inputError is pg_input_is_valid_common (misc.c): the error of the input function of the
// type that typeText names, nil if it accepts text. The value goes the way of a field in
// COPY, which applies a type modifier as the input functions do: without the cuts of a cast.
func inputError(ctx *Context, text, typeText string) (*ExecError, error) {
	if strings.TrimSpace(typeText) == "" {
		return nil, &ExecError{Code: "42601", Message: "invalid type name \"" + typeText + "\""}
	}
	t, err := parser.ParseTypeName(typeText)
	if err != nil {
		return nil, typeNameError(err, typeText)
	}
	if err := typenameType(ctx, t, 0); err != nil {
		return nil, err
	}
	typ := catalog.Type{Name: t.Name, IsArray: t.IsArray, Args: t.Args}
	if t.Schema != "" && t.Schema != "pg_catalog" {
		typ.Name = t.Schema + "." + t.Name
	}
	domain, err := domainOfType(ctx, typ.Name)
	if err != nil {
		return nil, err
	}
	if domain != nil && !typ.IsArray {
		_, err = typedFieldInput(ctx, typ, text, 0)
	} else {
		c := &CopyFromExecutor{ctx: ctx, plan: &optimizer.Copy{Table: &catalog.Table{}, ColumnIndex: []int{0}},
			cols: []catalog.Column{{Type: typ}}}
		var inputs []copyInput
		if inputs, err = c.columnInputs(); err == nil {
			_, err = c.input(&inputs[0], copyField{bytes: []byte(text)}, timeZoneFromCtx(ctx), dateInputFromCtx(ctx).order)
		}
	}
	var ee *ExecError
	if !errors.As(err, &ee) {
		return nil, err
	}
	switch {
	case ee.Code == "", strings.HasPrefix(ee.Code, "0A"), strings.HasPrefix(ee.Code, "XX"), strings.HasPrefix(ee.Code, "57"):
		return nil, err // not about the value
	}
	return ee, nil
}

func typeNameError(err error, typeText string) error {
	var se *parser.SyntaxError
	if !errors.As(err, &se) {
		return err
	}
	out := &ExecError{Code: cmp.Or(se.Code, "42601"), Message: se.Message}
	if !se.Raw {
		out.Message = fmt.Sprintf("syntax error at or near \"%s\"", se.Message)
	}
	if out.Code == "42601" {
		out.Context = "invalid type name \"" + typeText + "\""
	}
	return out
}
