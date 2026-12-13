package executor

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/parser"
)

// TestCopyFromUniqueViolationRejected pins M0149-0071a against PG 18.3's
// CopyFrom → ExecInsertIndexTuples(UNIQUE_CHECK_YES): a COPY FROM row whose
// key already exists in a unique / primary-key index fails with 23505
// "duplicate key value violates unique constraint", in both of CopyFrom's
// insert methods — the buffered CIM_MULTI path (checked at the flush, each
// row against the rows before it, so a duplicate inside one buffer is
// caught) and the row-at-a-time CIM_SINGLE path (here forced by a volatile
// default on an omitted column). Before the fix only the partition-routing
// path checked, so COPY stored duplicate keys (029_on_error.pl's initial
// table sync copied over an existing row instead of failing).
func TestCopyFromUniqueViolationRejected(t *testing.T) {
	cases := []struct {
		name, ddl string
		cols      []int
		lines     []string
	}{
		{"multi-existing-key", "CREATE TABLE cu_m1 (i int PRIMARY KEY, t text)", []int{0, 1}, []string{"2\tb", "1\tdup"}},
		{"multi-in-buffer", "CREATE TABLE cu_m2 (i int PRIMARY KEY, t text)", []int{0, 1}, []string{"5\ta", "5\tb"}},
		{"single-existing-key", "CREATE TABLE cu_s1 (i int PRIMARY KEY, t text DEFAULT random()::text)", []int{0}, []string{"1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cat, cleanup := newDDLFixture(t)
			defer cleanup()
			if err := runDDL(t, ctx, tc.ddl); err != nil {
				t.Fatalf("CREATE TABLE: %v", err)
			}
			name := tc.ddl[len("CREATE TABLE ") : len("CREATE TABLE ")+5]
			if _, err := runSQLCtxErr(t, ctx, "INSERT INTO "+name+" (i) VALUES (1)"); err != nil {
				t.Fatalf("INSERT: %v", err)
			}
			tbl, ok := cat.LookupTable(parser.ObjectName{Name: name})
			if !ok {
				t.Fatalf("%s not found", name)
			}
			cf, err := NewCopyFromExecutor(ctx, &optimizer.Copy{
				Direction:   optimizer.CopyFrom,
				Table:       tbl,
				ColumnIndex: tc.cols,
				Endpoint:    optimizer.CopyEndpointStdin,
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range tc.lines {
				if err = cf.PushLine([]byte(l)); err != nil {
					break
				}
			}
			if err == nil {
				err = cf.Finish()
			}
			var xe *ExecError
			if !errors.As(err, &xe) || xe.Code != "23505" || xe.Message != `duplicate key value violates unique constraint "`+name+`_pkey"` {
				t.Fatalf("err = %v, want 23505 duplicate key value violates unique constraint %q", err, name+"_pkey")
			}
		})
	}
}
