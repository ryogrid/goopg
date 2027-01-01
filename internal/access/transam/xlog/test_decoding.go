package xlog

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/sqlkeywords"
	"github.com/goopg/goopg/internal/storage"
)

// TestDecoding is contrib/test_decoding: the textual output plugin the
// recovery TAP tests and the SQL decoding functions use ("BEGIN 750",
// "table public.t: INSERT: a[integer]:1", "COMMIT 750"). Each Write to w
// is one output row (OutputPluginWrite). M0149-0035a.
type TestDecoding struct {
	snap *CatalogSnapshot
	w    io.Writer

	includeXids      bool
	includeTimestamp bool
	skipEmptyXacts   bool

	xid   storage.TransactionID
	wrote bool
}

// NewTestDecoding is pg_decode_startup: options are the (name, value)
// pairs pg_logical_slot_get_changes / START_REPLICATION pass. An empty
// value means true, as for a DefElem without an argument. The errors are
// test_decoding's (ERRCODE_INVALID_PARAMETER_VALUE).
func NewTestDecoding(snap *CatalogSnapshot, w io.Writer, options [][2]string) (*TestDecoding, error) {
	td := &TestDecoding{snap: snap, w: w, includeXids: true}
	for _, o := range options {
		name, val := o[0], o[1]
		var dst *bool
		switch name {
		case "include-xids":
			dst = &td.includeXids
		case "include-timestamp":
			dst = &td.includeTimestamp
		case "skip-empty-xacts":
			dst = &td.skipEmptyXacts
		case "force-binary", "only-local", "include-rewrites", "stream-changes":
			// Accepted and parsed; goopg has no binary output mode, no
			// replication origins to filter by, no rewrite decoding and no
			// streaming for this plugin (ledgered).
			var ignored bool
			dst = &ignored
		default:
			return nil, &TestDecodingOptionError{Message: fmt.Sprintf("option \"%s\" = \"%s\" is unknown", name, valOrNull(val))}
		}
		if val == "" {
			*dst = true
			continue
		}
		b, ok := parsePGBool(val)
		if !ok {
			return nil, &TestDecodingOptionError{Message: fmt.Sprintf("could not parse value \"%s\" for parameter \"%s\"", val, name)}
		}
		*dst = b
	}
	return td, nil
}

// TestDecodingOptionError is a rejected test_decoding option (SQLSTATE
// 22023).
type TestDecodingOptionError struct{ Message string }

func (e *TestDecodingOptionError) Error() string { return e.Message }

func valOrNull(v string) string {
	if v == "" {
		return "(null)"
	}
	return v
}

// parsePGBool is parse_bool (utils/adt/bool.c): a case-insensitive unique
// prefix of true/false/yes/no, on/off (at least two letters), or 1/0.
func parsePGBool(s string) (bool, bool) {
	v := strings.ToLower(strings.TrimSpace(s))
	if v == "" {
		return false, false
	}
	switch {
	case strings.HasPrefix("true", v), strings.HasPrefix("yes", v):
		return true, true
	case strings.HasPrefix("false", v), strings.HasPrefix("no", v):
		return false, true
	case len(v) >= 2 && strings.HasPrefix("on", v):
		return true, true
	case len(v) >= 2 && strings.HasPrefix("off", v):
		return false, true
	case v == "1":
		return true, true
	case v == "0":
		return false, true
	}
	return false, false
}

func (t *TestDecoding) write(s string) error {
	_, err := t.w.Write([]byte(s))
	return err
}

func (t *TestDecoding) beginLine() string {
	if t.includeXids {
		return "BEGIN " + strconv.FormatUint(uint64(t.xid), 10)
	}
	return "BEGIN"
}

// Begin is pg_decode_begin_txn: BEGIN now, or with the first change under
// skip-empty-xacts.
func (t *TestDecoding) Begin(xid storage.TransactionID, _ uint64) error {
	t.xid, t.wrote = xid, false
	if t.skipEmptyXacts {
		return nil
	}
	return t.write(t.beginLine())
}

