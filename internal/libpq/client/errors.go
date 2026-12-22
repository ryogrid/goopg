package client

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// errBuf is PGconn.errorMessage: text accumulates until the next command starts.
type errBuf struct {
	text string
	// reported is PGconn.errorReported: how much of text earlier results carry already.
	reported int
}

// appendf is libpq_append_conn_error: the format has no trailing newline.
func (b *errBuf) appendf(format string, args ...any) {
	b.text += fmt.Sprintf(format, args...) + "\n"
}

func (b *errBuf) appendRaw(s string) { b.text += s }

// clear is pqClearConnErrorState.
func (b *errBuf) clear() { b.text, b.reported = "", 0 }

func (b *errBuf) endWithNewline() {
	if !strings.HasSuffix(b.text, "\n") {
		b.text += "\n"
	}
}

// Error is a failure reported by the client itself (as opposed to a server
// error, which arrives as a Result). Its text is libpq's PQerrorMessage without
// the trailing newline.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

func (b *errBuf) err() error { return &Error{Msg: chomp(b.text)} }

// chomp is pchomp: it removes all trailing newlines.
func chomp(s string) string { return strings.TrimRight(s, "\n") }

// strerror returns the C library's text for err. Go's errno texts are the same
// strings with the first letter in lower case.
func strerror(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	s := errno.Error()
	return strings.ToUpper(s[:1]) + s[1:]
}

const serverClosedMsg = "server closed the connection unexpectedly\n" +
	"\tThis probably means the server terminated abnormally\n" +
	"\tbefore or while processing the request."

// Field codes of ErrorResponse and NoticeResponse (postgres_ext.h PG_DIAG_*).
const (
	DiagSeverity             byte = 'S'
	DiagSeverityNonLocalized byte = 'V'
	DiagSQLState             byte = 'C'
	DiagMessagePrimary       byte = 'M'
	DiagMessageDetail        byte = 'D'
	DiagMessageHint          byte = 'H'
	DiagStatementPosition    byte = 'P'
	DiagInternalPosition     byte = 'p'
	DiagInternalQuery        byte = 'q'
	DiagContext              byte = 'W'
	DiagSchemaName           byte = 's'
	DiagTableName            byte = 't'
	DiagColumnName           byte = 'c'
	DiagDatatypeName         byte = 'd'
	DiagConstraintName       byte = 'n'
	DiagSourceFile           byte = 'F'
	DiagSourceLine           byte = 'L'
	DiagSourceFunction       byte = 'R'
)

// Fields is the content of an ErrorResponse or NoticeResponse. Absent fields
// are "" (and 0); Lookup tells an absent field from an empty one.
type Fields struct {
	Severity             string // possibly translated by the server
	SeverityNonLocalized string
	SQLState             string
	Message              string
	Detail               string
	Hint                 string
	Position             int // in characters, from 1
	InternalPosition     int
	InternalQuery        string
	Context              string
	Schema               string
	Table                string
	Column               string
	Datatype             string
	Constraint           string
	File                 string
	Line                 string
	Routine              string

	raw []rawField
}

type rawField struct {
	code  byte
	value string
}

// Lookup is PQresultErrorField; ok is false where that returns NULL.
func (f *Fields) Lookup(code byte) (value string, ok bool) {
	if f == nil {
		return "", false
	}
	// pqSaveMessageField prepends, so the last field of a code is the one found.
	for i := len(f.raw) - 1; i >= 0; i-- {
		if f.raw[i].code == code {
			return f.raw[i].value, true
		}
	}
	return "", false
}

func (f *Fields) add(code byte, value string) {
	f.raw = append(f.raw, rawField{code, value})
	switch code {
	case DiagSeverity:
		f.Severity = value
	case DiagSeverityNonLocalized:
		f.SeverityNonLocalized = value
	case DiagSQLState:
		f.SQLState = value
	case DiagMessagePrimary:
		f.Message = value
	case DiagMessageDetail:
		f.Detail = value
	case DiagMessageHint:
		f.Hint = value
	case DiagStatementPosition:
		f.Position, _ = strconv.Atoi(value)
	case DiagInternalPosition:
		f.InternalPosition, _ = strconv.Atoi(value)
	case DiagInternalQuery:
		f.InternalQuery = value
	case DiagContext:
		f.Context = value
	case DiagSchemaName:
		f.Schema = value
	case DiagTableName:
		f.Table = value
	case DiagColumnName:
		f.Column = value
	case DiagDatatypeName:
		f.Datatype = value
	case DiagConstraintName:
		f.Constraint = value
	case DiagSourceFile:
		f.File = value
	case DiagSourceLine:
		f.Line = value
	case DiagSourceFunction:
		f.Routine = value
	}
}

