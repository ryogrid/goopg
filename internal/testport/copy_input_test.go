package testport

import "testing"

// What COPY and the input functions of numbers take, compared with PostgreSQL.

func TestPort_CopyNumeric(t *testing.T) { runCompareScript(t, "copy_numeric") }

func TestPort_NumericText(t *testing.T) { runCompareScript(t, "numeric_text") }

func TestPort_CopyOnError(t *testing.T) { runCompareScript(t, "copy_on_error") }