// Commit is pg_decode_commit_txn. include-timestamp's "(at …)" suffix
// needs the commit time, which the decoder does not pass (ledgered).
func (t *TestDecoding) Commit(xid storage.TransactionID, _ uint64) error {
	if t.skipEmptyXacts && !t.wrote {
		return nil
	}
	if t.includeXids {
		return t.write("COMMIT " + strconv.FormatUint(uint64(xid), 10))
	}
	return t.write("COMMIT")
}

// wroteChange is the "output BEGIN if we haven't yet" step shared by
// changes, truncates and transactional messages.
func (t *TestDecoding) wroteChange() error {
	if t.skipEmptyXacts && !t.wrote {
		t.wrote = true
		return t.write(t.beginLine())
	}
	t.wrote = true
	return nil
}

// Change is pg_decode_change / pg_decode_truncate.
func (t *TestDecoding) Change(c Change) error {
	if c.Kind == ChangeTruncate {
		return t.truncate(c)
	}
	rel, _, ok := t.snap.CurrentAt(c.Rel, c.LSN)
	if !ok || !relationIsLogicallyLogged(rel) {
		return nil
	}
	if err := t.wroteChange(); err != nil {
		return err
	}
	defer dropToast(rel, c)
	var b strings.Builder
	b.WriteString("table ")
	b.WriteString(qualifiedName(rel))
	b.WriteByte(':')
	switch c.Kind {
	case ChangeInsert:
		b.WriteString(" INSERT:")
		if len(c.NewTuple) == 0 {
			b.WriteString(" (no-tuple-data)")
		} else if err := t.tuple(&b, rel, c.NewTuple, false, c); err != nil {
			return err
		}
	case ChangeUpdate:
		b.WriteString(" UPDATE:")
		if len(c.OldTuple) != 0 {
			b.WriteString(" old-key:")
			if err := t.tuple(&b, rel, c.OldTuple, true, c); err != nil {
				return err
			}
			b.WriteString(" new-tuple:")
		}
		if len(c.NewTuple) == 0 {
			b.WriteString(" (no-tuple-data)")
		} else if err := t.tuple(&b, rel, c.NewTuple, false, c); err != nil {
			return err
		}
	case ChangeDelete:
		b.WriteString(" DELETE:")
		if len(c.OldTuple) == 0 {
			b.WriteString(" (no-tuple-data)")
		} else if err := t.tuple(&b, rel, c.OldTuple, true, c); err != nil {
			return err
		}
	default:
		return nil
	}
	return t.write(b.String())
}

// truncate is pg_decode_truncate: "table a, b: TRUNCATE: restart_seqs
// cascade" (or "(no-flags)").
func (t *TestDecoding) truncate(c Change) error {
	var names []string
	for _, oid := range c.Relids {
		rel, _, ok := t.snap.CurrentAt(storage.RelFileNode{RelOid: oid}, c.LSN)
		if !ok || !relationIsLogicallyLogged(rel) {
			continue
		}
		names = append(names, qualifiedName(rel))
	}
	if len(names) == 0 {
		return nil
	}
	if err := t.wroteChange(); err != nil {
		return err
	}
	s := "table " + strings.Join(names, ", ") + ": TRUNCATE:"
	flags := ""
	if c.TruncateFlags&XLHTruncateRestartSeqs != 0 {
		flags += " restart_seqs"
	}
	if c.TruncateFlags&XLHTruncateCascade != 0 {
		flags += " cascade"
	}
	if flags == "" {
		flags = " (no-flags)"
	}
	return t.write(s + flags)
}

// LogicalMessage is pg_decode_message.
func (t *TestDecoding) LogicalMessage(_ storage.TransactionID, _ uint64, transactional bool, prefix string, content []byte) error {
	if transactional {
		if err := t.wroteChange(); err != nil {
			return err
		}
	}
	tr := 0
	if transactional {
		tr = 1
	}
	return t.write(fmt.Sprintf("message: transactional: %d prefix: %s, sz: %d content:", tr, prefix, len(content)) + string(content))
}

