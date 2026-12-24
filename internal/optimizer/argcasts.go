package optimizer

import (
	"slices"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser/parsefunc"
)

// ImplicitArgTypes are the types to which parse analysis coerces the arguments of a
// built-in function (make_fn_arguments); "" for an argument that has its type, or for
// which it is not known. The planner leaves most of these casts to the executor.
// ordered are the keys of WITHIN GROUP, which follow the arguments.
func ImplicitArgTypes(cat catalog.Catalog, name string, args, ordered []Expr) (types []string) {
	all := append(slices.Clip(args), ordered...)
	none := make([]string, len(all))
	if name == "" {
		return none
	}
	defer func() {
		if p := recover(); p != nil {
			if _, ok := p.(parsefunc.Unresolved); !ok {
				panic(p)
			}
			types = none
		}
	}()
	c := parsefunc.NewCatalog(cat)
	given := argTyper{c}.args(all)
	actual := make([]uint32, len(all))
	for i, g := range given {
		actual[i] = g.Type
	}
	want := slices.Clone(actual)
	schema, bare, qualified := strings.Cut(name, ".")
	if !qualified {
		schema, bare = "", name
	}
	switch bare {
	case "coalesce", "greatest", "least":
		common := c.SelectCommonType(actual)
		for i := range want {
			want[i] = common
		}
	case "rank", "dense_rank", "percent_rank", "cume_dist":
		// The arguments of a hypothetical-set aggregate have the types of the keys.
		if len(args) != len(ordered) {
			return none
		}
		for i := range args {
			common := c.SelectCommonType([]uint32{actual[len(args)+i], actual[i]})
			want[i], want[len(args)+i] = common, common
		}
	default:
		fn, err := c.ResolveFunction(parsefunc.FuncName{Schema: schema, Name: bare}, given)
		if err != nil || fn.ProcInfo == nil || fn.OID >= parsefunc.FirstGenbkiObjectID || len(fn.Declared) != len(all) {
			return none
		}
		for i, declared := range fn.Declared {
			if parsefunc.IsPolymorphic(declared) {
				if actual[i] != parsefunc.UnknownOID {
					continue
				}
				declared = c.EnforceGenericTypeConsistency(slices.Clone(actual), slices.Clone(fn.Declared), declared)
			}
			want[i] = declared
		}
	}
	out := make([]string, len(all))
	for i, w := range want {
		if t := c.Type(w); w != actual[i] && w != 0 && t != nil && t.TypType != 'p' {
			out[i] = c.GoopgTypeName(w)
		}
	}
	return out
}
