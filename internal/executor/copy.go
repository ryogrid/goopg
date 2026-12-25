package executor

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/utils/mb"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// IsBinaryFormat reports whether the COPY options select binary format.
// Recognises `FORMAT binary` (new-style) and bare `BINARY` keyword (legacy).
func IsBinaryFormat(opts []parser.CopyOption) bool {
	for _, o := range opts {
		if strings.EqualFold(o.Name, "format") && strings.EqualFold(o.Value, "binary") {
			return true
		}
		if strings.EqualFold(o.Name, "binary") && o.Bool {
			return true
		}
	}
	return false
}

// RunCopyTo drives a planner.Copy whose Direction is CopyTo. For
// table-form, it builds a SeqScan over plan.Table; for query-form, it
// builds the inner Query subtree. Each visible row is rendered as a
// COPY TEXT line and passed to emit. RunCopyTo returns the number of
// rows emitted.
//
// emit owns the line bytes (no shared backing array) so callers can
// hand the slice straight to the wire-protocol writer without copying.
//
// The executor opens the source operator on the supplied ctx; the
// caller must have populated Pool/Catalog/TxnMgr/Tx/Snap when the
// source touches storage. Query-form expressions that don't touch
// storage (e.g. `COPY (SELECT 1) TO STDOUT`) work with a bare
// NewContext().
// RunCopyTo drives a planner.Copy whose Direction is CopyTo.
// When the plan's options select binary format, it emits the 19-byte
// PGCOPY header, binary rows, and the 2-byte trailer; otherwise it
// emits text rows (one per call to emit). Returns the row count and
// whether binary format was selected (so the caller can set the
// wire-protocol format code accordingly).
func RunCopyTo(ctx *Context, plan *optimizer.Copy, emit func([]byte) error) (count int64, binary bool, err error) {
	if plan == nil || plan.Direction != optimizer.CopyTo {
		return 0, false, &ExecError{Code: "XX000", Message: "RunCopyTo: plan is nil or not CopyTo"}
	}
	if err := rejectFileEndpoint(plan); err != nil {
		return 0, false, err
	}
	return runCopyToCore(ctx, plan, emit)
}

// The predefined roles that COPY with a file or a program needs.
const (
	rolePgReadServerFiles      uint32 = 4569
	rolePgWriteServerFiles     uint32 = 4570
	rolePgExecuteServerProgram uint32 = 4571
)

// CheckCopyServerAccess is the first step of DoCopy (copy.c): COPY with a file
// or a program of the server is only for roles with the privileges of a
// predefined role. It comes before the relation and the query are looked at, so
// callers run it before they plan the statement.
func CheckCopyServerAccess(ctx *Context, s *parser.CopyStmt) error {
	role, name, message, detail := rolePgExecuteServerProgram, "pg_execute_server_program",
		"permission denied to COPY to or from an external program", "COPY to or from an external program"
	switch {
	case s.Endpoint == parser.CopyEndpointProgram:
	case s.Endpoint != parser.CopyEndpointFile:
		return nil
	case s.Direction == parser.CopyFrom:
		role, name, message, detail = rolePgReadServerFiles, "pg_read_server_files", "permission denied to COPY from a file", "COPY from a file"
	default:
		role, name, message, detail = rolePgWriteServerFiles, "pg_write_server_files", "permission denied to COPY to a file", "COPY to a file"
	}
	if im, ok := underlyingInMemory(ctx.Catalog); ok && im.HasPrivsOfRole(currentRoleOID(im, ctx), role) {
		return nil
	}
	return &ExecError{Code: "42501", Message: message,
		Detail: fmt.Sprintf("Only roles with privileges of the \"%s\" role may %s.", name, detail),
		Hint:   "Anyone can COPY to stdout or from stdin. psql's \\copy command also works for anyone."}
}

// RunCopyToFile implements server-side `COPY ... TO 'filepath'`: it opens
// the file for writing and drives the same row-encoding path RunCopyTo
// uses for STDOUT, so the two endpoints stay byte-for-byte identical
// (aside from the wire CopyData framing, which a real file has no need
// of). Mirrors RunCopyFromFile's counterpart on the read side. M0134-0107.
func RunCopyToFile(ctx *Context, plan *optimizer.Copy) (int64, error) {
	if plan == nil || plan.Direction != optimizer.CopyTo {
		return 0, &ExecError{Code: "XX000", Message: "RunCopyToFile: plan is nil or not CopyTo"}
	}
	if plan.Endpoint != optimizer.CopyEndpointFile || plan.Filename == "" {
		return 0, &ExecError{Code: "XX000", Message: "RunCopyToFile: not a file endpoint"}
	}
	f, err := openCopyFile(plan)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	w := bufio.NewWriter(f)
	count, _, err := runCopyToCore(ctx, plan, func(line []byte) error {
		_, werr := w.Write(line)
		return werr
	})
	if err != nil {
		return count, err
	}
	if ferr := w.Flush(); ferr != nil {
		return count, &ExecError{Code: "58030", Pos: plan.Pos(), Message: fmt.Sprintf("could not write to file \"%s\": %s", plan.Filename, ferr)}
	}
	return count, nil
}

func runCopyToCore(ctx *Context, plan *optimizer.Copy, emit func([]byte) error) (count int64, binary bool, err error) {
	binary = IsBinaryFormat(plan.Options)
	var format copyToFormat
	if !binary {
		format = copyToFormatFromOptions(plan.Options)
	}
	src, cols, projection, buildErr := buildCopySource(plan)
	if buildErr != nil {
		return 0, binary, buildErr
	}
	if openErr := src.Open(ctx); openErr != nil {
		_ = src.Close()
		return 0, binary, openErr
	}
	defer src.Close()

	if binary {
		for _, c := range cols {
			if err := checkBinaryBase(ctx, c, true); err != nil {
				return 0, true, err
			}
		}
		hdr := CopyBinaryHeader()
		if err := emit(hdr); err != nil {
			return 0, true, err
		}
	} else if format.hasHeader() {
		line := format.appendHeader(nil, cols)
		if err := emit(line); err != nil {
			return 0, false, err
		}
	}

	out := NewRowOutput(ctx, len(cols), func(i int) catalog.Type { return cols[i].Type })
	var buf []byte
	for {
		slot, nextErr := src.Next()
		if nextErr == EOF {
			break
		}
		if nextErr != nil {
			return count, binary, nextErr
		}
		row := slotRow(slot)
		if projection != nil {
			projected := make(Row, len(projection))
			for i, idx := range projection {
				projected[i] = row[idx]
			}
			row = projected
		}
		buf = buf[:0]
		var encErr error
		switch {
		case binary:
			buf, encErr = AppendCopyBinaryRow(ctx, buf, row, cols)
		case format.csv:
			buf, encErr = appendCopyCsvRow(buf, row, cols, format, out)
		default:
			delim, nullStr := format.delim, format.nullStr
			if delim == 0 {
				delim = '\t'
			}
			buf, encErr = appendCopyTextRow(buf, row, out, delim, nullStr)
		}
		if encErr != nil {
			return count, binary, encErr
		}
		// Hand a copy to emit so callers can keep references safely.
		line := make([]byte, len(buf))
		copy(line, buf)
		if err := emit(line); err != nil {
			return count, binary, err
		}
		count++
	}

	if binary {
		trailer := AppendCopyBinaryTrailer(nil)
		if err := emit(trailer); err != nil {
			return count, true, err
		}
	}
	return count, binary, nil
}

