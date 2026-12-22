package fdw

import "testing"

func TestRegistry(t *testing.T) {
	r := new(int)
	Register("$libdir/demo", "demo_handler", r)
	defer Unregister("demo", "demo_handler")
	for _, lib := range []string{"demo", "$libdir/demo", "/usr/lib/postgresql/demo.so"} {
		if got := Lookup(lib, "demo_handler"); got != any(r) {
			t.Errorf("Lookup(%q) = %v", lib, got)
		}
	}
	if got := Lookup("demo", "other"); got != nil {
		t.Errorf("unknown symbol = %v", got)
	}
}
