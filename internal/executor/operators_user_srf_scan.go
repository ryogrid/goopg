package executor

import (
	"cmp"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// userSrfScanOp executes a user-defined SETOF function in the FROM clause.
// It calls evalSQLFunctionSetof / evalPLpgSQLFunctionSetof and emits each
// returned value as one row. M0097-0153.
type userSrfScanOp struct {
	plan      *optimizer.UserSrfScan
	ctx       *Context
	outerSlot SlotView
	rows      materialBuffer
	records   bool // the rows of rows have the columns of the output
	n, idx    int
}

func newUserSrfScanOp(p *optimizer.UserSrfScan) *userSrfScanOp {
	return &userSrfScanOp{plan: p}
}

func (o *userSrfScanOp) Schema() optimizer.Schema {
	return o.plan.Output()
}

// BindLateralOuter binds the outer row's slot for lateral arg evaluation.
// Called by joinOp before each per-outer-row Open when this scan sits on the
// right of a Join.Lateral == true (e.g. `FROM t, LATERAL f(t.col)` for a
// user-defined SETOF function). Mirrors pgGetSequenceDataOp. M0134-0126.
func (o *userSrfScanOp) BindLateralOuter(slot SlotView) { o.outerSlot = slot }

func (o *userSrfScanOp) Open(ctx *Context) error {
	o.ctx = ctx
	r := o.plan.Routine
	if err := checkRoutineExecute(ctx, r, r.Name); err != nil {
		return err
	}
	args := make([]Datum, len(o.plan.Args))
	for i, argExpr := range o.plan.Args {
		d, err := evalExprSlot(argExpr, o.outerSlot, ctx)
		if err != nil {
			return err
		}
		args[i] = d
	}
	o.rows.refill(ctx)
	o.records, o.n, o.idx = o.plan.RecordColumns != nil || r.Language == "c" || r.Language == "internal", 0, 0
	var err error
	switch {
	case o.plan.RecordColumns != nil:
		o.n, err = callRecordFunction(ctx, r, args, o.plan.RecordColumns, o.plan.Pos(), &o.rows.tupleStore)
		return err
	case r.Language == "internal":
		var rows []Row
		rows, err = builtinSRFRows(ctx, cmp.Or(r.Body, r.Name), args)
		if len(rows) == 0 && !r.ReturnsSet {
			rows = []Row{make(Row, len(o.plan.Output()))}
		}
		for _, row := range rows {
			if err == nil {
				err = o.rows.append(row)
			}
		}
	case r.Language == "c":
		var rows []Row
		rows, err = evalCFunctionSetof(r, args, ctx)
		for _, row := range rows {
			if err == nil {
				err = o.rows.append(row)
			}
		}
	case r.Language == "plpgsql":
		err = evalPLpgSQLFunctionSetof(r, args, ctx, o.plan.Pos(), &o.rows.tupleStore)
	default:
		err = evalSQLFunctionSetof(r, args, ctx, o.plan.Pos(), &o.rows.tupleStore)
	}
	o.n = o.rows.count
	return err
}

func (o *userSrfScanOp) Close() error {
	o.rows.close()
	return nil
}

func (o *userSrfScanOp) Next() (TupleSlot, error) {
	if o.idx >= o.n {
		return nil, EOF
	}
	stored, err := o.rows.rowAt(o.idx)
	if err != nil {
		return nil, err
	}
	o.idx++
	sch := o.Schema()
	if o.records {
		return asSlot(sch, stored), nil
	}
	d := stored[0]
	// The datum of a row is a composite text "(v1,v2,...)" — decompose it into
	// individual column values.
	if o.plan.Row && d.Kind == KindNull {
		return asSlot(sch, make(Row, len(sch))), nil
	}
	if o.plan.Row && d.Kind == KindString {
		row, err := functionResultRow(o.ctx, d.StringValue(), sch)
		if err != nil {
			return nil, err
		}
		return asSlot(sch, row), nil
	}
	return asSlot(sch, stored), nil
}

// functionResultRow is the columns of a function's record, as values of their
// types: as text, amounts would sort 11 before 2.
func functionResultRow(ctx *Context, text string, sch optimizer.Schema) (Row, error) {
	row := decomposeCompositeText(text, len(sch))
	for i := range row {
		if t := sch[i].Type; t.Name != "" && t.Name != "record" && t.Name != "unknown" {
			var err error
			if row[i], err = CoerceParamToDeclaredType(row[i], valueTypeName(t), ctx); err != nil {
				return nil, err
			}
		}
	}
	return row, nil
}

// valueTypeName is the name of t without its length, for a cast to it.
func valueTypeName(t catalog.Type) string {
	name, isArray := strings.CutSuffix(t.Name, "[]")
	if len(t.Args) > 0 && (name == "char" || name == "character") {
		name = "bpchar" // char(n); "char" alone is the type of one byte
	}
	if t.IsArray || isArray {
		name += "[]"
	}
	return name
}

// decomposeCompositeText splits a PostgreSQL composite literal "(v1,v2,...)"
// into n Datum values. Empty fields become NullDatum.
func decomposeCompositeText(s string, n int) Row {
	// record_in's tokenizer: quoted fields may hold commas, parentheses and
	// doubled quotes (M0146-0165).
	if fields, nulls, err := parseRecordText(s); err == nil {
		row := make(Row, n)
		for i := range row {
			if i < len(fields) && !nulls[i] {
				row[i] = NewStringDatum(fields[i])
			} else {
				row[i] = NullDatum
			}
		}
		return row
	}
	// Strip outer parens.
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		s = s[1 : len(s)-1]
	}
	// Simple comma-split (no quoted-string handling — sufficient for
	// text/int/regclass values that don't contain commas).
	parts := strings.SplitN(s, ",", n)
	row := make(Row, n)
	for i := range row {
		if i < len(parts) && parts[i] != "" {
			row[i] = NewStringDatum(parts[i])
		} else {
			row[i] = NullDatum
		}
	}
	return row
}