// CopyFromExecutor receives COPY TEXT or COPY BINARY data from the wire
// and writes it through the heap-write path.
//
// Text path: the wire layer splits CopyData payloads on '\n' and calls PushLine.
// Binary path: the wire layer accumulates CopyData payloads and calls PushBinaryData.
type CopyFromExecutor struct {
	ignore  *copyIgnore
	leaves routedLeaves
	ctx    *Context
	plan   *optimizer.Copy
	cols   []catalog.Column // table's full column list, in declared order
	rowsIn int64
	// defaults holds, per column, the resolved DEFAULT expression of a
	// column the COPY column list omits (nil otherwise). Resolved once per
	// statement and evaluated per row through the full evaluator, as PG's
	// BeginCopyFrom prepares defexprs — so a volatile default such as
	// random() or clock_timestamp() gets a fresh value per row (M0146-0054).
	defaults []optimizer.Expr
	// markedDefaults caches the resolved DEFAULT of each listed column a
	// DEFAULT marker has filled (COPY FROM ... DEFAULT 'string').
	markedDefaults map[int]optimizer.Expr
	// Trigger state (M0146-0055). PG's CopyFrom fires BEFORE STATEMENT
	// before the first row, BEFORE ROW per row (ExecBRInsertTriggers,
	// which may suppress the row), queues AFTER ROW events and fires them,
	// then AFTER STATEMENT, when the statement ends (AfterTriggerEndQuery).
	// hasRowBefore / hasStmtTriggers are computed once;
	// stmtBegun / stmtEnded make the statement-level hooks fire exactly
	// once whichever entry point (text, binary trailer, Finish) reaches
	// them; after holds the events of the stored rows for the AFTER ROW
	// triggers and the foreign keys.
	hasRowBefore    bool
	hasStmtTriggers bool
	insteadOf bool // INSTEAD OF INSERT triggers of a view take the rows
	stmtBegun       bool
	stmtEnded       bool
	after           afterTriggerQuery
	at     copyPosition
	entry  errContextEntry
	inputs []copyInput // of the listed columns
	fields []copyField // of the last record, for their memory
	// omitted has the columns that are not listed.
	omitted map[*catalog.Column]bool
	binary  bool
	eol     byte // the last byte of the first line end, 0 before it

	// format carries the text/CSV knobs (delimiter, quote, escape, NULL
	// string, header) parsed from the option list. The same struct drives
	// COPY TO; input and output MUST read the option list identically or a
	// session cannot COPY back in what it just COPYed out.
	format copyToFormat

	// headerPending is set while the first line of the stream is still the
	// column-name header that HEADER asked us to discard.
	headerPending bool
	// partial is the part of a record before a line end that belongs to it: in a
	// quoted CSV field, or after a backslash of the text format.
	partial []byte

	// binary path state
	binaryBuf        []byte
	binaryHeaderSeen bool
	binaryDone       bool // the trailer was there

	// srcEnc is the resolved PG encoding ID that incoming raw lines must be
	// converted FROM (into the UTF8 server encoding) before decoding, or -1
	// when no conversion is needed (UTF8 source, or the encoding could not
	// be resolved — matching PG's "no proc needed" fast paths in
	// pg_do_encoding_conversion). Resolved once per statement in
	// newCopyFromExecutor from the COPY ENCODING option, falling back to
	// the session's client_encoding GUC — mirrors PG's ProcessCopyOptions /
	// BeginCopyFrom precedence (options.c: an explicit ENCODING option wins
	// over client_encoding for that one COPY). M0134-0107.
	srcEnc int32

	// missing[i]=true when column i is absent from the COPY column list
	// (PG copyfrom.c defmap: only columns NOT in the list get a default —
	// a column present in the list but holding an explicit NULL input is
	// not "missing"). Computed once per statement since plan.ColumnIndex
	// is immutable across rows. M0134-0005l.
	missing []bool
	omits   bool // it has a true
	// needsConstraints is the fast-path guard: true only when the target
	// table actually has DEFAULTs, NOT NULL columns, CHECK constraints, or
	// domain-typed columns to enforce. COPY is the bulk-load path, so a
	// constraint-free table (the common case for staging loads) skips the
	// whole default/constraint sequence below rather than paying a
	// per-row cost for work that can never fire. M0134-0005l.
	needsConstraints bool

	// PG's CopyMultiInsertBuffer and BulkInsertState (copyfrom.c,
	// M0146-0009h). multiInsert is CopyFrom's CIM_MULTI: rows are buffered
	// and flushed in batches of MAX_BUFFERED_TUPLES rows or MAX_BUFFERED_BYTES
	// of input lines, each batch prepared before any of it is placed. bulk
	// lives for the whole COPY and drives page choice and relation extension
	// for every heap write it makes, batched or not.
	multiInsert bool
	batch       []Row
	batchBytes  int
	// lineLen is the current input record's length without its line end —
	// the size CopyMultiInsertInfoStore counts (cstate->line_buf.len); 0 for
	// binary input.
	lineLen int
	batchLines []int64 // the line of each row of batch
	bulk    *bulkInsertState

	foreign *foreignCopy // the target is a foreign table
	route   *foreignCopyRoute
}

// copyMaxBufferedTuples and copyMaxBufferedBytes are copyfrom.c's
// MAX_BUFFERED_TUPLES and MAX_BUFFERED_BYTES: a multi-insert buffer is
// flushed once it holds that many rows or that many bytes of input lines.
const (
	copyMaxBufferedTuples = 1000
	copyMaxBufferedBytes  = 65535
)

// NewCopyFromExecutor binds a CopyFromExecutor to ctx and plan.
// Returns an error when plan is wrong-shape, the endpoint is
// file/PROGRAM, or the storage handles are missing.
func NewCopyFromExecutor(ctx *Context, plan *optimizer.Copy) (*CopyFromExecutor, error) {
	if plan == nil || plan.Direction != optimizer.CopyFrom {
		return nil, &ExecError{Code: "XX000", Message: "NewCopyFromExecutor: plan is nil or not CopyFrom"}
	}
	if plan.Table == nil {
		return nil, &ExecError{Code: "0A000", Pos: plan.Pos(), Message: "COPY FROM requires a target table"}
	}
	if err := checkCopyFromReadOnly(ctx, plan.Table); err != nil {
		return nil, err
	}
	if err := rejectFileEndpoint(plan); err != nil {
		return nil, err
	}
	if ctx.Pool == nil || ctx.Catalog == nil || ctx.TxnMgr == nil {
		return nil, &ExecError{Code: "XX000", Pos: plan.Pos(), Message: "COPY FROM requires storage handles in Context"}
	}
	return newCopyFromExecutor(ctx, plan)
}

