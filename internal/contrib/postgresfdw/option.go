package postgresfdw

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/misc"
)

// Port of option.c: the options of servers, user mappings, tables and columns.

// The catalogs an option can be stored in.
const (
	attributeRelationID     = 1249
	foreignServerRelationID = 1417
	userMappingRelationID   = 1418
	foreignTableRelationID  = 3118
)

type fdwOption struct {
	keyword  string
	catalog  uint32
	libpqOpt bool
}

// nonLibpqOptions are the options libpq does not know, and those it knows that
// are valid on a user mapping as well as on a server.
var nonLibpqOptions = []fdwOption{
	{"schema_name", foreignTableRelationID, false},
	{"table_name", foreignTableRelationID, false},
	{"column_name", attributeRelationID, false},
	{"use_remote_estimate", foreignServerRelationID, false},
	{"use_remote_estimate", foreignTableRelationID, false},
	{"fdw_startup_cost", foreignServerRelationID, false},
	{"fdw_tuple_cost", foreignServerRelationID, false},
	{"extensions", foreignServerRelationID, false},
	{"updatable", foreignServerRelationID, false},
	{"updatable", foreignTableRelationID, false},
	{"truncatable", foreignServerRelationID, false},
	{"truncatable", foreignTableRelationID, false},
	{"fetch_size", foreignServerRelationID, false},
	{"fetch_size", foreignTableRelationID, false},
	{"batch_size", foreignServerRelationID, false},
	{"batch_size", foreignTableRelationID, false},
	{"async_capable", foreignServerRelationID, false},
	{"async_capable", foreignTableRelationID, false},
	{"parallel_commit", foreignServerRelationID, false},
	{"parallel_abort", foreignServerRelationID, false},
	{"keep_connections", foreignServerRelationID, false},
	{"password_required", userMappingRelationID, false},
	{"analyze_sampling", foreignServerRelationID, false},
	{"analyze_sampling", foreignTableRelationID, false},
	{"use_scram_passthrough", foreignServerRelationID, false},
	{"use_scram_passthrough", userMappingRelationID, false},
	{"sslcert", userMappingRelationID, true},
	{"sslkey", userMappingRelationID, true},
	{"gssdelegation", userMappingRelationID, true},
}

// fdwOptions is InitPgFdwOptions.
var fdwOptions = sync.OnceValue(func() []fdwOption {
	var out []fdwOption
	for _, o := range client.ConnDefaults() {
		// Debug options, and settings the FDW makes itself.
		if strings.Contains(o.DispChar, "D") || o.Keyword == "fallback_application_name" || o.Keyword == "client_encoding" {
			continue
		}
		if strings.HasPrefix(o.Keyword, "oauth_") {
			continue
		}
		where := uint32(foreignServerRelationID)
		if o.Keyword == "user" || strings.Contains(o.DispChar, "*") {
			where = userMappingRelationID
		}
		out = append(out, fdwOption{o.Keyword, where, true})
	}
	return append(out, nonLibpqOptions...)
})

func isLibpqOption(keyword string) bool {
	return slices.ContainsFunc(fdwOptions(), func(o fdwOption) bool { return o.libpqOpt && o.keyword == keyword })
}

// optionBool is defGetBoolean of an option with a value.
func optionBool(name, value string) (bool, error) {
	switch strings.ToLower(value) {
	case "true", "on":
		return true, nil
	case "false", "off":
		return false, nil
	}
	return false, &executor.ExecError{Code: "42601", Message: name + " requires a Boolean value"}
}

func invalidValue(format string, args ...any) error {
	return &executor.ExecError{Code: "22023", Message: fmt.Sprintf(format, args...)}
}

// Validator is postgres_fdw_validator(options text[], catalog oid).
func Validator(ctx *executor.Context, args []executor.Datum) (executor.Datum, error) {
	catalogOID := uint32(args[1].Int)
	for _, o := range executor.ParseTextArrayLiteral(args[0].StringValue()) {
		name, value, hasValue := strings.Cut(o, "=")
		if err := validateOption(ctx, name, value, hasValue, catalogOID); err != nil {
			return executor.Datum{}, err
		}
	}
	return executor.NewStringDatum(""), nil
}

