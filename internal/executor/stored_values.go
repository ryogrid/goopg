package executor

import (
	"encoding/binary"
	"math"
	"slices"

	"github.com/goopg/goopg/internal/access/common/pglz"
	"github.com/goopg/goopg/internal/access/common/varatt"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
)

// storedReads has, for the scans of a plan, the columns of which only the stored
// form is read (KindStored): the size of a long value, or a part of it, is had
// without reading all of it from the TOAST relation. PostgreSQL passes every value
// like that; here the scan makes values, except for these columns.
type storedReads map[optimizer.Node][]bool

// computeStoredReads finds these columns by two walks of indexReadSetWalk: one with
// all columns that are read, and one with those that are read as values.
func computeStoredReads(root optimizer.Node) storedReads {
	if !findsStoredForm(root) {
		return nil
	}
	all, values := scanReadSets(root, exprReadSet), scanReadSets(root, exprValueReadSet)
	var sets storedReads
	for n, read := range all {
		value := values[n]
		if read == nil || value == nil {
			continue
		}
		var set []bool
		for i, r := range read {
			if r && (i >= len(value) || !value[i]) {
				if set == nil {
					set = make([]bool, len(read))
				}
				set[i] = true
			}
		}
		if set != nil {
			if sets == nil {
				sets = storedReads{}
			}
			sets[n] = set
		}
	}
	return sets
}

// findsStoredForm reports whether readsStoredForm holds for a function in the plan.
func findsStoredForm(root optimizer.Node) (found bool) {
	switch root.(type) {
	case nil:
		return false
	case *optimizer.Insert, *optimizer.Update, *optimizer.Delete, *optimizer.Merge:
		return slices.ContainsFunc(optimizer.PlanChildren(root), findsStoredForm)
	}
	optimizer.WalkPlanExprsDeep(root, func(e optimizer.Expr) {
		if x, ok := e.(*optimizer.FuncCall); ok && !found {
			found = readsStoredForm(x)
		}
	})
	return found
}

// scanReadSets has the columns of each scan of a user's table that are read, by the
// rule reads. nil is all of them.
func scanReadSets(root optimizer.Node, reads func([]optimizer.Expr) []bool) map[optimizer.Node][]bool {
	sets := map[optimizer.Node][]bool{}
	w := indexReadSetWalk{sets: indexReadSets{}, reads: reads}
	w.table = func(n optimizer.Node, table *catalog.Table, need []bool) {
		if table == nil || table.OID < catalog.FirstUserOID {
			return
		}
		need = readSetFit(need, len(table.Columns))
		if prev, ok := sets[n]; ok {
			need = readSetUnion(prev, need)
		}
		sets[n] = need
	}
	walked := map[optimizer.Node]bool{}
	var from func(n optimizer.Node)
	from = func(n optimizer.Node) {
		if !walked[n] {
			walked[n] = true
			w.walk(n, nil)
		}
	}
	w.other = func(n optimizer.Node) {
		for _, c := range optimizer.PlanChildren(n) {
			from(c)
		}
	}
	from(root)
	optimizer.WalkPlanExprsDeep(root, func(e optimizer.Expr) {
		for _, sub := range optimizer.ExprSubplans(e) {
			from(sub)
		}
	})
	for n, need := range w.sets {
		if n.Table.OID >= catalog.FirstUserOID {
			sets[n] = need
		}
	}
	return sets
}

// exprValueReadSet is exprReadSet without the columns that are read as they are
// stored.
func exprValueReadSet(exprs []optimizer.Expr) []bool {
	set := exprReadSet(exprs)
	if set == nil {
		return nil
	}
	reads := make([]int, len(set))
	count := func(e optimizer.Expr, n int) {
		if c, ok := e.(*optimizer.ColumnRef); ok && c.Index >= 0 {
			reads[c.Index] += n
		}
	}
	for _, e := range exprs {
		if e == nil {
			continue
		}
		optimizer.WalkExprHostScope(e, func(x optimizer.Expr) {
			count(x, 1)
			switch x := x.(type) {
			case *optimizer.FuncCall:
				if readsStoredForm(x) {
					count(x.Args[0], -1)
				}
			case *optimizer.IsNullExpr:
				if c, ok := x.Operand.(*optimizer.ColumnRef); ok && c.Type.Class == 0 {
					count(c, -1)
				}
			}
		})
	}
	for i := range set {
		set[i] = reads[i] > 0
	}
	return set
}

