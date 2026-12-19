package initdb

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestInitRejectsInvalidSet pins initdb's bootstrap read of the generated
// postgresql.conf: --set with an unknown parameter or a value the parameter
// rejects fails initdb ("configuration file ... contains errors"), while a
// known parameter and a dotted custom placeholder succeed. initdb/t/001_initdb.pl
// "fails for invalid --set option". M0095-0004k1.
func TestInitRejectsInvalidSet(t *testing.T) {
	for _, c := range []struct {
		set     GUCSetting
		wantErr string
	}{
		{GUCSetting{Name: "foo", Value: "bar"}, `unrecognized configuration parameter "foo"`},
		{GUCSetting{Name: "work_mem", Value: "abc"}, `contains errors`},
		{GUCSetting{Name: "work_mem", Value: "128"}, ""},
		{GUCSetting{Name: "myext.knob", Value: "1"}, ""},
	} {
		err := Init(Options{DataDir: filepath.Join(t.TempDir(), "data"), NoSync: true, ExtraGUC: []GUCSetting{c.set}})
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("--set %s=%s: %v", c.set.Name, c.set.Value, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("--set %s=%s: err = %v, want it to contain %q", c.set.Name, c.set.Value, err, c.wantErr)
		}
	}
}
