package executor

// operators_project_set.go — ProjectSet operator: evaluate one set-returning
// function call per child row and emit each row of its composite result as
// one output row. Closes the libpqrcv `fetch_table_list` probe-survival gap
// for the goopg primary + PG subscriber path: the probe shape
// `(pg_get_publication_tables(VARIADIC array_agg(pubname::text))).*` plans
// as `Aggregate → ProjectSet(srf(<agg-output-col>))` and ProjectSet expands
// the SRF's three-column composite over each child row. M0103-0008.
//
// M0097-0045: Extended to handle generate_series() in SELECT target list.
// When plan.SrfCols is non-empty, the operator expands each SRF per child
// row and zips multiple SRFs together (parallel expansion with NULL padding).

import (
	"cmp"
	"math"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
)

type projectSetOp struct {
	plan   *optimizer.ProjectSet
	child  Operator
	schema optimizer.Schema

	ctx  *Context
	rows []Row
	pos  int
	user []materialBuffer // the results of the functions of UserSrfCols

	// next returns the next row that the current input row expands to, or nil
	// after the last one. nil: another input row is needed (SELECT-list mode).
	next func() (Row, error)
}

func newProjectSetOp(p *optimizer.ProjectSet, child Operator) *projectSetOp {
	return &projectSetOp{plan: p, child: child, schema: p.Output()}
}

func (o *projectSetOp) Schema() optimizer.Schema { return o.schema }

func (o *projectSetOp) Open(ctx *Context) error {
	o.ctx = ctx
	o.rows = nil
	o.pos = 0
	o.next = nil
	for _, c := range o.plan.UserSrfCols {
		if err := checkRoutineExecute(ctx, c.Routine, c.Routine.Name); err != nil {
			return err
		}
	}
	if err := o.child.Open(ctx); err != nil {
		return err
	}

	// SELECT-list SRF mode: generate_series() / unnest() / regexp_matches() / user SETOF functions in target list.
	if o.selectListMode() {
		return nil
	}

	// Legacy composite-SRF mode (pg_get_publication_tables).
	for {
		slot, err := o.child.Next()
		if err == EOF {
			break
		}
		if err != nil {
			return err
		}
		row := slotRow(slot)
		args := make([]Datum, 0, len(o.plan.SrfArgs))
		for _, a := range o.plan.SrfArgs {
			d, err := evalExpr(a, row, ctx)
			if err != nil {
				return err
			}
			args = append(args, d)
		}
		switch o.plan.SrfName {
		case "pg_get_publication_tables":
			sub, err := buildPgGetPublicationTablesRows(ctx, args)
			if err != nil {
				return err
			}
			o.rows = append(o.rows, sub...)
		default:
			return &ExecError{Code: "0A000",
				Message: "ProjectSet: unsupported set-returning function " + o.plan.SrfName}
		}
	}
	return nil
}

// selectListMode reports set-returning functions in the select list.
func (o *projectSetOp) selectListMode() bool {
	return len(o.plan.SrfCols) > 0 || len(o.plan.UnnestCols) > 0 || len(o.plan.RegexpMatchesCols) > 0 || len(o.plan.UserSrfCols) > 0
}

