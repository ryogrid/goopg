package testport

import "testing"

// Names that differ only in case, and the system columns, in statements of all
// kinds on local and foreign tables.
func TestPort_ColumnNames(t *testing.T) {
	n := startLoopback(t)
	for _, name := range []string{"system_columns"} {
		t.Run(name, func(t *testing.T) { runAsPostgreSQL(t, n, "names", name) })
	}
}
