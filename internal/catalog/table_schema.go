package catalog

// InSchema reports whether schema, as written in schema.table.column, is the
// schema of t. A table created by an unqualified name keeps an empty Schema,
// which stands for public; pg_temp is the schema of a temporary table; an item that
// is no relation has an empty Schema too, and no OID.
func (t *Table) InSchema(schema string) bool {
	switch {
	case t.Temp && schema == "pg_temp":
		return true
	case t.Schema != "":
		return schema == t.Schema
	}
	return t.OID != 0 && schema == "public"
}
