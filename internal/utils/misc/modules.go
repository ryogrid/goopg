package misc

import (
	"fmt"
	"slices"
	"strings"
)

// Variables of loadable libraries, and custom (dotted) names in general.
//
// PostgreSQL defines a library's variables when a backend loads it: _PG_init
// calls DefineCustom*Variable and MarkGUCPrefixReserved. A Registry is shared
// by all sessions without a lock, so here every built-in library's variables
// exist in it from the start, set aside; a session sees them only after
// LoadModule. Before that the name is what it is in PostgreSQL: a placeholder
// if it has been given a value, unrecognised otherwise.

// moduleDef is what a library's _PG_init does to the GUC table.
type moduleDef struct {
	name, prefix string
	vars         func() []*Variable
}

var moduleDefs []moduleDef

// DefineModule declares a library's variables, and the prefix it reserves, for
// every Registry built afterwards. Call it from an init function.
func DefineModule(name, prefix string, vars func() []*Variable) {
	moduleDefs = append(moduleDefs, moduleDef{name, prefix, vars})
}

type moduleVar struct {
	module string
	v      *Variable
}

func (r *Registry) defineModules() {
	r.moduleVars = map[string]moduleVar{}
	for _, d := range moduleDefs {
		if d.vars == nil {
			continue
		}
		for _, v := range d.vars() {
			r.moduleVars[strings.ToLower(v.Name)] = moduleVar{d.name, v}
		}
	}
}

// SetSharedModules records the libraries of shared_preload_libraries, which
// every session has loaded from the start. It returns the warnings of loading
// them.
func (r *Registry) SetSharedModules(names []string) []*ValidationError {
	probe := NewSessionRegistry(r)
	var warnings []*ValidationError
	for _, n := range names {
		warnings = append(warnings, probe.LoadModule(n)...)
	}
	r.sharedModules = names
	return warnings
}

// newPlaceholder is add_placeholder_variable.
func newPlaceholder(name string) *Variable {
	return NewVariable(Variable{
		Name:    name,
		Type:    TypeString,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagCustom | FlagDisallowInFile | FlagNotInSample,
	})
}

// placeholder returns the server-wide placeholder for a lower-case name: one
// that a configuration file or the command line has given a value.
func (r *Registry) placeholder(lname string) (*Variable, bool) {
	m := r.placeholders.Load()
	if m == nil {
		return nil, false
	}
	v, ok := (*m)[lname]
	return v, ok
}

// setCustomGlobal gives a custom name a server-wide value. The map is replaced,
// not changed, because sessions read it. It reports whether the value changed.
func (r *Registry) setCustomGlobal(name, value string, source Source) (bool, error) {
	if !isCustomGUCName(name) {
		return false, customNameError(name, nil)
	}
	key := strings.ToLower(name)
	old, had := r.placeholder(key)
	if had && old.Source > source {
		return false, nil
	}
	if mv, ok := r.moduleVars[key]; ok {
		canon, err := mv.v.canonicalize(value)
		if err != nil {
			return false, err
		}
		mv.v.Value, mv.v.Source = canon, source
		noteChange()
	}
	v := newPlaceholder(name)
	v.Value, v.Source = value, source
	next := map[string]*Variable{}
	if m := r.placeholders.Load(); m != nil {
		for k, p := range *m {
			next[k] = p
		}
	}
	next[key] = v
	r.placeholders.Store(&next)
	return !had || old.Value != value, nil
}

// reloadPlaceholders resets the custom names that the configuration files no
// longer mention and returns those that changed.
func (r *Registry) reloadPlaceholders(present map[string]bool) []string {
	m := r.placeholders.Load()
	if m == nil {
		return nil
	}
	var changed []string
	for key, v := range *m {
		if v.Source != SourceConfigFile || present[key] {
			continue
		}
		if mv, ok := r.moduleVars[key]; ok {
			mv.v.Value, mv.v.Source = mv.v.BootVal, SourceDefault
			noteChange()
		}
		if v.Value != "" {
			changed = append(changed, v.Name)
		}
		// PostgreSQL's placeholder stays, at its default.
		_, _ = r.setCustomGlobal(v.Name, "", SourceConfigFile)
	}
	slices.Sort(changed)
	return changed
}

// customNameError is assignable_custom_variable_name: why name may not be
// created as a placeholder, nil when it may.
func customNameError(name string, reserved []string) error {
	prefix, _, dotted := strings.Cut(name, ".")
	switch {
	case !dotted:
		return &ValidationError{Code: "42704", Msg: fmt.Sprintf("unrecognized configuration parameter \"%s\"", name)}
	case !isCustomGUCName(name):
		return &ValidationError{Code: "42602", Msg: fmt.Sprintf("invalid configuration parameter name \"%s\"", name),
			Detail: "Custom parameter names must be two or more simple identifiers separated by dots."}
	case slices.Contains(reserved, prefix):
		return &ValidationError{Code: "42602", Msg: fmt.Sprintf("invalid configuration parameter name \"%s\"", name),
			Detail: fmt.Sprintf("\"%s\" is a reserved prefix.", prefix)}
	}
	return nil
}