// readsStoredForm reports whether x is a function that takes its first argument as
// KindStored.
func readsStoredForm(x *optimizer.FuncCall) bool {
	if x.RoutineOID != 0 || x.ReturnType != "" || len(x.Args) == 0 {
		return false
	}
	switch x.Name {
	case "pg_column_size", "pg_column_compression", "pg_column_toast_chunk_id":
		return len(x.Args) == 1
	case "octet_length", "length", "substr", "substring":
		c, ok := x.Args[0].(*optimizer.ColumnRef)
		if !ok || c.Type.IsArray || c.Type.Class != 0 {
			return false
		}
		for _, arg := range x.Args[1:] { // evaluated twice
			simple := true
			optimizer.WalkExprHostScope(arg, func(e optimizer.Expr) {
				_, call := e.(*optimizer.FuncCall)
				simple = simple && !call && len(optimizer.ExprSubplans(e)) == 0
			})
			if !simple {
				return false
			}
		}
		switch c.Type.Name {
		case "bytea":
			return true
		case "text", "varchar":
			return x.Name != "length"
		case "bpchar", "char":
			return x.Name == "octet_length"
		}
	}
	return false
}

// applyStoredReads marks the columns of plan's table that the scan passes on as
// they are stored.
func applyStoredReads(ctx *Context, plan optimizer.Node, info []colTypeInfo) {
	if ctx.storedReads == nil {
		return
	}
	for i, stored := range ctx.storedReads[plan] {
		if stored && i < len(info) && info[i].attLen == -1 {
			info[i].stored, info[i].isNumeric = true, false
		}
	}
}

// storedDatum copies the stored form of the value that data begins with.
func storedDatum(data []byte) (d Datum, size int, ok bool) {
	if varatt.IsExternal(data) {
		size, ok = varatt.PointerSize, len(data) >= varatt.PointerSize
	} else {
		size, ok = physicalPGVarlenaSize(data)
	}
	if !ok {
		return d, 0, false
	}
	return Datum{Kind: KindStored, Buf: append([]byte(nil), data[:size]...)}, size, true
}

// storedRawSize is toast_raw_datum_size without the length word.
func storedRawSize(stored []byte) (int64, error) {
	switch {
	case varatt.IsExternal(stored):
		ptr, err := varatt.ParsePointer(stored)
		return int64(ptr.RawSize) - 4, err
	case varatt.IsCompressed(stored):
		return int64(binary.LittleEndian.Uint32(stored[4:]) &^ (3 << 30)), nil
	case stored[0]&1 == 1:
		return int64(len(stored)) - 1, nil
	}
	return int64(len(stored)) - 4, nil
}

const noteCompressed = 1 << 30

// storedNote is what a value made from stored still tells of it, in Datum.Hi: the
// size, whether it is compressed, and its chunk_id if it is out of line. A value
// that was neither has no note: columnSize knows its size.
func storedNote(stored []byte) uint64 {
	size, id := uint64(len(stored)), uint64(0)
	compressed := varatt.IsCompressed(stored)
	if varatt.IsExternal(stored) {
		ptr, err := varatt.ParsePointer(stored)
		if err != nil {
			return 0
		}
		size, id, compressed = uint64(ptr.Size()), uint64(ptr.ValueID), ptr.Compressed()
	}
	note := id<<32 | size
	if compressed {
		note |= noteCompressed
	}
	return note
}

// noteCompressedSize gives d, the value of the compressed stored value that data
// begins with, its storedNote.
//
//go:noinline
func noteCompressedSize(d *Datum, data []byte) {
	if n, ok := physicalPGVarlenaSize(data); ok {
		d.Hi = uint64(n) | noteCompressed
	}
}

