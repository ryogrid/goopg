package misc

import (
	"cmp"
	"math"
	"sort"
	"strconv"
	"strings"
)

// pgSettingMeta is the static half of one pg_settings row: the columns
// GetConfigOptionValues (postgres/src/backend/utils/misc/guc_funcs.c) reads
// from guc_tables.c rather than from the variable's current state.
// pg_settings_meta_gen.go holds PostgreSQL 18.3's rows.
type pgSettingMeta struct {
	Name      string
	Unit      string
	Category  string
	ShortDesc string
	ExtraDesc string
	Context   string
	VarType   string
	MinVal    string
	MaxVal    string
	EnumVals  string
	BootVal   string
	// Has marks the nullable columns that are non-NULL (pgMeta* bits).
	Has uint8
}

const (
	pgMetaUnit uint8 = 1 << iota
	pgMetaExtraDesc
	pgMetaMin
	pgMetaMax
	pgMetaEnum
	pgMetaBoot
)

// PGSettingsColumnCount is pg_settings' column count (NUM_PG_SETTINGS_ATTS).
const PGSettingsColumnCount = 17

// gucSourceNames is GucSource_Names (guc_tables.c) for goopg's sources.
var gucSourceNames = map[Source]string{
	SourceDefault:     "default",
	SourceEnvVar:      "environment variable",
	SourceConfigFile:  "configuration file",
	SourceCommandLine: "command line",
	SourceOverride:    "override",
	SourceSession:     "session",
	SourceLocal:       "session",
}

var gucContextNames = map[Context]string{
	ContextInternal:   "internal",
	ContextPostmaster: "postmaster",
	ContextSigHup:     "sighup",
	ContextSuBackend:  "superuser-backend",
	ContextBackend:    "backend",
	ContextSuset:      "superuser",
	ContextUserset:    "user",
}

var gucTypeNames = map[Type]string{
	TypeBool:   "bool",
	TypeInt:    "integer",
	TypeReal:   "real",
	TypeString: "string",
	TypeEnum:   "enum",
}

// unitBase is the size of one unit in its domain's base (bytes for memory,
// milliseconds for time); time reports whether the unit is a time unit.
func unitBase(u Unit) (base float64, time, ok bool) {
	switch u {
	case UnitBytes:
		return 1, false, true
	case UnitKB:
		return 1 << 10, false, true
	case UnitMB:
		return 1 << 20, false, true
	case UnitGB:
		return 1 << 30, false, true
	case UnitTB:
		return 1 << 40, false, true
	case UnitBlocks:
		return blockSize, false, true
	case UnitMs:
		return 1, true, true
	case UnitS:
		return 1000, true, true
	case UnitMin:
		return 60000, true, true
	case UnitH:
		return 3600000, true, true
	case UnitD:
		return 86400000, true, true
	}
	return 0, false, false
}

// pgUnitBase is unitBase for the unit names pg_settings prints
// (get_config_unit_name).
func pgUnitBase(name string) (base float64, time, ok bool) {
	switch name {
	case "B":
		return 1, false, true
	case "kB":
		return 1 << 10, false, true
	case "8kB":
		return blockSize, false, true
	case "MB":
		return 1 << 20, false, true
	case "ms":
		return 1, true, true
	case "s":
		return 1000, true, true
	case "min":
		return 60000, true, true
	}
	return 0, false, false
}

// formatPGReal is C's printf("%g") — GetConfigOptionValues and
// ShowGUCOption print real values with it.
func formatPGReal(f float64) string {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', 6, 64)
}

// pgSettingValue renders a canonical goopg value of v the way
// ShowGUCOption(conf, false) shows it in pg_settings.setting: integers and
// reals as bare numbers in PostgreSQL's unit for the variable (goopg keeps
// some variables in a different unit, e.g. shared_buffers in kB where
// PostgreSQL counts 8 kB blocks), everything else as is.
func pgSettingValue(v *Variable, meta *pgSettingMeta, raw string) string {
	// PostgreSQL's type decides: goopg keeps a few numeric variables
	// (wal_segment_size) as strings.
	numeric := meta.VarType == "integer" || meta.VarType == "real"
	if !numeric {
		return raw
	}
	pgUnit := meta.Unit
	if octalModeGUCs[strings.ToLower(v.Name)] {
		// log_file_mode and friends: an int whose show hook prints octal;
		// pg_settings.setting is the hook's text, boot/reset_val decimal.
		return raw
	}
	f, gb, gt, ok := parseGUCNumber(v, raw)
	if !ok {
		return raw
	}
	if gb != 0 {
		if pb, pt, ok := pgUnitBase(pgUnit); ok && gt == pt && gb != pb && f > 0 {
			// -1 and 0 are sentinels ("disabled", "use the default") in
			// every unit, so only positive values are converted.
			f = f * gb / pb
		}
	}
	if meta.VarType == "integer" {
		return strconv.FormatInt(int64(math.Round(f)), 10)
	}
	return formatPGReal(f)
}

