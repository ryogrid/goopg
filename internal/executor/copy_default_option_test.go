package executor

import (
	"strings"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestCopyFromDefaultOption pins COPY FROM ... (DEFAULT 'string') (PG 16+,
// copyfromparse.c NextCopyFrom): an unquoted field equal to the marker takes
// the column's default instead of going through the input function; a quoted
// one in CSV is data; in TEXT the raw field (before backslash processing) is
// compared; a marker in a column without a default is 22P04 "unexpected
// default marker in COPY data". The CSV rows and expected output are
// psql/t/001_basic.pl's \copy ... default 'placeholder' step. M0095-0004c2.
func TestCopyFromDefaultOption(t *testing.T) {
	ctx, cat, cleanup := newDDLFixture(t)
	defer cleanup()
	runSQL(t, ctx, `CREATE TABLE copy_default (
		id integer PRIMARY KEY,
		text_value text NOT NULL DEFAULT 'test',
		ts_value timestamp without time zone NOT NULL DEFAULT '2022-07-05')`)
	tbl, ok := cat.LookupTable(parser.ObjectName{Name: "copy_default"})
	if !ok {
		t.Fatal("copy_default not found")
	}
	copyFrom := func(opts []parser.CopyOption, lines ...string) error {
		t.Helper()
		cf, err := NewCopyFromExecutor(ctx, &optimizer.Copy{
			Direction: optimizer.CopyFrom, Table: tbl, ColumnIndex: []int{0, 1, 2},
			Endpoint: optimizer.CopyEndpointStdin, Options: opts,
		})
		if err != nil {
			return err
		}
		for _, l := range lines {
			if err := cf.PushLine([]byte(l)); err != nil {
				return err
			}
		}
		return cf.Finish()
	}
	csv := []parser.CopyOption{{Name: "format", Value: "csv"}, {Name: "default", Value: "placeholder"}}
	if err := copyFrom(csv, "1,value,2022-07-04", "2,placeholder,2022-07-03", "3,placeholder,placeholder",
		`4,"placeholder",2022-07-01`); err != nil {
		t.Fatal(err)
	}
	if err := copyFrom([]parser.CopyOption{{Name: "default", Value: `\D`}}, "5\t\\D\t\\D"); err != nil {
		t.Fatal(err)
	}
	want := "1|value|2022-07-04 00:00:00;2|test|2022-07-03 00:00:00;3|test|2022-07-05 00:00:00;" +
		"4|placeholder|2022-07-01 00:00:00;5|test|2022-07-05 00:00:00"
	if got := strings.Join(renderRows(runSQL(t, ctx, "SELECT id, text_value, ts_value::text FROM copy_default ORDER BY id")), ";"); got != want {
		t.Fatalf("rows\ngot  %s\nwant %s", got, want)
	}

	err := copyFrom(csv, "placeholder,value,2022-07-04")
	xe, isExec := err.(*ExecError)
	if !isExec || xe.Code != "22P04" || xe.Message != "unexpected default marker in COPY data" ||
		xe.Detail != `Column "id" has no default value.` {
		t.Fatalf("marker in a column without a default: %#v", err)
	}
}
