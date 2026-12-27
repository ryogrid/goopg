package executor

import "github.com/goopg/goopg/internal/catalog"

// columnList identifies a list of columns by its place.
type columnList struct {
	first *catalog.Column
	n     int
}

// enumColumns has the enum types among cols, resolved once per statement, for
// rows that do not come from storage: their values can be labels, which compare as
// text.
func (ctx *Context) enumColumns(cols []catalog.Column) []*catalog.EnumType {
	if len(cols) == 0 {
		return nil
	}
	key := columnList{&cols[0], len(cols)}
	types, ok := ctx.enumCols[key]
	if ok {
		return types
	}
	for i := range cols {
		if cols[i].Dropped || cols[i].Type.IsArray {
			continue
		}
		if et, ok := enumInputType(ctx, cols[i].Type.Name); ok {
			if types == nil {
				types = make([]*catalog.EnumType, len(cols))
			}
			types[i] = et
		}
	}
	if ctx.enumCols == nil {
		ctx.enumCols = map[columnList][]*catalog.EnumType{}
	}
	ctx.enumCols[key] = types
	return types
}

// applyEnumColumns makes enum values of the labels in the columns that enumColumns
// found.
func applyEnumColumns(row Row, types []*catalog.EnumType) {
	if types == nil {
		return
	}
	for i, et := range types {
		if et == nil || i >= len(row) || row[i].Kind != KindString {
			continue
		}
		if v := et.ByLabel(row[i].StringValue()); v != nil {
			row[i] = NewEnumDatum(v)
		}
	}
}
