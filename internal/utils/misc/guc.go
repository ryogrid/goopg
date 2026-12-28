package misc

import (
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// ValidationError is returned by Variable.Set/canonicalize(From) when a
// value fails GUC-specific validation and PostgreSQL would attach a HINT
// alongside the ERROR (e.g. an enum GUC's "Available values: ..." list —
// postgres/src/backend/utils/misc/guc.c's PGC_ENUM branch of
// set_config_option). Error() returns just Msg so existing callers that
// only look at the message keep working unchanged; a caller that can
// surface a HINT (e.g. the wire protocol's ExecError.Hint) should
// `errors.As` for this type instead.
type ValidationError struct {
	Msg    string
	Hint   string
	Detail string
	// Code is the SQLSTATE when it is not 22023 (invalid_parameter_value),
	// e.g. interval_in's 22007 raised from inside check_timezone.
	Code string
}

func (e *ValidationError) Error() string { return e.Msg }

// SQLState is the error's SQLSTATE: Code, defaulting to 22023.
func (e *ValidationError) SQLState() string {
	if e.Code != "" {
		return e.Code
	}
	return "22023"
}

// cantChangeError is set_config_option's refusal (guc.c) when a SET, or a
// value from the startup packet, targets a parameter whose context forbids
// it: SQLSTATE 55P02 with the message for that context. goopg used to answer
// every context with "cannot be changed now" and SQLSTATE 22023.
func cantChangeError(v *Variable) error {
	msg := "parameter %q cannot be changed now" // PGC_SIGHUP
	switch v.Context {
	case ContextInternal:
		msg = "parameter %q cannot be changed"
	case ContextPostmaster:
		msg = "parameter %q cannot be changed without restarting the server"
	case ContextSuBackend, ContextBackend:
		msg = "parameter %q cannot be set after connection start"
	}
	return &ValidationError{Msg: fmt.Sprintf(msg, v.Name), Code: "55P02"}
}

// Type is the value type of a GUC. Mirrors guc.c's PGC_BOOL / PGC_INT /
// PGC_REAL / PGC_STRING / PGC_ENUM.
type Type int

const (
	TypeBool Type = iota
	TypeInt
	TypeReal
	TypeString
	TypeEnum
)

// Context is "where this variable can be set". Mirrors GucContext in
// postgres/src/include/utils/guc.h:71-80. The constants are ordered
// from most-restricted to least-restricted; SET semantics check
// `Context >= Suset` (or Userset) for sql-driven changes.
type Context int

const (
	ContextInternal   Context = iota // never settable from SQL or config
	ContextPostmaster                // requires server restart
	ContextSigHup                    // requires reload
	ContextSuBackend                 // superuser-only at backend start
	ContextBackend                   // settable at backend start (e.g. via PGOPTIONS)
	ContextSuset                     // superuser-only via SET
	ContextUserset                   // anyone via SET
)

// Source records where the *current* value came from. Higher numbers
// override lower ones for the same variable, except where SET LOCAL and
// SET layer on top via SessionRegistry.
type Source int

const (
	SourceDefault Source = iota
	SourceEnvVar
	SourceConfigFile
	SourceCommandLine
	SourceOverride // CLI flag explicitly overrides the config file
	SourceSession  // SET inside a session
	SourceLocal    // SET LOCAL inside a transaction
)

// Scope answers "at which scope can this variable carry a value". The
// SessionRegistry layering handles the dynamic SET / SET LOCAL part;
// the Server / Database / Role layers are recorded but not yet wired
// in (no catalog).
type Scope int

const (
	ScopeServer Scope = 1 << iota
	ScopeDatabase
	ScopeRole
	ScopeSession
	ScopeTransaction
)

// Unit is the value-unit suffix the parser honours. Numeric units ("8MB",
// "1500ms") are interpreted at Set() time according to the variable's
// declared unit.
type Unit int

const (
	UnitNone Unit = iota
	UnitBytes
	UnitKB
	UnitMB
	UnitGB
	UnitTB
	UnitMs
	UnitS
	UnitMin
	UnitH
	UnitD
	// UnitBlocks mirrors upstream's GUC_UNIT_BLOCKS: the value is stored
	// as a count of BLCKSZ-sized blocks. Used by the min_parallel_*_scan_size
	// GUCs, which upstream declares in blocks and displays in kB/MB.
	// There is deliberately no "block" suffix in unitFromSuffix — upstream
	// accepts only byte suffixes on input for these GUCs too.
	UnitBlocks
)

// blockSize is BLCKSZ, the on-disk page size, in bytes. It is the conversion
// factor for UnitBlocks. Kept local to the config package because the GUC
// layer must not import storage.
const blockSize = 8192

// VarFlag is a bitmask of behaviour modifiers. Mirrors
// postgres/src/include/utils/guc.h flags but only the ones we use.
type VarFlag uint32

const (
	// FlagReport: emit ParameterStatus when this variable changes.
	FlagReport VarFlag = 1 << iota
	// FlagDisallowInFile: cannot appear in postgresql.conf.
	FlagDisallowInFile
	// FlagNotInSample: omitted from the generated sample config.
	FlagNotInSample
	// FlagCustom: defined outside the seeded set (placeholder value).
	FlagCustom
	// FlagExplain: mirrors guc_tables.c's GUC_EXPLAIN — this variable
	// affects query planning and is eligible for EXPLAIN (SETTINGS)
	// once its effective value differs from BootVal. See
	// get_explain_guc_options / ExplainPrintSettings (explain.c).
	FlagExplain
	// FlagNoShowAll: guc.h GUC_NO_SHOW_ALL — omitted from SHOW ALL, still
	// reachable by name.
	FlagNoShowAll
	// FlagListInput: guc.h GUC_LIST_INPUT — SET accepts a comma-separated
	// list of values (flatten_set_variable_args); other variables reject
	// more than one.
	FlagListInput
	// FlagListQuote: guc.h GUC_LIST_QUOTE — SET double-quotes each string
	// element of the list unless it is a plain identifier.
	FlagListQuote
)

// Variable is one GUC. Use NewVariable in BuildDefaultRegistry rather
// than instantiating this directly so validation is consistent.
type Variable struct {
	Name        string
	Type        Type
	Unit        Unit
	BootVal     string
	Value       string // current effective value, in canonical string form
	Source      Source
	Context     Context
	Scope       Scope
	Flags       VarFlag
	MinVal      float64 // valid for Int/Real
	MaxVal      float64
	EnumOptions []string            // valid for Enum
	// EnumHidden maps a hidden config_enum_entry name (hidden = true in
	// guc_tables.c) to the visible option with the same value: accepted
	// on input, stored and shown as that option, and never listed in
	// enumvals or the error HINT (`debug` -> `debug2` for the message-level
	// enums). Keys are lower case.
	EnumHidden map[string]string
	CheckFn    func(string) error // optional validation of the canonical value, every type
	// ShortDesc is DefineCustom*Variable's short_desc. The built-in variables'
	// texts are in pg_settings_meta_gen.go.
	ShortDesc string
}

// canonicalize normalises an incoming string value into the form we
// store, merging against v.Value as the current-value baseline. Returns
// (canonical, error). Correct for every call site except
// SessionRegistry.Set/SetInternal, where a session/transaction-scoped
// override can diverge from the global v.Value — those use
// canonicalizeFrom with the session's actual effective value instead.
func (v *Variable) canonicalize(value string) (string, error) {
	return v.canonicalizeFrom(v.Value, value)
}

// canonicalizeFrom is canonicalize with an explicit current-value
// baseline. DateStyle is the only GUC whose canonical form depends on it
// (a partial spec like "SET datestyle = 'SQL'" must keep the existing
// order component — see mergeDateStyle); every other type ignores current.
func (v *Variable) canonicalizeFrom(current, value string) (string, error) {
	canon, err := v.canonicalizeType(current, value)
	if err != nil || v.CheckFn == nil {
		return canon, err
	}
	// The check hook sees the canonical form, as PG's check hooks see the
	// parsed value (check_ssl gets a bool, not the spelling "yes").
	if err := v.CheckFn(canon); err != nil {
		return "", err
	}
	return canon, nil
}

func (v *Variable) canonicalizeType(current, value string) (string, error) {
	if strings.EqualFold(v.Name, "DateStyle") {
		return mergeDateStyle(current, v.BootVal, value)
	}
	switch v.Type {
	case TypeBool:
		b, ok := parseBool(value)
		if !ok {
			return "", &ValidationError{Msg: fmt.Sprintf("parameter \"%s\" requires a Boolean value", v.Name)}
		}
		if b {
			return "on", nil
		}
		return "off", nil
	case TypeInt:
		return v.canonicalizeInt(value)
	case TypeReal:
		return v.canonicalizeReal(value)
	case TypeString:
		switch strings.ToLower(v.Name) {
		case "client_encoding":
			// check_client_encoding stores pg_encoding_to_char's spelling
			// (`SET client_encoding = utf8` shows UTF8).
			if canon := encodingNameToCanonical(value); canon != "" {
				return canon, nil
			}
		case "timezone":
			// check_timezone: the stored value is the name the zone shows
			// as — the tz file's own spelling (`SET timezone = utc` shows
			// UTC), the upper-cased POSIX spec, or the fixed-offset zone an
			// INTERVAL / numeric offset becomes (<+02>-02).
			return checkTimeZone(value)
		case "log_timezone":
			return checkLogTimeZone(value)
		}
		return value, nil
	case TypeEnum:
		for _, opt := range v.EnumOptions {
			if strings.EqualFold(opt, value) {
				return opt, nil
			}
		}
		// config_enum_lookup_by_name matches hidden rows too; the value they
		// carry shows as the first visible row with it
		// (config_enum_lookup_by_value).
		if opt, ok := v.EnumHidden[strings.ToLower(value)]; ok {
			return opt, nil
		}
		// Upstream registers boolean synonyms for on/off-bearing enums as
		// HIDDEN config_enum_entry rows (hidden = true) — see
		// debug_parallel_query_options in
		// postgres/src/backend/utils/misc/guc_tables.c:395-405, which lists
		// true/false/yes/no/1/0 with hidden=true. `SET
		// debug_parallel_query = true` is therefore accepted, while the
		// synonyms stay out of pg_settings.enumvals and out of the error
		// HINT. Reproduce that by accepting them only
		// when the enum actually offers both "on" and "off" — which keeps
		// enums like IntervalStyle unaffected — and by NOT adding the
		// synonyms to EnumOptions, so enumvals and the error text below
		// stay PG-shaped.
		//
		if enumHasBoolPair(v.EnumOptions) {
			switch strings.ToLower(value) {
			case "true", "yes", "1":
				return "on", nil
			case "false", "no", "0":
				return "off", nil
			}
		}
		// Matches guc.c's set_config_option PGC_ENUM branch exactly:
		// `invalid value for parameter "<name>": "<value>"` as the ERROR,
		// `Available values: <opt>, <opt>, ....` as a SEPARATE HINT (not
		// baked into the message) — see config_enum_lookup_by_name /
		// config_enum_get_options in postgres/src/backend/utils/misc/guc.c.
		return "", &ValidationError{
			Msg:  fmt.Sprintf("invalid value for parameter %q: %q", v.Name, value),
			Hint: "Available values: " + strings.Join(v.EnumOptions, ", ") + ".",
		}
	}
	return value, nil
}

// Set assigns a new value and source. Returns an error if the new
// source is not allowed to override the existing one (e.g. SET
// against a Postmaster-context variable), or if the value fails
// validation.
func (v *Variable) Set(value string, source Source) error {
	// Source-based gating: SET / SET LOCAL only allowed when context
	// permits SQL-driven changes.
	if (source == SourceSession || source == SourceLocal) && v.Context < ContextSuset {
		return cantChangeError(v)
	}
	canon, err := v.canonicalize(value)
	if err != nil {
		return err
	}
	v.Value = canon
	noteChange()
	v.Source = source
	return nil
}

// reset is a copy of the variable that has its boot value, in the form of Value.
func (v *Variable) reset() *Variable {
	boot, err := v.canonicalizeFrom(v.BootVal, v.BootVal)
	if err != nil { // NewVariable has accepted it
		boot = v.BootVal
	}
	return v.with(boot, SourceDefault)
}

// Display returns the canonical wire-form value for SHOW /
// ParameterStatus. For booleans that's "on" or "off"; for integers
// with units we keep the canonical no-unit form (callers needing the
// human-readable "8MB" can format separately).
func (v *Variable) Display() string { return v.Value }

// NewVariable constructs a Variable with its boot value installed.
// Panics if the boot value fails validation — boot values are author
// errors, not user errors.
func NewVariable(spec Variable) *Variable {
	v := &spec
	if v.Value == "" {
		v.Value = v.BootVal
		noteChange()
	}
	canon, err := v.canonicalize(v.Value)
	if err != nil {
		panic(fmt.Sprintf("guc %q: invalid boot value %q: %v", v.Name, v.Value, err))
	}
	v.Value = canon
	noteChange()
	if v.Source == 0 {
		v.Source = SourceDefault
	}
	return v
}

// Registry is the per-server GUC table. Not goroutine-safe — callers
// either set it up before launching the listener (the common case) or
// guard external access through a SessionRegistry.
type Registry struct {
	tables atomic.Pointer[gucTables]
	// writing is held from the load of tables to the store of their successor.
	writing  sync.Mutex
	onChange map[string]func(value string) // M0054-0006e-followup

	// See modules.go.
	sharedModules []string
}

// gucTables are the variables and their values. Tables that the registry has
// published are never written, nor are the variables in them: a change makes
// new ones, so that any goroutine reads them without a lock and a session can
// keep the values it has (SessionRegistry.AcceptReload).
type gucTables struct {
	vars         map[string]*Variable
	moduleVars   map[string]moduleVar
	placeholders map[string]*Variable
}

// change publishes the tables that f has made of copies of the present ones. f
// replaces variables, see with, and does not write to them.
func (r *Registry) change(f func(t *gucTables)) {
	r.writing.Lock()
	defer r.writing.Unlock()
	old := r.tables.Load()
	next := &gucTables{maps.Clone(old.vars), maps.Clone(old.moduleVars), maps.Clone(old.placeholders)}
	f(next)
	r.tables.Store(next)
	noteChange()
}

// with is a copy of the variable that has the value.
func (v *Variable) with(value string, source Source) *Variable {
	c := *v
	c.Value, c.Source = value, source
	return &c
}

// NewRegistry returns an empty registry. Most callers want
// BuildDefaultRegistry instead.
func NewRegistry() *Registry {
	r := &Registry{onChange: map[string]func(value string){}}
	r.tables.Store(&gucTables{vars: map[string]*Variable{}, moduleVars: definedModuleVars(), placeholders: map[string]*Variable{}})
	return r
}

// OnChange registers a process-global callback fired whenever a
// session successfully `SET`s the named variable (case-insensitive).
// The callback receives the canonicalised value AFTER the session
// layer is updated. Use cases: bridging SQL-level toggles to
// package-level atomic flags. Only
// one callback per name is supported; a second registration replaces
// the first. (M0054-0006e-followup.)
func (r *Registry) OnChange(name string, fn func(value string)) {
	if r.onChange == nil {
		r.onChange = map[string]func(value string){}
	}
	r.onChange[strings.ToLower(name)] = fn
}

// invokeOnChange calls the registered callback (if any) for `name`.
// Used by SessionRegistry.Set / Reset to bridge to package globals.
func (r *Registry) invokeOnChange(name, value string) {
	if r == nil || r.onChange == nil {
		return
	}
	if fn, ok := r.onChange[strings.ToLower(name)]; ok {
		fn(value)
	}
}

// Register adds or replaces a variable. Returns an error if a variable
// with the same name already exists with a different type — that is
// almost certainly a programming bug.
//
// The registry is keyed case-insensitively; v.Name is preserved as
// supplied so display paths (SHOW, ParameterStatus) emit the original
// spelling — `DateStyle` and `TimeZone` rather than the lowercased
// forms. Upstream uses the same convention.
//
// It writes to the published table, and belongs to the time before any other
// goroutine reads the registry.
func (r *Registry) Register(v *Variable) error {
	key := strings.ToLower(v.Name)
	vars := r.tables.Load().vars
	if existing, ok := vars[key]; ok && existing.Type != v.Type {
		return fmt.Errorf("re-registering %q with different type", v.Name)
	}
	vars[key] = v
	noteChange()
	return nil
}

// MustRegister panics on Register error; for use during init.
func (r *Registry) MustRegister(v *Variable) {
	if err := r.Register(v); err != nil {
		panic(err)
	}
}

// Get returns the variable with the given name (case-insensitive).
//
// perf-optimize-take3/06 candidate F. GUC lookups run several times per
// statement, and together with SessionRegistry.Get they were 4.5% of read-path
// CPU — dominating both strings.ToLower (54% of its samples) and
// mapaccess2_faststr (43%). Registration always stores strings.ToLower(v.Name)
// as the key (see Register), and essentially every internal caller passes a
// lowercase compile-time constant, so probing the map with the raw name first
// turns a full-string scan plus a lookup into just the lookup. ToLower does not
// allocate for an already-lowercase string, but it still scans every byte on
// every call, and it does not stop early.
//
// The variable keeps its value: a later change of the setting is in the one that
// the next Get returns.
func (r *Registry) Get(name string) (*Variable, bool) { return r.tables.Load().get(name) }

func (t *gucTables) get(name string) (*Variable, bool) {
	if v, ok := t.vars[name]; ok {
		return v, true
	}
	v, ok := t.vars[strings.ToLower(name)]
	return v, ok
}

// Set canonicalises and assigns a value to the named variable.
func (r *Registry) Set(name, value string, source Source) error {
	v, ok := r.Get(name)
	if !ok {
		_, err := r.setCustomGlobal(name, value, source)
		return err
	}
	c := *v
	if err := c.Set(value, source); err != nil {
		return err
	}
	r.change(func(t *gucTables) { t.vars[strings.ToLower(name)] = &c })
	return nil
}

// All returns every variable, sorted by name.
func (r *Registry) All() []*Variable { return r.tables.Load().all() }

func (t *gucTables) all() []*Variable {
	out := make([]*Variable, 0, len(t.vars))
	for _, v := range t.vars {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ApplyConfigEntries walks parsed entries in order and Sets each one
// with SourceConfigFile. Unknown entries return errors aggregated as
// strings (so a malformed file is a hard failure, not silent
// ignorance).
func (r *Registry) ApplyConfigEntries(entries []ConfigEntry) error {
	var errs []string
	for _, e := range entries {
		v, ok := r.Get(e.Name)
		if !ok {
			// A custom (dotted) name is a placeholder upstream — e.g. one
			// ALTER SYSTEM wrote for an extension — not a startup failure.
			if isCustomGUCName(e.Name) {
				if _, err := r.setCustomGlobal(e.Name, e.Value, SourceConfigFile); err != nil {
					errs = append(errs, fmt.Sprintf("%s:%d: %v", e.SourceFile, e.SourceLine, err))
				}
				continue
			}
			errs = append(errs, fmt.Sprintf("%s:%d: unknown parameter %q", e.SourceFile, e.SourceLine, e.Name))
			continue
		}
		// The configuration file sets variables that SET cannot (PGC_POSTMASTER).
		canon, err := v.canonicalize(e.Value)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s:%d: %v", e.SourceFile, e.SourceLine, err))
			continue
		}
		r.change(func(t *gucTables) { t.vars[strings.ToLower(e.Name)] = v.with(canon, SourceConfigFile) })
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "\n"))
	}
	return nil
}

