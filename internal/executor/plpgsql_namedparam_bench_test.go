package executor

import (
	"fmt"
	"strings"
	"testing"
)

// BenchmarkTriggerFiring measures a row-level PL/pgSQL trigger firing per
// inserted row (review/260831 ES-9): the trigger body used to be re-parsed on
// every firing.
func BenchmarkTriggerFiring(b *testing.B) {
	ctx, cleanup := newVMFixture(b)
	defer cleanup()
	run := func(sql string) { benchExecSQL(b, ctx, sql) }

	run("CREATE TABLE trigbench (id int, v int)")
	run(`CREATE FUNCTION trigbench_fn() RETURNS trigger AS $$
BEGIN
  NEW.v := NEW.v + 1;
  RETURN NEW;
END;
$$ LANGUAGE plpgsql`)
	run("CREATE TRIGGER trigbench_trg BEFORE INSERT ON trigbench FOR EACH ROW EXECUTE FUNCTION trigbench_fn()")

	var vals strings.Builder
	for i := 0; i < 100; i++ {
		if i > 0 {
			vals.WriteString(",")
		}
		fmt.Fprintf(&vals, "(%d, %d)", i, i)
	}
	stmt := "INSERT INTO trigbench VALUES " + vals.String()

	b.ReportAllocs()
	for b.Loop() {
		run(stmt)
	}
}
