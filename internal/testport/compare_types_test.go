package testport

import (
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

func runCompareScript(t *testing.T, name string) {
	t.Helper()
	if testing.Short() {
		t.Skip("starts a server")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)
	n := tapnode.NewGoopg(t, repo, name, "--encoding=UTF8", "--locale=C")
	n.Start()
	defer n.Stop("fast")
	compareScript(t, n.ConnStr(), name)
}

// TestPort_CompareTimestamptz: timestamptz with timestamp and date.
func TestPort_CompareTimestamptz(t *testing.T) { runCompareScript(t, "compare_timestamptz") }

// TestPort_CompareFloat4: float4 with float8 and numeric.
func TestPort_CompareFloat4(t *testing.T) { runCompareScript(t, "compare_float4") }

// TestPort_ExecuteParams: the arguments of EXECUTE and their types.
func TestPort_ExecuteParams(t *testing.T) { runCompareScript(t, "execute_params") }

// TestPort_FloatAggregates: the aggregates over float4 and float8.
func TestPort_FloatAggregates(t *testing.T) { runCompareScript(t, "float_aggregates") }

// TestPort_CompareIndex: index scans find for two types what a sequential scan finds.
func TestPort_CompareIndex(t *testing.T) { runCompareScript(t, "compare_index") }

// TestPort_ComparePlans: the plans for comparisons of two types.
func TestPort_ComparePlans(t *testing.T) { runCompareScript(t, "compare_plans") }

// TestPort_FunctionLiterals: date and time literals in functions.
func TestPort_FunctionLiterals(t *testing.T) { runCompareScript(t, "function_literals") }

// TestPort_AssignFloat: float4 and float8 stored as numeric and as integers.
func TestPort_AssignFloat(t *testing.T) { runCompareScript(t, "assign_float") }

func TestPort_AssignFloatFunctions(t *testing.T) { runCompareScript(t, "assign_float_functions") }

func TestPort_AssignFloatPLpgSQL(t *testing.T) { runCompareScript(t, "assign_float_plpgsql") }

func TestPort_AssignFloatArrays(t *testing.T) { runCompareScript(t, "assign_float_arrays") }

// TestPort_ArrayLiterals: how the text of an array is read.
func TestPort_ArrayLiterals(t *testing.T) { runCompareScript(t, "array_literals") }