// newCopyFromExecutor builds the executor without the endpoint/handle
// checks, so the file endpoint (RunCopyFromFile) and the STDIN endpoint
// share one option-interpretation site. They previously diverged by
// construction: each hand-built the struct and read only the NULL option.
// resolveCopyFromEncoding returns the PG encoding ID that COPY FROM must
// convert incoming bytes from, or -1 when the source is already UTF8 (the
// only server encoding goopg supports) and no conversion is needed. An
// explicit COPY ... ENCODING 'name' option takes precedence over the
// session's client_encoding GUC, matching PG's BeginCopyFrom (copyfromparse.c
// consults cstate->file_encoding, which ProcessCopyOptions seeds from the
// ENCODING DefElem when present, else pg_get_client_encoding()).
func resolveCopyFromEncoding(opts []parser.CopyOption, getSetting func(string) (string, bool)) int32 {
	name := ""
	for _, o := range opts {
		if strings.EqualFold(o.Name, "encoding") {
			name = o.Value
			break
		}
	}
	if name == "" && getSetting != nil {
		if v, ok := getSetting("client_encoding"); ok {
			name = v
		}
	}
	if name == "" {
		return -1
	}
	upper := strings.ToUpper(name)
	if upper == "UTF8" || upper == "UNICODE" {
		return -1
	}
	id := catalog.EncodingNameToID(upper)
	if id <= 0 { // -1 unknown, 0 SQL_ASCII (any byte string is valid — no conversion)
		return -1
	}
	return id
}

func newCopyFromExecutor(ctx *Context, plan *optimizer.Copy) (*CopyFromExecutor, error) {
	format := copyToFormatFromOptions(plan.Options)
	cols := plan.Table.Columns

	srcEnc := int32(-1)
	if ctx != nil {
		srcEnc = resolveCopyFromEncoding(plan.Options, ctx.GetSetting)
	}

	// missing[i]=true for every target column not in the COPY column list
	// (defaults to "all missing" for a bare `COPY tbl FROM ...` with no
	// column list, since plan.ColumnIndex then covers every column and
	// clears every entry). Computed once per statement — M0134-0005l.
	missing := make([]bool, len(cols))
	for i := range missing {
		missing[i] = true
	}
	for _, tgtOrd := range plan.ColumnIndex {
		if tgtOrd >= 0 && tgtOrd < len(missing) {
			missing[tgtOrd] = false
		}
	}

	// needsConstraints: the fast-path guard computed ONCE per COPY
	// statement (not per row) — a table with no DEFAULTs, no NOT NULL
	// columns, no CHECK constraints, and no domain-typed columns skips the
	// whole default/constraint sequence in insertSourceRow.
	needsConstraints := len(plan.Table.CheckConstraints) > 0
	for i, col := range cols {
		if col.NotNull || col.DeclaredTypeName != "" {
			needsConstraints = true
		}
		if missing[i] && col.DefaultExpr != nil { // a domain's needs DeclaredTypeName
			needsConstraints = true
		}
	}

	// The omitted columns' defaults, resolved once (copyfrom.c BeginCopyFrom:
	// build_column_default + ExecPrepareExpr for every column not in the
	// attribute list). GENERATED ALWAYS columns are computed later, and a
	// serial/identity column carries no DefaultExpr (its nextval is
	// autoGenerateSerialValues'), exactly as planInsert's
	// defaultAppendableColumns excludes them.
	var defaults []optimizer.Expr
	var cat catalog.Catalog
	if ctx != nil {
		cat = ctx.Catalog
	}
	for i, col := range cols {
		if !missing[i] || col.GeneratedAlways {
			continue
		}
		def := optimizer.ColumnDefault(cat, plan.Table, i)
		if def == nil {
			continue
		}
		pe, err := optimizer.ResolveColumnDefault(def, cat)
		if err != nil {
			return nil, err
		}
		if defaults == nil {
			defaults = make([]optimizer.Expr, len(cols))
		}
		defaults[i] = pe
	}

	var hasRowBefore, hasStmtTriggers, insteadOf bool
	for i := range plan.Table.Triggers {
		tr := &plan.Table.Triggers[i]
		if triggerMatchesEvent(tr, "instead of", "insert") {
			insteadOf = true
			continue
		}
		if !triggerMatchesEvent(tr, "before", "insert") && !triggerMatchesEvent(tr, "after", "insert") {
			continue
		}
		switch {
		case !tr.ForEachRow:
			hasStmtTriggers = true
		case tr.Timing == catalog.TriggerBefore:
			hasRowBefore = true
		}
	}

	if IsBinaryFormat(plan.Options) {
		for _, ord := range plan.ColumnIndex {
			if err := checkBinaryBase(ctx, cols[ord], false); err != nil {
				return nil, err
			}
		}
	}
	var foreign *foreignCopy
	if !optimizer.CopyFreeze(plan.Options) {
		var err error
		if foreign, err = beginForeignCopy(ctx, plan); err != nil {
			return nil, err
		}
	}

	forceFlags := func(option string) []bool {
		flags := make([]bool, len(plan.ColumnIndex))
		for _, o := range plan.Options {
			for i, col := range plan.ColumnIndex {
				if strings.EqualFold(o.Name, option) && (o.Star || slices.Contains(o.Cols, cols[col].Name)) {
					flags[i] = true
				}
			}
		}
		return flags
	}
	if format.csv {
		format.forceNotNull, format.forceNull = forceFlags("force_not_null"), forceFlags("force_null")
	}

	c := &CopyFromExecutor{
		binary:           IsBinaryFormat(plan.Options),
		foreign:          foreign,
		ctx:              ctx,
		plan:             plan,
		cols:             cols,
		defaults:         defaults,
		hasRowBefore:     hasRowBefore,
		hasStmtTriggers:  hasStmtTriggers,
		insteadOf:        insteadOf,
		format:           format,
		headerPending:    format.hasHeader(),
		missing:          missing,
		omits:            slices.Contains(missing, true),
		needsConstraints: needsConstraints,
		srcEnc:           srcEnc,
		multiInsert:      !plan.WhereVolatile && copyUsesMultiInsert(ctx, plan.Table, cols, missing),
	}
	c.ignore = copyIgnoreFrom(plan.Options)
	c.beginForeignRoute()
	return c, nil
}

// PushLine decodes one COPY TEXT or COPY CSV row and inserts it. line
// must not include a trailing newline. In CSV format a physical line is
// not necessarily a whole record (a quoted field may contain newlines),
// so PushLine can legitimately insert nothing and buffer instead; call
// Finish at end-of-stream to catch a record left unterminated.
func (c *CopyFromExecutor) PushLine(line []byte) error {
	if err := c.begin(); err != nil {
		return err
	}
	return c.inContext(func() error { return c.pushLine(line) })
}

