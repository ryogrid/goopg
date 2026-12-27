package testport

import "testing"

// TestSetConstraintsOutput compares SET CONSTRAINTS with PostgreSQL: over both
// protocols, names in schemas, constraints of partitions and domains.
func TestSetConstraintsOutput(t *testing.T) {
	comparePsqlOutput(t, "set_constraints")
}
