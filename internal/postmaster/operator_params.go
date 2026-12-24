package postmaster

import (
	"github.com/goopg/goopg/internal/utils/misc"
)

// operatorSearchPath is search_path as operators see it: unlike table lookup
// it does not fall back to public.
func operatorSearchPath(sess *misc.SessionRegistry) []string {
	_, eff, ok := sess.Get("search_path")
	return operatorSchemas(eff, ok)
}

func operatorSchemas(path string, ok bool) []string {
	if !ok {
		return []string{"public"}
	}
	var out []string
	for _, s := range misc.SearchPath(path) {
		if s != "$user" {
			out = append(out, s)
		}
	}
	return out
}
