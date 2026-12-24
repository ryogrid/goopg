package extension

import (
	"embed"
	"fmt"
	"io/fs"
	"math"
	"slices"
	"strings"
)

// The control files and scripts of sharedir/extension, and the part of
// commands/extension.c that reads them.

// scriptFS holds PostgreSQL's own extension scripts, unchanged. They are
// Portions Copyright (c) 1996-2026, PostgreSQL Global Development Group, under
// the PostgreSQL License.
//
//go:embed scripts/*.sql
var scriptFS embed.FS

// Extension is a control file (ExtensionControlFile) with its scripts.
type Extension struct {
	Name, DefaultVersion, Comment string
	ModulePathname                string
	// Schema is set only for an extension that must live in that schema.
	Schema                          string
	Relocatable, Superuser, Trusted bool
	Requires, NoRelocate            []string
	// Scripts maps "1.0" (installation) and "1.0--1.1" (update) to the script.
	// An empty script means that goopg provides the objects itself.
	Scripts map[string]string
}

var extensions = []*Extension{
	{
		Name: "postgres_fdw", DefaultVersion: "1.2", ModulePathname: "$libdir/postgres_fdw",
		Comment:     "foreign-data wrapper for remote PostgreSQL servers",
		Relocatable: true, Superuser: true, Scripts: embeddedScripts("postgres_fdw"),
	},
	{
		Name: "pg_prewarm", DefaultVersion: "1.2", ModulePathname: "$libdir/pg_prewarm",
		Comment:     "prewarm relation data",
		Relocatable: true, Superuser: true, Scripts: embeddedScripts("pg_prewarm"),
	},
	{
		Name: "plpgsql", DefaultVersion: "1.0", ModulePathname: "$libdir/plpgsql",
		Comment: "PL/pgSQL procedural language", Schema: "pg_catalog",
		Superuser: true, Trusted: true, Scripts: builtinScripts("1.0"),
	},
	// goopg implements the next three without catalog rows for their members, but for the
	// type hstore.
	{
		Name: "amcheck", DefaultVersion: "1.4", ModulePathname: "$libdir/amcheck",
		Comment:     "functions for verifying relation integrity",
		Relocatable: true, Superuser: true,
		Scripts: builtinScripts("1.0", "1.0--1.1", "1.1--1.2", "1.2--1.3", "1.3--1.4"),
	},
	{
		Name: "hstore", DefaultVersion: "1.8", ModulePathname: "$libdir/hstore",
		Comment:     "data type for storing sets of (key, value) pairs",
		Relocatable: true, Superuser: true, Trusted: true,
		Scripts: hstoreScripts(),
	},
	{
		Name: "injection_points", DefaultVersion: "1.0", ModulePathname: "$libdir/injection_points",
		Comment:     "Test code for injection points",
		Relocatable: true, Superuser: true, Scripts: builtinScripts("1.0"),
	},
}

func embeddedScripts(name string) map[string]string {
	files, err := fs.Glob(scriptFS, "scripts/"+name+"--*.sql")
	if err != nil {
		panic(err)
	}
	out := map[string]string{}
	for _, f := range files {
		text, err := scriptFS.ReadFile(f)
		if err != nil {
			panic(err)
		}
		out[strings.TrimSuffix(strings.TrimPrefix(f, "scripts/"+name+"--"), ".sql")] = string(text)
	}
	return out
}

func builtinScripts(keys ...string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		out[k] = ""
	}
	return out
}

// hstoreScripts have only the type and its text form of the real ones.
func hstoreScripts() map[string]string {
	out := builtinScripts("1.1--1.2", "1.2--1.3", "1.3--1.4", "1.4--1.5", "1.5--1.6", "1.6--1.7", "1.7--1.8")
	out["1.4"] = `
CREATE TYPE hstore;
CREATE FUNCTION hstore_in(cstring) RETURNS hstore AS 'MODULE_PATHNAME' LANGUAGE C STRICT IMMUTABLE PARALLEL SAFE;
CREATE FUNCTION hstore_out(hstore) RETURNS cstring AS 'MODULE_PATHNAME' LANGUAGE C STRICT IMMUTABLE PARALLEL SAFE;
CREATE TYPE hstore (INTERNALLENGTH = -1, INPUT = hstore_in, OUTPUT = hstore_out, STORAGE = extended);`
	return out
}

// Register makes an extension available; for tests.
func Register(e *Extension) { extensions = append(extensions, e) }

// Unregister undoes Register.
func Unregister(e *Extension) {
	extensions = slices.DeleteFunc(slices.Clone(extensions), func(x *Extension) bool { return x == e })
}

