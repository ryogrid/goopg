// Package extension describes the shared libraries and extensions that are
// built into goopg: what PostgreSQL finds as files in pkglibdir and
// sharedir/extension (dfmgr.c, commands/extension.c).
//
// It is a leaf package so that the optimizer, the executor and the server can
// all use it. The implementations live in higher packages, which register them
// here from an init function with executor.RegisterCFunction. Package fdw has
// the registry for what a foreign-data wrapper's handler returns.
package extension

import (
	"fmt"
	"strings"
	"sync"

	"github.com/goopg/goopg/internal/utils/misc"
)

// PkgLibDir is what $libdir expands to. No file there is ever opened; the path
// only appears in messages.
const PkgLibDir = "/usr/lib/postgresql/18/lib"

// Module stands in for a shared library. Modules are fixed at compile time;
// which of them a session has loaded is misc.SessionRegistry's business.
type Module struct {
	// Name and Version are PG_MODULE_MAGIC_EXT's, shown by
	// pg_get_loaded_modules(); Version is empty for a plain PG_MODULE_MAGIC,
	// which shows neither. Name is also the library's base name.
	Name, Version string
	// Symbols are the C functions of the library. nil means that goopg does
	// not dispatch calls through the library: functions naming it keep the
	// behaviour of an unknown library's.
	Symbols []string
	// GUCs returns the variables _PG_init defines, freshly allocated.
	GUCs func() []*misc.Variable
	// GUCPrefix is the argument of _PG_init's MarkGUCPrefixReserved.
	GUCPrefix string
}

// HasSymbol reports whether the library exports a function of that name.
func (m *Module) HasSymbol(symbol string) bool {
	for _, s := range m.Symbols {
		if s == symbol {
			return true
		}
	}
	return false
}

// File is the library's file name.
func (m *Module) File() string { return m.Name + ".so" }

var modules = []*Module{
	postgresFdwModule,
	{Name: "plpgsql", Version: misc.PGVersion, GUCPrefix: "plpgsql"},
	{Name: "pgoutput", Version: misc.PGVersion},
	{Name: "libpqwalreceiver", Version: misc.PGVersion},
	{Name: "amcheck", Version: misc.PGVersion},
	{Name: "hstore", Version: misc.PGVersion, Symbols: hstoreSymbols},
	{
		Name: "pg_prewarm", Version: misc.PGVersion,
		// Without autoprewarm's worker its functions have no implementation.
		Symbols: []string{"pg_prewarm", "autoprewarm_start_worker", "autoprewarm_dump_now"},
	},
	{Name: "injection_points"},
}

var hstoreSymbols = []string{
	"hstore_to_json", "hstore_to_json_loose", "hstore_to_jsonb", "hstore_to_jsonb_loose",
	"hstore_in", "hstore_out", "hstore_recv", "hstore_send", "hstore_version_diag",
	"hstore_fetchval", "hstore_slice_to_array", "hstore_slice_to_hstore", "hstore_exists",
	"hstore_exists_any", "hstore_exists_all", "hstore_defined", "hstore_delete",
	"hstore_delete_array", "hstore_delete_hstore", "hstore_concat", "hstore_contains",
	"hstore_contained", "hstore_from_text", "hstore_from_arrays", "hstore_from_array",
	"hstore_from_record", "hstore_to_array", "hstore_to_matrix", "hstore_akeys", "hstore_avals",
	"hstore_skeys", "hstore_svals", "hstore_each", "hstore_populate_record", "hstore_eq",
	"hstore_ne", "hstore_gt", "hstore_ge", "hstore_lt", "hstore_le", "hstore_cmp", "hstore_hash",
	"ghstore_in", "ghstore_out", "ghstore_compress", "ghstore_decompress", "ghstore_penalty",
	"ghstore_picksplit", "ghstore_union", "ghstore_same", "ghstore_consistent",
	"gin_extract_hstore", "gin_extract_hstore_query", "gin_consistent_hstore",
	"hstore_hash_extended", "ghstore_options", "hstore_subscript_handler",
}

// FindModule resolves a library name as given in AS, LOAD or a preload list.
// Only the base name counts, because there is no file: "postgres_fdw",
// "$libdir/postgres_fdw" and "/any/path/postgres_fdw.so" are the same module.
// Nothing is installed in $libdir/plugins.
func FindModule(path string) (*Module, bool) {
	dir, base := "", path
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		dir, base = path[:i], path[i+1:]
	}
	if dir == "$libdir/plugins" || dir == PkgLibDir+"/plugins" {
		return nil, false
	}
	base = strings.TrimSuffix(base, ".so")
	for _, m := range modules {
		if m.Name == base {
			return m, true
		}
	}
	return nil, false
}

// ExpandedPath is the library path as PostgreSQL would show it in a message
// about the loaded file.
func (m *Module) ExpandedPath() string { return PkgLibDir + "/" + m.File() }

// Implementations are keyed by library and C symbol. Registration happens in
// init functions, but tests may add their own later.
var (
	implMu  sync.RWMutex
	symbols = map[string]any{}
)

func implKey(library, symbol string) string { return library + "\x00" + symbol }

// RegisterSymbol installs the implementation of a C function. Use the typed
// executor.RegisterCFunction. It panics when the module does not list symbol.
func RegisterSymbol(library, symbol string, impl any) {
	m, ok := FindModule(library)
	if !ok || !m.HasSymbol(symbol) {
		panic(fmt.Sprintf("extension: library %q has no symbol %q", library, symbol))
	}
	implMu.Lock()
	defer implMu.Unlock()
	symbols[implKey(m.Name, symbol)] = impl
}

// Symbol returns what RegisterSymbol installed for a function whose pg_proc row
// has this probin and prosrc, or nil.
func Symbol(probin, prosrc string) any {
	m, ok := FindModule(probin)
	if !ok {
		return nil
	}
	implMu.RLock()
	defer implMu.RUnlock()
	return symbols[implKey(m.Name, prosrc)]
}