func validateOption(ctx *executor.Context, name, value string, hasValue bool, catalogOID uint32) error {
	var valid []string
	for _, o := range fdwOptions() {
		if o.catalog == catalogOID {
			valid = append(valid, o.keyword)
		}
	}
	if !slices.Contains(valid, name) {
		e := &executor.ExecError{Code: "HV00D", Message: fmt.Sprintf("invalid option \"%s\"", name)}
		if len(valid) == 0 {
			e.Hint = "There are no valid options in this context."
		} else if m := executor.ClosestMatch(name, valid, 4); m != "" {
			e.Hint = fmt.Sprintf("Perhaps you meant the option \"%s\".", m)
		}
		return e
	}

	getBool := func() (bool, error) {
		if !hasValue {
			return true, nil // defGetBoolean; only a direct call gets here
		}
		return optionBool(name, value)
	}
	needValue := func() error { // defGetString
		if hasValue {
			return nil
		}
		return &executor.ExecError{Code: "42601", Message: name + " requires a parameter"}
	}

	switch name {
	case "use_remote_estimate", "updatable", "truncatable", "async_capable",
		"parallel_commit", "parallel_abort", "keep_connections":
		_, err := getBool()
		return err
	case "fdw_startup_cost", "fdw_tuple_cost":
		if err := needValue(); err != nil {
			return err
		}
		v, ok := parseReal(value)
		if !ok {
			return invalidValue("invalid value for floating point option \"%s\": %s", name, value)
		}
		if v < 0 {
			return invalidValue("\"%s\" must be a floating point value greater than or equal to zero", name)
		}
	case "extensions":
		if err := needValue(); err != nil {
			return err
		}
		_, err := ExtractExtensionList(ctx, value, true)
		return err
	case "fetch_size", "batch_size":
		if err := needValue(); err != nil {
			return err
		}
		v, ok := parseInt(value)
		if !ok {
			return invalidValue("invalid value for integer option \"%s\": %s", name, value)
		}
		if v <= 0 {
			return invalidValue("\"%s\" must be an integer value greater than zero", name)
		}
	case "password_required":
		required, err := getBool()
		if err != nil {
			return err
		}
		if !required && !currentUserIsSuperuser(ctx) {
			return &executor.ExecError{Code: "42501", Message: "password_required=false is superuser-only",
				Hint: "User mappings with the password_required option set to false may only be created or modified by the superuser."}
		}
	case "sslcert", "sslkey":
		if catalogOID == userMappingRelationID && !currentUserIsSuperuser(ctx) {
			return &executor.ExecError{Code: "42501", Message: "sslcert and sslkey are superuser-only",
				Hint: "User mappings with the sslcert or sslkey options set may only be created or modified by the superuser."}
		}
	case "analyze_sampling":
		if err := needValue(); err != nil {
			return err
		}
		if !slices.Contains([]string{"off", "auto", "random", "system", "bernoulli"}, value) {
			return invalidValue("invalid value for string option \"%s\": %s", name, value)
		}
	}
	return nil
}

func currentUserIsSuperuser(ctx *executor.Context) bool {
	im, ok := executor.UnderlyingInMemory(ctx.Catalog)
	return ok && im.IsSuperuser(executor.CurrentRoleOID(ctx))
}

// What strtol with base 0 and strtod take from the start of a string.
var (
	cIntRE   = regexp.MustCompile(`^[ \t\n\v\f\r]*([+-]?)(0[xX][0-9a-fA-F]+|0[0-7]*|[1-9][0-9]*)`)
	cFloatRE = regexp.MustCompile(`^[ \t\n\v\f\r]*([+-]?(?:0[xX](?:[0-9a-fA-F]+\.?[0-9a-fA-F]*|\.[0-9a-fA-F]+)(?:[pP][+-]?[0-9]+)?|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?|(?i:infinity|inf|nan)))`)
)

const cSpace = " \t\n\v\f\r"

// strtod returns the number at the start of s and what follows it.
func strtod(s string) (v float64, rest string, ok bool) {
	m := cFloatRE.FindStringSubmatch(s)
	if m == nil {
		return 0, s, false
	}
	num := m[1]
	if strings.ContainsAny(num, "xX") && !strings.ContainsAny(num, "pP") {
		num += "p0" // Go wants the exponent
	}
	v, err := strconv.ParseFloat(num, 64)
	return v, s[len(m[0]):], err == nil && (v != 0 || !mantissaNonzero(num))
}

