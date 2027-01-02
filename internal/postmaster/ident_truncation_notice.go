package postmaster

import (
	"bytes"

	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/parser"
)

// writeIdentTruncationNotices sends the NOTICE PG's scanner raises for each
// identifier of query longer than NAMEDATALEN-1 bytes (truncate_identifier,
// 42622), before the statement runs — once per query string, as the scanner
// reads it once, in a simple Query or a Parse message. The truncation itself
// is the lexer's (every parse of the string clips the same way).
// client_min_messages filters them in WriteNoticeResponse. M0150-0154.
func writeIdentTruncationNotices(w *libpq.FrameWriter, query string) error {
	for _, msg := range parser.IdentifierTruncationNotices(query) {
		if err := w.WriteNoticeResponse([]libpq.ErrorField{
			{Code: libpq.FieldSeverity, Value: "NOTICE"},
			{Code: libpq.FieldSeverityNonLocal, Value: "NOTICE"},
			{Code: libpq.FieldSQLState, Value: "42622"},
			{Code: libpq.FieldMessage, Value: msg},
		}); err != nil {
			return err
		}
	}
	return nil
}

// parseMessageQuery is the query string of a Parse message (after the
// statement name), or "" when the payload is malformed.
func parseMessageQuery(payload []byte) string {
	i := bytes.IndexByte(payload, 0)
	if i < 0 {
		return ""
	}
	rest := payload[i+1:]
	j := bytes.IndexByte(rest, 0)
	if j < 0 {
		return ""
	}
	return string(rest[:j])
}
