package testport

import "testing"

// Names that differ only in case, the system columns, and user-defined operators in
// stored expressions, in statements of all kinds.
func TestPort_ColumnNames(t *testing.T) {
	for _, name := range []string{"names", "system_columns", "operators"} {
		t.Run(name, func(t *testing.T) { runAsPostgreSQL(t, startLoopback(t), "names", name) })
	}
}