// ReloadResult summarises one ApplyReloadEntries call for the
// caller's log line (`goopg reload` / SIGHUP).
type ReloadResult struct {
	// Changed lists the canonical names of variables whose effective
	// value actually changed.
	Changed []string
	// Warnings lists non-fatal problems: unknown parameters, values
	// that failed to canonicalise, and PGC_POSTMASTER/PGC_INTERNAL
	// entries that were present in the file but cannot take effect
	// without a restart. A reload never fails outright — matching
	// upstream ProcessConfigFile, which logs and keeps running.
	Warnings []string
}

// ApplyReloadEntries re-applies parsed config-file entries to a
// *running* server (the `goopg reload` / SIGHUP path), unlike
// ApplyConfigEntries which is for the initial boot-time load.
//
// Unlike boot, a reload must not clobber PGC_POSTMASTER variables
// (they require a restart per postgres/src/backend/utils/misc/guc.c's
// ProcessConfigFile) nor PGC_INTERNAL ones (never settable at all);
// both are reported as warnings and left untouched. Every other
// context is applied with SourceConfigFile, and — because the server
// is already live, unlike at boot — each successful change also fires
// the registry's OnChange bridge so process-global toggles observe the new
// value immediately.
//
// Sessions see the new values from their next message on (AcceptReload).
func (r *Registry) ApplyReloadEntries(entries []ConfigEntry) ReloadResult {
	var res ReloadResult
	// set has the new variables, all published at once below.
	set := map[string]*Variable{}
	present := make(map[string]bool, len(entries))
	for _, e := range entries {
		present[strings.ToLower(e.Name)] = true
	}
	// "parameter %s removed from configuration file, reset to default"
	// (ProcessConfigFileInternal): a variable whose value came from the
	// configuration files but no longer appears in them reverts to its boot
	// value — how ALTER SYSTEM RESET takes effect on pg_reload_conf().
	for key, v := range r.tables.Load().vars {
		if v.Source != SourceConfigFile || present[strings.ToLower(v.Name)] {
			continue
		}
		if v.Context == ContextPostmaster {
			res.Warnings = append(res.Warnings, fmt.Sprintf("parameter %q cannot be changed without restarting the server", v.Name))
			continue
		}
		if v.Context == ContextInternal {
			continue
		}
		set[key] = v.reset()
		if v.Value != set[key].Value {
			res.Changed = append(res.Changed, v.Name)
		}
	}
	res.Changed = append(res.Changed, r.reloadPlaceholders(present)...)
	for _, e := range entries {
		key := strings.ToLower(e.Name)
		v, ok := set[key] // the file can name a variable twice
		if !ok {
			v, ok = r.Get(key)
		}
		if !ok {
			if isCustomGUCName(e.Name) {
				changed, err := r.setCustomGlobal(e.Name, e.Value, SourceConfigFile)
				if err != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s:%d: %v", e.SourceFile, e.SourceLine, err))
				} else if changed {
					res.Changed = append(res.Changed, e.Name)
				}
				continue
			}
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s:%d: unrecognized configuration parameter %q", e.SourceFile, e.SourceLine, e.Name))
			continue
		}
		if v.Context == ContextInternal {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s:%d: parameter %q cannot be changed", e.SourceFile, e.SourceLine, v.Name))
			continue
		}
		if v.Context == ContextPostmaster {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s:%d: parameter %q cannot be changed without restarting the server", e.SourceFile, e.SourceLine, v.Name))
			continue
		}
		canon, err := v.canonicalize(e.Value)
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s:%d: %v", e.SourceFile, e.SourceLine, err))
			continue
		}
		if canon != v.Value {
			set[key] = v.with(canon, SourceConfigFile)
			res.Changed = append(res.Changed, v.Name)
		}
	}
	if len(set) > 0 {
		r.change(func(t *gucTables) { maps.Copy(t.vars, set) })
	}
	for _, name := range res.Changed {
		if v, ok := set[strings.ToLower(name)]; ok {
			r.invokeOnChange(v.Name, v.Value)
		}
	}
	return res
}

// enumHasBoolPair reports whether opts contains both "on" and "off", which is
// how this package recognises an enum for which upstream also accepts the
// hidden boolean synonyms (true/false/yes/no/1/0). See the TypeEnum arm of
// canonicalizeFrom.
func enumHasBoolPair(opts []string) bool {
	var on, off bool
	for _, o := range opts {
		switch strings.ToLower(o) {
		case "on":
			on = true
		case "off":
			off = true
		}
	}
	return on && off
}