func (c *CopyFromExecutor) pushLine(line []byte) error {
	c.at.line = nil
	if c.partial == nil {
		c.at.lineNo++
	}
	if c.srcEnc >= 0 {
		converted, err := mb.DoEncodingConversion(line, c.srcEnc, mb.PG_UTF8, mb.BuiltinLookup)
		if err != nil {
			return &ExecError{Code: "22021", Message: err.Error()}
		}
		line = converted
	}
	if c.partial != nil {
		line = append(append(c.partial, '\n'), line...)
		c.partial = nil
	}
	if !c.format.csv && !c.headerPending && endsWithBackslash(line) {
		c.partial = slices.Clone(line)
		return nil
	}
	record := trimCopyLineCR(line)
	c.at.line, c.lineLen = record, len(record)
	header := c.headerPending
	var fields []copyField
	var err error
	switch {
	case header:
		fields, err = c.splitHeader(record)
	default:
		fields, err = c.splitRecord(record)
	}
	if errors.Is(err, errCsvIncompleteRecord) {
		c.partial = slices.Clone(line)
		// CopyReadLineText counts line feeds only when it knows the line end.
		if c.eol == '\n' || c.eol != '\n' && isCRLF(line) {
			c.at.lineNo++
		}
		return nil
	}
	if c.eol == 0 {
		if c.eol = '\n'; isCRLF(line) {
			c.eol = '\r'
		}
	}
	c.headerPending = false
	if err != nil {
		return copyFormatError(err)
	}
	if header {
		return c.checkHeader(fields)
	}
	return c.pushFields(fields)
}

// splitHeader splits the line that HEADER announces.
func (c *CopyFromExecutor) splitHeader(line []byte) ([]copyField, error) {
	switch {
	case c.format.csv:
		format := c.format
		format.forceNotNull, format.forceNull = nil, nil
		return parseCopyCsvFields(line, format)
	case c.format.headerMatch:
		return splitCopyTextFields(line, cmp.Or(c.format.delim, '\t'), c.format.nullStr)
	}
	return nil, nil
}

// checkHeader is HEADER match: the header has the names of the columns.
func (c *CopyFromExecutor) checkHeader(fields []copyField) error {
	if !c.format.headerMatch {
		return nil
	}
	bad := func(format string, args ...any) error {
		return &ExecError{Code: "22P04", Message: fmt.Sprintf(format, args...)}
	}
	columns := c.listedColumns()
	if len(fields) != len(columns) {
		return bad("wrong number of fields in header line: got %d, expected %d", len(fields), len(columns))
	}
	for i, f := range fields {
		if f.isNull {
			return bad("column name mismatch in header line field %d: got null value (\"%s\"), expected \"%s\"", i+1, c.format.nullStr, columns[i].Name)
		}
		if string(f.bytes) != columns[i].Name {
			return bad("column name mismatch in header line field %d: got \"%s\", expected \"%s\"", i+1, f.bytes, columns[i].Name)
		}
	}
	return nil
}

// endsWithBackslash reports whether the end of the line is escaped.
func endsWithBackslash(line []byte) bool {
	n := len(line)
	for n > 0 && line[n-1] == '\\' {
		n--
	}
	return (len(line)-n)%2 == 1
}

// copyDisplay is CopyLimitPrintoutLength.
func copyDisplay(text []byte) string {
	const maxDisplay = 100 // MAX_COPY_DATA_DISPLAY
	if len(text) <= maxDisplay {
		return string(text)
	}
	n := maxDisplay
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return string(text[:n]) + "..."
}

// Finish ends the COPY after the last line.
func (c *CopyFromExecutor) Finish() error {
	if err := checkInterrupts(c.ctx); err != nil {
		return err
	}
	if c.binary && !c.binaryHeaderSeen {
		return c.binaryHeaderMissing()
	}
	if err := c.begin(); err != nil {
		return err
	}
	if err := c.inContext(c.atEnd); err != nil {
		return err
	}
	return c.endStatement()
}

// atEnd is the end of the data: an incomplete record, and the rows of the last batch.
func (c *CopyFromExecutor) atEnd() error {
	if c.binary {
		if err := c.binaryAtEnd(); err != nil {
			return err
		}
	}
	if line := c.partial; line != nil {
		c.partial = nil
		line = append(line, '\n')
		c.at.line, c.lineLen = line, len(line)
		if c.format.csv {
			return &ExecError{Code: "22P04", Message: "unterminated CSV quoted field"}
		}
		fields, err := c.splitRecord(line)
		if err != nil {
			return copyFormatError(err)
		}
		if err := c.pushFields(fields); err != nil {
			return err
		}
	}
	if err := c.flushBatch(); err != nil {
		return err
	}
	if c.route != nil {
		return c.route.queued(c.route.flush)
	}
	return nil
}

// beginStatement fires the BEFORE STATEMENT INSERT triggers once, ahead of
// the first stored row (PG CopyFrom: ExecBSInsertTriggers before the row
// loop).
func (c *CopyFromExecutor) beginStatement() error {
	if c.stmtBegun {
		return nil
	}
	c.stmtBegun = true
	if c.hasStmtTriggers {
		return fireStatementTriggers(c.ctx, c.plan.Table, "before", "insert")
	}
	return nil
}

// endStatement runs once, after the last row is stored: the queued AFTER
// ROW triggers in row order, then AFTER STATEMENT (PG: AfterTriggerEndQuery
// fires the queued row events, ExecASInsertTriggers the statement ones). A
// COPY that stored no rows still fires its statement triggers.
func (c *CopyFromExecutor) endStatement() error {
	if c.stmtEnded {
		return nil
	}
	if err := c.beginStatement(); err != nil {
		return err
	}
	c.stmtEnded = true
	if c.route != nil {
		n, err := c.route.finish()
		if err != nil {
			return err
		}
		c.rowsIn += n
	}
	c.ignore.reportSkipped(c.ctx)
	saved := c.ctx.afterTrigQuery
	c.ctx.afterTrigQuery = &c.after
	err := fireAfterTriggerQuery(c.ctx, &c.after)
	c.ctx.afterTrigQuery = saved
	if err != nil {
		return err
	}
	if c.hasStmtTriggers {
		if err := fireStatementTriggers(c.ctx, c.plan.Table, "after", "insert"); err != nil {
			return err
		}
	}
	if c.foreign != nil {
		return c.foreign.state.End()
	}
	return nil
}

// InCsvQuotedField reports whether the reader is mid-record inside a
// quoted CSV field. The wire layer consults it before honouring the
// deprecated `\.` end-of-data marker: inside quotes that line is DATA,
// as upstream demonstrates by reporting `unterminated CSV quoted field`
// with the `\.` swallowed into the field.
func (c *CopyFromExecutor) InCsvQuotedField() bool { return c.format.csv && c.partial != nil }

