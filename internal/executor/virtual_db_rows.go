package executor

// databaseRows returns the rows of the system catalog table in the connection's database,
// if they are not those of every database (Context.DatabaseRows).
func databaseRows(ctx *Context, table string) ([][]string, bool) {
	if ctx == nil || ctx.DatabaseRows == nil {
		return nil, false
	}
	rows, ok := ctx.DatabaseRows(table)
	if ok {
		switch table {
		case "pg_attrdef":
			rows = shownAttrdefRows(ctx, rows)
		case "pg_depend":
			rows = append(rows, typeDependRows(ctx)...)
		}
	}
	return rows, ok
}
