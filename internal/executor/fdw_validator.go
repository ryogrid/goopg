package executor

import (
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/parser"
)

// postgresqlFDWValidatorOID is pg_proc's postgresql_fdw_validator(text[],
// oid), the one validator PostgreSQL ships (foreign.c). It is not a user
// routine, so lookupFDWValidator knows it by name.
const postgresqlFDWValidatorOID = 2316

// The catalog whose options a validator is checking — the second argument
// PostgreSQL passes to the validator (transformGenericOptions' catalogId).
const (
	fdwOptionsCatalogWrapper     = 2328 // ForeignDataWrapperRelationId
	fdwOptionsCatalogServer      = 1417 // ForeignServerRelationId
	fdwOptionsCatalogUserMapping = 1418 // UserMappingRelationId
	fdwOptionsCatalogForeignTbl  = 3118 // ForeignTableRelationId
	fdwOptionsCatalogAttribute   = 1249 // AttributeRelationId
)

// libpqConninfoOptions is foreign.c's libpq_conninfo_options: the options
// postgresql_fdw_validator accepts, each in one catalog (user and password
// only on a user mapping, the rest only on a server).
var libpqConninfoOptions = []struct {
	name    string
	catalog uint32
}{
	{"authtype", fdwOptionsCatalogServer},
	{"service", fdwOptionsCatalogServer},
	{"user", fdwOptionsCatalogUserMapping},
	{"password", fdwOptionsCatalogUserMapping},
	{"connect_timeout", fdwOptionsCatalogServer},
	{"dbname", fdwOptionsCatalogServer},
	{"host", fdwOptionsCatalogServer},
	{"hostaddr", fdwOptionsCatalogServer},
	{"port", fdwOptionsCatalogServer},
	{"tty", fdwOptionsCatalogServer},
	{"options", fdwOptionsCatalogServer},
	{"requiressl", fdwOptionsCatalogServer},
	{"sslmode", fdwOptionsCatalogServer},
	{"gsslib", fdwOptionsCatalogServer},
	{"gssdelegation", fdwOptionsCatalogServer},
}

// builtinFDWValidatorOID resolves a validator name to a built-in validator:
// postgresql_fdw_validator, unqualified or pg_catalog-qualified.
func builtinFDWValidatorOID(name parser.ObjectName) (uint32, bool) {
	if (name.Schema == "" || strings.EqualFold(name.Schema, "pg_catalog")) &&
		strings.EqualFold(name.Name, "postgresql_fdw_validator") {
		return postgresqlFDWValidatorOID, true
	}
	return 0, false
}

// callFDWValidator has a wrapper's validator check the options destined for
// catalogOID (OidFunctionCall2 in transformGenericOptions). The value it
// returns is ignored: a validator complains by raising an error. A LANGUAGE c
// validator goes through the same call as any other C function.
func callFDWValidator(ctx *Context, validatorOID uint32, options []string, catalogOID uint32) error {
	switch validatorOID {
	case 0:
		return nil
	case postgresqlFDWValidatorOID:
		return postgresqlFDWValidator(options, catalogOID)
	}
	var r *catalog.Routine
	if rs := routineRegistry(ctx); rs != nil {
		r = rs.LookupByOID(validatorOID)
	}
	if r == nil {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for function %d", validatorOID)}
	}
	// No options are an empty array, so a validator need not be non-strict.
	res, err := executeStoredRoutine(r, []Datum{NewStringDatum(formatTextArray(options)), NewIntDatum(int64(catalogOID))}, ctx, 0)
	if err != nil {
		return err
	}
	// OidFunctionCall2: void is NULL in LANGUAGE sql only.
	if void := strings.EqualFold(r.ReturnType.Name, "void"); void && strings.EqualFold(r.Language, "sql") || !void && res.IsNull() {
		return &ExecError{Code: "XX000", Message: fmt.Sprintf("function %d returned NULL", validatorOID)}
	}
	return nil
}

// postgresqlFDWValidator is postgresql_fdw_validator (foreign.c).
func postgresqlFDWValidator(options []string, catalogOID uint32) error {
	for _, o := range options {
		name := o
		if i := strings.IndexByte(o, '='); i >= 0 {
			name = o[:i]
		}
		if isConninfoOption(name, catalogOID) {
			continue
		}
		// postgresql_fdw_validator: complain, hinting at a similar option
		// valid in this catalog (or that there are none).
		var candidates []string
		for _, opt := range libpqConninfoOptions {
			if opt.catalog == catalogOID {
				candidates = append(candidates, opt.name)
			}
		}
		e := &ExecError{Code: "42601", Message: fmt.Sprintf("invalid option %q", name)}
		switch {
		case len(candidates) == 0:
			e.Hint = "There are no valid options in this context."
		default:
			if m := closestMatch(name, candidates, 4); m != "" {
				e.Hint = fmt.Sprintf("Perhaps you meant the option %q.", m)
			}
		}
		return e
	}
	return nil
}

// isConninfoOption is foreign.c's is_conninfo_option.
func isConninfoOption(name string, catalogOID uint32) bool {
	for _, opt := range libpqConninfoOptions {
		if opt.catalog == catalogOID && opt.name == name {
			return true
		}
	}
	return false
}

// ClosestMatch is closestMatch for the validators of modules.
func ClosestMatch(source string, candidates []string, maxD int) string {
	return closestMatch(source, candidates, maxD)
}

// closestMatch is varlena.c's initClosestMatch / updateClosestMatch /
// getClosestMatch: the first candidate at the smallest Levenshtein distance
// that is at most maxD and at most half the source's length, or "".
func closestMatch(source string, candidates []string, maxD int) string {
	if source == "" {
		return ""
	}
	best, bestD := "", -1
	half := len(source) / 2 // strlen: bytes
	for _, c := range candidates {
		if c == "" {
			continue
		}
		d := levenshtein(source, c)
		if d <= maxD && d <= half && (bestD == -1 || d < bestD) {
			best, bestD = c, d
		}
	}
	return best
}

// levenshtein is the unit-cost edit distance by character, as
// varstr_levenshtein computes it.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			sub := prev[j-1]
			if ra[i-1] != rb[j-1] {
				sub++
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, sub)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