// trimCopyLineCR drops the CR of a CRLF record terminator. Only the
// record's own terminator is affected — a CR inside a quoted field is
// followed by the restored '\n', not by end-of-line.
func trimCopyLineCR(line []byte) []byte {
	if n := len(line); n > 0 && line[n-1] == '\r' {
		return line[:n-1]
	}
	return line
}

// listedColumns returns the columns the user listed, in the order the
// input rows carry them.
func (c *CopyFromExecutor) listedColumns() []catalog.Column {
	listed := make([]catalog.Column, len(c.plan.ColumnIndex))
	for i, ord := range c.plan.ColumnIndex {
		listed[i] = c.cols[ord]
	}
	return listed
}

// scatterSourceRow places a decoded input row into the table's full column
// slice; columns the COPY statement did not list stay NULL (the default
// filling below decides what they end up as).
func (c *CopyFromExecutor) scatterSourceRow(src Row) Row {
	row := make(Row, len(c.cols))
	for i := range c.cols {
		row[i] = NullDatum
	}
	for srcIdx, tgtOrd := range c.plan.ColumnIndex {
		row[tgtOrd] = src[srcIdx]
	}
	return row
}

// storeCopyRow runs the per-row work that is the SAME for every COPY input
// format — defaults, constraints, the heap write, index maintenance — so the
// text/CSV and BINARY paths cannot drift apart. Upstream has one CopyFrom()
// loop for all three formats (copyfrom.c), and the binary path here used to
// inline its own write instead, skipping defaults, NOT NULL, CHECK and domain
// constraints entirely (review/260831-2 EC-4).
func (c *CopyFromExecutor) storeCopyRow(row Row) error {
	if err := c.beginStatement(); err != nil {
		return err
	}
	// M0134-0005l: apply the same default-filling and constraint sequence
	// insertOp.Next runs, so COPY FROM stops silently accepting rows PG
	// rejects and stops storing NULL where PG stores a default
	// (postgres/src/backend/commands/copyfrom.c ExecConstraints runs
	// unconditionally per row; defmap/defexprs fill omitted columns).
	// needsConstraints is computed once per statement (newCopyFromExecutor)
	// so a constraint-free table pays nothing extra per row.
	if c.needsConstraints {
		// DEFAULT filling for columns absent from the COPY column list. A
		// column present in the list but holding an explicit NULL is NOT
		// "missing" — c.missing only marks columns plan.ColumnIndex never
		// targets, matching PG's defmap.
		if err := c.fillDefaults(row); err != nil {
			return err
		}
		// An omitted serial or identity column takes its sequence's next
		// value: in PG its DEFAULT is the nextval() build_column_default
		// returns, which BeginCopyFrom puts in defexprs like any other.
		// goopg keeps that nextval out of DefaultExpr
		// (autoGenerateSerialValues), so COPY t (a, b) left the column NULL
		// and failed its NOT NULL. Serial and identity columns are NOT NULL,
		// so this sits inside the needsConstraints gate. M0149-0044a.
		if c.omits {
			if err := autoGenerateSerialValues(c.ctx, c.plan.Table, c.cols, row, c.missing); err != nil {
				return err
			}
		}
	}

	if where := c.plan.Where; where != nil {
		v, err := evalExpr(where, row, c.ctx)
		if err != nil {
			return err
		}
		if v.IsNull() || !v.BoolValue() {
			return nil
		}
	}

	if c.insteadOf {
		// Counts also if the trigger returns NULL (CopyFrom).
		c.rowsIn++
		_, _, err := fireTriggers(c.ctx, c.plan.Table, "instead of", "insert", nil, row)
		return err
	}

	if c.route != nil {
		if routed, err := c.route.store(row, c.lineLen); routed || err != nil {
			return err
		}
	}

	// BEFORE ROW INSERT triggers see the row with its defaults and may
	// replace or suppress it; constraints check what they return (PG
	// CopyFrom: ExecBRInsertTriggers precedes ExecConstraints). A
	// suppressed row is not stored and not counted (M0146-0055).
	if c.hasRowBefore && c.plan.Table.PartitionMethod == "" { // else storeRoutedRow
		newRow, ok, err := fireTriggers(c.ctx, c.plan.Table, "before", "insert", nil, row)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		row = newRow
	}
	// Stored generated columns are computed after the BEFORE ROW triggers
	// and before the constraints check them, the INSERT path's order
	// (ExecComputeStoredGenerated in CopyFrom). COPY never computed them, so
	// a GENERATED ALWAYS ... STORED column was stored NULL (M0146-0055).
	if c.plan.Table.PartitionMethod == "" {
		if err := computeStoredGenerated(c.ctx, c.plan.Table, c.cols, row); err != nil {
			return err
		}
	}
	if c.foreign != nil {
		if c.plan.Table.PartitionParentOID != 0 {
			if err := checkPartitionConstraint(c.ctx, c.plan.Table, c.cols, row, nil); err != nil {
				return err
			}
		}
		return c.storeForeignRow(row)
	}

	// A row of a partitioned table is checked against its leaf
	// (storeRoutedRow), which has the parent's constraints and its own.
	if c.needsConstraints && c.plan.Table.PartitionMethod == "" {

		// NOT NULL constraint enforcement.
		for i := range c.cols {
			if col := &c.cols[i]; col.NotNull && i < len(row) && row[i].IsNull() {
				return (&ExecError{
					Code:    "23502",
					Message: fmt.Sprintf("null value in column %q of relation %q violates not-null constraint", col.Name, c.plan.Table.Name),
					Detail:  formatRowForDetail(c.ctx, c.cols, row),
				}).aboutColumn(c.plan.Table, col.Name)
			}
		}

		// CHECK constraint enforcement.
		if len(c.plan.Table.CheckConstraints) > 0 {
			if err := checkConstraints(c.ctx, c.plan.Table, row); err != nil {
				return err
			}
		}

		// Domain NOT NULL / CHECK constraint enforcement for domain-typed
		// columns.
		if err := c.checkDomains(row); err != nil {
			return err
		}
	}

	if c.plan.Table.PartitionParentOID != 0 && c.plan.Table.PartitionMethod == "" {
		if err := checkPartitionConstraint(c.ctx, c.plan.Table, c.cols, row, nil); err != nil {
			return err
		}
	}

	if c.multiInsert {
		// CopyMultiInsertInfoStore + CopyMultiInsertInfoIsFull.
		c.batch = append(c.batch, row)
		c.batchLines = append(c.batchLines, c.at.lineNo)
		c.batchBytes += c.lineLen
		c.rowsIn++ // accepted; written by the flush
		if len(c.batch) >= copyMaxBufferedTuples || c.batchBytes >= copyMaxBufferedBytes {
			return c.flushBatch()
		}
		return nil
	}
	if c.plan.Table.PartitionMethod != "" {
		return c.storeRoutedRow(row)
	}
	// Unique / primary-key check: CopyFrom's ExecInsertIndexTuples runs
	// every row's index inserts with UNIQUE_CHECK_YES, so a COPY row whose
	// key already exists fails with 23505 like an INSERT. Only the
	// partition-routing path checked; the plain table took duplicate keys
	// (a subscription's table sync copied over existing rows). M0149-0071a.
	if err := checkUniqueIndexesForInsert(c.ctx, c.plan.Table, c.cols, row, c.plan.Pos()); err != nil {
		return err
	}
	// CIM_SINGLE: table_tuple_insert through the statement's bistate.
	rel, bs := c.bulkState()
	c.ctx.bulkInsert = bs
	ptr, err := writeHeapRowReturning(c.ctx, rel, c.cols, row)
	c.ctx.bulkInsert = nil
	if err != nil {
		return err
	}
	// M0097-0058: maintain btree indexes for COPY-loaded rows.
	// writeHeapRow only inserts the heap tuple; unique/primary-key
	// indexes must be updated separately, otherwise index scans
	// return zero rows for COPY-loaded data.
	if err := maintainUniqueIndexesForInsert(c.ctx, c.plan.Table, c.cols, row, ptr); err != nil {
		return err
	}
	// CIM_SINGLE twin of the flushBatch emit: heap_insert ends with
	// pgstat_count_heap_insert(relation, 1) (heapam.c:2251), so each single-row
	// COPY insert counts one tuple (M-NIGHTLY, 2026-10-31).
	recordRelInsert(c.ctx, tableOIDFromCatalog(c.plan.Table), 1)
	c.rowsIn++
	return c.queueStored(c.plan.Table, row, row, ptr)
}