// octalModeGUCs are the integer variables PostgreSQL shows in octal
// (show_data_directory_mode, show_log_file_mode, show_unix_socket_permissions);
// goopg keeps them as their octal text.
var octalModeGUCs = map[string]bool{
	"data_directory_mode":     true,
	"log_file_mode":           true,
	"unix_socket_permissions": true,
}

// pgOctalModeDecimal is the decimal boot/reset_val PostgreSQL prints for an
// octal-mode variable ("0600" -> "384").
func pgOctalModeDecimal(raw string) string {
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 8, 64)
	if err != nil {
		return raw
	}
	return strconv.FormatInt(n, 10)
}

// parseGUCNumber reads a canonical numeric value of v: a bare number in v's
// unit, or (as goopg stores a few) a number followed by a unit suffix. It
// returns the number and the size of its unit in the domain's base.
func parseGUCNumber(v *Variable, raw string) (f, base float64, time, ok bool) {
	raw = strings.TrimSpace(raw)
	gb, gt, hasUnit := unitBase(v.Unit)
	if n, err := strconv.ParseFloat(raw, 64); err == nil {
		return n, gb, gt, true
	}
	i := realNumericPrefixLen(raw)
	if i == 0 {
		return 0, 0, false, false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(raw[:i]), 64)
	if err != nil {
		return 0, 0, false, false
	}
	u, known := unitFromSuffix(strings.ToLower(strings.TrimSpace(raw[i:])))
	if !known {
		return 0, 0, false, false
	}
	sb, st, ok := unitBase(u)
	if !ok || (hasUnit && st != gt) {
		return 0, 0, false, false
	}
	return n, sb, st, true
}

// pgSettingsOwnerHeldBoot lists variables whose goopg boot value differs from
// PostgreSQL's by an owner-held decision (M0122-0008 audit: changing the
// default moves every plan instrument). The hand-written pg_settings rows
// this builder replaced showed PostgreSQL's value for these two, and the
// pass-required sysviews regress case depends on it, so while a variable is
// still at goopg's boot value its row keeps showing PostgreSQL's boot value.
// A SET is shown as set. Deferral ledger 2026-12-19 (M0095-0004b3).
var pgSettingsOwnerHeldBoot = map[string]bool{
	"enable_partitionwise_aggregate": true,
	"enable_partitionwise_join":      true,
}

// PGSettingsRows returns the session's pg_settings rows, as show_all_settings
// builds them: every registered variable PostgreSQL does not hide
// (GUC_NO_SHOW_ALL), sorted by name case-insensitively (guc_name_compare),
// with the session's effective value, its source and its RESET value.
// null is the caller's SQL NULL cell marker. sourcefile/sourceline are NULL:
// goopg does not record where a configuration-file value came from.
func (s *SessionRegistry) PGSettingsRows(null string) [][]string {
	return pgSettingsRows(s.allVariables(), func(v *Variable) (string, string, string) {
		key := strings.ToLower(v.Name)
		reset := v.Value
		if val, ok := s.startup[key]; ok {
			reset = val
		}
		if val, ok := s.local[key]; ok {
			return val, "session", reset
		}
		if val, ok := s.session[key]; ok {
			if st, ok := s.startup[key]; ok && st == val {
				return val, "client", reset
			}
			return val, "session", reset
		}
		return v.Value, gucSourceNames[v.Source], reset
	}, null)
}

// DefaultPGSettingsRows is PGSettingsRows for a session that has set
// nothing, over the built-in boot values — the fallback for callers with no
// session.
func DefaultPGSettingsRows(null string) [][]string {
	return pgSettingsRows(builtinRegistry().All(), func(v *Variable) (string, string, string) {
		return v.Value, gucSourceNames[v.Source], v.Value
	}, null)
}

// PGSettingShortDesc is pg_settings.short_desc for name ("" when unknown) —
// the third column of SHOW ALL.
func PGSettingShortDesc(name string) string {
	lname := strings.ToLower(name)
	if m, ok := pgSettingsMeta[lname]; ok {
		return m.ShortDesc
	}
	if mv, ok := builtinRegistry().moduleVars[lname]; ok {
		return mv.v.ShortDesc
	}
	return customSettingShortDescs[lname]
}

