package executor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// copyToFormat captures the COPY TO output knobs derived from the option
// list. Only the text/CSV-relevant settings are interpreted here; binary
// format is handled separately by IsBinaryFormat. The zero value is the
// default TEXT format (tab delimiter, "\N" NULL, no header). M0097-0024.
type copyToFormat struct {
	csv     bool
	header  bool
	delim   byte
	quote   byte
	escape  byte
	nullStr string
	// hasDefault / defaultStr are COPY FROM's DEFAULT 'string' (PG 16+): an
	// unquoted raw field equal to it takes the column's default.
	hasDefault bool
	defaultStr string
	// forceQuote selects the columns (by name) that are always quoted in
	// CSV output. forceQuoteAll is the `FORCE QUOTE *` form.
	forceQuote    map[string]bool
	forceQuoteAll bool
}

// copyToFormatFromOptions interprets the parsed COPY options into a
// copyToFormat. It assumes binary format has already been ruled out by
// the caller (RunCopyTo). Unknown options are ignored here — the planner's
// validateCopyOptions already rejected anything unsupported. M0097-0024.
func copyToFormatFromOptions(opts []parser.CopyOption) copyToFormat {
	f := copyToFormat{
		delim:   '\t',
		quote:   '"',
		escape:  '"',
		nullStr: `\N`,
	}
	for _, o := range opts {
		switch strings.ToLower(o.Name) {
		case "format":
			if strings.EqualFold(o.Value, "csv") {
				f.csv = true
			}
		case "csv":
			if o.Bool {
				f.csv = true
			}
		case "header":
			// Bare HEADER, or HEADER true/on. "match" is an input-only
			// directive; for output it behaves as a header line too.
			f.header = o.Bool || copyOptionTruthy(o.Value)
		case "delimiter":
			if len(o.Value) > 0 {
				f.delim = o.Value[0]
			}
		case "quote":
			if len(o.Value) > 0 {
				f.quote = o.Value[0]
			}
		case "escape":
			if len(o.Value) > 0 {
				f.escape = o.Value[0]
			}
		case "null":
			f.nullStr = o.Value
		case "default":
			f.hasDefault, f.defaultStr = true, o.Value
		case "force_quote":
			if o.Star {
				f.forceQuoteAll = true
			} else {
				if f.forceQuote == nil {
					f.forceQuote = make(map[string]bool, len(o.Cols))
				}
				for _, c := range o.Cols {
					f.forceQuote[c] = true
				}
			}
		}
	}
	// CSV defaults differ from TEXT: comma delimiter, empty NULL string.
	if f.csv {
		if f.delim == '\t' {
			f.delim = ','
		}
		if f.nullStr == `\N` {
			f.nullStr = ""
		}
	}
	return f
}

func copyOptionTruthy(v string) bool {
	switch strings.ToLower(v) {
	case "true", "on", "match":
		return true
	}
	return false
}

// hasHeader reports whether a header line should be emitted.
func (f copyToFormat) hasHeader() bool { return f.header }

// appendHeader writes the column-name header line. CSV column names follow
// CSV quoting rules (but never force-quote); TEXT names use text escaping.
func (f copyToFormat) appendHeader(dst []byte, cols []catalog.Column) []byte {
	for i, c := range cols {
		if i > 0 {
			dst = append(dst, f.delim)
		}
		if f.csv {
			dst = appendCsvField(dst, c.Name, false, f.delim, f.quote, f.escape)
		} else {
			dst = appendCopyTextEscaped(dst, c.Name)
		}
	}
	return append(dst, '\n')
}

// EncodeCopyCsvRow renders one row in CSV format per the supplied format
// settings. NULL fields are written as the (unquoted) null string; all
// other fields are quoted when they need it or when force-quote applies.
// dateStyle/dateOrder select DATE column rendering, same as EncodeCopyTextRow.
// byteaMode selects the `bytea_output` GUC's rendering, same as
// EncodeCopyTextRow (M0134-0001 S12).
func EncodeCopyCsvRow(dst []byte, row Row, cols []catalog.Column, f copyToFormat, dateStyle, dateOrder, timeZone, byteaMode string, cat catalog.Catalog, qualify bool, visible ...func(schema string) bool) ([]byte, error) {
	for i, c := range cols {
		if i > 0 {
			dst = append(dst, f.delim)
		}
		d := row[i]
		if d.IsNull() {
			dst = append(dst, f.nullStr...)
			continue
		}
		s, err := datumToCopyText(c.Type, d, dateStyle, dateOrder, timeZone, byteaMode, cat, qualify, visible...)
		if err != nil {
			return nil, err
		}
		// Force-quote when the rendered text would otherwise be
		// indistinguishable from NULL (matches f.nullStr unquoted) or,
		// on a single-column row, from the COPY end-of-data marker `\.`
		// (postgres/src/backend/commands/copyto.c CopyAttributeOutCSV).
		fq := f.forceQuoteAll || f.forceQuote[c.Name] || s == f.nullStr || (len(cols) == 1 && s == "\\.")
		dst = appendCsvField(dst, s, fq, f.delim, f.quote, f.escape)
	}
	return append(dst, '\n'), nil
}