// queueStored queues the AFTER ROW events of a row that was stored in tbl, the
// target or a partition of it. row has the columns of the target, and stored
// those of tbl. They fire when all rows are there (endStatement).
func (c *CopyFromExecutor) queueStored(tbl *catalog.Table, row, stored Row, ptr storage.ItemPointer) error {
	target := c.plan.Table
	saved := c.ctx.afterTrigQuery
	c.ctx.afterTrigQuery = &c.after
	defer func() { c.ctx.afterTrigQuery = saved }()
	return queueAfterRowEvent(c.ctx, tbl, "insert", nil, stored, nil, fkCheckOf(c.ctx, target, tbl, ptr, nil, row, target.ForeignKeys))
}

// storeRoutedRow is CopyFrom's tuple routing (copyfrom.c, proute =
// ExecSetupPartitionTupleRouting; ExecFindPartition per row): a COPY into a
// partitioned table stores each row in the leaf partition its key selects,
// with the leaf's NOT NULL, default-partition and unique checks naming the
// leaf, as INSERT's routed arm does. A partitioned table has no storage of
// its own, so writing the row to the parent's relfilenode — what this path
// did before — reported "COPY n" and stored nothing a scan could see
// (M0149-0059b). goopg routes row by row; PG's CIM_MULTI_CONDITIONAL keeps
// one multi-insert buffer per leaf (copyUsesMultiInsert declines the
// buffer for a partitioned target), which changes only page placement.
func (c *CopyFromExecutor) storeRoutedRow(row Row) error {
	im, ok := c.ctx.Catalog.(*catalog.InMemory)
	if !ok {
		return &ExecError{Code: "0A000", Pos: c.plan.Pos(),
			Message: fmt.Sprintf("COPY into partitioned table %q requires the in-memory catalog", c.plan.Table.Name)}
	}
	leaf, err := routeToPartition(c.plan.Table, row, im, c.ctx)
	if err != nil {
		return err
	}
	if err := c.leaves.lock(c.ctx, c.plan.Table, leaf); err != nil {
		return err
	}
	leafRow, ok, err := beforeInsertInPartition(c.ctx, leaf, remapRowForPartition(c.plan.Table.Columns, leaf.Columns, row), func() error {
		if c.route == nil {
			return nil
		}
		return c.route.queued(c.route.flush)
	})
	if err != nil || !ok {
		return err
	}
	if err := computeStoredGenerated(c.ctx, leaf, leaf.Columns, leafRow); err != nil {
		return err
	}
	if err := checkRoutedRow(c.ctx, c.plan.Table, leaf, leafRow); err != nil {
		return err
	}
	if err := checkRowConstraintsForWrite(c.ctx, leaf, leaf.Columns, leafRow, func(*catalog.Column) bool { return true }); err != nil {
		return err
	}
	if err := checkUniqueIndexesForInsert(c.ctx, leaf, leaf.Columns, leafRow, c.plan.Pos()); err != nil {
		return err
	}
	rel := c.ctx.Catalog.RelFileNode(leaf)
	if c.bulk == nil || c.bulk.rel != rel {
		c.bulk = newBulkInsertState(rel)
	}
	c.ctx.bulkInsert = c.bulk
	row = remapRowForPartition(leaf.Columns, c.plan.Table.Columns, leafRow)
	ptr, err := writeHeapRowReturning(c.ctx, rel, leaf.Columns, leafRow)
	c.ctx.bulkInsert = nil
	if err != nil {
		return err
	}
	if err := maintainUniqueIndexesForInsert(c.ctx, leaf, leaf.Columns, leafRow, ptr); err != nil {
		return err
	}
	recordRelInsert(c.ctx, tableOIDFromCatalog(leaf), 1)
	c.rowsIn++
	return c.queueStored(leaf, row, leafRow, ptr)
}

// bulkState returns the target relation and the COPY's bulk insert state,
// created on first use.
func (c *CopyFromExecutor) bulkState() (storage.RelFileNode, *bulkInsertState) {
	rel := c.ctx.Catalog.RelFileNode(c.plan.Table)
	if c.bulk == nil || c.bulk.rel != rel {
		c.bulk = newBulkInsertState(rel)
	}
	return rel, c.bulk
}

// followsRows reports whether a stored row has index entries, triggers or foreign keys.
func (c *CopyFromExecutor) followsRows() bool {
	tbl := c.plan.Table
	return len(tbl.Triggers) > 0 || len(tbl.ForeignKeys) > 0 || tbl.PartitionParentOID != 0 ||
		len(c.ctx.Catalog.IndexesOnTable(tbl, catalog.NamespaceDBOid(c.ctx.CurrentDatabaseOid))) > 0
}