// All returns every available extension, sorted by name.
func All() []*Extension {
	out := slices.Clone(extensions)
	slices.SortFunc(out, func(a, b *Extension) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// Find is read_extension_control_file, false when there is no control file.
func Find(name string) (*Extension, bool) {
	for _, e := range extensions {
		if e.Name == name {
			return e, true
		}
	}
	return nil, false
}

// NameError is an invalid extension or version name (SQLSTATE 22023).
type NameError struct{ Msg, Detail string }

func (e *NameError) Error() string { return e.Msg }

func checkName(what, plural, name string) error {
	detail := ""
	switch {
	case name == "":
		detail = plural + " names must not be empty."
	case strings.Contains(name, "--"):
		detail = plural + ` names must not contain "--".`
	case name[0] == '-' || name[len(name)-1] == '-':
		detail = plural + ` names must not begin or end with "-".`
	case strings.Contains(name, "/"):
		detail = plural + " names must not contain directory separator characters."
	default:
		return nil
	}
	return &NameError{Msg: fmt.Sprintf("invalid %s name: \"%s\"", what, name), Detail: detail}
}

// CheckName is check_valid_extension_name.
func CheckName(name string) error { return checkName("extension", "Extension", name) }

// CheckVersionName is check_valid_version_name.
func CheckVersionName(name string) error { return checkName("extension version", "Version", name) }

// Script returns the script text for an installation (from is "") or an update
// step. Substitutions are the caller's.
func (e *Extension) Script(from, version string) string {
	if from != "" {
		version = from + "--" + version
	}
	return e.Scripts[version]
}

// ScriptFile is the file name PostgreSQL shows in an error context.
func (e *Extension) ScriptFile(from, version string) string {
	if from != "" {
		version = from + "--" + version
	}
	return e.Name + "--" + version + ".sql"
}

// versionInfo is ExtensionVersionInfo.
type versionInfo struct {
	name        string
	reachable   []*versionInfo
	installable bool
	known       bool
	distance    int
	previous    *versionInfo
}

type versionGraph []*versionInfo

func (g *versionGraph) get(name string) *versionInfo {
	for _, v := range *g {
		if v.name == name {
			return v
		}
	}
	v := &versionInfo{name: name, distance: math.MaxInt}
	*g = append(*g, v)
	return v
}

// versions is get_ext_ver_list.
func (e *Extension) versions() versionGraph {
	keys := make([]string, 0, len(e.Scripts))
	for k := range e.Scripts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var g versionGraph
	for _, k := range keys {
		from, to, update := strings.Cut(k, "--")
		if !update {
			g.get(from).installable = true
			continue
		}
		v := g.get(from)
		v.reachable = append(v.reachable, g.get(to))
	}
	return g
}

// path is find_update_path: the versions to go through after start, nil when
// target cannot be reached.
func (g versionGraph) path(start, target *versionInfo, rejectIndirect bool) []string {
	for _, v := range g {
		v.known, v.distance, v.previous = false, math.MaxInt, nil
	}
	start.distance = 0
	for {
		var v *versionInfo
		for _, c := range g {
			if !c.known && (v == nil || v.distance > c.distance) {
				v = c
			}
		}
		if v == nil || v.distance == math.MaxInt {
			break
		}
		v.known = true
		if v == target {
			break
		}
		for _, r := range v.reachable {
			if rejectIndirect && r.installable {
				continue
			}
			switch d := v.distance + 1; {
			case d < r.distance:
				r.distance, r.previous = d, v
			case d == r.distance && r.previous != nil && v.name < r.previous.name:
				r.previous = v
			}
		}
	}
	if !target.known {
		return nil
	}
	var out []string
	for v := target; v != start; v = v.previous {
		out = append(out, v.name)
	}
	slices.Reverse(out)
	return out
}

// installPath is find_install_path.
func (g versionGraph) installPath(target *versionInfo) (start *versionInfo, best []string) {
	if target.installable {
		return target, nil
	}
	for _, v := range g {
		if !v.installable {
			continue
		}
		p := g.path(v, target, true)
		if p == nil {
			continue
		}
		if start == nil || len(p) < len(best) || len(p) == len(best) && start.name < v.name {
			start, best = v, p
		}
	}
	return start, best
}

// InstallPath returns the version whose installation script is run for version,
// and the updates to apply after it. ok is false when there is no way.
func (e *Extension) InstallPath(version string) (start string, updates []string, ok bool) {
	g := e.versions()
	v, updates := g.installPath(g.get(version))
	if v == nil {
		return "", nil, false
	}
	return v.name, updates, true
}

// UpdatePath is identify_update_path, nil when there is none. The two versions
// must differ.
func (e *Extension) UpdatePath(from, to string) []string {
	g := e.versions()
	start, target := g.get(from), g.get(to)
	return g.path(start, target, false)
}

// AvailableVersions lists the versions in the order of
// pg_available_extension_versions().
func (e *Extension) AvailableVersions() []string {
	g := e.versions()
	var out []string
	for _, v := range g {
		if !v.installable {
			continue
		}
		out = append(out, v.name)
		for _, v2 := range g {
			if v2.installable {
				continue
			}
			if start, _ := g.installPath(v2); start == v {
				out = append(out, v2.name)
			}
		}
	}
	return out
}

// VersionPath is a row of pg_extension_update_paths(); Path is nil when Target
// cannot be reached.
type VersionPath struct {
	Source, Target string
	Path           []string
}

// UpdatePaths is pg_extension_update_paths().
func (e *Extension) UpdatePaths() []VersionPath {
	g := e.versions()
	var out []VersionPath
	for _, a := range g {
		for _, b := range g {
			if a != b {
				out = append(out, VersionPath{a.name, b.name, g.path(a, b, false)})
			}
		}
	}
	return out
}
