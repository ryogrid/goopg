package executor

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"
	"unsafe"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// copyPosition is what CopyFromErrorCallback reports.
type copyPosition struct {
	lineNo int64  // PostgreSQL's cur_lineno
	line   []byte // the current record of a text format, nil if it is not known
	column string // the column whose input function runs
	value  []byte // its text, nil for null
	table  bool   // only the name of the table
}

// errContext is CopyFromErrorCallback.
func (c *CopyFromExecutor) errContext(_ *Context, ee *ExecError) string {
	ee.Pos = 0
	p := &c.at
	if p.table {
		return "COPY " + c.plan.Table.Name
	}
	at := fmt.Sprintf("COPY %s, line %d", c.plan.Table.Name, p.lineNo)
	switch {
	case c.binary && p.column != "":
		return at + ", column " + p.column
	case c.binary:
		return at
	case p.column != "" && p.value == nil:
		return fmt.Sprintf("%s, column %s: null input", at, p.column)
	case p.column != "":
		return fmt.Sprintf("%s, column %s: \"%s\"", at, p.column, copyDisplay(p.value))
	case p.line != nil:
		return fmt.Sprintf("%s: \"%s\"", at, copyDisplay(p.line))
	}
	return at
}

// inContext runs f with the position of the COPY on the error context stack.
func (c *CopyFromExecutor) inContext(f func() error) error {
	c.entry = errContextEntry{outer: c.ctx.errContexts, errContexter: c}
	c.ctx.errContexts = &c.entry
	defer func() { c.ctx.errContexts = c.entry.outer }()
	return c.ctx.withErrContext(f())
}

// begin is the part of CopyFrom before its loop. The client already sends the data.
func (c *CopyFromExecutor) begin() error {
	if c.stmtBegun {
		return nil
	}
	if err := c.refuseFreeze(); err != nil {
		return err
	}
	return c.beginStatement()
}

// copyInput is the input function of a listed column.
type copyInput struct {
	col    int
	cast   string        // the type to cast the text to; "" if copyTextToDatum knows it
	coerce bool          // the type modifier, or a type of the catalog
	check  bool          // what goopg finds out when it stores the value
	maxLen int           // of a string: a shorter one needs no check
	domain *domainColumn // its constraints
	plain  bool          // none of these but maxLen
	limit  int64         // numeric(p,s): values of scale s below it fit
	scale  int16
}

// textInputTypes are the types whose value goopg does not keep as the input text.
var textInputTypes = map[string]bool{
	"float4": true, "real": true, "float8": true, "double precision": true, "uuid": true, "json": true, "jsonb": true, "xml": true,
	"inet": true, "cidr": true, "macaddr": true, "macaddr8": true, "oid": true, "bytea": true, "int2vector": true, "oidvector": true,
	"point": true, "lseg": true, "path": true, "box": true, "polygon": true, "line": true, "circle": true,
}

func (c *CopyFromExecutor) columnInputs() ([]copyInput, error) {
	if c.inputs != nil {
		return c.inputs, nil
	}
	domains, err := domainColumns(c.ctx, c.cols)
	if err != nil {
		return nil, err
	}
	tbl := c.plan.Table
	unread := c.plan.Where == nil && len(tbl.Triggers) == 0 && len(tbl.CheckConstraints) == 0 && len(domains) == 0 && c.foreign == nil &&
		tbl.PartitionMethod == "" && tbl.PartitionParentOID == 0 && !slices.ContainsFunc(c.cols, func(col catalog.Column) bool { return col.GeneratedAlways })
	inputs := make([]copyInput, len(c.plan.ColumnIndex))
	for i, ord := range c.plan.ColumnIndex {
		in := copyInput{col: ord}
		col := c.cols[ord]
		_, isEnum := enumInputType(c.ctx, col.Type.Name)
		_, isRecord := compositeCastTarget(c.ctx, columnTypeName(c.ctx, col.Type))
		switch {
		case isRegIdentifierTypeName(col.Type.Name) || isTypmodNumericColumn(col) || isEnum || isRecord || rangeColumnType(c.ctx, col.Type.Name) ||
			isHstoreTypeName(col.Type.Name):
			in.coerce = true
		case col.Type.IsArray:
			in.coerce, in.check = true, true
			if !hasInputValue(col.Type.Name) {
				in.cast = col.Type.Name + "[]"
				if col.Type.Name == "char" && len(col.Type.Args) > 0 { // char(n); "char" is one byte
					in.cast = "bpchar[]"
				}
			}
		case unread && (col.Type.Name == "float8" || col.Type.Name == "float4"):
			in.check = true // the text is stored without a conversion to a Datum
		case textInputTypes[col.Type.Name]:
			in.cast = col.Type.Name
		default:
			switch col.Type.Name {
			case "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "bool", "boolean", "text",
				"date", "timestamp", "timestamptz", "time", "timetz", "interval", "numeric", "decimal", "money":
			case "varchar", "character varying", "bpchar", "char", "character":
				in.check = len(col.Type.Args) > 0 || col.Type.Name == "character"
				if len(col.Type.Args) > 0 {
					in.maxLen = int(col.Type.Args[0])
				}
			default:
				in.check = true
			}
		}
		for j := range domains {
			if domains[j].col == ord {
				in.domain = &domains[j]
			}
		}
		if args := col.Type.Args; isTypmodNumericColumn(col) && args[0] <= 18 && (len(args) == 1 || args[1] >= 0) {
			in.limit = 1
			for range args[0] {
				in.limit *= 10
			}
			if len(args) > 1 {
				in.scale = int16(args[1])
			}
		}
		in.plain = in.cast == "" && !in.coerce && (!in.check || in.maxLen > 0) && in.domain == nil && !col.Type.IsArray
		inputs[i] = in
	}
	c.inputs = inputs
	return inputs, nil
}

