package extension

import (
	"fmt"
	"path"
	"strings"

	"github.com/goopg/goopg/internal/utils/misc"
)

// Finding a library by the name a user gives (dfmgr.c, miscinit.c).

func init() {
	for _, m := range modules {
		misc.DefineModule(m.Name, m.GUCPrefix, m.GUCs)
	}
}

// LibraryError is an error of dfmgr.c.
type LibraryError struct{ Code, Msg string }

func (e *LibraryError) Error() string { return e.Msg }

// Resolve finds the library to load for LOAD or a preload list. When restricted
// is set only libraries directly in $libdir/plugins are allowed; none is
// installed there.
func Resolve(name string, restricted bool) (*Module, error) {
	const plugins = "$libdir/plugins/"
	if restricted && (!strings.HasPrefix(name, plugins) || strings.Contains(name[len(plugins):], "/")) {
		return nil, &LibraryError{"42501", fmt.Sprintf("access to library \"%s\" is not allowed", name)}
	}
	// substitute_path_macro
	if dir, _, slash := strings.Cut(name, "/"); slash && strings.HasPrefix(name, "$") && dir != "$libdir" {
		return nil, &LibraryError{"42602", "invalid macro name in path: " + name}
	}
	if m, ok := FindModule(name); ok {
		return m, nil
	}
	return nil, &LibraryError{"58P01", fmt.Sprintf("could not access file \"%s\": No such file or directory", name)}
}

// PreloadList is load_libraries' reading of a preload variable: the library
// names in it. syntaxOK is false for a malformed list, which is then ignored.
func PreloadList(value string, restricted bool) (names []string, syntaxOK bool) {
	names, ok := splitDirectories(value)
	if !ok {
		return nil, false
	}
	for i, n := range names {
		if restricted && !strings.Contains(n, "/") {
			names[i] = "$libdir/plugins/" + n
		}
	}
	return names, true
}

// splitDirectories is SplitDirectoriesString with ',' as the separator.
func splitDirectories(s string) ([]string, bool) {
	const space = " \t\n\r\f\v"
	s = strings.TrimLeft(s, space)
	if s == "" {
		return nil, true
	}
	var out []string
	for {
		var name string
		if strings.HasPrefix(s, `"`) {
			s = s[1:]
			for {
				i := strings.IndexByte(s, '"')
				if i < 0 {
					return nil, false
				}
				name += s[:i]
				s = s[i+1:]
				if !strings.HasPrefix(s, `"`) {
					break
				}
				name += `"`
				s = s[1:]
			}
		} else {
			i := strings.IndexByte(s, ',')
			if i < 0 {
				i = len(s)
			}
			name = strings.TrimRight(s[:i], space)
			if name == "" {
				return nil, false
			}
			s = s[i:]
		}
		if name != "" {
			name = path.Clean(name)
		}
		out = append(out, name)
		s = strings.TrimLeft(s, space)
		if s == "" {
			return out, true
		}
		if s[0] != ',' {
			return nil, false
		}
		s = strings.TrimLeft(s[1:], space)
	}
}
