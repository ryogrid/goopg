package executor

import (
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
)

// columnSize is pg_column_size (varlena.c) for the value v of arg: the size of
// its type, or the size of the value with its length, which is one byte in a row
// and four in a computed value. The size of a value that is compressed or out of
// line in the table is not known here; v is what it stands for.
func columnSize(ctx *Context, arg optimizer.Expr, v Datum) int64 {
	t, ok := optimizer.ExprResultType(arg)
	if lit, isLit := arg.(*optimizer.StringConst); !ok || t.Name == optimizer.UnknownTypeName || isLit && lit.IsUntyped() {
		return int64(len(v.Format())) + 1 // a cstring
	}
	if im := ctx.inMemory(); im != nil && t.Class == 0 {
		t.Class = im.TypeClass(t, ctx.CurrentDatabaseOid)
	}
	if t.Name == "char" && len(t.Args) == 0 && !t.IsArray {
		return 1
	}
	if a := colTypeDescriptor(t); a.TypLen > 0 {
		return int64(a.TypLen)
	}
	_, stored := arg.(*optimizer.ColumnRef)
	if n, ok := storedSize(ctx, t, v, stored); ok {
		return int64(n)
	}
	return int64(len(v.Format()))
}

// storedSize is VARSIZE_ANY of the value as it is stored, with the short header of a
// value in a row if short.
func storedSize(ctx *Context, t catalog.Type, v Datum, short bool) (int, bool) {
	enc, err := encodeValuePGCtx(t, v, ctx, 0)
	if err != nil {
		return 0, false
	}
	body, n, err := decodePhysicalPGVarlena(enc)
	if err != nil {
		return n, true
	}
	if short && len(body) <= pgVarlenaShortMaxBody {
		return len(body) + 1, true
	}
	return len(body) + 4, true
}