// input calls the input function of a column. A NULL has only the check of a domain.
func (c *CopyFromExecutor) input(in *copyInput, f *copyField) (Datum, error) {
	typ := &c.cols[in.col].Type
	if in.plain && !f.isNull {
		switch typ.Name {
		case "numeric":
			if v, scale, ok := parseNumericFastScale(unsafe.String(unsafe.SliceData(f.bytes), len(f.bytes)), -1); ok {
				return Datum{Kind: KindNumeric, Int: v, Scale: scale}, nil
			}
		case "text", "varchar", "character varying", "bpchar", "char", "character":
			if (in.maxLen == 0 || len(f.bytes) <= in.maxLen) && !c.format.csv && !c.binary { // the text is the field's own
				return NewStringDatum(unsafe.String(unsafe.SliceData(f.bytes), len(f.bytes))), nil
			}
		case "timestamp", "date":
			if v, ok := isoDateTime(typ.Name, f.bytes); ok {
				return v, nil
			}
		}
	}
	domain := (*domainChecker)(nil)
	if in.domain != nil {
		domain = in.domain.domain
	}
	if f.isNull {
		if domain != nil {
			return NullDatum, domain.check(c.ctx, NullDatum)
		}
		return NullDatum, nil
	}
	var d Datum
	var err error
	if in.cast != "" {
		d, err = evalCast(NewStringDatum(string(f.bytes)), in.cast, 0, c.ctx)
	} else {
		zone, dateOrder := "", ""
		switch typ.Name {
		case "date", "timestamp", "timestamptz", "time", "timetz":
			zone, dateOrder = timeZoneFromCtx(c.ctx), dateInputFromCtx(c.ctx).order
		}
		d, err = copyTextToDatum(*typ, f.bytes, zone, dateOrder)
		if err == nil && typ.Name == "interval" && !typ.IsArray && d.Kind == KindString { // without a type modifier it is not read yet
			d, err = evalCast(d, "interval", 0, c.ctx)
		}
	}
	if err != nil {
		return d, err
	}
	fits := in.limit > 0 && d.Kind == KindNumeric && !isBigNumeric(d) && d.Scale == in.scale && -in.limit < d.Int && d.Int < in.limit
	if in.coerce && !fits {
		row := Row{d}
		if err := coerceRowForConstraintChecks(c.cols[in.col:in.col+1], row, func(int) bool { return true }, c.ctx, 0); err != nil {
			return d, err
		}
		d = row[0]
	}
	if in.check && (in.maxLen == 0 || len(f.bytes) > in.maxLen) {
		if _, err := encodeValuePGCtx(*typ, d, c.ctx, 0); err != nil {
			return d, err
		}
		if in.maxLen > 0 { // varchar_input cuts spaces at the end
			if r := []rune(d.StringValue()); len(r) > in.maxLen {
				d = NewStringDatum(string(r[:in.maxLen]))
			}
		}
	}
	switch {
	case domain != nil:
		err = domain.check(c.ctx, d)
	case in.domain != nil:
		_, err = typedFieldInput(c.ctx, in.domain.typ, string(d.AppendValueText(nil)), 0)
	}
	return d, err
}