// flushBatch is CopyMultiInsertBufferFlush (copyfrom.c): heap_multi_insert
// the buffered rows — prepare every tuple, then place them in order through
// the bulk insert state, whose extensions are sized by what the rest of the
// batch needs — and then insert their index entries.
func (c *CopyFromExecutor) flushBatch() error {
	if len(c.batch) == 0 {
		return nil
	}
	if c.foreign != nil {
		return c.flushForeign()
	}
	batch, lines := c.batch, c.batchLines
	c.batch, c.batchLines, c.batchBytes = nil, nil, 0
	saved := c.at
	c.at.line = nil
	defer func() { c.at = saved }()
	at := func(i int, err error) error {
		c.at.lineNo = lines[i]
		return c.ctx.withErrContext(err)
	}
	rel, bs := c.bulkState()
	prepared := make([]preparedHeapTuple, len(batch))
	lens := make([]int, len(batch))
	for i, row := range batch {
		pt, err := prepareHeapTuple(c.ctx, rel, c.cols, row)
		if err != nil {
			return at(i, err)
		}
		prepared[i], lens[i] = pt, len(pt.bytes)
	}
	ff := c.ctx.heapFillfactor(rel)
	if ff <= 0 {
		ff = storage.HeapDefaultFillfactor
	}
	bs.beginBatch(lens, storage.BlockSize*(100-ff)/100)
	c.ctx.bulkInsert = bs
	ptrs := make([]storage.ItemPointer, len(batch))
	var err error
	for i := range prepared {
		if ptrs[i], err = placeHeapTuple(c.ctx, rel, prepared[i]); err != nil {
			break
		}
	}
	c.ctx.bulkInsert = nil
	bs.endBatch()
	if err != nil {
		return err
	}
	// pgstat row counters: heap_multi_insert ends with
	// pgstat_count_heap_insert(rel, ntuples) (heapam.c:2702), so a COPY FROM
	// batch counts as one multi-insert of len(batch) rows. goopg's COPY never
	// called recordRelInsert, so COPY-loaded tables carried ins=0/mod=0 and
	// the autovacuum insert-growth triggers (AutovacuumNeeds) never fired for pgbench -i style loads
	// (M-NIGHTLY, 2026-10-31). recordRelInsert keeps INSERT's staged
	// semantics: folded into pending immediately in autocommit, staged until
	// COMMIT in an explicit block.
	recordRelInsert(c.ctx, tableOIDFromCatalog(c.plan.Table), int64(len(batch)))
	if !c.followsRows() {
		return nil
	}
	for i, row := range batch {
		// CopyMultiInsertBufferFlush: ExecInsertIndexTuples per buffered
		// tuple, in order, after heap_multi_insert — each row's unique check
		// sees the index entries of the rows before it (a duplicate inside
		// one batch is caught too). The heap tuples already placed die with
		// the aborted transaction. M0149-0071a.
		if err := checkUniqueIndexesForInsert(c.ctx, c.plan.Table, c.cols, row, c.plan.Pos()); err != nil {
			return at(i, err)
		}
		if err := maintainUniqueIndexesForInsert(c.ctx, c.plan.Table, c.cols, row, ptrs[i]); err != nil {
			return at(i, err)
		}
		if err := c.queueStored(c.plan.Table, row, row, ptrs[i]); err != nil {
			return at(i, err)
		}
	}
	return nil
}

// PushBinaryData accepts a chunk of binary COPY data, accumulates it,
// and inserts all complete rows it contains. The stream can be cut into chunks
// anywhere. Returns (done, error) where done=true means the trailer was found;
// the COPY ends with Finish all the same, as more data after it is an error and
// the client can still send CopyFail.
func (c *CopyFromExecutor) PushBinaryData(chunk []byte) (done bool, err error) {
	c.binaryBuf = append(c.binaryBuf, chunk...)
	if !c.binaryHeaderSeen {
		n, err := ParseCopyBinaryHeader(c.binaryBuf)
		if err != nil || n == 0 {
			return false, err
		}
		c.binaryBuf = c.binaryBuf[n:]
		c.binaryHeaderSeen = true
	}
	if err := c.begin(); err != nil {
		return false, err
	}
	err = c.inContext(func() error {
		done, err = c.pushBinaryRows()
		return err
	})
	return done, err
}

func (c *CopyFromExecutor) pushBinaryRows() (done bool, err error) {
	if c.binaryDone {
		return true, c.binaryAfterTrailer()
	}
	rows, trailerFound, consumed, parseErr := ParseCopyBinaryRows(c.ctx, c.binaryBuf, c.listedColumns())
	c.binaryBuf = c.binaryBuf[consumed:]

	c.lineLen = 0
	for _, src := range rows {
		c.at.lineNo++
		// Same per-row work as the text/CSV path: PG's CopyFrom() applies
		// defaults and ExecConstraints for every format, so a binary stream
		// must not be a way around NOT NULL / CHECK / DEFAULT (EC-4).
		if storeErr := c.storeCopyRow(c.scatterSourceRow(src)); storeErr != nil {
			return false, storeErr
		}
	}
	if parseErr != nil {
		c.at.lineNo++
		var col *copyColumnError
		if errors.As(parseErr, &col) {
			c.at.column = col.column
			parseErr = col.err
		}
		var ee *ExecError
		if errors.As(parseErr, &ee) {
			return false, parseErr
		}
		return false, &ExecError{Code: "22P04", Message: fmt.Sprintf("COPY BINARY: %v", parseErr)}
	}
	if trailerFound {
		c.binaryDone = true
		return true, c.binaryAfterTrailer()
	}
	return false, nil
}

func (c *CopyFromExecutor) binaryAfterTrailer() error {
	if len(c.binaryBuf) == 0 {
		return nil
	}
	c.at.lineNo++
	return &ExecError{Code: "22P04", Message: "received copy data after EOF marker"}
}

// binaryHeaderMissing is the error for data that end inside the header.
func (c *CopyFromExecutor) binaryHeaderMissing() error {
	message := "invalid COPY file header (wrong length)"
	switch n := len(c.binaryBuf) - len(copyBinarySignature); {
	case n < 0:
		message = "COPY file signature not recognized"
	case n < 4:
		message = "invalid COPY file header (missing flags)"
	case n < 8:
		message = "invalid COPY file header (missing length)"
	}
	return &ExecError{Code: "22P04", Message: message}
}

// binaryAtEnd refuses a stream that ends inside a row. The trailer may be missing.
func (c *CopyFromExecutor) binaryAtEnd() error {
	if len(c.binaryBuf) >= 2 { // of the number of fields, one byte counts as none
		c.at.lineNo++
		return &ExecError{Code: "22P04", Message: "unexpected EOF in COPY data"}
	}
	return nil
}

// IsBinary reports whether this executor is in binary mode.
func (c *CopyFromExecutor) IsBinary() bool {
	return c.binary
}

// RowsInserted reports how many rows have been successfully appended.
func (c *CopyFromExecutor) RowsInserted() int64 { return c.rowsIn }

