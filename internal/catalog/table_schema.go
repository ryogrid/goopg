package catalog

// InSchema reports whether schema, as written in schema.table.column, is the
// schema of t. A table created by an unqualified name keeps an empty Schema,
// which stands for public, or pg_temp for a temporary table; a FROM item that
// is no relation has an empty Schema too, and no OID.
func (t *Table) InSchema(schema string) bool {
	switch {
	case t.Schema != "":
		return schema == t.Schema
	case t.Temp:
		return schema == "pg_temp"
	}
	return t.OID != 0 && schema == "public"
}