// pushFields is what follows the split of a record: NextCopyFrom, and the rest of
// CopyFrom's loop.
func (c *CopyFromExecutor) pushFields(fields []copyField) error {
	if err := checkInterrupts(c.ctx); err != nil {
		return err
	}
	row := make(Row, len(c.cols))
	for i := range row {
		row[i] = NullDatum
	}
	if len(c.plan.ColumnIndex) == 0 {
		if len(c.at.line) != 0 {
			return copyFormatError(errCopyExtraData)
		}
		return c.storeCopyRow(row)
	}
	switch n := len(c.plan.ColumnIndex); {
	case len(fields) > n:
		return copyFormatError(errCopyExtraData)
	case len(fields) < n:
		return copyFormatError(copyMissingData(c.cols[c.plan.ColumnIndex[len(fields)]].Name))
	}
	inputs, err := c.columnInputs()
	if err != nil {
		return err
	}
	if mask := copyDefaultMask(fields); mask != nil {
		if err := c.checkMarkedDefaults(mask); err != nil {
			return err
		}
	}
	for i := range fields {
		f := &fields[i]
		in := &inputs[i]
		c.at.column, c.at.value = c.cols[in.col].Name, f.bytes
		if f.isNull {
			c.at.value = nil
		} else if c.at.value == nil {
			c.at.value = []byte{}
		}
		if f.isDefault {
			c.at.value = []byte(c.format.defaultStr)
			one := make([]bool, len(fields))
			one[i] = true
			if err = c.fillMarkedDefaults(row, one); err == nil && in.domain != nil {
				err = checkDomainsOf(c.ctx, c.cols, row, func(col *catalog.Column) bool { return col == &c.cols[in.col] })
			}
			if err != nil {
				return c.ctx.withErrContext(err)
			}
			continue
		}
		if row[in.col], err = c.input(in, f); err == nil {
			continue
		}
		var ee *ExecError
		if c.ignore == nil || errors.As(err, &ee) && ee.Code == "57014" {
			return c.ctx.withErrContext(err)
		}
		return c.skipRecord()
	}
	c.at.column, c.at.value = "", nil
	return c.storeCopyRow(row)
}

// skipRecord is ON_ERROR ignore for the current record and column.
func (c *CopyFromExecutor) skipRecord() error {
	defer func() { c.at.column, c.at.value = "", nil }()
	c.ignore.skipped++
	if c.ignore.verbose {
		value := "null input"
		if c.at.value != nil {
			value = "\"" + copyDisplay(c.at.value) + "\""
		}
		c.at.table = true
		c.ctx.AddNotice(fmt.Sprintf("skipping row due to data type incompatibility at line %d for column \"%s\": %s", c.at.lineNo, c.at.column, value))
		c.at.table = false
	}
	if c.ignore.limit > 0 && c.ignore.skipped > c.ignore.limit {
		return c.ctx.withErrContext(&ExecError{Code: "22P02",
			Message: fmt.Sprintf("skipped more than REJECT_LIMIT (%d) rows due to data type incompatibility", c.ignore.limit)})
	}
	return nil
}

// copyFormatError is for a record that cannot be split into the columns.
func copyFormatError(err error) error {
	var ee *ExecError
	if errors.As(err, &ee) {
		return err
	}
	return &ExecError{Code: "22P04", Message: err.Error()}
}

// checkMarkedDefaults refuses the DEFAULT marker for a column without a default.
func (c *CopyFromExecutor) checkMarkedDefaults(mask []bool) error {
	for i, marked := range mask {
		if !marked {
			continue
		}
		ord := c.plan.ColumnIndex[i]
		if col := c.cols[ord]; col.GeneratedAlways || optimizer.ColumnDefault(c.ctx.Catalog, c.plan.Table, ord) == nil {
			return &ExecError{Code: "22P04", Message: "unexpected default marker in COPY data",
				Detail: fmt.Sprintf("Column \"%s\" has no default value.", col.Name)}
		}
	}
	return nil
}

// splitRecord splits the current record of a text format.
func (c *CopyFromExecutor) splitRecord(line []byte) ([]copyField, error) {
	if c.format.csv {
		return parseCopyCsvFields(line, c.format)
	}
	if len(c.plan.ColumnIndex) == 0 {
		return nil, nil
	}
	def := (*string)(nil)
	if c.format.hasDefault {
		def = &c.format.defaultStr
	}
	fields, err := splitCopyTextFieldsDefault(c.fields, line, cmp.Or(c.format.delim, '\t'), c.format.nullStr, def)
	if err == nil {
		c.fields = fields
	}
	return fields, err
}

// checkDomains checks the domains of the columns that no input function has checked.
func (c *CopyFromExecutor) checkDomains(row Row) error {
	if c.hasRowBefore || c.binary {
		return checkDomainConstraintsForRow(c.ctx, c.cols, row)
	}
	if !c.omits {
		return nil
	}
	if c.omitted == nil {
		c.omitted = map[*catalog.Column]bool{}
		for i := range c.cols {
			c.omitted[&c.cols[i]] = c.missing[i]
		}
	}
	return checkDomainsOf(c.ctx, c.cols, row, func(col *catalog.Column) bool { return c.omitted[col] })
}

// isCRLF reports a carriage return at the end of the line.
func isCRLF(line []byte) bool { return bytes.HasSuffix(line, []byte("\r")) }
