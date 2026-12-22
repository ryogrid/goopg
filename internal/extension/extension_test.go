package extension

import (
	"reflect"
	"testing"
)

func TestFindModuleUsesTheBaseName(t *testing.T) {
	for _, p := range []string{"postgres_fdw", "postgres_fdw.so", "$libdir/postgres_fdw", "/any/dummy/path/postgres_fdw.so"} {
		if m, ok := FindModule(p); !ok || m.Name != "postgres_fdw" {
			t.Errorf("FindModule(%q) = %v, %v", p, m, ok)
		}
	}
	for _, p := range []string{"", "fdw", "$libdir/plugins/postgres_fdw", "postgres_fdw/x"} {
		if m, ok := FindModule(p); ok {
			t.Errorf("FindModule(%q) = %v, want none", p, m)
		}
	}
}

func TestResolveErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restricted bool
		code, msg  string
	}{
		{"nosuch", false, "58P01", `could not access file "nosuch": No such file or directory`},
		{"$foo/x", false, "42602", "invalid macro name in path: $foo/x"},
		{"postgres_fdw", true, "42501", `access to library "postgres_fdw" is not allowed`},
		{"$libdir/plugins/a/b", true, "42501", `access to library "$libdir/plugins/a/b" is not allowed`},
		{"$libdir/plugins/postgres_fdw", true, "58P01", `could not access file "$libdir/plugins/postgres_fdw": No such file or directory`},
	} {
		_, err := Resolve(tc.name, tc.restricted)
		if le, ok := err.(*LibraryError); !ok || le.Code != tc.code || le.Msg != tc.msg {
			t.Errorf("Resolve(%q, %v) = %v", tc.name, tc.restricted, err)
		}
	}
}

func TestPreloadList(t *testing.T) {
	for _, tc := range []struct {
		in         string
		restricted bool
		want       []string
		ok         bool
	}{
		{"", false, nil, true},
		{" a , \"b\"\"c, d\" ,/x//y/ ", false, []string{"a", `b"c, d`, "/x/y"}, true},
		{"a, x/b", true, []string{"$libdir/plugins/a", "x/b"}, true},
		{"a,,b", false, nil, false},
		{"a,", false, nil, false},
		{`"a`, false, nil, false},
		{`"a" b`, false, nil, false},
	} {
		if got, ok := PreloadList(tc.in, tc.restricted); ok != tc.ok || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("PreloadList(%q) = %q, %v", tc.in, got, ok)
		}
	}
}

func TestVersionPaths(t *testing.T) {
	fdw, _ := Find("postgres_fdw")
	if start, updates, ok := fdw.InstallPath("1.2"); !ok || start != "1.0" || !reflect.DeepEqual(updates, []string{"1.1", "1.2"}) {
		t.Errorf("InstallPath(1.2) = %q %q %v", start, updates, ok)
	}
	if _, _, ok := fdw.InstallPath("9.9"); ok {
		t.Error("InstallPath(9.9) found a way")
	}
	if got := fdw.AvailableVersions(); !reflect.DeepEqual(got, []string{"1.0", "1.1", "1.2"}) {
		t.Errorf("AvailableVersions = %q", got)
	}
	if got := fdw.UpdatePath("1.2", "1.0"); got != nil {
		t.Errorf("UpdatePath(1.2, 1.0) = %q", got)
	}

	// The shortest way wins, then the version that sorts first; an installable
	// version nearer to the target is preferred to one further away.
	e := &Extension{Name: "x", Scripts: builtinScripts("1", "1--2a", "1--2b", "2a--3", "2b--3", "3--4", "2--3", "2", "1--5", "5--6", "6--3")}
	if got := e.UpdatePath("1", "3"); !reflect.DeepEqual(got, []string{"2a", "3"}) {
		t.Errorf("UpdatePath(1, 3) = %q", got)
	}
	if start, updates, _ := e.InstallPath("4"); start != "2" || !reflect.DeepEqual(updates, []string{"3", "4"}) {
		t.Errorf("InstallPath(4) = %q %q", start, updates)
	}
}

func TestRegisterChecksTheSymbolList(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("registering an unknown symbol did not panic")
		}
	}()
	RegisterSymbol("postgres_fdw", "nosuch", 1)
}
