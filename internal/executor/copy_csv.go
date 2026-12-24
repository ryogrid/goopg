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
	// forceNotNull and forceNull are COPY FROM's options FORCE_NOT_NULL and
	// FORCE_NULL for each field.
	forceNotNull, forceNull []bool
	headerMatch             bool // COPY FROM checks the names of the header
}

// copyToFormatFromOptions interprets the parsed COPY options into a
// copyToFormat. It assumes binary format has already been ruled out by
// the caller (RunCopyTo). Unknown options are ignored here — the planner's
// validateCopyOptions already rejected anything unsupported. M0097-0024.
func copyToFormatFromOptions(opts []parser.CopyOption) copyToFormat {
	f := copyToFormat{
		delim:   '\t',
		quote:   '"',
		nullStr: `\N`,
	}
	var haveDelim, haveNull bool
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
			f.headerMatch = strings.EqualFold(o.Value, "match")
		case "delimiter":
			if len(o.Value) > 0 {
				haveDelim = true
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
			haveNull = true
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
		if !haveDelim {
			f.delim = ','
		}
		if !haveNull {
			f.nullStr = ""
		}
	}
	if f.escape == 0 {
		f.escape = f.quote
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
// CSV quoting rules, without FORCE_QUOTE; TEXT names use text escaping.
func (f copyToFormat) appendHeader(dst []byte, cols []catalog.Column) []byte {
	for i, c := range cols {
		if i > 0 {
			dst = append(dst, f.delim)
		}
		if f.csv {
			dst = appendCsvField(dst, c.Name, c.Name == f.nullStr, f.delim, f.quote, f.escape)
		} else {
			dst = appendCopyTextEscaped(dst, c.Name)
		}
	}
	return append(dst, '\n')
}

// appendCopyCsvRow is CopyOneRowTo for the format csv: NULL is the NULL string
// without quotes, other values are quoted when they need it or FORCE_QUOTE
// asks for it.
func appendCopyCsvRow(dst []byte, row Row, cols []catalog.Column, f copyToFormat, out *RowOutput) ([]byte, error) {
	out.NextRow()
	for i, c := range cols {
		if i > 0 {
			dst = append(dst, f.delim)
		}
		d := row[i]
		if d.IsNull() {
			dst = append(dst, f.nullStr...)
			continue
		}
		if d.Kind == KindToastPointer {
			return nil, errToastPointerOutput
		}
		s := out.text(i, d)
		// Quotes tell the value from NULL and, in a row of one column, from the
		// end marker (CopyAttributeOutCSV).
		fq := f.forceQuoteAll || f.forceQuote[c.Name] || string(s) == f.nullStr || (len(cols) == 1 && string(s) == "\\.")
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
//     two NULLs but `"",""` is two empty strings), unless FORCE_NULL or
//     FORCE_NOT_NULL say otherwise.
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
		isNull := string(field) == f.nullStr
		if i := len(out); sawQuote {
			isNull = isNull && i < len(f.forceNull) && f.forceNull[i]
		} else if isNull && i < len(f.forceNotNull) && f.forceNotNull[i] {
			out, isNull = append(out, copyField{bytes: []byte(f.nullStr)}), false
			if !foundDelim {
				break
			}
			continue
		}
		if isNull {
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
func appendCsvField[T string | []byte](dst []byte, s T, force bool, delim, quote, escape byte) []byte {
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
