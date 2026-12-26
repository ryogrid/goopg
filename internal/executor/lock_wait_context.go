package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/storage"
)

// lockWait says what waits for the end of a transaction (XactLockTableWaitErrorCb).
// format has the place of the tuple ptr; its relation is rel.
type lockWait struct {
	format string
	ptr    storage.ItemPointer
	rel    storage.RelFileNode
}

const (
	waitUpdate           = "while updating tuple (%d,%d)"
	waitDelete           = "while deleting tuple (%d,%d)"
	waitLock             = "while locking tuple (%d,%d)"
	waitLockUpdated      = "while locking updated version (%d,%d) of tuple"
	waitInsertIndex      = "while inserting index tuple (%d,%d)"
	waitFetchUpdated     = "while rechecking updated tuple (%d,%d)"
	waitRecheckExclusion = "while checking exclusion constraint on tuple (%d,%d)"
)

func (w *lockWait) errContext(ctx *Context, _ *ExecError) string {
	im, ok := underlyingInMemory(ctx.Catalog)
	if !ok {
		return ""
	}
	tbl, ok := im.LookupTableByOID(ctx.relidOf(w.rel), catalog.NamespaceDBOid(ctx.CurrentDatabaseOid))
	if !ok {
		return ""
	}
	return fmt.Sprintf(w.format+" in relation \"%s\"", w.ptr.Block, w.ptr.Offset, tbl.Name)
}

// riQuery is a query of the foreign key triggers, which goopg runs without its text. It
// is about the rows of tbl, whose columns cols are compared with cols of the other table.
type riQuery struct {
	command     string // "SELECT 1", "DELETE" or "UPDATE"
	tbl, other  *catalog.Table
	cols, given []string
	referenced  bool // tbl is the referenced table

	set   []string // the columns that an UPDATE sets
	value string   // to what, "" for the new key
}

func (q *riQuery) errContext(ctx *Context, ee *ExecError) string {
	at := &spiContext{what: "SQL statement", query: q.text(ctx)}
	return at.errContext(ctx, ee)
}

// text is the query as ri_triggers.c makes it.
func (q *riQuery) text(ctx *Context) string {
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	schema := q.tbl.Schema
	if schema == "" {
		schema = "public"
	}
	rel := quote(schema) + "." + quote(q.tbl.Name)
	if q.tbl.PartitionMethod == "" {
		rel = "ONLY " + rel
	}
	var b strings.Builder
	param := 1
	switch q.command {
	case "UPDATE":
		b.WriteString("UPDATE " + rel + " SET")
		for i, c := range q.set {
			value := q.value
			if value == "" {
				value = fmt.Sprintf("$%d", param)
				param++
			}
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(" " + quote(c) + " = " + value)
		}
	case "DELETE":
		b.WriteString("DELETE FROM " + rel)
	default:
		b.WriteString("SELECT 1 FROM " + rel + " x")
	}
	column, given := fkColumnIndexes(q.tbl.Columns, q.cols), fkColumnIndexes(q.other.Columns, q.given)
	for i, c := range q.cols {
		left, right := quote(c), fmt.Sprintf("$%d", param+i)
		if column[i] >= 0 && i < len(given) && given[i] >= 0 {
			left += riOperandCast(ctx, q.tbl.Columns[column[i]].Type)
			right += riOperandCast(ctx, q.other.Columns[given[i]].Type)
		}
		if !q.referenced {
			left, right = right, left
		}
		if i == 0 {
			b.WriteString(" WHERE ")
		} else {
			b.WriteString(" AND ")
		}
		b.WriteString(left + " OPERATOR(pg_catalog.=) " + right)
	}
	if q.command == "SELECT 1" {
		b.WriteString(" FOR KEY SHARE OF x")
	}
	return b.String()
}

// riOperandCast is the cast of generate_operator_clause for a column of type t whose
// equality operator takes another type.
func riOperandCast(ctx *Context, t catalog.Type) string {
	name := t.Name
	im, _ := underlyingInMemory(ctx.Catalog)
	if im != nil {
		if base, ok := im.DomainBaseType(name, ctx.CurrentDatabaseOid); ok {
			name, t.IsArray = base.Name, base.IsArray
		}
	}
	operand := name
	switch {
	case t.IsArray:
		operand = "anyarray"
	case strings.EqualFold(name, "varchar") || strings.EqualFold(name, "character varying"):
		operand = "text"
	case im != nil:
		if _, ok := im.LookupEnum(name, ctx.CurrentDatabaseOid); ok {
			operand = "anyenum"
		}
	}
	if operand == t.Name {
		return ""
	}
	return "::pg_catalog." + operand
}
