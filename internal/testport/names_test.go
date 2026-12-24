package testport

import "testing"

// Names that differ only in case, and the system columns, in statements of all
// kinds on local and foreign tables.
func TestPort_ColumnNames(t *testing.T) {
	for _, name := range []string{"names", "system_columns"} {
		t.Run(name, func(t *testing.T) { runAsPostgreSQL(t, startLoopback(t), "names", name) })
	}
}