// buildCopySource constructs the source Operator for a CopyTo plan,
// the columns the codec should encode against, and an optional
// projection (a slice of indices into the source row to pick + reorder
// when the user-supplied column list differs from the table's
// declared order). projection is nil when no reordering is needed.
func buildCopySource(plan *optimizer.Copy) (Operator, []catalog.Column, []int, error) {
	if plan.Query != nil {
		op, err := buildStatementScoped(plan.Query)
		if err != nil {
			return nil, nil, nil, err
		}
		// Prefer the Copy node's resolved schema: data-modifying inner
		// plans (Insert/Update/Delete) report Output()==nil even with a
		// RETURNING clause, so the planner stashes the RETURNING schema
		// on the Copy node directly. SELECT inner plans carry the same
		// schema, sourced from their own Output().
		schema := plan.Output()
		if schema == nil {
			schema = plan.Query.Output()
		}
		cols := make([]catalog.Column, len(schema))
		for i, sc := range schema {
			cols[i] = catalog.Column{Name: sc.Name, Type: sc.Type, Ordinal: i}
		}
		return op, cols, nil, nil
	}
	if plan.Table == nil {
		return nil, nil, nil, &ExecError{Code: "XX000", Pos: plan.Pos(), Message: "COPY TO: plan has neither Table nor Query"}
	}
	scan := newSeqScanOp(&optimizer.SeqScan{Table: plan.Table})
	declared := plan.Table.Columns
	// projection only needed when ColumnIndex is non-default.
	projection := plan.ColumnIndex
	def := true
	if len(projection) != len(declared) {
		def = false
	} else {
		for i, ord := range projection {
			if ord != i {
				def = false
				break
			}
		}
	}
	if def {
		return scan, declared, nil, nil
	}
	cols := make([]catalog.Column, len(projection))
	for i, ord := range projection {
		cols[i] = declared[ord]
	}
	return scan, cols, projection, nil
}

func rejectFileEndpoint(plan *optimizer.Copy) error {
	switch plan.Endpoint {
	case optimizer.CopyEndpointFile:
		return &ExecError{Code: "0A000", Pos: plan.Pos(), Message: "COPY to/from file is not supported"}
	}
	return rejectCopyProgram(plan)
}

func rejectCopyProgram(plan *optimizer.Copy) error {
	if plan.Endpoint == optimizer.CopyEndpointProgram {
		return &ExecError{Code: "0A000", Pos: plan.Pos(), Message: "COPY to/from PROGRAM is not supported"}
	}
	return nil
}

// RunCopyFromFile implements server-side COPY table FROM 'filepath'.
// It opens the file, reads tab-delimited text rows, and inserts them
// using the same CopyFromExecutor path as COPY FROM STDIN.
// The file must use PostgreSQL's COPY TEXT format (tab-separated, \N for NULL).
func RunCopyFromFile(ctx *Context, plan *optimizer.Copy) (int64, error) {
	if plan.Endpoint != optimizer.CopyEndpointFile || plan.Filename == "" {
		return 0, &ExecError{Code: "XX000", Message: "RunCopyFromFile: not a file endpoint"}
	}
	if plan.Table == nil {
		return 0, &ExecError{Code: "0A000", Pos: plan.Pos(), Message: "COPY FROM requires a target table"}
	}
	if err := checkCopyFromReadOnly(ctx, plan.Table); err != nil {
		return 0, err
	}
	f, err := openCopyFile(plan)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	// Build a CopyFromExecutor directly (bypassing rejectFileEndpoint).
	fe, err := newCopyFromExecutor(ctx, plan)
	if err != nil {
		return 0, err
	}

	// FORMAT binary: the file is a PGCOPY stream, fed through the same binary
	// reader COPY FROM STDIN uses. Before this the file was split into text
	// lines, so a binary file failed on its "PGCOPY" signature as a column
	// value. M0149-0001k4.
	if fe.IsBinary() {
		data, rerr := io.ReadAll(f)
		if rerr != nil {
			return 0, &ExecError{Code: "58030", Pos: plan.Pos(),
				Message: fmt.Sprintf("error reading COPY file: %v", rerr)}
		}
		if _, err := fe.PushBinaryData(data); err != nil {
			return fe.rowsIn, err
		}
		if err := fe.Finish(); err != nil {
			return fe.rowsIn, err
		}
		return fe.rowsIn, nil
	}

	reader := bufio.NewReaderSize(f, 1<<16)
	for {
		line, rerr := reader.ReadBytes('\n')
		if rerr != nil && rerr != io.EOF {
			return fe.rowsIn, &ExecError{Code: "58030", Pos: plan.Pos(),
				Message: fmt.Sprintf("error reading COPY file: %v", rerr)}
		}
		if len(line) == 0 {
			break
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		if string(trimCopyLineCR(line)) == `\.` && !fe.InCsvQuotedField() {
			break
		}
		if err := fe.PushLine(line); err != nil {
			return fe.rowsIn, err
		}
	}
	if err := fe.Finish(); err != nil {
		return fe.rowsIn, err
	}
	return fe.rowsIn, nil
}

// fillMarkedDefaults is NextCopyFrom's cstate->defaults[m] arm: every listed
// column whose field matched the DEFAULT marker takes its default expression
// (built for every column when the option is given, copyfrom.c
// BeginCopyFrom); a column without one is "unexpected default marker in COPY
// data". M0095-0004c2.
func (c *CopyFromExecutor) fillMarkedDefaults(row Row, defMask []bool) error {
	var filled []bool
	for srcIdx, marked := range defMask {
		if !marked || srcIdx >= len(c.plan.ColumnIndex) {
			continue
		}
		tgt := c.plan.ColumnIndex[srcIdx]
		var cat catalog.Catalog
		if c.ctx != nil {
			cat = c.ctx.Catalog
		}
		def := optimizer.ColumnDefault(cat, c.plan.Table, tgt)
		if c.markedDefaults == nil {
			c.markedDefaults = map[int]optimizer.Expr{}
		}
		e, ok := c.markedDefaults[tgt]
		if !ok {
			pe, err := optimizer.ResolveColumnDefault(def, cat)
			if err != nil {
				return err
			}
			e = pe
			c.markedDefaults[tgt] = e
		}
		v, err := evalExprSlot(e, nil, c.ctx)
		if err != nil {
			return err
		}
		row[tgt] = v.MaterializeArena()
		if filled == nil {
			filled = make([]bool, len(row))
		}
		filled[tgt] = true
	}
	if filled == nil {
		return nil
	}
	return coerceRowForConstraintChecks(c.cols, row, func(i int) bool { return filled[i] }, c.ctx, c.plan.Pos())
}

// fillDefaults evaluates each omitted column's DEFAULT for one row through
// the full expression evaluator, then coerces the value to the column type
// the way the INSERT path coerces its appended defaults. An evaluation
// error fails the COPY, as PG's ExecEvalExpr does — never a silent NULL
// (M0146-0054; the old fillMissingDefaults route knew only a handful
// of functions and left anything else NULL).
func (c *CopyFromExecutor) fillDefaults(row Row) error {
	if c.defaults == nil {
		return nil
	}
	for i, e := range c.defaults {
		if e == nil || i >= len(row) {
			continue
		}
		v, err := evalExprSlot(e, nil, c.ctx)
		if err != nil {
			return err
		}
		row[i] = v.MaterializeArena()
	}
	return coerceRowForConstraintChecks(c.cols, row, func(i int) bool {
		return i < len(c.defaults) && c.defaults[i] != nil
	}, c.ctx, c.plan.Pos())
}
