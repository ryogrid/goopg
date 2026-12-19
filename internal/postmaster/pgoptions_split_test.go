package postmaster

import (
	"reflect"
	"testing"
)

// TestParsePGOptionsSplitOpts pins postinit.c pg_split_opts and
// process_postgres_switches for the startup "options" string: a backslash
// escapes the next character (pgbench 001 sends
// `-c default_transaction_isolation=repeatable\ read`), and `--name=value`
// is a GUC switch with '-' in the name read as '_'. M0095-0004i10.
func TestParsePGOptionsSplitOpts(t *testing.T) {
	for _, c := range []struct {
		in   string
		want map[string]string
	}{
		{`-c default_transaction_isolation=repeatable\ read`, map[string]string{"default_transaction_isolation": "repeatable read"}},
		{`-c application_name=a\ b -c work_mem=1MB`, map[string]string{"application_name": "a b", "work_mem": "1MB"}},
		{`-cwork_mem=2MB   --search-path=x\\y`, map[string]string{"work_mem": "2MB", "search_path": `x\y`}},
		{`-c`, map[string]string{}},
		{`  -c  a=1\	b  `, map[string]string{"a": "1\tb"}},
	} {
		if got := parsePGOptions(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("parsePGOptions(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