// hasStoredNote reports whether Hi of a datum of that kind is free for the note.
func hasStoredNote(d Datum) bool { return d.Kind != KindInterval && d.Kind != KindTime }

// noteOf is the storedNote of v, the value of e.
func noteOf(e optimizer.Expr, v Datum) (note uint64, err error) {
	switch {
	case v.Kind == KindStored:
		if note = storedNote(v.Buf); note == 0 {
			_, err = varatt.ParsePointer(v.Buf)
		}
	case hasStoredNote(v):
		_, column := e.(*optimizer.ColumnRef)
		if _, outer := e.(*optimizer.OuterColumnRef); column || outer || v.Kind != KindNumeric { // -n keeps it
			note = v.Hi
		}
	}
	return note, err
}

// storedSlice is detoast_attr_slice: length bytes of the value from offset on, or
// fewer if it ends before.
func storedSlice(ctx *Context, stored []byte, offset, length int64) ([]byte, error) {
	total, err := storedRawSize(stored)
	if err != nil {
		return nil, err
	}
	offset = min(offset, total)
	end := offset + min(length, total-offset)
	if !varatt.IsExternal(stored) {
		if varatt.IsCompressed(stored) {
			raw, err := varatt.DecompressPrefix(stored[4:], int(end))
			if err != nil {
				return nil, &ExecError{Code: "XX001", Message: err.Error()}
			}
			return raw[offset:], nil
		}
		return stored[int64(len(stored))-total:][offset:end], nil
	}
	ptr, err := varatt.ParsePointer(stored)
	if err != nil {
		return nil, err
	}
	main, err := mainRelOfToast(ctx, ptr.ToastRelID)
	if err != nil {
		return nil, err
	}
	if !ptr.Compressed() {
		return fetchToastSlice(ctx, main, ptr, int(offset), int(end-offset), nil)
	}
	need := min(4+pglz.MaxCompressedSize(int(end)), ptr.Size())
	data, err := fetchToastSlice(ctx, main, ptr, 0, need, nil)
	if err != nil {
		return nil, err
	}
	raw, err := varatt.DecompressPrefix(data, int(end))
	if err != nil {
		return nil, &ExecError{Code: "XX001", Message: err.Error()}
	}
	return raw[offset:], nil
}

// mainRelOfToast is the file of the table whose TOAST relation has the OID oid.
func mainRelOfToast(ctx *Context, oid uint32) (storage.RelFileNode, error) {
	if im, ok := underlyingInMemory(ctx.Catalog); ok {
		if t, ok := im.ToastParentTable(oid, ctx.CurrentDatabaseOid); ok {
			return im.RelFileNode(t), nil
		}
	}
	return storage.RelFileNode{}, &ExecError{Code: "XX000", Message: "could not open relation with OID " + NewIntDatum(int64(oid)).Format()}
}

// storedSubstrArgs reads of the first argument of substr, as it is stored, what the
// other arguments ask for: of a bytea the bytes themselves, and from is moved to
// them; of a text everything before their end, as its characters are counted.
func storedSubstrArgs(x *optimizer.FuncCall, slot SlotView, ctx *Context, stored []byte, from Datum) (src, newFrom Datum, err error) {
	count := Datum{Kind: KindInt, Int: math.MaxInt64 / 8} // more than a value has
	if len(x.Args) == 3 {
		if count, err = evalExprSlot(x.Args[2], slot, ctx); err != nil {
			return NullDatum, from, err
		}
	}
	bytea := x.Args[0].(*optimizer.ColumnRef).Type.Name == "bytea"
	skip, end := int64(0), int64(math.MaxInt64)
	if from.Kind == KindInt && count.Kind == KindInt && count.Int >= 0 { // not a pattern
		end = max(from.Int+count.Int-1, 0)
		if bytea {
			skip = min(max(from.Int-1, 0), end)
			from.Int -= skip
		} else {
			end *= 4 // pg_encoding_max_length
		}
	}
	data, err := storedSlice(ctx, stored, skip, end-skip)
	if bytea {
		return NewBytesDatum(data), from, err
	}
	return NewStringDatum(string(data)), from, err
}
