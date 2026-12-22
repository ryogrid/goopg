package executor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
)

// TestPgCurrentLogfile checks misc.c pg_current_logfile: the first line
// without an argument, the matching line per format, NULL when the file or
// the line is missing, and 22023 for an unsupported format.
func TestPgCurrentLogfile(t *testing.T) {
	dir := t.TempDir()
	ctx := &Context{DataDir: dir}
	call := func(args ...optimizer.Expr) (Datum, error) {
		return evalPgCurrentLogfile(&optimizer.FuncCall{Name: "pg_current_logfile", Args: args}, nil, ctx)
	}
	lit := func(s string) optimizer.Expr { return &optimizer.StringConst{Value: s} }
	if d, err := call(); err != nil || !d.IsNull() {
		t.Fatalf("no current_logfiles: %v %v", d, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "current_logfiles"),
		[]byte("stderr log/a.log\ncsvlog log/a.csv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []optimizer.Expr
		want string
	}{
		{nil, "log/a.log"},
		{[]optimizer.Expr{lit("csvlog")}, "log/a.csv"},
	} {
		d, err := call(tc.args...)
		if err != nil || d.StringValue() != tc.want {
			t.Errorf("%v: %q %v, want %q", tc.args, d.StringValue(), err, tc.want)
		}
	}
	if d, err := call(lit("jsonlog")); err != nil || !d.IsNull() {
		t.Errorf("jsonlog without a line: %v %v", d, err)
	}
	_, err := call(lit("foo"))
	if ee, ok := err.(*ExecError); !ok || ee.Code != "22023" {
		t.Errorf("foo: %v", err)
	}
}
