package testport

import (
	_ "embed"
	"testing"
)

//go:embed testdata/literal_operands.sql
var literalOperandsScript string

// TestPort_LiteralOperands: a literal takes the type of the other operand, and a
// value which that type does not accept is an error. Such literals were compared
// as text, so `delete … where id <> 'x'` deleted every row.
func TestPort_LiteralOperands(t *testing.T) {
	sameAsPG(t, literalOperandsScript)
}