// errCsvIncompleteRecord reports that the bytes handed to the CSV reader
// end inside a quoted field, so the record continues on the next physical
// line. Upstream never surfaces this: CopyReadLineText tracks the quote
// state itself and only hands a COMPLETE record to CopyReadAttributesCSV
// (`postgres/src/backend/commands/copyfromparse.c`). goopg's wire layer
// splits CopyData on '\n' before the executor sees it, so the executor
// re-joins the pieces instead — see CopyFromExecutor.pushCsvLine.
var errCsvIncompleteRecord = errors.New("COPY CSV: record continues on the next line")

// DecodeCopyCsvRow parses a single CSV-formatted record (with no trailing
// newline) into Datums shaped by cols. It is the read-side counterpart of
// EncodeCopyCsvRow. Returns errCsvIncompleteRecord when the record ends
// inside a quoted field.
//
// timeZone is the session TimeZone GUC ("" = UTC); it reaches the per-field
// input functions through datumsFromCopyFields, so the CSV and TEXT readers
// cannot drift on the GUC-dependent types. M0119-0006 (48th slice).
func DecodeCopyCsvRow(line []byte, cols []catalog.Column, f copyToFormat, timeZone string) (Row, error) {
	row, _, err := decodeCopyCsvRowDefaults(line, cols, f, timeZone)
	return row, err
}

// decodeCopyCsvRowDefaults is DecodeCopyCsvRow that also reports which fields
// matched the DEFAULT marker (nil when none did).
func decodeCopyCsvRowDefaults(line []byte, cols []catalog.Column, f copyToFormat, timeZone string) (Row, []bool, error) {
	if len(cols) == 0 {
		row, err := decodeZeroColumnCopyRow(line)
		return row, nil, err
	}
	fields, err := parseCopyCsvFields(line, f)
	if err != nil {
		return nil, nil, err
	}
	// Upstream reports the two field-count mismatches with distinct
	// messages (copyfromparse.c NextCopyFrom / CopyReadAttributesCSV);
	// the TEXT reader's own message is left as it was.
	if len(fields) > len(cols) {
		return nil, nil, errCopyExtraData
	}
	if len(fields) < len(cols) {
		return nil, nil, fmt.Errorf("missing data for column %q", cols[len(fields)].Name)
	}
	row, err := datumsFromCopyFields(fields, cols, timeZone)
	return row, copyDefaultMask(fields), err
}

// parseCopyCsvFields splits one CSV record into fields, mirroring
// upstream's CopyReadAttributesCSV. The rules that differ from COPY TEXT
// and that this reader implements:
//
//   - backslash escapes are NOT processed; the only escaping is the
//     escape character INSIDE a quoted section (escape defaults to the
//     quote character, which yields the familiar doubled quote);
//   - a quoted section can be entered and left mid-field, so `"ab"cd`
//     is the single field `abcd`;
//   - the NULL rule keys on quoting, not on content: an UNQUOTED field
//     whose raw text equals the null string is SQL NULL, while a quoted
//     field is never NULL (so with the CSV default null string, `,,` is
//     two NULLs but `"",""` is two empty strings).
func parseCopyCsvFields(line []byte, f copyToFormat) ([]copyField, error) {
	var out []copyField
	pos := 0
	for {
		var field []byte
		sawQuote := false
		foundDelim := false
		rawStart := pos
		for pos < len(line) {
			c := line[pos]
			pos++
			if c == f.delim {
				foundDelim = true
				break
			}
			if c != f.quote {
				field = append(field, c)
				continue
			}
			// Quoted section: runs to the next unescaped quote. Note
			// escape == quote in the default configuration, so the
			// escape arm below is what turns "" into a literal quote.
			sawQuote = true
			closed := false
			for pos < len(line) {
				c = line[pos]
				pos++
				if c == f.escape && pos < len(line) {
					if n := line[pos]; n == f.escape || n == f.quote {
						field = append(field, n)
						pos++
						continue
					}
				}
				if c == f.quote {
					closed = true
					break
				}
				field = append(field, c)
			}
			if !closed {
				return nil, errCsvIncompleteRecord
			}
		}
		rawEnd := pos
		if foundDelim {
			rawEnd--
		}
		if !sawQuote && string(field) == f.nullStr {
			out = append(out, copyField{isNull: true})
		} else if f.hasDefault && string(line[rawStart:rawEnd]) == f.defaultStr {
			// CopyReadAttributesCSV compares the RAW field (quotes included)
			// with the default marker, so only an unquoted one matches.
			out = append(out, copyField{isDefault: true})
		} else {
			if field == nil {
				field = []byte{}
			}
			out = append(out, copyField{bytes: field})
		}
		// A record ending in the delimiter still has one trailing
		// (empty) field after it, so only a delimiter-less exhaustion
		// of the line ends the record.
		if !foundDelim {
			break
		}
	}
	return out, nil
}

// appendCsvField writes a single CSV field, quoting it when forced or when
// it contains the delimiter, the quote character, or a newline/carriage
// return. Embedded quote and escape characters are prefixed by the escape
// character (which defaults to the quote character, yielding doubled
// quotes). Mirrors PostgreSQL's CopyAttributeOutCSV. M0097-0024.
func appendCsvField(dst []byte, s string, force bool, delim, quote, escape byte) []byte {
	needQuote := force
	if !needQuote {
		for i := 0; i < len(s); i++ {
			c := s[i]
			if c == delim || c == quote || c == '\n' || c == '\r' {
				needQuote = true
				break
			}
		}
	}
	if !needQuote {
		return append(dst, s...)
	}
	dst = append(dst, quote)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == quote || c == escape {
			dst = append(dst, escape)
		}
		dst = append(dst, c)
	}
	return append(dst, quote)
}
