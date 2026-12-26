package client

import (
	"encoding/binary"
	"strconv"
	"strings"
)

// ResultStatus is ExecStatusType, reduced to the states this client produces.
type ResultStatus int

const (
	EmptyQuery ResultStatus = iota // PGRES_EMPTY_QUERY
	CommandOK                      // PGRES_COMMAND_OK
	TuplesOK                       // PGRES_TUPLES_OK
	CopyOut                        // PGRES_COPY_OUT
	CopyIn                         // PGRES_COPY_IN
	CopyBoth                       // PGRES_COPY_BOTH
	FatalError                     // PGRES_FATAL_ERROR
)

// String returns PQresStatus's name.
func (s ResultStatus) String() string {
	switch s {
	case EmptyQuery:
		return "PGRES_EMPTY_QUERY"
	case CommandOK:
		return "PGRES_COMMAND_OK"
	case TuplesOK:
		return "PGRES_TUPLES_OK"
	case CopyOut:
		return "PGRES_COPY_OUT"
	case CopyIn:
		return "PGRES_COPY_IN"
	case CopyBoth:
		return "PGRES_COPY_BOTH"
	case FatalError:
		return "PGRES_FATAL_ERROR"
	}
	return "invalid ExecStatusType code"
}

// Column describes a result column (one entry of RowDescription).
type Column struct {
	Name     string
	TableOID uint32
	AttNum   int16
	TypeOID  uint32
	TypeLen  int16
	TypeMod  int32
	Format   int16 // 0 text, 1 binary
}

// Result is a PGresult.
type Result struct {
	Status  ResultStatus
	Columns []Column
	Tag     string // CommandComplete tag

	// Err holds the server's error fields when Status is FatalError. It is nil
	// if the client generated the error (connection lost, protocol violation);
	// the text is then in ErrMsg and, together with everything reported since the
	// command was sent, in Conn.ErrorMessage.
	Err *Fields
	// ErrMsg is PQresultErrorMessage: the formatted text with trailing newline.
	ErrMsg string

	// rows are the values of each DataRow message as they came: the length, or
	// -1 for NULL, and the bytes. dataRow has checked them.
	rows [][]byte
}

// NumRows is PQntuples.
func (r *Result) NumRows() int { return len(r.rows) }

// Value is PQgetvalue: a cell, or nil for NULL. The bytes are immutable and
// stay valid as long as they are referenced; a small cell keeps the block of
// up to 64 kB it was received in alive, so copy what outlives the result.
func (r *Result) Value(row, col int) []byte {
	cell, rest := nextCell(r.rows[row])
	for ; col > 0; col-- {
		cell, rest = nextCell(rest)
	}
	return cell
}

func nextCell(p []byte) (cell, rest []byte) {
	n := int32(binary.BigEndian.Uint32(p))
	if p = p[4:]; n < 0 {
		return nil, p
	}
	return p[:n:n], p[n:]
}

// Row returns the cells of one row.
func (r *Result) Row(row int) [][]byte { return r.AppendRow(nil, row) }

// AppendRow appends the cells of one row to cells.
func (r *Result) AppendRow(cells [][]byte, row int) [][]byte {
	p := r.rows[row]
	for range r.Columns {
		var cell []byte
		cell, p = nextCell(p)
		cells = append(cells, cell)
	}
	return cells
}

// CmdTuples is PQcmdTuples: the row count of the command tag as text, or "".
func (r *Result) CmdTuples() string {
	word, rest, _ := strings.Cut(r.Tag, " ")
	switch word {
	case "INSERT":
		_, rest, _ = strings.Cut(rest, " ")
	case "SELECT", "DELETE", "UPDATE", "FETCH", "MERGE", "MOVE", "COPY":
	default:
		return ""
	}
	if rest == "" || strings.Trim(rest, "0123456789") != "" {
		return ""
	}
	return rest
}

// RowsAffected is CmdTuples as a number, 0 if the tag has none.
func (r *Result) RowsAffected() int64 {
	n, _ := strconv.ParseInt(r.CmdTuples(), 10, 64)
	return n
}