// tuple is tuple_to_stringinfo: " name[type]:value" per column, NULLs
// skipped in an old tuple. The values are the columns' text output, as
// pgoutput's text-mode tuple carries them.
func (t *TestDecoding) tuple(b *strings.Builder, rel *RelationDef, raw []byte, skipNulls bool, c Change) error {
	ext := func(col ColumnDef, ptr varatt.Pointer) (byte, []byte, error) {
		if c.toast != nil {
			if val, ok, err := c.toast.value(catalog.ToastFileOf(c.Rel.DBOid, c.Rel.RelOid), ptr); err != nil {
				return 0, nil, err
			} else if ok {
				text, _, err := columnText(&col, val, t.snap.RegOut)
				return pgoColText, text, err
			}
		}
		return pgoColUnchanged, nil, nil
	}
	var body []byte
	var err error
	if skipNulls {
		// An old tuple holds the replica identity only (heap_update /
		// heap_delete log ExtractReplicaIdentity's key tuple), unless the
		// identity is FULL; goopg logs the whole row, so the other columns
		// are nulled here, as pgoutput's 'K' tuple does.
		_, body, err = encodePgoOldTuple(rel, raw, t.snap.RegOut, nil)
	} else {
		body, err = encodePgoTupleMasked(rel.Columns, raw, t.snap.RegOut, nil, ext)
	}
	if err != nil {
		return err
	}
	cols, err := decodeTupleBody(&reader{buf: body})
	if err != nil {
		return err
	}
	for i, col := range rel.Columns {
		// tuple_to_stringinfo: "print attribute name, type and value",
		// skipping attisdropped columns.
		if col.Dropped {
			continue
		}
		var dc DecodedColumn
		if i < len(cols) {
			dc = cols[i]
		} else {
			dc.Status = pgoColNull
		}
		if dc.Status == pgoColNull && skipNulls {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(sqlkeywords.QuoteIdentifier(col.Name))
		b.WriteByte('[')
		b.WriteString(formatTypeBe(col.Type))
		b.WriteString("]:")
		switch dc.Status {
		case pgoColNull:
			b.WriteString("null")
		case pgoColUnchanged:
			b.WriteString("unchanged-toast-datum")
		default:
			printLiteral(b, col.Type, string(dc.Bytes))
		}
	}
	return nil
}

// printLiteral is test_decoding's print_literal: numbers bare, bit
// strings as B'…', booleans as true/false, everything else quoted with
// embedded quotes doubled (standard_conforming_strings on).
func printLiteral(b *strings.Builder, t catalog.Type, s string) {
	if !t.IsArray {
		switch t.Name {
		case "int2", "smallint", "int4", "int", "integer", "int8", "bigint", "oid",
			"float4", "real", "float8", "double precision", "numeric", "decimal":
			b.WriteString(s)
			return
		case "bit", "varbit", "bit varying":
			b.WriteString("B'" + s + "'")
			return
		case "bool", "boolean":
			if s == "t" {
				b.WriteString("true")
			} else {
				b.WriteString("false")
			}
			return
		}
	}
	b.WriteByte('\'')
	b.WriteString(strings.ReplaceAll(s, "'", "''"))
	b.WriteByte('\'')
}

// formatTypeBe is format_type_be for a column's type: the SQL spelling
// of a built-in type ("integer", "character varying", "text[]"), the
// type name otherwise.
func formatTypeBe(t catalog.Type) string {
	// A type of the user has no OID by name, which reads as text.
	if oid := pgoColumnTypeOID(t); oid != 0 && t.Class == 0 {
		if n, ok := catalog.BuiltinFormatTypeName(oid); ok {
			return n
		}
	}
	if t.IsArray {
		return t.Name + "[]"
	}
	return t.Name
}

// qualifiedName is quote_qualified_identifier(namespace, relname).
func qualifiedName(rel *RelationDef) string {
	return sqlkeywords.QuoteIdentifier(relationNamespace(rel.Schema)) + "." + sqlkeywords.QuoteIdentifier(rel.Name)
}

// relationIsLogicallyLogged is RelationIsLogicallyLogged as the reorder
// buffer applies it: a user relation's changes reach the output plugin,
// a catalog's do not. Unlike pgoutput, test_decoding has no publication
// check, so a materialized view's heap writes are printed too.
func relationIsLogicallyLogged(rel *RelationDef) bool {
	switch rel.Schema {
	case "pg_catalog", "information_schema", "pg_toast":
		return false
	}
	return rel.OID >= catalog.FirstUserOID
}