// CheckCustomName is customNameError where no session is at hand to know
// reserved prefixes.
func CheckCustomName(name string) error { return customNameError(name, nil) }

// CheckAssignableName reports whether this session may set name: nil for a
// variable it has, otherwise the answer of assignable_custom_variable_name.
func (s *SessionRegistry) CheckAssignableName(name string) error {
	if _, ok := s.lookupVariable(name); ok {
		return nil
	}
	if isPostgresGUC(name) {
		return nil // one that goopg does not have, or an old name
	}
	return customNameError(name, s.reserved)
}

// ModuleLoaded reports whether the session has loaded the library.
func (s *SessionRegistry) ModuleLoaded(module string) bool {
	return slices.Contains(s.modules, module)
}

// LoadedModules lists the session's libraries in the order they were loaded.
func (s *SessionRegistry) LoadedModules() []string { return slices.Clone(s.modules) }

// LoadModule makes the library part of the session, doing for the GUC table
// what its _PG_init does. The warnings it returns are for the client. Loading
// is not undone by a rollback.
func (s *SessionRegistry) LoadModule(module string) []*ValidationError {
	if s.ModuleLoaded(module) {
		return nil
	}
	s.modules = append(s.modules, module)
	var warnings []*ValidationError
	for key, mv := range s.global.moduleVars {
		if mv.module == module {
			warnings = append(warnings, s.replacePlaceholder(key, mv.v)...)
		}
	}
	for _, d := range moduleDefs {
		if d.name == module && d.prefix != "" {
			warnings = append(warnings, s.reservePrefix(d.prefix)...)
		}
	}
	return warnings
}

// layers are the maps that may hold a session's value for a name.
func (s *SessionRegistry) layers() []map[string]string {
	return []map[string]string{s.startup, s.session, s.local}
}

// replacePlaceholder is define_custom_variable: the values given to the
// placeholder become the variable's, except those it does not accept.
func (s *SessionRegistry) replacePlaceholder(key string, v *Variable) []*ValidationError {
	delete(s.custom, key)
	var warnings []*ValidationError
	for _, layer := range s.layers() {
		value, ok := layer[key]
		if !ok {
			continue
		}
		canon, err := v.canonicalize(value)
		if err != nil {
			delete(layer, key)
			noteChange()
			warnings = append(warnings, &ValidationError{Code: "22023", Msg: err.Error()})
			continue
		}
		layer[key] = canon
		noteChange()
	}
	return warnings
}

// reservePrefix is MarkGUCPrefixReserved: it removes the placeholders under the
// prefix and refuses new ones.
func (s *SessionRegistry) reservePrefix(prefix string) []*ValidationError {
	found := map[string]string{} // lower-case name → name
	collect := func(m map[string]*Variable) {
		for key, v := range m {
			if strings.HasPrefix(v.Name, prefix+".") {
				if _, defined := s.lookupModuleVar(key); !defined {
					found[key] = v.Name
				}
			}
		}
	}
	collect(s.custom)
	if m := s.global.placeholders.Load(); m != nil {
		collect(*m)
	}
	s.reserved = append(s.reserved, prefix)
	var warnings []*ValidationError
	for key, name := range found {
		delete(s.custom, key)
		delete(s.txPrior, key)
		for _, layer := range s.layers() {
			delete(layer, key)
			noteChange()
		}
		warnings = append(warnings, &ValidationError{Code: "42602",
			Msg:    fmt.Sprintf("invalid configuration parameter name \"%s\", removing it", name),
			Detail: fmt.Sprintf("\"%s\" is now a reserved prefix.", prefix)})
	}
	slices.SortFunc(warnings, func(a, b *ValidationError) int { return strings.Compare(a.Msg, b.Msg) })
	return warnings
}

// lookupModuleVar finds a variable of a library the session has loaded.
func (s *SessionRegistry) lookupModuleVar(lname string) (*Variable, bool) {
	mv, ok := s.global.moduleVars[lname]
	if !ok || !s.ModuleLoaded(mv.module) {
		return nil, false
	}
	return mv.v, true
}

// lookupCustom finds a name that is not in the main table: a loaded library's
// variable, or a placeholder of this session or of the server.
func (s *SessionRegistry) lookupCustom(lname string) (*Variable, bool) {
	if v, ok := s.lookupModuleVar(lname); ok {
		return v, true
	}
	if v, ok := s.custom[lname]; ok {
		return v, true
	}
	v, ok := s.global.placeholder(lname)
	if !ok {
		return nil, false
	}
	if prefix, _, _ := strings.Cut(v.Name, "."); slices.Contains(s.reserved, prefix) {
		return nil, false // reservePrefix has removed it from this session
	}
	return v, true
}

// allVariables is the global table plus the loaded libraries' variables, in
// the order of Registry.All.
func (s *SessionRegistry) allVariables() []*Variable {
	all := s.global.All()
	for _, mv := range s.global.moduleVars {
		if s.ModuleLoaded(mv.module) {
			all = append(all, mv.v)
		}
	}
	slices.SortFunc(all, func(a, b *Variable) int { return strings.Compare(a.Name, b.Name) })
	return all
}