// buildErrorMessage is pqBuildErrorMessage3 with default verbosity and context
// shown for errors only. query is the statement the position refers to, or "".
func buildErrorMessage(f *Fields, isError bool, query string, utf8Text bool) string {
	var b strings.Builder
	if v, ok := f.Lookup(DiagSeverity); ok {
		b.WriteString(v + ":  ")
	}
	if v, ok := f.Lookup(DiagMessagePrimary); ok {
		b.WriteString(v)
	}
	text, pos := "", 0
	if v, ok := f.Lookup(DiagStatementPosition); ok {
		if query != "" {
			text, pos = query, f.Position
		} else {
			b.WriteString(" at character " + v)
		}
	} else if v, ok := f.Lookup(DiagInternalPosition); ok {
		if iq, ok := f.Lookup(DiagInternalQuery); ok {
			text, pos = iq, f.InternalPosition
		} else {
			b.WriteString(" at character " + v)
		}
	}
	b.WriteByte('\n')
	if text != "" && pos > 0 {
		b.WriteString(errorPosition(text, pos, utf8Text))
	}
	for _, l := range []struct {
		code  byte
		label string
	}{
		{DiagMessageDetail, "DETAIL"}, {DiagMessageHint, "HINT"},
		{DiagInternalQuery, "QUERY"}, {DiagContext, "CONTEXT"},
	} {
		if l.code == DiagContext && !isError {
			continue
		}
		if v, ok := f.Lookup(l.code); ok {
			b.WriteString(l.label + ":  " + v + "\n")
		}
	}
	return b.String()
}

// errorPosition is reportErrorPosition: the "LINE n: ..." excerpt with a caret
// under character loc. Multibyte encodings other than UTF-8 are measured in
// bytes, which can only misplace the caret.
func errorPosition(query string, loc int, utf8Text bool) string {
	const displaySize, minRightCut = 60, 10

	loc--
	var chars []string // one per character
	var scr []int      // screen column of each character
	col, lineNo := 0, 1
	beg, end := 0, -1
	for rest := query; rest != ""; {
		n, w := 1, 1
		if utf8Text {
			var r rune
			r, n = utf8.DecodeRuneInString(rest)
			if isWide(r) {
				w = 2
			}
		}
		ch := rest[:n]
		rest = rest[n:]
		cno := len(chars)
		scr = append(scr, col)
		switch ch {
		case "\t":
			ch = " "
		case "\r", "\n":
			if cno < loc {
				if ch == "\r" || cno == 0 || chars[cno-1] != "\r" {
					lineNo++
				}
				beg = cno + 1
			} else {
				end = cno
			}
		}
		if end >= 0 {
			break
		}
		chars = append(chars, ch)
		col += w
	}
	cno := len(chars)
	if end < 0 {
		end = cno
		scr = append(scr, col)
	}
	if loc > cno {
		return ""
	}

	begTrunc, endTrunc := false, false
	if scr[end]-scr[beg] > displaySize {
		if scr[beg]+displaySize >= scr[loc]+minRightCut {
			for scr[end]-scr[beg] > displaySize {
				end--
			}
			endTrunc = true
		} else {
			for scr[loc]+minRightCut < scr[end] {
				end--
				endTrunc = true
			}
			for scr[end]-scr[beg] > displaySize {
				beg++
				begTrunc = true
			}
		}
	}

	prefix := fmt.Sprintf("LINE %d: ", lineNo)
	if begTrunc {
		prefix += "..."
	}
	line := prefix + strings.Join(chars[beg:end], "")
	if endTrunc {
		line += "..."
	}
	return line + "\n" + strings.Repeat(" ", len(prefix)+scr[loc]-scr[beg]) + "^\n"
}

// isWide covers the double-width blocks that matter for caret placement.
func isWide(r rune) bool {
	return r >= 0x1100 && (r <= 0x115f || r >= 0x2e80 && r <= 0xa4cf || r >= 0xac00 && r <= 0xd7a3 ||
		r >= 0xf900 && r <= 0xfaff || r >= 0xfe30 && r <= 0xfe6f || r >= 0xff00 && r <= 0xff60 ||
		r >= 0xffe0 && r <= 0xffe6 || r >= 0x1f300 && r <= 0x1faff || r >= 0x20000 && r <= 0x3fffd)
}
