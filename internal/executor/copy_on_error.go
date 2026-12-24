package executor

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// copyIgnore is COPY FROM ... ON_ERROR ignore: a row that has a value which
// the input function of its column refuses is skipped.
type copyIgnore struct {
	limit   int64 // REJECT_LIMIT, 0 for none
	skipped int64
	silent  bool
	verbose bool
}

// refuseFreeze has the checks of the relation kind for FREEZE. They come when
// the client already sends the data.
func (c *CopyFromExecutor) refuseFreeze() error {
	if c.lineNo > 1 || !optimizer.CopyFreeze(c.plan.Options) {
		return nil
	}
	switch {
	case c.plan.Table.PartitionMethod != "":
		return &ExecError{Code: "0A000", Message: "cannot perform COPY FREEZE on a partitioned table"}
	case c.plan.Table.ForeignServerName != "":
		return &ExecError{Code: "0A000", Message: "cannot perform COPY FREEZE on a foreign table"}
	}
	return nil
}

func copyIgnoreFrom(options []parser.CopyOption) *copyIgnore {
	ignore := false
	c := &copyIgnore{}
	for _, o := range options {
		switch strings.ToLower(o.Name) {
		case "on_error":
			ignore = strings.EqualFold(o.Value, "ignore")
		case "reject_limit":
			c.limit, _ = strconv.ParseInt(strings.TrimSpace(o.Value), 10, 64) // checked by the planner
		case "log_verbosity":
			c.silent, c.verbose = strings.EqualFold(o.Value, "silent"), strings.EqualFold(o.Value, "verbose")
		}
	}
	if !ignore {
		return nil
	}
	return c
}

func (i *copyIgnore) reportSkipped(ctx *Context) {
	switch {
	case i == nil || i.skipped == 0 || i.silent:
	case i.skipped == 1:
		ctx.AddNotice("1 row was skipped due to data type incompatibility")
	default:
		ctx.AddNotice(fmt.Sprintf("%d rows were skipped due to data type incompatibility", i.skipped))
	}
}

// inputError gives an error from after the split of the current line the
// column, if its input function in PostgreSQL would have raised it.
func (c *CopyFromExecutor) inputError(err error) error {
	var ee *ExecError
	if c.line == nil || len(c.plan.ColumnIndex) == 0 || !errors.As(err, &ee) {
		return err
	}
	var fields []copyField
	var splitErr error
	if c.format.csv {
		fields, splitErr = parseCopyCsvFields(c.line, c.format)
	} else {
		fields, splitErr = splitCopyTextFieldsDefault(c.line, cmp.Or(c.format.delim, '\t'), c.format.nullStr, nil)
	}
	if splitErr != nil || len(fields) != len(c.plan.ColumnIndex) {
		return err
	}
	for i, f := range fields {
		var at *ExecError
		if f.isDefault || !errors.As(c.checkInput(i, f), &at) || at.Code != ee.Code || at.Message != ee.Message {
			continue
		}
		value := "null input"
		if !f.isNull {
			value = "\"" + copyDisplay(f.bytes) + "\""
		}
		return WithErrorContext(err, fmt.Sprintf("%s, column %s: %s", c.copyContext(), c.cols[c.plan.ColumnIndex[i]].Name, value))
	}
	return err
}

// pushFields is what follows the split of a line with ON_ERROR ignore.
func (c *CopyFromExecutor) pushFields(fields []copyField) error {
	cols := c.listedColumns()
	if err := checkCopyFieldCount(fields, cols); err != nil {
		return c.decodeError(err)
	}
	for i, f := range fields {
		if f.isDefault {
			continue
		}
		err := c.checkInput(i, f)
		if err == nil {
			continue
		}
		var ee *ExecError
		if errors.As(err, &ee) && ee.Code == "57014" {
			return err
		}
		c.ignore.skipped++
		value := "null input"
		if !f.isNull {
			value = "\"" + copyDisplay(f.bytes) + "\""
		}
		if c.ignore.verbose {
			c.ctx.AddNotice(fmt.Sprintf("skipping row due to data type incompatibility at line %d for column \"%s\": %s", c.lineNo, cols[i].Name, value))
		}
		if c.ignore.limit > 0 && c.ignore.skipped > c.ignore.limit {
			return &ExecError{Code: "22P02",
				Message: fmt.Sprintf("skipped more than REJECT_LIMIT (%d) rows due to data type incompatibility", c.ignore.limit),
				Context: fmt.Sprintf("%s, column %s: %s", c.copyContext(), cols[i].Name, value)}
		}
		return nil
	}
	src, err := datumsFromCopyFields(fields, cols, timeZoneFromCtx(c.ctx), dateInputFromCtx(c.ctx).order)
	if err != nil {
		return c.decodeError(err)
	}
	return c.atRow(c.insertSourceRow(src, copyDefaultMask(fields)))
}

// checkInput does what the input function of a column does, of which goopg
// has parts in the later steps of a COPY.
func (c *CopyFromExecutor) checkInput(i int, f copyField) error {
	col := c.cols[c.plan.ColumnIndex[i]]
	declared := columnDeclaredType(c.ctx, col)
	if f.isNull {
		return checkNullOf(c.ctx, declared)
	}
	d, err := copyTextToDatum(col.Type, f.bytes, timeZoneFromCtx(c.ctx), dateInputFromCtx(c.ctx).order)
	if err != nil {
		return err
	}
	if col.DeclaredTypeName != "" {
		if _, err := typedFieldInput(c.ctx, declared, string(f.bytes), 0); err != nil {
			return err
		}
	}
	row := Row{d}
	if err := coerceRowForConstraintChecks(c.cols[c.plan.ColumnIndex[i]:][:1], row, func(int) bool { return true }, c.ctx, 0); err != nil {
		return err
	}
	_, err = encodeValuePG(col.Type, row[0])
	return err
}