// expand evaluates the set-returning functions for one input row and returns
// the function that makes the output rows, one for each step; a function that
// has fewer rows than another gives NULLs.
//
// ExecProjectSRF (nodeProjectSet.c) goes over the target list once for each
// output row, and once more to find that all functions are done. So the other
// entries are evaluated for each output row, when it is asked for, and at the
// end: a volatile one such as a serial column's nextval() DEFAULT yields a
// fresh value on each row (`INSERT … VALUES (DEFAULT, generate_series(1,3))`
// inserts ids 1..3). M0149-0104.
func (o *projectSetOp) expand(slot TupleSlot, ctx *Context) (func() (Row, error), error) {
	childRow := slotRow(slot)
	n := len(o.plan.OtherExprs)
	others := func(out Row) error {
		for j, expr := range o.plan.OtherExprs {
			if expr == nil {
				continue // SRF slot
			}
			d, err := evalExpr(expr, childRow, ctx)
			if err != nil {
				return err
			}
			out[j] = d
		}
		return nil
	}
	first := make(Row, n)
	if err := others(first); err != nil {
		return nil, err
	}

	// Evaluate each generate_series SRF and collect series values.
	type seriesResult struct {
		colIdx  int
		vals    []int64
		datums  []Datum // the numeric and timestamp forms
		wrapped bool    // raw value goes into the eval row, not the output row
	}
	genResults := make([]seriesResult, len(o.plan.SrfCols))
	maxLen := 0
	for k, sc := range o.plan.SrfCols {
		args, isNull, err := evalSeriesArgs(sc.Start, sc.Stop, sc.Step, sc.Zone, slot, ctx)
		if err != nil {
			return nil, err
		}
		if isNull { // the functions are strict: an empty series
			genResults[k] = seriesResult{colIdx: sc.ColIdx, wrapped: sc.Wrapped}
			continue
		}
		if !seriesIsInteger(sc.Type) {
			series, err := newDatumSeries(sc.Type, args, sc.Step != nil, sc.Zone != nil, ctx)
			if err != nil {
				return nil, err
			}
			var datums []Datum
			for {
				val, ok, err := series.next()
				if err != nil {
					return nil, err
				}
				if !ok {
					break
				}
				datums = append(datums, val)
			}
			genResults[k] = seriesResult{colIdx: sc.ColIdx, datums: datums, wrapped: sc.Wrapped}
			maxLen = max(maxLen, len(datums))
			continue
		}
		start, _ := datumInt64(args[0])
		stop, _ := datumInt64(args[1])
		step := int64(1)
		if sc.Step != nil {
			step, _ = datumInt64(args[2])
		}
		// review/260831-2 EO2-3: a zero step used to yield an empty
		// series instead of PG's error, and `v += step` wraps at the
		// int64 ceiling — the wrapped value is back inside the bounds, so
		// the loop appended forever and the backend grew without limit.
		// PG raises for step 0 (int8.c generate_series_int8,
		// ERRCODE_INVALID_PARAMETER_VALUE) and ends the series when the
		// addition overflows (pg_add_s64_overflow).
		if step == 0 {
			return nil, &ExecError{Code: "22023", Message: "step size cannot equal zero"}
		}
		var vals []int64
		if step > 0 {
			for v := start; v <= stop; v += step {
				vals = append(vals, v)
				if v > math.MaxInt64-step {
					break
				}
			}
		} else {
			for v := start; v >= stop; v += step {
				vals = append(vals, v)
				if v < math.MinInt64-step {
					break
				}
			}
		}
		genResults[k] = seriesResult{colIdx: sc.ColIdx, vals: vals, wrapped: sc.Wrapped}
		if len(vals) > maxLen {
			maxLen = len(vals)
		}
	}

	// Evaluate unnest(array) SRF columns. M0097-0106.
	type unnestResult struct {
		colIdx  int
		vals    []Datum
		wrapped bool // raw element goes into the eval row (M0149-0001h1a78)
	}
	unnestResults := make([]unnestResult, len(o.plan.UnnestCols))
	for k, uc := range o.plan.UnnestCols {
		var vals []Datum
		arrD := NullDatum
		var err error
		if split, ok := uc.ArrExpr.(*optimizer.FuncCall); ok && uc.FuncName == "regexp_split_to_table" {
			vals, err = evalRegexpSplitToTable(childRow, ctx, split.Collation, split.Args)
		} else {
			arrD, err = evalExpr(uc.ArrExpr, childRow, ctx)
		}
		if err != nil {
			return nil, err
		}
		if !arrD.IsNull() {
			// Use expandArrayDatum for multi-dimensional array flattening (PG semantics).
			elems, err := unnestDatum(ctx, uc.ArrExpr, arrD)
			if err != nil {
				return nil, err
			}
			elem := elemType(optimizer.ExprType(uc.ArrExpr)).Name
			for _, d := range elems {
				d = coerceUnnestElem(ctx, d, elem)
				if !d.IsNull() && uc.CastType != "" {
					// Apply element-level cast when unnest(...)::type syntax used. M0097-0035.
					if cd, cerr := evalCastTyped(d, uc.CastType, elem, 0, ctx); cerr == nil {
						d = cd
					}
				}
				vals = append(vals, d)
			}
		}
		unnestResults[k] = unnestResult{colIdx: uc.ColIdx, vals: vals, wrapped: uc.Wrapped}
		if len(vals) > maxLen {
			maxLen = len(vals)
		}
	}

	// Evaluate regexp_matches(string, pattern[, flags]) SRF columns. Each
	// step's value is one WHOLE match's capture-group array (not one
	// flattened element like unnest), one row per match with the 'g'
	// flag. M0122-0002.
	type regexpMatchesResult struct {
		colIdx  int
		vals    []Datum
		wrapped bool // raw value goes into the eval row (M0149-0001h1a78)
	}
	regexpMatchesResults := make([]regexpMatchesResult, len(o.plan.RegexpMatchesCols))
	for k, rc := range o.plan.RegexpMatchesCols {
		vals, rmErr := evalRegexpMatchesSRF(childRow, ctx, rc.Collation, []optimizer.Expr{rc.StringExpr, rc.PatternExpr, rc.FlagsExpr})
		if rmErr != nil {
			return nil, rmErr
		}
		regexpMatchesResults[k] = regexpMatchesResult{colIdx: rc.ColIdx, vals: vals, wrapped: rc.Wrapped}
		if len(vals) > maxLen {
			maxLen = len(vals)
		}
	}

	// Evaluate user-defined SETOF SQL functions. M0097-0020.
	type userSrfResult struct {
		colIdx  int
		vals    []Datum
		rows    *materialBuffer // in place of vals
		wrapped bool            // raw value goes into the eval row (M0149-0001h1a78)
	}
	if o.user == nil {
		o.user = make([]materialBuffer, len(o.plan.UserSrfCols))
	}
	userResults := make([]userSrfResult, len(o.plan.UserSrfCols))
	for k, usc := range o.plan.UserSrfCols {
		args := make([]Datum, len(usc.Args))
		for j, arg := range usc.Args {
			d, err := evalExpr(arg, childRow, ctx)
			if err != nil {
				return nil, err
			}
			args[j] = d
		}
		var (
			vals   []Datum
			rows   *materialBuffer
			srfErr error
		)
		if usc.Routine.OID == 0 && optimizer.IsPopulateRecordFunc(usc.Routine.Name) {
			vals, srfErr = populateRecordValues(ctx, usc.Routine.Name, usc.Args[0], args)
		} else if strings.EqualFold(usc.Routine.Language, "internal") {
			vals, srfErr = builtinSRFSetofValues(cmp.Or(usc.Routine.Body, usc.Routine.Name), args, ctx)
		} else if strings.EqualFold(usc.Routine.Language, "c") {
			var rows []Row
			rows, srfErr = evalCFunctionSetof(usc.Routine, args, ctx)
			for _, r := range rows {
				if len(r) == 1 {
					vals = append(vals, r[0])
				} else {
					vals = append(vals, NewStringDatum(recordText(r)))
				}
			}
		} else {
			rows = &o.user[k]
			rows.refill(ctx)
			if strings.EqualFold(usc.Routine.Language, "plpgsql") {
				srfErr = evalPLpgSQLFunctionSetof(usc.Routine, args, ctx, usc.FuncPos, &rows.tupleStore)
			} else {
				srfErr = evalSQLFunctionSetof(usc.Routine, args, ctx, usc.FuncPos, &rows.tupleStore)
			}
			maxLen = max(maxLen, rows.count)
		}
		if srfErr != nil {
			return nil, srfErr
		}
		userResults[k] = userSrfResult{colIdx: usc.ColIdx, vals: vals, rows: rows, wrapped: usc.Wrapped}
		if len(vals) > maxLen {
			maxLen = len(vals)
		}
	}

	hasWrappers := len(o.plan.Wrappers) > 0
	step := -1
	return func() (Row, error) {
		step++
		outRow := first
		if step > 0 {
			outRow = make(Row, n)
			if err := others(outRow); err != nil {
				return nil, err
			}
		}
		if step >= maxLen {
			return nil, nil
		}
		// Eval row for nested-SRF wrappers: child row in [0:ChildWidth),
		// wrapped-SRF per-step raw values in the temp slots above. M0118-0008.
		var evalRow Row
		if hasWrappers {
			evalRow = make(Row, o.plan.EvalRowWidth)
			copy(evalRow, childRow)
		}
		for _, sr := range genResults {
			var val Datum
			if step < len(sr.datums) {
				val = sr.datums[step]
			} else if step < len(sr.vals) {
				val = NewIntDatum(sr.vals[step])
			} else {
				val = Datum{} // NULL
			}
			if sr.wrapped {
				evalRow[sr.colIdx] = val
			} else {
				outRow[sr.colIdx] = val
			}
		}
		for _, unnr := range unnestResults {
			val := Datum{} // NULL
			if step < len(unnr.vals) {
				val = unnr.vals[step]
			}
			if unnr.wrapped {
				evalRow[unnr.colIdx] = val
			} else {
				outRow[unnr.colIdx] = val
			}
		}
		for _, ur := range userResults {
			val := Datum{} // NULL
			if step < len(ur.vals) {
				val = ur.vals[step]
			} else if ur.rows != nil && step < ur.rows.count {
				row, err := ur.rows.rowAt(step)
				if err != nil {
					return nil, err
				}
				val = row[0]
			}
			if ur.wrapped {
				evalRow[ur.colIdx] = val
			} else {
				outRow[ur.colIdx] = val
			}
		}
		for _, rmr := range regexpMatchesResults {
			val := Datum{} // NULL
			if step < len(rmr.vals) {
				val = rmr.vals[step]
			}
			if rmr.wrapped {
				evalRow[rmr.colIdx] = val
			} else {
				outRow[rmr.colIdx] = val
			}
		}
		// Apply nested-SRF wrappers: each reads its SRF's per-step value
		// from evalRow and writes the enclosing scalar result. M0118-0008.
		for _, w := range o.plan.Wrappers {
			d, werr := evalExpr(w.Expr, evalRow, ctx)
			if werr != nil {
				return nil, werr
			}
			outRow[w.OutCol] = d
		}
		return outRow, nil
	}, nil
}

func (o *projectSetOp) Close() error {
	for i := range o.user {
		o.user[i].close()
	}
	return o.child.Close()
}

func (o *projectSetOp) Next() (TupleSlot, error) {
	for o.selectListMode() {
		if o.next != nil {
			row, err := o.next()
			if err != nil {
				return nil, err
			}
			if row != nil {
				return SlotFromRow(nil, row), nil
			}
			o.next = nil
		}
		slot, err := o.child.Next()
		if err != nil {
			return nil, err
		}
		if o.next, err = o.expand(slot, o.ctx); err != nil {
			return nil, err
		}
	}
	if o.pos >= len(o.rows) {
		return nil, EOF
	}
	row := o.rows[o.pos]
	o.pos++
	return SlotFromRow(nil, row), nil
}