func pgSettingsRows(all []*Variable, eff func(*Variable) (value, source, reset string), null string) [][]string {
	rows := make([][]string, 0, len(all))
	opt := func(has bool, s string) string {
		if has {
			return s
		}
		return null
	}
	for _, v := range all {
		if v.Flags&FlagNoShowAll != 0 {
			continue
		}
		lname := strings.ToLower(v.Name)
		meta, ok := pgSettingsMeta[lname]
		if !ok {
			if _, isPG := pgGUCs[lname]; isPG {
				// A PostgreSQL variable without a pg_settings row is one
				// PostgreSQL marks GUC_NO_SHOW_ALL.
				continue
			}
			meta = goopgSettingMeta(v)
		}
		value, source, reset := eff(v)
		boot := v.BootVal
		if canon, err := v.canonicalize(v.BootVal); err == nil {
			boot = canon
		}
		if pgSettingsOwnerHeldBoot[lname] && meta.Has&pgMetaBoot != 0 {
			if source == "default" {
				value = meta.BootVal
			}
			if reset == boot {
				reset = meta.BootVal
			}
			boot = meta.BootVal
		}
		row := []string{
			meta.Name,
			pgSettingValue(v, &meta, value),
			opt(meta.Has&pgMetaUnit != 0, meta.Unit),
			meta.Category,
			meta.ShortDesc,
			opt(meta.Has&pgMetaExtraDesc != 0, meta.ExtraDesc),
			meta.Context,
			meta.VarType,
			source,
			opt(meta.Has&pgMetaMin != 0, meta.MinVal),
			opt(meta.Has&pgMetaMax != 0, meta.MaxVal),
			opt(meta.Has&pgMetaEnum != 0, meta.EnumVals),
			opt(meta.Has&pgMetaBoot != 0, pgSettingValue(v, &meta, boot)),
			pgSettingValue(v, &meta, reset),
			null,
			null,
			"f",
		}
		if v.Type == TypeEnum && len(v.EnumOptions) > 0 && meta.Has&pgMetaEnum != 0 {
			// The oracle build lacks lz4 and io_uring; goopg has both. When
			// goopg accepts a different option set its own list is the
			// truth (PostgreSQL's order otherwise).
			if mine := pgEnumVals(v.EnumOptions); !sameEnumSet(mine, meta.EnumVals) {
				row[11] = mine
			}
		}
		if octalModeGUCs[lname] {
			row[12] = opt(meta.Has&pgMetaBoot != 0, pgOctalModeDecimal(boot))
			row[13] = pgOctalModeDecimal(reset)
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return strings.ToLower(rows[i][0]) < strings.ToLower(rows[j][0]) })
	return rows
}

// customSettingShortDescs are the short_desc texts of the custom variables
// goopg defines the way an extension would (DefineCustom*Variable's
// short_desc). M0095-0004d2.
var customSettingShortDescs = map[string]string{
	"plpgsql.variable_conflict":   "Sets handling of conflicts between PL/pgSQL variable names and table column names.",
	"plpgsql.print_strict_params": "Print information about parameters in the DETAIL part of the error messages generated on INTO ... STRICT failures.",
	"plpgsql.check_asserts":       "Perform checks given in ASSERT statements.",
	"plpgsql.extra_warnings":      "List of programming constructs that should produce a warning.",
	"plpgsql.extra_errors":        "List of programming constructs that should produce an error.",
}

// goopgSettingMeta describes a goopg-only variable (goopg.*) the way
// PostgreSQL describes an extension's DefineCustom*Variable: category
// "Customized Options", goopg's own context, type and bounds.
func goopgSettingMeta(v *Variable) pgSettingMeta {
	m := pgSettingMeta{
		Name:      v.Name,
		Category:  "Customized Options",
		ShortDesc: cmp.Or(v.ShortDesc, customSettingShortDescs[strings.ToLower(v.Name)]),
		Context:  gucContextNames[v.Context],
		VarType:  gucTypeNames[v.Type],
		Has:      pgMetaBoot,
	}
	switch v.Type {
	case TypeInt:
		m.MinVal, m.MaxVal = strconv.FormatInt(int64(v.MinVal), 10), strconv.FormatInt(int64(v.MaxVal), 10)
		m.Has |= pgMetaMin | pgMetaMax
	case TypeReal:
		m.MinVal, m.MaxVal = formatPGReal(v.MinVal), formatPGReal(v.MaxVal)
		m.Has |= pgMetaMin | pgMetaMax
	case TypeEnum:
		m.EnumVals = "{" + strings.Join(v.EnumOptions, ",") + "}"
		m.Has |= pgMetaEnum
	}
	return m
}

// pgEnumVals renders an enum's visible options as pg_settings.enumvals
// (text[] output: an element is double-quoted when it holds a space, comma,
// quote, backslash or brace, or is empty).
func pgEnumVals(opts []string) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, o := range opts {
		if i > 0 {
			b.WriteByte(',')
		}
		if o == "" || strings.EqualFold(o, "null") || strings.ContainsAny(o, " ,\"\\{}") {
			b.WriteByte('"')
			b.WriteString(strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(o))
			b.WriteByte('"')
		} else {
			b.WriteString(o)
		}
	}
	b.WriteByte('}')
	return b.String()
}

// sameEnumSet reports whether two enumvals texts list the same options.
func sameEnumSet(a, b string) bool {
	split := func(s string) []string {
		f := strings.Split(strings.Trim(s, "{}"), ",")
		sort.Strings(f)
		return f
	}
	return strings.Join(split(a), ",") == strings.Join(split(b), ",")
}
