package misc

import (
	"strings"
	"testing"
)

func withModule(t *testing.T) *Registry {
	t.Helper()
	saved := moduleDefs
	t.Cleanup(func() { moduleDefs = saved })
	DefineModule("mod", "mod", func() []*Variable {
		return []*Variable{
			NewVariable(Variable{Name: "mod.name", Type: TypeString, Context: ContextUserset}),
			NewVariable(Variable{Name: "mod.num", Type: TypeInt, BootVal: "7", Context: ContextUserset}),
		}
	})
	return BuildDefaultRegistry()
}

func get(t *testing.T, s *SessionRegistry, name string) string {
	t.Helper()
	_, v, ok := s.Get(name)
	if !ok {
		return "<none>"
	}
	return v
}

func TestLoadModuleTurnsPlaceholdersIntoVariables(t *testing.T) {
	r := withModule(t)
	if err := r.ApplyConfigEntries([]ConfigEntry{{Name: "mod.name", Value: "file"}, {Name: "mod.bogus", Value: "x"}, {Name: "other.x", Value: "y"}}); err != nil {
		t.Fatal(err)
	}
	s, other := NewSessionRegistry(r), NewSessionRegistry(r)
	if got := get(t, s, "mod.name"); got != "file" {
		t.Errorf("placeholder from the file = %q", got)
	}
	if got := get(t, s, "mod.num"); got != "<none>" {
		t.Errorf("unset variable of an unloaded library = %q", got)
	}
	for name, v := range map[string]string{"mod.num": "nonsense", "mod.typo": "1"} {
		if err := s.Set(name, v, false); err != nil {
			t.Fatal(err)
		}
	}
	var msgs []string
	for _, w := range s.LoadModule("mod") {
		msgs = append(msgs, w.Msg)
	}
	if got := strings.Join(msgs, "|"); strings.Count(got, "|") != 2 ||
		!strings.Contains(got, `invalid configuration parameter name "mod.bogus", removing it|invalid configuration parameter name "mod.typo", removing it`) {
		t.Errorf("warnings = %q", got)
	}
	for name, want := range map[string]string{"mod.name": "file", "mod.num": "7", "mod.typo": "<none>", "mod.bogus": "<none>", "other.x": "y"} {
		if got := get(t, s, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	err := s.Set("mod.typo", "1", false)
	if ve, ok := err.(*ValidationError); !ok || ve.SQLState() != "42602" || ve.Detail != `"mod" is a reserved prefix.` {
		t.Errorf("SET under a reserved prefix: %v", err)
	}
	// Only this session has loaded the library.
	if got := get(t, other, "mod.bogus"); got != "x" {
		t.Errorf("other session's placeholder = %q", got)
	}
	if err := other.Set("mod.typo", "1", false); err != nil {
		t.Error(err)
	}
}

func TestCustomNamesFromFilesAndCommandLine(t *testing.T) {
	r := withModule(t)
	if err := r.ApplyConfigEntries([]ConfigEntry{{Name: "mod.name", Value: "file"}, {Name: "a.b", Value: "file"}, {Name: "c.d", Value: "file"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Set("a.b", "argv", SourceCommandLine); err != nil {
		t.Fatal(err)
	}
	res := r.ApplyReloadEntries([]ConfigEntry{{Name: "mod.name", Value: "new"}, {Name: "a.b", Value: "ignored"}})
	if got := strings.Join(res.Changed, ","); got != "c.d,mod.name" {
		t.Errorf("changed = %q", got)
	}
	s := NewSessionRegistry(r)
	s.LoadModule("mod")
	for name, want := range map[string]string{"mod.name": "new", "a.b": "argv", "c.d": ""} {
		if got := get(t, s, name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestResetCreatesPlaceholder(t *testing.T) {
	s := NewSessionRegistry(BuildDefaultRegistry())
	if err := s.Reset("foo.bar"); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "foo.bar"); got != "" {
		t.Errorf("foo.bar = %q", got)
	}
	if err := s.Reset("1a.b"); err == nil || !strings.Contains(err.Error(), "invalid configuration parameter name") {
		t.Errorf("RESET 1a.b: %v", err)
	}
}