// mantissaNonzero reports whether a number that parsed as 0 was not one
// (ERANGE).
func mantissaNonzero(num string) bool {
	num = strings.TrimLeft(strings.ToLower(num), "+-")
	exp := "e"
	if hex, isHex := strings.CutPrefix(num, "0x"); isHex {
		num, exp = hex, "p"
	}
	mantissa, _, _ := strings.Cut(num, exp)
	return strings.Trim(mantissa, "0.") != ""
}

// parseReal is guc.c parse_real for a value without unit.
func parseReal(s string) (float64, bool) {
	v, rest, ok := strtod(s)
	return v, ok && !math.IsNaN(v) && strings.Trim(rest, cSpace) == ""
}

// parseInt is guc.c parse_int for a value without unit: octal, hexadecimal and
// floating-point input is accepted, the latter rounded.
func parseInt(s string) (int, bool) {
	var v float64
	rest := s
	reparse := false
	if m := cIntRE.FindStringSubmatch(s); m != nil {
		rest = s[len(m[0]):]
		i, err := strconv.ParseInt(m[1]+m[2], 0, 64)
		v, reparse = float64(i), err != nil
	}
	if reparse || rest != "" && strings.ContainsRune(".eE", rune(rest[0])) {
		var ok bool
		if v, rest, ok = strtod(s); !ok {
			return 0, false
		}
	} else if len(rest) == len(s) {
		return 0, false
	}
	if math.IsNaN(v) || strings.Trim(rest, cSpace) != "" {
		return 0, false
	}
	v = math.RoundToEven(v)
	if v > math.MaxInt32 || v < math.MinInt32 {
		return 0, false
	}
	return int(v), true
}

// ExtractConnectionOptions returns the options meant for libpq.
func ExtractConnectionOptions(opts []optimizer.ForeignOption) []client.KV {
	var out []client.KV
	for _, o := range opts {
		if isLibpqOption(o.Name) {
			out = append(out, client.KV{Key: o.Name, Value: o.Value})
		}
	}
	return out
}

// ExtractExtensionList returns the OIDs of the extensions in a comma-separated
// list. Unknown ones are ignored, with a warning if asked for.
func ExtractExtensionList(ctx *executor.Context, list string, warnOnMissing bool) ([]uint32, error) {
	names, ok := misc.SplitIdentifierList(list)
	if !ok {
		return nil, invalidValue("parameter \"%s\" must be a list of extension names", "extensions")
	}
	im, _ := executor.UnderlyingInMemory(ctx.Catalog)
	var oids []uint32
	for _, n := range names {
		var oid uint32
		if im != nil {
			oid = im.ExtensionOID(n, ctx.CurrentDatabase)
		}
		switch {
		case oid != 0:
			oids = append(oids, oid)
		case warnOnMissing:
			ctx.AddWarningFields("42704", fmt.Sprintf("extension \"%s\" is not installed", n), "", "", "")
		}
	}
	return oids, nil
}

// processAppName is process_pgfdw_appname: it replaces the % escapes of an
// application_name.
func processAppName(ctx *executor.Context, name string) string {
	info := ctx.SessionModules
	setting := func(n string) string {
		if ctx.GetSetting == nil {
			return ""
		}
		v, _ := ctx.GetSetting(n)
		return v
	}
	known := func(v string) string {
		if v == "" {
			return "[unknown]"
		}
		return v
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] != '%' {
			b.WriteByte(name[i])
			continue
		}
		if i++; i == len(name) {
			break
		}
		switch name[i] {
		case '%':
			b.WriteByte('%')
		case 'a':
			b.WriteString(setting("application_name"))
		case 'c':
			fmt.Fprintf(&b, "%x.%x", info.Start.Unix(), info.PID)
		case 'C':
			b.WriteString(setting("cluster_name"))
		case 'd':
			b.WriteString(known(info.Database))
		case 'p':
			b.WriteString(strconv.FormatUint(uint64(info.PID), 10))
		case 'u':
			b.WriteString(known(info.LoginUser))
		}
	}
	return b.String()
}

// databaseOID is the database whose foreign objects the session sees.
func databaseOID(ctx *executor.Context) uint32 { return catalog.NamespaceDBOid(ctx.CurrentDatabaseOid) }
