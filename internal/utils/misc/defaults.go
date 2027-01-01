package misc

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/utils/adt/datetime"
)

// BuildDefaultRegistry returns a Registry seeded with every GUC the
// goopg server currently advertises. Variables added here should cite
// the upstream entry in postgres/src/backend/utils/misc/guc_tables.c so
// the choice of defaults is auditable.
//
// The list is intentionally small — just what the existing
// ParameterStatus block, the simple-query SHOW path, and the auth /
// listener wiring need. Each later milestone should append the GUCs it
// actually consumes rather than batch-importing the whole upstream
// table.
func BuildDefaultRegistry() *Registry {
	r := NewRegistry()

	// preset / report GUCs (all PGC_INTERNAL or PGC_USERSET in upstream)
	r.MustRegister(NewVariable(Variable{
		Name: "server_version", Type: TypeString, BootVal: "18.3",
		Context: ContextInternal, Flags: FlagReport | FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "server_version_num", Type: TypeInt, BootVal: "180003",
		Context: ContextInternal, Flags: FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "server_encoding", Type: TypeString, BootVal: "UTF8",
		Context: ContextInternal, Flags: FlagReport | FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	// block_size reports the data-page size (BLCKSZ) the cluster was built
	// with. A read-only preset (PGC_INTERNAL) — not settable, not in
	// postgresql.conf.sample. Exercised by current_setting('block_size') in the
	// stats isolation spec (sizing a large pg_notify payload). M0118-0009.
	r.MustRegister(NewVariable(Variable{
		Name: "block_size", Type: TypeInt, BootVal: "8192",
		Context: ContextInternal, Flags: FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	// The other PGC_INTERNAL "Preset Options" (guc_tables.c): read-only
	// reports of compile-time limits and server state. Clients query some of
	// them on connect (`SHOW max_identifier_length`); goopg answered
	// "unrecognized configuration parameter" (M0122-0008 slice 7). The
	// limits are PG's NAMEDATALEN-1, FUNC_MAX_ARGS, INDEX_MAX_KEYS, RELSEG_SIZE
	// and XLOG_BLCKSZ, which goopg's on-disk format and catalogs follow.
	for _, c := range []struct {
		name, boot string
		unit       Unit
	}{
		{"max_identifier_length", "63", UnitNone},
		{"max_function_args", "100", UnitNone},
		{"max_index_keys", "32", UnitNone},
		{"segment_size", "131072", UnitBlocks}, // RELSEG_SIZE: 1GB segments
		{"wal_block_size", "8192", UnitNone},
	} {
		r.MustRegister(NewVariable(Variable{
			Name: c.name, Type: TypeInt, Unit: c.unit, BootVal: c.boot,
			Context: ContextInternal, Flags: FlagDisallowInFile,
			Scope: ScopeServer,
		}))
	}
	r.MustRegister(NewVariable(Variable{
		Name: "debug_assertions", Type: TypeBool, BootVal: "off",
		Context: ContextInternal, Flags: FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	// Accepted for the regression tests; it has no effect.
	r.MustRegister(NewVariable(Variable{
		Name: "debug_discard_caches", Type: TypeInt, BootVal: "0", MinVal: 0, MaxVal: 5,
		Context: ContextSuset, Flags: FlagNotInSample, Scope: ScopeSession,
	}))
	// data_checksums and huge_pages_status describe the running cluster: the
	// boot values are PG's, and cmd/goopg records the real state at start
	// (pg_control's data_checksum_version; goopg never maps huge pages), as
	// PG's startup does with SetConfigOption(PGC_S_DYNAMIC_DEFAULT).
	r.MustRegister(NewVariable(Variable{
		Name: "data_checksums", Type: TypeBool, BootVal: "off",
		Context: ContextInternal, Flags: FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "huge_pages_status", Type: TypeEnum, BootVal: "unknown",
		EnumOptions: []string{"off", "on", "unknown"},
		Context:     ContextInternal, Flags: FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "client_encoding", Type: TypeString, BootVal: "UTF8",
		Context: ContextUserset, Flags: FlagReport,
		Scope:   ScopeSession | ScopeTransaction,
		CheckFn: checkClientEncoding,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "DateStyle", Type: TypeString, BootVal: "ISO, MDY",
		Context: ContextUserset, Flags: FlagReport | FlagListInput,
		Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "IntervalStyle", Type: TypeEnum, BootVal: "postgres",
		EnumOptions: []string{"postgres", "postgres_verbose", "sql_standard", "iso_8601"},
		Context:     ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "TimeZone", Type: TypeString, BootVal: "UTC",
		Context: ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))
	// timezone_abbreviations selects the abbreviation set used when parsing
	// timestamps (e.g. 'Default', 'Australia', 'India'). PostgreSQL validates
	// the value against an abbreviation file; goopg accepts any string since
	// pg_timezone_abbrevs is a static stub. Required by sysviews.sql, which
	// issues `SET timezone_abbreviations = 'Australia'` / `'India'`. Not a
	// GUC_REPORT parameter in upstream, so no FlagReport here. M0097-0032.
	r.MustRegister(NewVariable(Variable{
		Name: "timezone_abbreviations", Type: TypeString, BootVal: "Default",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		// check_timezone_abbreviations: the set must load (load_tzoffsets).
		// M0149-0001h1a82.
		CheckFn: func(v string) error {
			if err := datetime.ValidAbbrevSet(v); err != nil {
				return fmt.Errorf("invalid value for parameter %q: %q", "timezone_abbreviations", v)
			}
			return nil
		},
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "integer_datetimes", Type: TypeBool, BootVal: "on",
		Context: ContextInternal, Flags: FlagReport | FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "standard_conforming_strings", Type: TypeBool, BootVal: "on",
		Context: ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))
	// escape_string_warning controls whether ordinary string literals containing
	// backslash escapes emit a deprecation warning (COMPAT_OPTIONS_PREVIOUS,
	// postgres/src/backend/utils/misc/guc_tables.c). goopg does not implement the
	// lexer-side warning at all, so this is a settable/gettable no-op stub only —
	// not GUC_REPORT-flagged upstream, so no FlagReport here. M0134-0070.
	r.MustRegister(NewVariable(Variable{
		Name: "escape_string_warning", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "is_superuser", Type: TypeBool, BootVal: "off",
		Context: ContextInternal, Flags: FlagReport | FlagDisallowInFile | FlagNoShowAll,
		Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "session_authorization", Type: TypeString, BootVal: "",
		Context: ContextUserset, Flags: FlagReport | FlagNoShowAll,
		Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "in_hot_standby", Type: TypeBool, BootVal: "off",
		Context: ContextInternal, Flags: FlagReport | FlagDisallowInFile,
		Scope: ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_transaction_read_only", Type: TypeBool, BootVal: "off",
		Context: ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_transaction_deferrable", Type: TypeBool, BootVal: "off",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "application_name", Type: TypeString, BootVal: "",
		Context: ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_transaction_isolation", Type: TypeEnum, BootVal: "read committed",
		EnumOptions: []string{"serializable", "repeatable read", "read committed", "read uncommitted"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// Object-creation default GUCs (CLIENT_CONN_STATEMENT). pg_dump/pg_restore
	// emit `SET default_tablespace = '';` and `SET default_table_access_method
	// = heap;` before every CREATE TABLE section (and `SET
	// default_toast_compression = 'pglz';` when a column carries non-default
	// compression), so an unregistered name aborted a real-PG dump replay on
	// goopg with "unrecognized configuration parameter". Register them as
	// accepted stubs: goopg only implements the heap access method and uses its
	// own built-in TOAST default, and has no real tablespaces, so a SET to the
	// default value is a true no-op and a non-default value is accepted and
	// ignored (behavioral no-op ledgered, same as the enable_*/geqo stubs).
	// Names, contexts, and boot values mirror
	// postgres/src/backend/utils/misc/guc_tables.c (CLIENT_CONN_STATEMENT, all
	// PGC_USERSET); DEFAULT_TABLE_ACCESS_METHOD ("heap", tableam.h) and
	// TOAST_PGLZ_COMPRESSION ("pglz", toast_compression.h) supply the defaults;
	// the toast enum options match the reference PG 18.3 build's --with-lz4.
	// M0122-0007.
	r.MustRegister(NewVariable(Variable{
		Name: "default_table_access_method", Type: TypeString, BootVal: "heap",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_tablespace", Type: TypeString, BootVal: "",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_toast_compression", Type: TypeEnum, BootVal: "pglz",
		EnumOptions: []string{"pglz", "lz4"},
		Context:     ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	// initdb-authored GUCs (M0131-S1). Every name below is written into a
	// postgresql.conf by an initdb — either a stock PG 18.3 initdb (the
	// first eight, verified against a real PG-written conf) or goopg's own
	// `goopg init` when a locale / text-search / --pwfile / group-access
	// flag is passed (internal/initdb/config_seed.go:32-83,
	// internal/initdb/locale.go:235-245). Until they were registered,
	// ApplyConfigEntries (guc.go) made each one a hard "unrecognized
	// configuration parameter" error and internal/goopgmain/main.go exited 1 — so
	// goopg refused to start on a PG-created data directory (and, for the
	// last two plus the lc_* four, on one of its OWN directories) before
	// reading a single catalog page.
	//
	// All ten are ACCEPTED STUBS in the sense of the pg_dump block above:
	// parsed, range/enum-checked, stored, reportable via SHOW — and read by
	// no engine code. goopg is a single process with no DSM segments and no
	// autovacuum worker pool; it emits English messages only, formats
	// money/numeric/date in the C locale by construction
	// (internal/pgdatetime, PGFloatOut); it has no text-search
	// configurations on disk; it has no zone-aware log formatter; and its
	// CREATE ROLE ... PASSWORD path does not consult password_encryption
	// (internal/initdb/auth_bootstrap.go:170 picks the verifier form from
	// the pg_hba auth methods directly). Behavioral no-ops, ledgered.
	//
	// Names, contexts, boot values and enum option lists mirror
	// postgres/src/backend/utils/misc/guc_tables.c (:5247
	// dynamic_shared_memory_type, :4321 log_timezone, :3598
	// autovacuum_worker_slots, :4435-4471 the lc_* four, :4811
	// default_text_search_config, :5362 password_encryption, :2546
	// log_file_mode) — PG's default, never a goopg-tuned value.
	r.MustRegister(NewVariable(Variable{
		// dynamic_shared_memory_options (dsm_impl.c:95-109) minus the
		// Windows-only entry, matching the Linux reference build.
		Name: "dynamic_shared_memory_type", Type: TypeEnum, BootVal: "posix",
		EnumOptions: []string{"posix", "sysv", "mmap"},
		Context:     ContextPostmaster, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_timezone", Type: TypeString, BootVal: "GMT",
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_worker_slots", Type: TypeInt, BootVal: "16",
		MinVal: 1, MaxVal: 262143, // MAX_BACKENDS
		Context: ContextPostmaster, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "lc_messages", Type: TypeString, BootVal: "",
		Context: ContextSuset, Scope: ScopeSession | ScopeTransaction,
		// check_locale (pg_locale.c): setlocale must accept it. M0149-0001k5b.
		CheckFn: localeCheck("lc_messages"),
	}))
	// session_replication_role decides which triggers fire (trigger.c
	// TriggerEnabled): 'O' triggers fire in origin and local, 'R' only in
	// replica, 'A' always (guc_tables.c, PGC_SUSET). M0146-0082.
	r.MustRegister(NewVariable(Variable{
		Name: "session_replication_role", Type: TypeEnum, BootVal: "origin",
		EnumOptions: []string{"origin", "replica", "local"},
		Context:     ContextSuset, Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "lc_monetary", Type: TypeString, BootVal: "C",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		// check_locale (pg_locale.c): setlocale must accept it. M0149-0001k5b.
		CheckFn: localeCheck("lc_monetary"),
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "lc_numeric", Type: TypeString, BootVal: "C",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		// check_locale (pg_locale.c): setlocale must accept it. M0149-0001k5b.
		CheckFn: localeCheck("lc_numeric"),
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "lc_time", Type: TypeString, BootVal: "C",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		// check_locale (pg_locale.c): setlocale must accept it. M0149-0001k5b.
		CheckFn: localeCheck("lc_time"),
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "default_text_search_config", Type: TypeString, BootVal: "pg_catalog.simple",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "password_encryption", Type: TypeEnum, BootVal: "scram-sha-256",
		EnumOptions: []string{"md5", "scram-sha-256"},
		Context:     ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	registerSSLGUCs(r)
	r.MustRegister(NewVariable(Variable{
		// Upstream models this as an int parsed with strtol(..., base 0)
		// and *displayed* in octal by show_log_file_mode (guc_tables.c:2556),
		// so the only spellings that ever appear in a conf file or in SHOW
		// are octal ones. goopg keeps the literal text and validates it with
		// the same base-0 parse plus upstream's 0000-0777 range, which
		// reproduces PG's accept/reject set and PG's display for every
		// octal-spelled value; a decimal-spelled input is where the two
		// diverge (PG re-renders it as octal, goopg echoes it back).
		Name: "log_file_mode", Type: TypeString, BootVal: "0600",
		Context: ContextSigHup, Scope: ScopeSession,
		CheckFn: checkFileMode,
	}))
	// SSI predicate-lock sizing (M0104-0003). Names, defaults, and
	// ranges mirror postgres/src/backend/utils/misc/guc_tables.c so
	// existing tooling (postgresql.conf templates, parameter probes,
	// pgbench setups) keeps working unchanged.
	//
	// Upstream encodes the per-relation default as -2 (and per-xact-
	// coarsened-from-per-relation as a negative fraction). goopg
	// surfaces the GUC values verbatim here so the server-side
	// bridge into `mvcc.Manager.SetPredicateLockLimits` is the
	// only place that resolves the negative shorthand into positive
	// coarsening thresholds.
	r.MustRegister(NewVariable(Variable{
		Name: "max_pred_locks_per_transaction", Type: TypeInt, BootVal: "64",
		MinVal: 10, MaxVal: math.MaxInt32,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_pred_locks_per_relation", Type: TypeInt, BootVal: "-2",
		MinVal: math.MinInt32, MaxVal: math.MaxInt32,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_pred_locks_per_page", Type: TypeInt, BootVal: "2",
		MinVal: 0, MaxVal: math.MaxInt32,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// connection-level GUCs that goopg actually honours today.
	r.MustRegister(NewVariable(Variable{
		Name: "listen_addresses", Type: TypeString, BootVal: "localhost",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		Flags:   FlagListInput,
	}))
	// Unix-domain client sockets (pqcomm.c StreamServerPort for AF_UNIX).
	// DEFAULT_PGSOCKET_DIR is /tmp; permissions show in octal as PG's
	// show_unix_socket_permissions does. M0095-0004b2.
	r.MustRegister(NewVariable(Variable{
		Name: "unix_socket_directories", Type: TypeString, BootVal: "/tmp",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		Flags:   FlagListInput,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "unix_socket_permissions", Type: TypeString, BootVal: "0777",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "unix_socket_group", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "port", Type: TypeInt, BootVal: "5432",
		MinVal: 1, MaxVal: 65535,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_connections", Type: TypeInt, BootVal: "100",
		MinVal: 1, MaxVal: 262143,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// Resource-sizing GUCs echoed into global/pg_control by InitControlFile
	// (xlog.c:4223-4227) so a standby's CheckRequiredParameterValues can
	// verify it has at least as many resources as the primary.
	r.MustRegister(NewVariable(Variable{
		Name: "max_worker_processes", Type: TypeInt, BootVal: "8",
		MinVal: 0, MaxVal: 262143,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_prepared_transactions", Type: TypeInt, BootVal: "0",
		MinVal: 0, MaxVal: 262143,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_locks_per_transaction", Type: TypeInt, BootVal: "64",
		MinVal: 10, MaxVal: 2147483647,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "scram_iterations", Type: TypeInt, BootVal: "4096",
		MinVal: 1, MaxVal: math.MaxInt32,
		Context: ContextUserset, Flags: FlagReport,
		Scope: ScopeSession,
	}))

	r.MustRegister(NewVariable(Variable{
		Name: "createrole_self_grant", Type: TypeString, BootVal: "",
		Context: ContextUserset, Scope: ScopeSession,
		CheckFn: checkCreateRoleSelfGrant,
	}))

	// shared_buffers sizes the buffer pool. Upstream's default is 128
	// MB; goopg matches that so cmd/goopg start with no postgresql.conf
	// behaves like upstream initdb does. The unit is a block, so the value is
	// the number of slots of the pool.
	r.MustRegister(NewVariable(Variable{
		Name: "shared_buffers", Type: TypeInt, Unit: UnitBlocks, BootVal: "128MB",
		MinVal: 16, MaxVal: math.MaxInt32 / 2,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// transaction_buffers sizes the dedicated CLOG (commit-log) SLRU buffer
	// pool — the number of BLCKSZ pages of the 2-bit transaction-status cache
	// held resident at once (gap G6 / M0117-0006). Mirrors upstream's
	// guc_tables.c entry: PGC_POSTMASTER, RESOURCES_MEM, GUC_UNIT_BLOCKS, with
	// 0 meaning "auto-tune from a fraction of shared_buffers" (see
	// clog.c:CLOGShmemBuffers → mvcc.EffectiveCLOGBuffers). The raw integer is a
	// count of buffers (one block == one CLOG buffer upstream, so the stored
	// value matches PG's GUC_UNIT_BLOCKS value); goopg registers it unit-less
	// because the config layer has no 8 kB block unit. Max is
	// SLRU_MAX_ALLOWED_BUFFERS = 1 GiB / BLCKSZ.
	r.MustRegister(NewVariable(Variable{
		Name: "transaction_buffers", Type: TypeInt, Unit: UnitBlocks, BootVal: "0",
		MinVal: 0, MaxVal: (1 << 30) / 8192,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// subtransaction_buffers sizes the pg_subtrans SLRU (guc_tables.c:
	// PGC_POSTMASTER, GUC_UNIT_BLOCKS, 0 = a fraction of shared_buffers,
	// max SLRU_MAX_ALLOWED_BUFFERS). Accepted so a postgresql.conf that sets
	// it loads; goopg's subtransaction map is not an SLRU of this size.
	// M0149-0016.
	r.MustRegister(NewVariable(Variable{
		Name: "subtransaction_buffers", Type: TypeInt, Unit: UnitBlocks, BootVal: "0",
		MinVal: 0, MaxVal: (1 << 30) / 8192,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// WAL & checkpointer GUCs (milestone 0002). Names, units, ranges,
	// and defaults mirror upstream's
	// postgres/src/backend/utils/misc/guc_tables.c entries.
	// PGC_SIGHUP -> ContextSigHup so a goopg reload (control-socket
	// RELOAD, or SIGHUP) picks up a changed value on the running
	// server via Registry.ApplyReloadEntries.
	r.MustRegister(NewVariable(Variable{
		Name: "checkpoint_timeout", Type: TypeInt, Unit: UnitS, BootVal: "300",
		MinVal: 30, MaxVal: 86400,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "checkpoint_completion_target", Type: TypeReal, BootVal: "0.9",
		MinVal: 0.0, MaxVal: 1.0,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_wal_size", Type: TypeInt, Unit: UnitMB, BootVal: "1024",
		MinVal: 2, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "min_wal_size", Type: TypeInt, Unit: UnitMB, BootVal: "80",
		MinVal: 2, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "full_page_writes", Type: TypeBool, BootVal: "on",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// fsync mirrors upstream's GUC of the same name (guc_tables.c: "Forces
	// synchronization of updates to disk."): when off, every fsync/fdatasync
	// issued for durability — the WAL commit flush, checkpoint data-file
	// sync, CLOG/SLRU sync — is skipped. Write ordering and content are
	// unchanged, so a process crash still recovers; only host-crash
	// durability is forfeit. Default `on` (PG parity, GUC-defaults rule);
	// test harnesses opt into `off` per postgresql.conf, exactly like
	// upstream PostgreSQL::Test::Cluster. See
	// ci/design/test-gate-speedups/02-durability-off-for-test-servers.md.
	r.MustRegister(NewVariable(Variable{
		Name: "fsync", Type: TypeBool, BootVal: "on",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// wal_init_zero controls whether new WAL segments are zero-
	// filled at creation time so subsequent commit-path syncs
	// don't pay for inode metadata updates and don't trigger
	// filesystem allocations on the hot path. Default `on`
	// matches upstream. See
	// docs/design/0007-0001-wal-segment-preallocation.md.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_init_zero", Type: TypeBool, BootVal: "on",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// wal_sync_method selects the commit-path durability barrier
	// flushUpTo's dataSync stage uses. Enum options match what's
	// available on Linux upstream (postgres/src/backend/access/
	// transam/xlog.c's wal_sync_method_options — fsync_writethrough
	// is Windows/macOS-only, excluded here). Default "fdatasync"
	// matches upstream's PLATFORM_DEFAULT_WAL_SYNC_METHOD on Linux
	// (postgres/src/include/port/linux.h). Only "fsync"/"fdatasync"
	// are implemented today; "open_sync"/"open_datasync" are accepted
	// here (for SHOW/pg_settings parity with upstream) but rejected
	// by wal.NewWriter with ErrUnsupportedSyncMethod until O_SYNC/
	// O_DSYNC open-time flags are wired across every WAL segment-open
	// site — mirrors io_method=io_uring's ErrUnsupportedMethod
	// precedent below. ContextSigHup matches upstream's PGC_SIGHUP
	// (guc_tables.c); goopg reads it once at Writer construction, same
	// as every other ContextPostmaster/ContextSigHup WAL GUC — live
	// SIGHUP-triggered reconfiguration is out of scope until the
	// `reload` control-socket command stops being a no-op stub. See
	// docs/design/0007-0002-fdatasync-commit-path.md.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_sync_method", Type: TypeEnum, BootVal: "fdatasync",
		EnumOptions: []string{"fsync", "fdatasync", "open_sync", "open_datasync"},
		Context:     ContextSigHup,
		Scope:       ScopeServer,
	}))

	// track_io_timing gates per-I/O activity wait-event hooks
	// (BufferPin / DataFileRead / Write / Extend / Sync / AIO).
	// Default `off` mirrors upstream PG. ContextUserset: `SET
	// track_io_timing` takes effect immediately per session — the
	// hooks (internal/initdb/open.go) are always installed and check
	// the calling backend's live flag via
	// activity.ActivityRegistry.LookupTrackedGoroutine, which itself
	// short-circuits on a process-wide fast-path flag so the
	// default-off case still costs only one atomic load (M0092-0005's
	// original rationale; M0122-0003 runtime-SET follow-up). See
	// docs/design/0092-0005-lookup-goroutine-io-hooks-guc.md.
	r.MustRegister(NewVariable(Variable{
		Name: "track_io_timing", Type: TypeBool, BootVal: "off",
		Context: ContextSuset, // PGC_SUSET (guc_tables.c)
		Scope:   ScopeServer,
	}))

	// jit has no effect in a server without a provider (docs/design/jit).
	r.MustRegister(NewVariable(Variable{
		Name: "jit", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeServer,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name:        "compute_query_id",
		Type:        TypeEnum,
		BootVal:     "auto",
		EnumOptions: []string{"off", "on", "auto", "regress"},
		Context:     ContextSuset, // PGC_SUSET (guc_tables.c)
		Scope:       ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name:        "plan_cache_mode",
		Type:        TypeEnum,
		BootVal:     "auto",
		EnumOptions: []string{"auto", "force_generic_plan", "force_custom_plan"},
		Flags:       FlagExplain,
		Context:     ContextUserset,
		Scope:       ScopeServer,
	}))
	// The rest of the jit_* parameters, as in guc_tables.c.
	// jit_debugging_support, jit_profiling_support and jit_provider have no
	// effect.
	r.MustRegister(NewVariable(Variable{
		Name: "jit_debugging_support", Type: TypeBool, BootVal: "off",
		Context: ContextSuBackend,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_dump_bitcode", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_expressions", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_profiling_support", Type: TypeBool, BootVal: "off",
		Context: ContextSuBackend,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_tuple_deforming", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_provider", Type: TypeString, BootVal: "llvmjit",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// goopg.wal_sender_memory_buffer sizes (in bytes) the in-memory
	// ring of recent WAL bytes used by walsender's
	// RecordIterator. 0 disables the ring; >0 mirrors every
	// successful WAL write so senders can stream without
	// disk reads. Default 16 MiB. See
	// docs/design/0010-0002-walsender-in-memory-wal-handoff.md.
	//
	// PG 18.3 has no such parameter. goopg's own knobs live in the
	// "goopg." custom-variable namespace, the form PG gives an
	// extension's parameters (DefineCustomIntVariable), so a plain name
	// PG rejects is never accepted here (M0122-0008).
	r.MustRegister(NewVariable(Variable{
		Name: GoopgWalSenderMemoryBuffer, Type: TypeInt, BootVal: "16777216",
		MinVal: 0, MaxVal: 1 << 30,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// wal_buffers sizes the bounded in-memory WAL buffer that holds
	// generated WAL records before they hit segment files. Records ≤
	// wal_buffers stay in RAM until either (a) Append would overflow the
	// buffer (drain just enough to make room) or (b) FlushUpTo demands a
	// byte ≤ the requested LSN be on disk and durable. Records larger than
	// wal_buffers bypass the buffer in one shot rather than fragment. See
	// docs/design/0013-0001-wal-buffers-architecture.md.
	//
	// As in guc_tables.c it is counted in XLOG_BLCKSZ pages
	// (GUC_UNIT_XBLOCKS; UnitBlocks, the same 8kB), boot value -1 meaning
	// auto-tune, range -1..INT_MAX/XLOG_BLCKSZ. cmd/goopg resolves -1 the
	// way check_wal_buffers / XLOGChooseNumBuffers do (shared_buffers/32,
	// clamped to 8 pages .. one WAL segment), raises a manual value below 4
	// to 4, and stores the result back so SHOW reports it, as PG does.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_buffers", Type: TypeInt, Unit: UnitBlocks, BootVal: "-1",
		MinVal: -1, MaxVal: math.MaxInt32 / 8192,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// synchronous_commit controls whether a transaction commit waits
	// for the WAL record to be flushed to disk before returning to the
	// client. Default on matches upstream's safe default; off allows
	// faster commits at the cost of losing recent committed transactions
	// on a server crash (up to wal_writer_delay latency). See
	// docs/design/0042-0003-wal-buffer-and-writer-alignment.md.
	//
	// M0102-0005: upstream extends this GUC beyond a plain on/off boolean
	// to a 5-level enum (off / local / remote_write / on=remote_flush /
	// remote_apply). goopg accepts the enum spellings via TypeString so a
	// session can set `SET synchronous_commit = remote_apply` without a
	// parse error; the actual wait semantics live in
	// `internal/wal/syncrep.go`. `on` is the boot default, matching upstream.
	r.MustRegister(NewVariable(Variable{
		Name: "synchronous_commit", Type: TypeString, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))

	// synchronous_standby_names selects which standbys must acknowledge a
	// COMMIT before the primary releases its waiter. Grammar mirrors
	// upstream: empty = async (no wait); 'name' or 'a, b' = wait for any
	// listed (PG-pre-9.6 form, now == FIRST 1); 'FIRST n (a, b, c)' = wait
	// for the first n in list order; 'ANY n (a, b, c)' = wait for any n
	// of the listed names. A standby is identified by its
	// application_name. See docs/design/0102-0005-synchronous-replication.md.
	r.MustRegister(NewVariable(Variable{
		Name: "synchronous_standby_names", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
		Flags:   FlagListInput,
	}))

	// synchronized_standby_slots (PGC_SIGHUP, GUC_LIST_INPUT, guc_tables.c):
	// the physical slots a logical failover slot may not get ahead of
	// (replication/standby_slots.go). M0149-0072e.
	r.MustRegister(NewVariable(Variable{
		Name: "synchronized_standby_slots", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
		Flags:   FlagListInput,
	}))

	// cluster_name (PGC_POSTMASTER, guc_tables.c) names the server. PG puts
	// it in process titles; a standby's walreceiver also sends it as its
	// fallback_application_name (libpqwalreceiver.c), so a primary sees the
	// standby under that name in pg_stat_replication and
	// synchronous_standby_names (M0149-0014).
	r.MustRegister(NewVariable(Variable{
		Name: "cluster_name", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// wal_writer_delay sets the period (in milliseconds) of the
	// background WAL writer loop. The loop calls FlushUpTo to drain
	// buffered WAL bytes so they are not held in RAM indefinitely.
	// Default 200ms mirrors upstream's wal_writer_delay GUC. See
	// docs/design/0042-0003-wal-buffer-and-writer-alignment.md.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_writer_delay", Type: TypeInt, Unit: UnitMs, BootVal: "200",
		MinVal: 1, MaxVal: 10000,
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c); reloaded via Runtime.ApplyWriterSettings
		Scope:   ScopeServer,
	}))

	// wal_writer_flush_after sets the threshold, in XLOG_BLCKSZ pages
	// (GUC_UNIT_XBLOCKS; XLOG_BLCKSZ equals BLCKSZ, so UnitBlocks), above
	// which the WAL writer loop issues an fdatasync in addition to writing.
	// Default 128 pages (1MB) and range 0..INT_MAX follow guc_tables.c. 0
	// means always fsync on every loop iteration. cmd/goopg converts it to
	// bytes for the WAL writer. See
	// docs/design/0042-0003-wal-buffer-and-writer-alignment.md.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_writer_flush_after", Type: TypeInt, Unit: UnitBlocks, BootVal: "128",
		MinVal: 0, MaxVal: math.MaxInt32,
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c); reloaded via Runtime.ApplyWriterSettings
		Scope:   ScopeServer,
	}))

	// commit_delay / commit_siblings drive the backend-driven WAL flush group
	// commit (docs/design/wal-backend-flush/). The would-be flush holder sleeps
	// commit_delay microseconds — holding the WAL write lock — to widen the
	// batch, but only when at least commit_siblings other flushers are in
	// flight. PG defaults: commit_delay 0 (no delay), commit_siblings 5.
	r.MustRegister(NewVariable(Variable{
		Name: "commit_delay", Type: TypeInt, BootVal: "0",
		MinVal: 0, MaxVal: 100000,
		Context: ContextSuset, // PGC_SUSET (guc_tables.c)
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "commit_siblings", Type: TypeInt, BootVal: "5",
		MinVal: 0, MaxVal: 1000,
		Context: ContextUserset,
		Scope:   ScopeServer,
	}))

	// bgwriter_delay controls how often (in milliseconds) the background
	// writer goroutine wakes up to flush dirty buffer-pool pages.
	// Default 200ms mirrors upstream's bgwriter_delay GUC (M0048-0003).
	r.MustRegister(NewVariable(Variable{
		Name: "bgwriter_delay", Type: TypeInt, Unit: UnitMs, BootVal: "200",
		MinVal: 10, MaxVal: 10000,
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c); reloaded via Runtime.ApplyWriterSettings
		Scope:   ScopeServer,
	}))

	// checkpoint_flush_after / bgwriter_flush_after / backend_flush_after
	// set the writeback threshold (in BLCKSZ pages, GUC_UNIT_BLOCKS) for the checkpointer /
	// bgwriter / an individual backend's own dirty-victim-eviction writes;
	// once a context's running total crosses its threshold, goopg issues
	// a real sync_file_range(2) write-behind hint (0 disables it — see
	// storage/writeback.go, M0122-0003 pg_stat_io writeback/writeback_time
	// follow-up). Defaults (32/64/0) and max (256) mirror upstream's
	// DEFAULT_CHECKPOINT_FLUSH_AFTER/DEFAULT_BGWRITER_FLUSH_AFTER/
	// DEFAULT_BACKEND_FLUSH_AFTER and WRITEBACK_MAX_PENDING_FLUSHES
	// (pg_config_manual.h). backend_flush_after is PGC_USERSET upstream
	// (per-session); goopg applies it as a single process-wide threshold
	// instead (see deferral ledger).
	r.MustRegister(NewVariable(Variable{
		Name: "checkpoint_flush_after", Type: TypeInt, Unit: UnitBlocks, BootVal: "32",
		MinVal: 0, MaxVal: 256,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "bgwriter_flush_after", Type: TypeInt, Unit: UnitBlocks, BootVal: "64",
		MinVal: 0, MaxVal: 256,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "backend_flush_after", Type: TypeInt, Unit: UnitBlocks, BootVal: "0",
		MinVal: 0, MaxVal: 256,
		Context: ContextUserset,
	}))

	// bgwriter_lru_maxpages caps how many dirty pages the background
	// writer flushes per tick. 0 stops the writes. Default 100
	// mirrors upstream's bgwriter_lru_maxpages GUC (M0048-0003).
	r.MustRegister(NewVariable(Variable{
		Name: "bgwriter_lru_multiplier", Type: TypeReal, BootVal: "2",
		MinVal: 0.0, MaxVal: 10.0,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "bgwriter_lru_maxpages", Type: TypeInt, BootVal: "100",
		MinVal: 0, MaxVal: math.MaxInt32 / 2, // guc_tables.c: same limit as shared_buffers
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c); reloaded via Runtime.ApplyWriterSettings
		Scope:   ScopeServer,
	}))

	// io_method picks the AIO I/O method. `sync` runs every
	// I/O on the calling goroutine (the safe default that
	// matches v0's pre-AIO behaviour); `worker` uses a
	// goroutine pool. `io_uring` is reserved for a future loop
	// — selecting it here returns ErrUnsupportedMethod when
	// the engine is constructed. See
	// docs/design/0009-0001-aio-core.md.
	r.MustRegister(NewVariable(Variable{
		Name: "io_method", Type: TypeEnum, BootVal: "worker",
		EnumOptions: []string{"sync", "worker", "io_uring"},
		Context:     ContextPostmaster,
		Scope:       ScopeServer,
	}))
	// effective_io_concurrency / maintenance_io_concurrency (guc_tables.c,
	// RESOURCES_IO): how many simultaneous I/O requests a read stream issues,
	// default DEFAULT_*_IO_CONCURRENCY = 16, range 0 to MAX_IO_CONCURRENCY =
	// 1000. Declared for configuration parity — goopg's reads do not use them
	// yet; 048_vacuum_horizon_floor sets maintenance_io_concurrency = 0
	// before its VACUUM (M0149-0033).
	for _, name := range []string{"effective_io_concurrency", "maintenance_io_concurrency"} {
		r.MustRegister(NewVariable(Variable{
			Name: name, Type: TypeInt, BootVal: "16",
			MinVal: 0, MaxVal: 1000,
			Context: ContextUserset,
			Scope:   ScopeSession | ScopeTransaction,
		}))
	}
	// io_max_combine_limit / io_combine_limit (guc_tables.c, GUC_UNIT_BLOCKS):
	// the largest read or write the read stream combines, default
	// DEFAULT_IO_COMBINE_LIMIT = 128kB / BLCKSZ = 16 blocks, range 1 to
	// MAX_IO_COMBINE_LIMIT = PG_IOV_MAX (128 on Linux). io_combine_limit is
	// clamped to io_max_combine_limit upstream (assign_io_combine_limit).
	// Declared for configuration parity; goopg's reads do not combine by
	// these yet (048_vacuum_horizon_floor sets io_combine_limit = 1;
	// M0149-0033).
	r.MustRegister(NewVariable(Variable{
		Name: "io_max_combine_limit", Type: TypeInt, Unit: UnitBlocks, BootVal: "128kB",
		MinVal: 1, MaxVal: 128,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "io_combine_limit", Type: TypeInt, Unit: UnitBlocks, BootVal: "128kB",
		MinVal: 1, MaxVal: 128,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// io_workers is the goroutine count for `io_method=worker`.
	// Upstream's default is 3; we mirror it.
	r.MustRegister(NewVariable(Variable{
		Name: "io_workers", Type: TypeInt, BootVal: "3",
		MinVal: 1, MaxVal: 32, // MAX_IO_WORKERS (proc.h)
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// io_max_concurrency caps in-flight AIO operations
	// globally. 0 disables the cap (no backpressure). Upstream
	// names this `io_max_concurrency` and lets the platform
	// derive a default; we mirror upstream's "let the method
	// decide" by passing 0 through to the engine, which sets
	// 4×workers for the worker method.
	r.MustRegister(NewVariable(Variable{
		Name: "io_max_concurrency", Type: TypeInt, BootVal: "0",
		MinVal: 0, MaxVal: 1024,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	// Compatibility GUCs HammerDB / psql / pgbench issue with
	// SET before running their workloads. v0 doesn't honour any
	// of these semantically — the planner / executor ignores
	// the values — but registering them as ContextUserset lets
	// `SET <name> = <value>` succeed instead of failing with
	// `unrecognized configuration parameter`. Names, units,
	// ranges, and defaults mirror upstream's
	// postgres/src/backend/utils/misc/guc_tables.c entries
	// where applicable.
	r.MustRegister(NewVariable(Variable{
		// BootVal 4 is a deliberate goopg default (PG 18.3 ships 2): goopg
		// workers are goroutines, not scarce pre-allocated PG worker slots, so a
		// higher per-gather degree is cheaper to grant. The DECISION and
		// WORKER-COUNT logic stay PG-faithful — computeParallelWorkers is
		// compute_parallel_worker's log3 progression over min_parallel_table_scan_size,
		// capped by THIS value; the max_parallel_workers=8 cluster cap still bounds
		// total concurrency (operators_gather.go).
		Name: "max_parallel_workers_per_gather", Type: TypeInt, BootVal: "4",
		MinVal: 0, MaxVal: 1024,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_parallel_maintenance_workers", Type: TypeInt, BootVal: "2",
		MinVal: 0, MaxVal: 1024,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// P0: these two are GUC_UNIT_BLOCKS upstream, not kB. They were
	// previously registered as UnitKB with the byte counts as boot values
	// (8388608 / 524288), so `SHOW min_parallel_table_scan_size` reported
	// 8GB where PG reports 8MB — wrong by 1024x in both value and unit.
	// MinVal/MaxVal are in the native unit (blocks) and PG uses
	// 0 .. INT_MAX/3 for both, which is the same 715827882 the kB
	// registration happened to carry.
	// postgres/src/backend/utils/misc/guc_tables.c:3727-3747.
	r.MustRegister(NewVariable(Variable{
		Name: "min_parallel_table_scan_size", Type: TypeInt, Unit: UnitBlocks, BootVal: "8MB",
		MinVal: 0, MaxVal: 715827882,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "min_parallel_index_scan_size", Type: TypeInt, Unit: UnitBlocks, BootVal: "512kB",
		MinVal: 0, MaxVal: 715827882,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	// max_parallel_workers — the cluster-wide cap on concurrently active
	// parallel workers, distinct from the per-Gather cap. PG's default is 8
	// (guc_tables.c). goopg does not launch workers yet, but the knob must
	// exist and read back correctly; it becomes load-bearing when Gather
	// insertion lands, because goroutines have no natural scarcity to bound
	// oversubscription the way PG's pre-allocated worker slots do.
	r.MustRegister(NewVariable(Variable{
		Name: "max_parallel_workers", Type: TypeInt, BootVal: "8",
		MinVal: 0, MaxVal: 1024,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "client_min_messages", Type: TypeEnum, BootVal: "notice",
		EnumOptions: []string{"debug5", "debug4", "debug3", "debug2", "debug1", "log", "notice", "warning", "error"},
		// client_message_level_options' hidden rows: debug = DEBUG2, shown
		// as debug2; info = INFO, the only row with that level, so it
		// shows as itself (config_enum_lookup_by_value returns the first
		// row carrying the value, hidden or not).
		EnumHidden: map[string]string{"debug": "debug2", "info": "info"},
		Context:    ContextUserset,
		Scope:      ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "statement_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "work_mem", Type: TypeInt, Unit: UnitKB, BootVal: "512MB",
		MinVal: 64, MaxVal: math.MaxInt32,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	// maintenance_work_mem / vacuum_truncate: inert registrations (M0134-0021b).
	// goopg's VACUUM never truncates trailing pages regardless of these
	// settings (see internal/parser/parser.go:1947-1953), so both are accepted
	// and stored but do not yet steer behavior — SET/RESET simply stops
	// raising "unrecognized configuration parameter". PG 18.3 authority:
	// postgres/src/backend/utils/misc/guc_tables.c:2593 (maintenance_work_mem,
	// PGC_USERSET, RESOURCES_MEM, default 65536 kB / 64MB) and :2147
	// (vacuum_truncate, PGC_USERSET, VACUUM_DEFAULT, default on).
	r.MustRegister(NewVariable(Variable{
		Name: "maintenance_work_mem", Type: TypeInt, Unit: UnitKB, BootVal: "64MB",
		MinVal: 64, MaxVal: math.MaxInt32,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_truncate", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "extra_float_digits", Type: TypeInt, BootVal: "1",
		MinVal: -15, MaxVal: 3,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "bytea_output", Type: TypeEnum, BootVal: "hex",
		EnumOptions: []string{"escape", "hex"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "check_function_bodies", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "random_page_cost", Type: TypeReal, BootVal: "4.0",
		MinVal: 0, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "effective_cache_size", Type: TypeInt, Unit: UnitBlocks, BootVal: "4GB",
		MinVal: 1, MaxVal: math.MaxInt32,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	// The costs from which the executor compiles a plan (jit.Settings).
	r.MustRegister(NewVariable(Variable{
		Name: "jit_above_cost", Type: TypeReal, BootVal: "100000",
		MinVal: -1, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_optimize_above_cost", Type: TypeReal, BootVal: "500000",
		MinVal: -1, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "jit_inline_above_cost", Type: TypeReal, BootVal: "500000",
		MinVal: -1, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "parallel_setup_cost", Type: TypeReal, BootVal: "1000",
		// PG's ceiling is DBL_MAX (guc_tables.c), not 1e15.
		MinVal: 0, MaxVal: math.MaxFloat64,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "parallel_tuple_cost", Type: TypeReal, BootVal: "0.1",
		// PG's ceiling is DBL_MAX (guc_tables.c), not 1e15.
		MinVal: 0, MaxVal: math.MaxFloat64,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	// 2 MB is what InitializeGUCOptionsFromEnvironment sets with the usual limit of 8 MB
	// of the platform. It limits the depth of json and jsonb.
	r.MustRegister(NewVariable(Variable{
		Name: "max_stack_depth", Type: TypeInt, Unit: UnitKB, BootVal: "2MB",
		MinVal: 100, MaxVal: math.MaxInt32,
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
		CheckFn: checkMaxStackDepth,
	}))
	// logical_decoding_work_mem (RESOURCES_MEM, PGC_USERSET, kB, default
	// 64MB, min 64kB): the reorder buffer's memory limit, past which a
	// walsender streams the largest in-progress transaction to a
	// subscriber that asked for streaming (ReorderBufferCheckMemoryLimit).
	// M0149-0063a.
	r.MustRegister(NewVariable(Variable{
		Name: "logical_decoding_work_mem", Type: TypeInt, Unit: UnitKB, BootVal: "64MB",
		MinVal: 64, MaxVal: math.MaxInt32,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// debug_logical_replication_streaming (DEVELOPER_OPTIONS, PGC_USERSET,
	// buffered/immediate): immediate streams each change on the publisher
	// and makes a parallel apply leader serialize every change on the
	// subscriber. M0149-0063a.
	r.MustRegister(NewVariable(Variable{
		Name: "debug_logical_replication_streaming", Type: TypeEnum, BootVal: "buffered",
		EnumOptions: []string{"buffered", "immediate"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// debug_parallel_query (renamed from force_parallel_mode) — a developer
	// GUC that forces a parallel plan for testing. goopg has no parallel
	// executor so it is a no-op, but SET must succeed so upstream isolation
	// specs (serializable-parallel*) that flip it during session setup don't
	// fail with "unrecognized configuration parameter". Enum off/on/regress
	// mirrors postgres/src/backend/utils/misc/guc_tables.c.
	r.MustRegister(NewVariable(Variable{
		Name: "debug_parallel_query", Type: TypeEnum, BootVal: "off",
		EnumOptions: []string{"off", "on", "regress"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
		Flags:       FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "search_path", Type: TypeString, BootVal: `"$user", public`,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain | FlagListInput | FlagListQuote,
	}))

	// transaction_isolation is what JDBC's getTransactionIsolation()
	// reports back; stays read-only with FlagReport so SHOW works
	// without a separate `SET` path.
	r.MustRegister(NewVariable(Variable{
		Name: "transaction_isolation", Type: TypeEnum, BootVal: "read committed",
		EnumOptions: []string{"serializable", "repeatable read", "read committed", "read uncommitted"},
		Context:     ContextUserset, Flags: FlagReport,
		Scope: ScopeSession | ScopeTransaction,
	}))

	r.MustRegister(NewVariable(Variable{
		Name: "transaction_deferrable", Type: TypeBool, BootVal: "off",
		Context: ContextUserset, Flags: FlagNotInSample | FlagDisallowInFile,
		Scope:   ScopeSession | ScopeTransaction,
	}))

	// Opportunistic page pruning (M0046-0002). When on, the HOT-update
	// path tries to reclaim universally-dead tuples inline when a page
	// is full, avoiding an unnecessary relation extension. A goopg-only
	// knob, so it lives in the "goopg." namespace (M0122-0008).
	r.MustRegister(NewVariable(Variable{
		Name: GoopgEnableOpportunisticPrune, Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))

	// Library loading (guc_tables.c). dynamic_library_path and
	// extension_control_path can be set but have no effect: goopg's libraries
	// and extensions are built in, not files.
	for _, v := range []Variable{
		{Name: "shared_preload_libraries", Context: ContextPostmaster, Flags: FlagListInput | FlagListQuote},
		{Name: "session_preload_libraries", Context: ContextSuset, Flags: FlagListInput | FlagListQuote},
		{Name: "local_preload_libraries", Context: ContextUserset, Flags: FlagListInput | FlagListQuote},
		{Name: "dynamic_library_path", Context: ContextSuset, BootVal: "$libdir"},
		{Name: "extension_control_path", Context: ContextSuset, BootVal: "$system"},
	} {
		v.Type = TypeString
		v.Scope = ScopeServer
		if v.Context != ContextPostmaster {
			v.Scope = ScopeSession | ScopeTransaction
		}
		r.MustRegister(NewVariable(v))
	}

	// PL/pgSQL's parameters (pl_handler.c _PG_init DefineCustom*Variable).
	// PL/pgSQL is built into goopg, so they exist from boot, as with a
	// shared_preload_libraries load; PG defines them when the library first
	// loads in a session (deferral ledger). psql completes them from
	// pg_settings (010_tab_completion). M0095-0004d2.
	r.MustRegister(NewVariable(Variable{
		Name: "plpgsql.variable_conflict", Type: TypeEnum, BootVal: "error",
		EnumOptions: []string{"error", "use_variable", "use_column"},
		Context:     ContextSuset,
		Scope:       ScopeSession | ScopeTransaction,
		Flags:       FlagNotInSample,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "plpgsql.print_strict_params", Type: TypeBool, BootVal: "off",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagNotInSample,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "plpgsql.check_asserts", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagNotInSample,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "restrict_nonsystem_relation_kind", Type: TypeString, BootVal: "",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagListInput | FlagNotInSample,
		CheckFn: restrictNonsystemRelationKindCheck,
	}))
	for _, name := range []string{"plpgsql.extra_warnings", "plpgsql.extra_errors"} {
		name := name
		r.MustRegister(NewVariable(Variable{
			Name: name, Type: TypeString, BootVal: "none",
			Context: ContextUserset,
			Scope:   ScopeSession | ScopeTransaction,
			Flags:   FlagListInput | FlagNotInSample,
			CheckFn: func(v string) error { return plpgsqlExtraChecksCheck(name, v) },
		}))
	}

	// vacuum_cost_delay — sleep duration between vacuum cost cycles. Default 0
	// (disabled). Unit is ms; values < 1ms display in µs (e.g. "900us").
	// M0097-0031: stub so guc.sql SET/SHOW round-trips work.
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_cost_delay", Type: TypeReal, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 100,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// track_activities — controls pg_stat_activity tracking.
	r.MustRegister(NewVariable(Variable{
		Name: "track_activities", Type: TypeBool, BootVal: "on",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// track_counts — controls collection of per-relation row-count statistics
	// (n_tup_ins/upd/del, seq_scan, etc.). PGC_SUSET, boot on (guc_tables.c).
	// Registered for the isolation `stats` spec, which toggles it; goopg's
	// cumulative-statistics subsystem is being built incrementally
	// (M0118-0009 stats enabler) and consults this flag as it grows.
	r.MustRegister(NewVariable(Variable{
		Name: "track_counts", Type: TypeBool, BootVal: "on",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// track_functions — controls collection of per-function call statistics.
	// PGC_SUSET, enum {none, pl, all}, boot "none" (guc_tables.c). "pl" tracks
	// only procedural-language functions, "all" also C/SQL functions.
	// Registered for the isolation `stats` spec (M0118-0009 stats enabler).
	r.MustRegister(NewVariable(Variable{
		Name: "track_functions", Type: TypeEnum, BootVal: "none",
		EnumOptions: []string{"none", "pl", "all"},
		Context:     ContextSuset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// stats_fetch_consistency — controls how repeated accesses to cumulative
	// statistics within a transaction behave: "none" re-fetches each access,
	// "cache" caches the first access until end-of-xact / pg_stat_clear_snapshot,
	// "snapshot" caches all of a database's stats on first access. PGC_USERSET,
	// enum, boot "cache" (guc_tables.c). goopg fetches cumulative stats directly
	// (no async collector / snapshot cache), so the value is recognised but only
	// the externally observable behaviour the `stats` spec checks is honoured as
	// the subsystem is built out (M0118-0009 stats enabler).
	r.MustRegister(NewVariable(Variable{
		Name: "stats_fetch_consistency", Type: TypeEnum, BootVal: "cache",
		EnumOptions: []string{"none", "cache", "snapshot"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// default_with_oids — removed in PG12, retained as a recognised no-op.
	r.MustRegister(NewVariable(Variable{
		Name: "default_with_oids", Type: TypeBool, BootVal: "off",
		Context: ContextUserset, Flags: FlagNoShowAll,
		Scope: ScopeSession | ScopeTransaction,
	}))
	// allow_in_place_tablespaces — developer/regression option permitting
	// CREATE TABLESPACE ... LOCATION '' to create an in-place tablespace directly
	// inside pg_tblspc. PGC_SUSET, GUC_NOT_IN_SAMPLE, boot off (guc_tables.c).
	// M0095-0003.
	r.MustRegister(NewVariable(Variable{
		Name: "allow_in_place_tablespaces", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// allow_system_table_mods — developer/regression option permitting
	// modifications of the structure of system tables (e.g. REINDEX of a
	// TOAST relation, ALTER on a catalog). PGC_SUSET, DEVELOPER_OPTIONS,
	// GUC_NOT_IN_SAMPLE, boot off (guc_tables.c). Registered so test scripts
	// that `SET allow_system_table_mods = on` during setup succeed rather than
	// failing with `unrecognized configuration parameter`; goopg does not yet
	// gate any catalog-structure modification on it (M0118-0008,
	// reindex-concurrently-toast enabler).
	r.MustRegister(NewVariable(Variable{
		Name: "allow_system_table_mods", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// lo_compat_privileges — skip large-object privilege checks (PG < 9.0
	// behaviour); PGC_SUSET, default off (guc_tables.c). Consumed by the
	// large-object functions and has_largeobject_privilege. M0149-0001h1a.
	r.MustRegister(NewVariable(Variable{
		Name: "lo_compat_privileges", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// seq_page_cost — planner cost estimate for sequential page fetch.
	r.MustRegister(NewVariable(Variable{
		Name: "seq_page_cost", Type: TypeReal, BootVal: "1.0",
		MinVal: 0, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	// Per-tuple / per-operator planner cost estimates (guc_tables.c). goopg's
	// planner does not consume these yet, but they must be registered so
	// upstream specs that tune them (e.g. the index-only-scan isolation spec)
	// can SET them without an "unrecognized configuration parameter" error.
	r.MustRegister(NewVariable(Variable{
		Name: "cpu_tuple_cost", Type: TypeReal, BootVal: "0.01",
		MinVal: 0, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "cpu_index_tuple_cost", Type: TypeReal, BootVal: "0.005",
		MinVal: 0, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "cpu_operator_cost", Type: TypeReal, BootVal: "0.0025",
		MinVal: 0, MaxVal: math.MaxFloat64, // DBL_MAX (guc_tables.c)
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
		Flags:   FlagExplain,
	}))

	// Tuple-freeze age thresholds (M0046-0005). vacuum_freeze_min_age is
	// the minimum XID age before VACUUM rewrites xmin → FrozenTransactionId.
	// autovacuum_freeze_max_age is the maximum XID age before autovacuum
	// is forced for anti-wraparound protection.
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_freeze_min_age", Type: TypeInt, BootVal: "50000000",
		MinVal: 0, MaxVal: 1000000000,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_freeze_max_age", Type: TypeInt, BootVal: "200000000",
		MinVal: 100000, MaxVal: 2000000000,
		Context: ContextPostmaster,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// vacuum_multixact_freeze_min_age is the MultiXact-age analog of
	// vacuum_freeze_min_age: the minimum MultiXactId age before VACUUM
	// replaces a tuple's xmax MultiXact with a plain XID / FrozenTransactionId.
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_multixact_freeze_min_age", Type: TypeInt, BootVal: "5000000",
		MinVal: 0, MaxVal: 1000000000,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))

	// ——— VACUUM / Autovacuum parity bundle (not_ralph/vacuum-autovacuum-parity,
	// probe-audit follow-up): register the full upstream autovacuum/vacuum
	// family so SET/show and postgresql.conf.sample match vanilla PG 18.3.
	// Consumed today: autovacuum (launcher gate), autovacuum_naptime,
	// the threshold/scale-factor pairs, autovacuum_vacuum_max_threshold,
	// autovacuum_freeze_max_age / vacuum_freeze_(min|table)_age and the
	// vacuum_cost_* family. The rest are registered for operator parity and
	// currently inert (documented in the bundle).
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_cost_limit", Type: TypeInt, BootVal: "200",
		MinVal: 1, MaxVal: 10000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_cost_page_hit", Type: TypeInt, BootVal: "1",
		MinVal: 0, MaxVal: 10000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_cost_page_miss", Type: TypeInt, BootVal: "2",
		MinVal: 0, MaxVal: 10000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_cost_page_dirty", Type: TypeInt, BootVal: "20",
		MinVal: 0, MaxVal: 10000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_freeze_table_age", Type: TypeInt, BootVal: "150000000",
		MinVal: 0, MaxVal: 2000000000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_failsafe_age", Type: TypeInt, BootVal: "1600000000",
		MinVal: 0, MaxVal: 2100000000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_multixact_freeze_table_age", Type: TypeInt, BootVal: "150000000",
		MinVal: 0, MaxVal: 2000000000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "vacuum_multixact_failsafe_age", Type: TypeInt, BootVal: "1600000000",
		MinVal: 0, MaxVal: 2100000000,
		Context: ContextUserset,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum", Type: TypeBool, BootVal: "on",
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_naptime", Type: TypeInt, Unit: UnitS, BootVal: "60",
		MinVal: 1, MaxVal: 2147483,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_threshold", Type: TypeInt, BootVal: "50",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_scale_factor", Type: TypeReal, BootVal: "0.2",
		MinVal: 0, MaxVal: 100,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_insert_threshold", Type: TypeInt, BootVal: "1000",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_insert_scale_factor", Type: TypeReal, BootVal: "0.2",
		MinVal: 0, MaxVal: 100,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_analyze_threshold", Type: TypeInt, BootVal: "50",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_analyze_scale_factor", Type: TypeReal, BootVal: "0.1",
		MinVal: 0, MaxVal: 100,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_max_threshold", Type: TypeInt, BootVal: "100000000",
		MinVal: -1, MaxVal: math.MaxInt32, // guc_tables.c; -1 = no cap
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		// guc_tables.c: 400000000, 10000..2000000000. goopg had 4000000000
		// and 1000000..5000000000, and also registered a
		// vacuum_multixact_freeze_max_age PG does not have (M0122-0008).
		Name: "autovacuum_multixact_freeze_max_age", Type: TypeInt, BootVal: "400000000",
		MinVal: 10000, MaxVal: 2000000000,
		Context: ContextPostmaster,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_max_workers", Type: TypeInt, BootVal: "3",
		MinVal: 1, MaxVal: 262143,
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c)
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_work_mem", Type: TypeInt, Unit: UnitKB, BootVal: "-1",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup, // PGC_SIGHUP (guc_tables.c)
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_cost_delay", Type: TypeReal, Unit: UnitMs, BootVal: "2",
		MinVal: -1, MaxVal: 100,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "autovacuum_vacuum_cost_limit", Type: TypeInt, BootVal: "-1",
		MinVal: -1, MaxVal: 10000,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_autovacuum_min_duration", Type: TypeInt, Unit: UnitMs, BootVal: "600000",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))

	// Planner toggle GUCs. Upstream uses them for testing (`SET
	// enable_seqscan = off` to force an index plan). v0's planner
	// ignores them — the rule-based decisions still apply — but
	// the SET succeeds so test scripts don't trip. M0097-0069.
	for _, name := range []string{
		"enable_seqscan", "enable_indexscan", "enable_indexonlyscan",
		"enable_bitmapscan", "enable_hashjoin", "enable_mergejoin",
		"enable_nestloop", "enable_sort", "enable_hashagg",
		"enable_material", "enable_partition_pruning",
		// Additional planner method toggles present in catalog pg_settings
		// but missing from the registry — needed so SET succeeds. M0097-0069.
		"enable_parallel_hash", "enable_parallel_append",
		"enable_gathermerge", "enable_incremental_sort",
		// enable_memoize reaches the planner per statement through
		// PlannerSettings.EnableMemoize (take2 P2-02c).
		"enable_async_append", "enable_memoize",
		"enable_presorted_aggregate", "enable_distinct_reordering",
		"enable_group_by_reordering", "enable_self_join_elimination",
		"enable_tidscan",
	} {
		r.MustRegister(NewVariable(Variable{
			Name: name, Type: TypeBool, BootVal: "on",
			Context: ContextUserset,
			Scope:   ScopeSession | ScopeTransaction,
			// All upstream enable_* planner-method GUCs are GUC_EXPLAIN
			// (guc_tables.c).
			Flags: FlagExplain,
		}))
	}
	for _, name := range []string{"enable_partitionwise_join", "enable_partitionwise_aggregate"} {
		r.MustRegister(NewVariable(Variable{
			Name: name, Type: TypeBool, BootVal: "off",
			Context: ContextUserset,
			Scope:   ScopeSession | ScopeTransaction,
			Flags:   FlagExplain,
		}))
	}

	// GEQO (genetic query optimization) GUCs. The planner consumes them:
	// internal/optimizer/geqo.go is a port of PG's GEQO, which runs at
	// geqo_threshold and draws from PG's pg_prng seeded by geqo_seed
	// (M0146-0214). Names, defaults, and ranges mirror
	// postgres/src/backend/utils/misc/guc_tables.c (QUERY_TUNING_GEQO,
	// all PGC_USERSET / GUC_EXPLAIN); numeric bounds come from
	// src/include/optimizer/geqo.h. M0122-0007.
	r.MustRegister(NewVariable(Variable{
		Name: "geqo", Type: TypeBool, BootVal: "on",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_threshold", Type: TypeInt, BootVal: "12",
		MinVal: 2, MaxVal: 2147483647,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_effort", Type: TypeInt, BootVal: "5",
		MinVal: 1, MaxVal: 10,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_pool_size", Type: TypeInt, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_generations", Type: TypeInt, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_selection_bias", Type: TypeReal, BootVal: "2",
		MinVal: 1.5, MaxVal: 2,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "geqo_seed", Type: TypeReal, BootVal: "0",
		MinVal: 0, MaxVal: 1,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	// Other planner-tuning GUCs (QUERY_TUNING_OTHER). goopg's planner
	// ignores all three, but SET must succeed and the values surface in
	// pg_settings. constraint_exclusion is an enum {partition,on,off}
	// (default partition); cursor_tuple_fraction / recursive_worktable_factor
	// are reals. Mirrors guc_tables.c; recursive_worktable_factor's default
	// (10.0) is DEFAULT_RECURSIVE_WORKTABLE_FACTOR (cost.h),
	// cursor_tuple_fraction's (0.1) is DEFAULT_CURSOR_TUPLE_FRACTION
	// (planmain.h). M0122-0007.
	r.MustRegister(NewVariable(Variable{
		Name: "constraint_exclusion", Type: TypeEnum, BootVal: "partition",
		EnumOptions: []string{"partition", "on", "off"},
		Context:     ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "cursor_tuple_fraction", Type: TypeReal, BootVal: "0.1",
		MinVal: 0, MaxVal: 1,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recursive_worktable_factor", Type: TypeReal, BootVal: "10",
		MinVal: 0.001, MaxVal: 1000000,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))

	// Additional planner cost/limit GUCs. v0 ignores them but registers
	// them so SET succeeds. M0097-0069.
	r.MustRegister(NewVariable(Variable{
		Name: "parallel_leader_participation", Type: TypeBool, BootVal: "on",
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "from_collapse_limit", Type: TypeInt, BootVal: "8",
		MinVal: 1, MaxVal: 2147483647,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "join_collapse_limit", Type: TypeInt, BootVal: "8",
		MinVal: 1, MaxVal: 2147483647,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "hash_mem_multiplier", Type: TypeReal, BootVal: "2.0",
		MinVal: 1, MaxVal: 1000,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
		Flags: FlagExplain,
	}))

	// Time-bounded session GUCs commonly issued by JDBC / pgbouncer.
	r.MustRegister(NewVariable(Variable{
		Name: "lock_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "idle_in_transaction_session_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// deadlock_timeout: how long a backend waits on a lock before running the
	// deadlock detector. Superuser-set (PGC_SUSET), default 1s. goopg honours it
	// for LOCK TABLE waits on the transaction-scoped heavyweight lock manager
	// (executor.acquireRelLockTxn → lockmgr); the isolation deadlock specs set
	// it per session so the session with the shortest timeout deterministically
	// discovers the cycle. Mirrors guc_tables.c (M0118-0004).
	r.MustRegister(NewVariable(Variable{
		Name: "deadlock_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "1000",
		MinVal: 1, MaxVal: 2147483647,
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// Hot-standby conflict GUCs (guc_tables.c, REPLICATION_STANDBY):
	// max_standby_{streaming,archive}_delay bound how long replay waits for
	// conflicting standby queries (-1 = forever). Registered for
	// recovery/t/031_recovery_conflict, whose postgresql.conf sets them; the
	// conflict resolution that reads them is M0149-0031a.
	r.MustRegister(NewVariable(Variable{
		Name: "max_standby_streaming_delay", Type: TypeInt, Unit: UnitMs, BootVal: "30s",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_standby_archive_delay", Type: TypeInt, Unit: UnitMs, BootVal: "30s",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	// log_recovery_conflict_waits (LOGGING_WHAT, PGC_SIGHUP): log a recovery
	// conflict wait longer than deadlock_timeout. Read by the conflict
	// resolution of M0149-0031a.
	r.MustRegister(NewVariable(Variable{
		Name: "log_recovery_conflict_waits", Type: TypeBool, BootVal: "off",
		Context: ContextSigHup,
		Scope:   ScopeSession,
	}))
	// log_temp_files (LOGGING_WHAT, PGC_SUSET, kB): log temporary files at
	// least this large when they are deleted; -1 disables. goopg does not log
	// them yet (deferral ledger M0149-0031).
	r.MustRegister(NewVariable(Variable{
		Name: "log_temp_files", Type: TypeInt, Unit: UnitKB, BootVal: "-1",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// temp_tablespaces (CLIENT_CONN_STATEMENT, PGC_USERSET, list): where
	// temporary tables and sort files go; "" = the database's default
	// tablespace. goopg does not place temp files by it yet (deferral ledger
	// M0149-0031).
	r.MustRegister(NewVariable(Variable{
		Name: "temp_tablespaces", Type: TypeString, BootVal: "",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// transaction_timeout (PG 17+). pg_dump's setup_connection disables it
	// (SET transaction_timeout = 0) alongside the other timeouts; goopg does
	// not enforce it, but SET must succeed. Mirrors guc_tables.c.
	r.MustRegister(NewVariable(Variable{
		Name: "transaction_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// synchronize_seqscans. pg_dump's setup_connection turns this off (SET
	// synchronize_seqscans TO off) so a dump's row ordering is stable. goopg
	// has no synchronized-scan optimization, so the value is a no-op, but the
	// SET must succeed. Boot default mirrors guc_tables.c (on).
	r.MustRegister(NewVariable(Variable{
		Name: "synchronize_seqscans", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// row_security. pg_dump's setup_connection sets this (off unless
	// --enable-row-security). goopg has no row-level security, so it is a
	// no-op, but the SET must succeed. Boot default mirrors guc_tables.c (on).
	r.MustRegister(NewVariable(Variable{
		Name: "row_security", Type: TypeBool, BootVal: "on",
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// xmloption. Every pg_dump archive opens with `SET xmloption = content;`
	// (dumpDatabase's standard preamble, unconditional — not gated on the
	// dump containing any xml columns), so a round-trip restore hits this
	// before touching any user object. goopg's xml codec always parses/
	// serializes as content fragments regardless of the setting (no
	// document-vs-content XML parsing distinction is implemented), so this
	// is a no-op registration, but SET/SHOW must succeed. Mirrors
	// guc_tables.c's "xmloption" entry (PGC_USERSET, enum content/document,
	// default content).
	r.MustRegister(NewVariable(Variable{
		Name: "xmloption", Type: TypeEnum, BootVal: "content",
		EnumOptions: []string{"content", "document"},
		Context:     ContextUserset,
		Scope:       ScopeSession | ScopeTransaction,
	}))

	// Logging GUCs. Stubs so `SET log_statement = 'all'` and
	// related psql / connection-pool wrappers don't trip.
	r.MustRegister(NewVariable(Variable{
		Name: "log_statement", Type: TypeEnum, BootVal: "none",
		EnumOptions: []string{"none", "ddl", "mod", "all"},
		Context:     ContextSuset,
		Scope:       ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_min_duration_statement", Type: TypeInt, Unit: UnitMs, BootVal: "-1",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSuset,
		Scope:   ScopeSession,
	}))
	// log_statement_stats (guc_tables.c, PGC_SUSET). check_log_stats also
	// refuses it together with log_parser_stats, log_planner_stats or
	// log_executor_stats, which goopg does not have. M0149-0080g.
	r.MustRegister(NewVariable(Variable{
		Name: "log_statement_stats", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeSession | ScopeTransaction,
	}))
	// log_min_messages / log_error_verbosity (guc_tables.c, PGC_SUSET):
	// registered with PG's option lists so a postgresql.conf or
	// postgresql.auto.conf naming them — a pg_basebackup of a PG cluster
	// carries its auto file — does not stop the server at startup
	// (ProcessConfigFileInternal treats an unknown name as fatal there, so
	// the failure itself is PG-faithful; the gap was the missing names).
	// goopg's server log does not filter or format by them yet.
	// The logging collector's parameters (guc_tables.c LOGGING_WHERE;
	// syslogger.c consumes them). M0095-0004h1.
	r.MustRegister(NewVariable(Variable{
		Name: "logging_collector", Type: TypeBool, BootVal: "off",
		Context: ContextPostmaster, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_destination", Type: TypeString, BootVal: "stderr",
		Context: ContextSigHup, Scope: ScopeSession,
		CheckFn: checkLogDestination,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_directory", Type: TypeString, BootVal: "log",
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_filename", Type: TypeString, BootVal: "postgresql-%Y-%m-%d_%H%M%S.log",
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_rotation_age", Type: TypeInt, Unit: UnitMin, BootVal: "1d",
		MinVal: 0, MaxVal: 2147483647 / 60,
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_rotation_size", Type: TypeInt, Unit: UnitKB, BootVal: "10MB",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_truncate_on_rotation", Type: TypeBool, BootVal: "off",
		Context: ContextSigHup, Scope: ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_min_messages", Type: TypeEnum, BootVal: "warning",
		EnumOptions: []string{"debug5", "debug4", "debug3", "debug2", "debug1", "info", "notice", "warning", "error", "log", "fatal", "panic"},
		EnumHidden:  map[string]string{"debug": "debug2"},
		Context:     ContextSuset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// log_parameter_max_length / log_parameter_max_length_on_error
	// (guc_tables.c, GUC_UNIT_BYTE, -1 = log in full): how much of each bind
	// parameter statement logging and error CONTEXT show. M0095-0004i4a.
	r.MustRegister(NewVariable(Variable{
		Name: "log_parameter_max_length", Type: TypeInt, Unit: UnitBytes, BootVal: "-1",
		MinVal: -1, MaxVal: 2147483647 / 2,
		Context: ContextSuset, Scope: ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_parameter_max_length_on_error", Type: TypeInt, Unit: UnitBytes, BootVal: "0",
		MinVal: -1, MaxVal: 2147483647 / 2,
		Context: ContextUserset, Scope: ScopeSession | ScopeTransaction,
	}))
	// log_min_error_statement (guc_tables.c, PGC_SUSET, default error):
	// a failed statement at or above this level is logged with its
	// STATEMENT line. M0095-0004h2.
	r.MustRegister(NewVariable(Variable{
		Name: "log_min_error_statement", Type: TypeEnum, BootVal: "error",
		EnumOptions: []string{"debug5", "debug4", "debug3", "debug2", "debug1", "info", "notice", "warning", "error", "log", "fatal", "panic"},
		EnumHidden:  map[string]string{"debug": "debug2"},
		Context:     ContextSuset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_error_verbosity", Type: TypeEnum, BootVal: "default",
		EnumOptions: []string{"terse", "default", "verbose"},
		Context:     ContextSuset,
		Scope:       ScopeSession | ScopeTransaction,
	}))
	// log_line_prefix: PGC_SIGHUP in upstream (guc_tables.c) — config-file
	// only, never client-SET-able, unlike log_statement/log_min_duration_statement
	// above. goopg's statement/duration log lines
	// (internal/server/statement_log.go) expand the %m/%p/%u/%d/%a/%x subset
	// of PG's escape set against it; BootVal mirrors upstream's own default.
	// log_connections / log_disconnections (PG 18 guc_tables.c, both
	// PGC_SU_BACKEND). log_connections became a list of connection-setup
	// aspects in PG 18; check_log_connections still accepts the pre-18
	// booleans, alone. goopg logs every connection regardless. M0149-0005.
	r.MustRegister(NewVariable(Variable{
		Name: "log_connections", Type: TypeString, BootVal: "",
		Context: ContextSuBackend,
		Scope:   ScopeServer | ScopeSession,
		CheckFn: checkLogConnections,
	}))
	// log_checkpoints (PGC_SIGHUP, default on since PG 15): the checkpointer's
	// "checkpoint starting:" and "checkpoint complete:" lines, applied at
	// start and on every reload. M0149-0015, M0149-0078i.
	r.MustRegister(NewVariable(Variable{
		Name: "log_checkpoints", Type: TypeBool, BootVal: "on",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// log_replication_commands (guc_tables.c, PGC_SUSET, off): a walsender
	// logs each replication command it receives. PostgreSQL::Test::Cluster
	// writes it on, and a postgresql.conf naming an unknown parameter does
	// not start. M0150-0098.
	r.MustRegister(NewVariable(Variable{
		Name: "log_replication_commands", Type: TypeBool, BootVal: "off",
		Context: ContextSuset,
		Scope:   ScopeServer | ScopeSession | ScopeTransaction,
	}))
	// restart_after_crash (guc_tables.c, PGC_SIGHUP, on): whether the
	// postmaster reinitializes after a backend crash. goopg has no separate
	// backend processes to lose, so it is accepted and shown but changes
	// nothing (ledger M0150-0098). M0150-0098.
	r.MustRegister(NewVariable(Variable{
		Name: "restart_after_crash", Type: TypeBool, BootVal: "on",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_disconnections", Type: TypeBool, BootVal: "off",
		Context: ContextSuBackend,
		Scope:   ScopeServer | ScopeSession,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "log_line_prefix", Type: TypeString, BootVal: "%m [%p] ",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// default_statistics_target is read by ANALYZE clients to
	// gauge sample sizes; pgAdmin / DBeaver inspect it on
	// connection. v0's ANALYZE doesn't honour it (full-table
	// scan), but registering avoids the "unrecognized parameter"
	// failure on those tools.
	r.MustRegister(NewVariable(Variable{
		Name: "default_statistics_target", Type: TypeInt, BootVal: "100",
		MinVal: 1, MaxVal: 10000,
		Context: ContextUserset,
		Scope:   ScopeSession | ScopeTransaction,
	}))

	// Streaming-replication GUCs (milestone 0005). Names, units,
	// ranges, and defaults mirror upstream's
	// postgres/src/backend/utils/misc/guc_tables.c entries.

	// data_directory_mode is reported by upstream as the permission
	// mask of the data directory; pg_basebackup issues `SHOW
	// data_directory_mode` early in its replication handshake to
	// preserve permissions on the cloned cluster. v0 always uses
	// 0700 (group read/write disallowed); see upstream guc_tables.c
	// "data_directory_mode" entry.
	// wal_segment_size reports the WAL segment size the primary
	// writes. pg_basebackup issues `SHOW wal_segment_size` to size
	// its WAL streaming buffers and align the backup stream with
	// segment boundaries; upstream's parser (sscanf "%d%s") expects
	// the value to carry a unit suffix ("16MB"), so we report it as
	// a pre-formatted string. goopg v0 always uses 16 MiB segments
	// (wal.DefaultSegmentSize); see upstream guc_tables.c
	// "wal_segment_size".
	r.MustRegister(NewVariable(Variable{
		Name: "wal_segment_size", Type: TypeString, BootVal: "16MB",
		Context: ContextInternal,
		Flags:   FlagDisallowInFile,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "data_directory_mode", Type: TypeInt, BootVal: "448",
		MinVal:  0,
		MaxVal:  511,
		Context: ContextInternal,
		Flags:   FlagDisallowInFile,
		Scope:   ScopeServer,
	}))

	// summarize_wal toggles the WAL-summarizer background worker (PG17+).
	// pg_basebackup issues `SHOW summarize_wal` during option negotiation
	// to decide whether incremental backups are available; goopg v0 has
	// no summarizer so the value is always off. Full implementation
	// tracked in M0095-0002.
	r.MustRegister(NewVariable(Variable{
		Name: "summarize_wal", Type: TypeBool, BootVal: "off",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// wal_summary_keep_time: how long a WAL summary file whose WAL is gone
	// is kept (guc_tables.c: minutes, 10 days, 0..INT_MAX/60, PGC_SIGHUP;
	// 0 disables removal). The summarizer applies it once per checkpoint
	// cycle (MaybeRemoveOldWalSummaries). M0122-0009 S5.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_summary_keep_time", Type: TypeInt, Unit: UnitMin, BootVal: "14400",
		MinVal: 0, MaxVal: math.MaxInt32 / 60,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// Primary-side: how many concurrent replication connections /
	// slots / how long the walsender waits for client status
	// updates before giving up. v0 honours these by configuration
	// but doesn't yet enforce hard limits — the slot store is
	// unbounded, walsender count is unbounded.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_level", Type: TypeEnum, BootVal: "replica",
		EnumOptions: []string{"minimal", "replica", "logical"},
		Context:     ContextPostmaster,
		Scope:       ScopeServer,
	}))
	// wal_log_hints and wal_skip_threshold (guc_tables.c): accepted. goopg
	// WAL-logs every relation change at every wal_level, so it never skips
	// WAL for a relation created in the same transaction (the minimal-level
	// optimisation wal_skip_threshold tunes). M0149-0006.
	// track_commit_timestamp (commit_ts.c): record each commit's time and
	// replication origin, for the apply worker's origin_differs conflict
	// detection. M0149-0061j.
	r.MustRegister(NewVariable(Variable{
		Name: "track_commit_timestamp", Type: TypeBool, BootVal: "off",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "wal_log_hints", Type: TypeBool, BootVal: "off",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "wal_skip_threshold", Type: TypeInt, Unit: UnitKB, BootVal: "2MB",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextUserset,
		Scope:   ScopeServer | ScopeSession | ScopeTransaction,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_wal_senders", Type: TypeInt, BootVal: "10",
		MinVal: 0, MaxVal: 262143,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_replication_slots", Type: TypeInt, BootVal: "10",
		MinVal: 0, MaxVal: 262143,
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// M0131-S3: accepted stub. goopg runs no logical-replication apply
	// workers, but a real PG conf may set this (the pgcluster test harness
	// does, internal/testutil/pgcluster/cluster.go appendConf), and an
	// unregistered name is a hard start failure — config.ApplyConfigEntries
	// (guc.go). Boot value / range from guc_tables.c:3353-3361 (4, 0,
	// MAX_BACKENDS), never a goopg-tuned value.
	r.MustRegister(NewVariable(Variable{
		Name: "max_logical_replication_workers", Type: TypeInt, BootVal: "4",
		MinVal: 0, MaxVal: 262143, // MAX_BACKENDS
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// max_active_replication_origins (PG 18, PGC_POSTMASTER, guc_tables.c:
	// 10, 0, MAX_BACKENDS): the replication origins a subscriber may track.
	// pg_createsubscriber reads it from the target server, and a
	// postgresql.conf setting it must not stop the start. M0095-0004b4.
	r.MustRegister(NewVariable(Variable{
		Name: "max_active_replication_origins", Type: TypeInt, BootVal: "10",
		MinVal: 0, MaxVal: 262143, // MAX_BACKENDS
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	// max_parallel_apply_workers_per_subscription (PGC_SIGHUP, default 2,
	// 0..MAX_PARALLEL_WORKER_LIMIT): parallel apply workers a streaming =
	// parallel subscription may use. M0149-0063c.
	r.MustRegister(NewVariable(Variable{
		Name: "max_parallel_apply_workers_per_subscription", Type: TypeInt, BootVal: "2",
		MinVal: 0, MaxVal: 1024,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "wal_sender_timeout", Type: TypeInt, Unit: UnitMs, BootVal: "60s",
		MinVal: 0, MaxVal: math.MaxInt32,
		Context: ContextUserset, // PGC_USERSET (guc_tables.c); the walsender has no timeout yet
		Scope:   ScopeServer,
	}))
	// wal_keep_size: the minimum past WAL kept in pg_wal for standbys
	// (xlog.c KeepLogSeg). PGC_SIGHUP, MB, 0 disables. M0149-0017.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_keep_size", Type: TypeInt, Unit: UnitMB, BootVal: "0",
		MinVal: 0, MaxVal: math.MaxInt32,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "max_slot_wal_keep_size", Type: TypeInt, Unit: UnitMB, BootVal: "-1",
		MinVal: -1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))

	// Standby-side: the consumer-side configuration. cmd/goopg
	// start reads these when `<DataDir>/standby.signal` is
	// present, dialing the named primary and acquiring the named
	// slot before the walreceiver Run loop begins.
	r.MustRegister(NewVariable(Variable{
		Name: "primary_conninfo", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "primary_slot_name", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// Archive recovery: restore_command is the shell command used to fetch
	// WAL segments from archival storage during archive recovery (triggered
	// by recovery.signal). %f expands to the segment filename, %p to the
	// destination path in pg_wal. PGC_SIGHUP as in PG 18 (guc_tables.c,
	// WAL_ARCHIVE_RECOVERY): a reload reaches recovery (M0122-0013). An empty
	// value with recovery.signal and no standby.signal is FATAL at start
	// (validateRecoveryParameters, cmd/goopg).
	r.MustRegister(NewVariable(Variable{
		Name: "restore_command", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// archive_cleanup_command: the shell command a standby runs at every
	// restartpoint, %r naming the oldest WAL file still needed (guc_tables.c,
	// PGC_SIGHUP, WAL_ARCHIVE_RECOVERY; xlog.c CreateRestartPoint). Read by
	// the checkpointer at each restartpoint (M0122-0013).
	r.MustRegister(NewVariable(Variable{
		Name: "archive_cleanup_command", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// recovery_end_command: the shell command run once at the end of archive
	// recovery — standby promotion or the end of recovery.signal recovery
	// (guc_tables.c PGC_SIGHUP; xlog.c CleanupAfterArchiveRecovery). Read at
	// promotion (M0122-0013).
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_end_command", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// recovery_min_apply_delay (guc_tables.c): a standby holds each replayed
	// commit until its commit time plus this delay. M0149-0013.
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_min_apply_delay", Type: TypeInt, Unit: UnitMs, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// The WAL archiver's settings (guc_tables.c, pgarch.c). M0149-0018a.
	r.MustRegister(NewVariable(Variable{
		Name: "archive_mode", Type: TypeEnum, BootVal: "off",
		EnumOptions: []string{"always", "on", "off"},
		Context:     ContextPostmaster,
		Scope:       ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "archive_command", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "archive_library", Type: TypeString, BootVal: "",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "archive_timeout", Type: TypeInt, Unit: UnitS, BootVal: "0",
		MinVal: 0, MaxVal: 1073741823,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// wal_retrieve_retry_interval (guc_tables.c): how long a standby waits
	// before retrying to fetch WAL from any source (archive, pg_wal,
	// stream) after a failure. M0149-0018a.
	r.MustRegister(NewVariable(Variable{
		Name: "wal_retrieve_retry_interval", Type: TypeInt, Unit: UnitMs, BootVal: "5000",
		MinVal: 1, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// hot_standby_feedback (guc_tables.c): a standby reports its xmin
	// upstream so the primary's VACUUM keeps the rows its queries need.
	// M0149-0077i.
	r.MustRegister(NewVariable(Variable{
		Name: "hot_standby_feedback", Type: TypeBool, BootVal: "off",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// sync_replication_slots (guc_tables.c): a standby runs the slot sync
	// worker, which keeps the primary's failover logical slots in step
	// locally. M0149-0038.
	r.MustRegister(NewVariable(Variable{
		Name: "sync_replication_slots", Type: TypeBool, BootVal: "off",
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	// idle_replication_slot_timeout (PG 18, guc_tables.c): seconds a slot
	// may stay idle before a checkpoint invalidates it; 0 = off. M0149-0037.
	r.MustRegister(NewVariable(Variable{
		Name: "idle_replication_slot_timeout", Type: TypeInt, Unit: UnitS, BootVal: "0",
		MinVal: 0, MaxVal: 2147483647,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "wal_receiver_status_interval", Type: TypeInt, Unit: UnitS, BootVal: "10",
		MinVal: 0, MaxVal: 2147483,
		Context: ContextSigHup,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_timeline", Type: TypeString, BootVal: "latest",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTargetTimeline,
	}))
	// The recovery-target family (guc_tables.c WAL_RECOVERY_TARGET): the
	// 'immediate', LSN, xid, name and time targets, whether the stop includes
	// the target record, and what happens once it is reached (M0149-0023a).
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTarget,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_name", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTargetName,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_time", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTargetTime,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_lsn", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTargetLSN,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_xid", Type: TypeString, BootVal: "",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
		CheckFn: checkRecoveryTargetXid,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_inclusive", Type: TypeBool, BootVal: "on",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "recovery_target_action", Type: TypeEnum, BootVal: "pause",
		EnumOptions: []string{"pause", "promote", "shutdown"},
		Context:     ContextPostmaster,
		Scope:       ScopeServer,
	}))
	r.MustRegister(NewVariable(Variable{
		Name: "hot_standby", Type: TypeBool, BootVal: "on",
		Context: ContextPostmaster,
		Scope:   ScopeServer,
	}))

	return r
}

// checkFileMode validates a file-permission GUC value the way upstream's
// parse_int does for log_file_mode (guc_tables.c:2546-2556): strtol with
// base 0, so a leading "0" means octal and "0x" means hex, then the
// declared 0000-0777 range. Kept as a CheckFn on a TypeString variable
// because goopg preserves the literal spelling for SHOW rather than
// re-rendering it through show_log_file_mode.
func checkFileMode(value string) error {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 0, 64)
	if err != nil {
		return fmt.Errorf("invalid file mode value %q", value)
	}
	if n < 0 || n > 0o777 {
		return fmt.Errorf("value %s out of range [0000, 0777]", value)
	}
	return nil
}

// registerSSLGUCs registers the CONN_AUTH_SSL family (plus ssl_library and
// ssl_renegotiation_limit) as guc_tables.c defines it for a build WITHOUT
// USE_SSL — the configuration of the PG 18.3 oracle under ./postgres, and of
// goopg, which answers every SSLRequest with 'N'. Boot values are the
// #ifndef USE_SSL arms: ssl_ciphers and ssl_groups are "none", ssl_library
// is empty. Design: docs/design/0100-0149/0122-0008-ssl-guc-family-nossl-build.md.
func registerSSLGUCs(r *Registry) {
	sighup := func(name string, typ Type, boot string) Variable {
		return Variable{Name: name, Type: typ, BootVal: boot, Context: ContextSigHup, Scope: ScopeServer}
	}
	ssl := sighup("ssl", TypeBool, "off")
	ssl.CheckFn = checkSSL
	r.MustRegister(NewVariable(ssl))
	for _, s := range []struct{ name, boot string }{
		{"ssl_ca_file", ""},
		{"ssl_cert_file", "server.crt"},
		{"ssl_ciphers", "none"},
		{"ssl_crl_dir", ""},
		{"ssl_crl_file", ""},
		{"ssl_dh_params_file", ""},
		{"ssl_groups", "none"},
		{"ssl_key_file", "server.key"},
		{"ssl_passphrase_command", ""},
		{"ssl_tls13_ciphers", ""},
	} {
		r.MustRegister(NewVariable(sighup(s.name, TypeString, s.boot)))
	}
	r.MustRegister(NewVariable(sighup("ssl_passphrase_command_supports_reload", TypeBool, "off")))
	r.MustRegister(NewVariable(sighup("ssl_prefer_server_ciphers", TypeBool, "on")))
	// ssl_protocol_versions_info; the minimum omits its PG_TLS_ANY ("") row.
	minProto := sighup("ssl_min_protocol_version", TypeEnum, "TLSv1.2")
	minProto.EnumOptions = []string{"TLSv1", "TLSv1.1", "TLSv1.2", "TLSv1.3"}
	r.MustRegister(NewVariable(minProto))
	maxProto := sighup("ssl_max_protocol_version", TypeEnum, "")
	maxProto.EnumOptions = []string{"", "TLSv1", "TLSv1.1", "TLSv1.2", "TLSv1.3"}
	r.MustRegister(NewVariable(maxProto))
	r.MustRegister(NewVariable(Variable{
		Name: "ssl_library", Type: TypeString, BootVal: "",
		Context: ContextInternal, Flags: FlagDisallowInFile | FlagNotInSample,
		Scope: ScopeServer,
	}))
	// A compatibility stub: renegotiation was removed, and the only
	// accepted value is 0. MinVal = MaxVal = 0 reads as "unbounded" to the
	// int canonicaliser, so the 0..0 range lives in a CheckFn.
	r.MustRegister(NewVariable(Variable{
		Name: "ssl_renegotiation_limit", Type: TypeInt, BootVal: "0",
		Context: ContextUserset,
		Flags:   FlagNoShowAll | FlagNotInSample | FlagDisallowInFile,
		Scope:   ScopeSession | ScopeTransaction,
		CheckFn: func(value string) error {
			if value != "0" {
				return &ValidationError{Msg: fmt.Sprintf(
					"%s is outside the valid range for parameter \"ssl_renegotiation_limit\" (0 .. 0)", value)}
			}
			return nil
		},
	}))
}

// checkSSL is commands/variable.c check_ssl for a build without USE_SSL.
func checkSSL(value string) error {
	if value == "on" {
		return &ValidationError{Msg: "SSL is not supported by this build"}
	}
	return nil
}

// checkLogConnections is check_log_connections (tcop/backend_startup.c): a
// comma list of receipt, authentication, authorization, setup_durations and
// all, or one of the pre-18 boolean spellings on its own.
// checkLogDestination is elog.c check_log_destination: a comma-separated
// list of stderr, csvlog, jsonlog and syslog (eventlog is Windows-only).
// Case does not matter.
func checkLogDestination(v string) error {
	bad := func(detail string) error {
		return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter %q: %q", "log_destination", v), Detail: detail}
	}
	items, ok := SplitIdentifierList(v)
	if !ok {
		return bad("List syntax is invalid.")
	}
	for _, it := range items {
		switch strings.ToLower(it) {
		case "stderr", "csvlog", "jsonlog", "syslog":
		default:
			return bad(fmt.Sprintf("Unrecognized key word: \"%s\".", it))
		}
	}
	return nil
}

func checkLogConnections(v string) error {
	var items []string
	for _, it := range strings.Split(v, ",") {
		it = strings.TrimSpace(it)
		if it == "" {
			if strings.TrimSpace(v) == "" {
				return nil
			}
			return fmt.Errorf("invalid value for parameter \"log_connections\": \"%s\"", v)
		}
		items = append(items, strings.ToLower(strings.Trim(it, `"`)))
	}
	for _, b := range []string{"off", "false", "no", "0", "on", "true", "yes", "1"} {
		if items[0] == b {
			if len(items) > 1 {
				return fmt.Errorf("invalid value for parameter \"log_connections\": \"%s\"", v)
			}
			return nil
		}
	}
	for _, it := range items {
		switch it {
		case "receipt", "authentication", "authorization", "setup_durations", "all":
		default:
			return fmt.Errorf("invalid value for parameter \"log_connections\": \"%s\"", v)
		}
	}
	return nil
}

// plpgsqlExtraChecksCheck is pl_handler.c plpgsql_extra_checks_check_hook:
// "none" or "all" alone, else a list of shadowed_variables, too_many_rows and
// strict_multi_assignment (case-insensitive, comma-separated).
func plpgsqlExtraChecksCheck(name, value string) error {
	items := strings.Split(value, ",")
	for i := range items {
		items[i] = strings.TrimSpace(items[i])
	}
	if len(items) == 1 && (strings.EqualFold(items[0], "none") || strings.EqualFold(items[0], "all")) {
		return nil
	}
	for _, it := range items {
		switch strings.ToLower(it) {
		case "shadowed_variables", "too_many_rows", "strict_multi_assignment":
		case "none", "all":
			return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter %q: %q", name, value),
				Detail: fmt.Sprintf("Key word \"%s\" cannot be combined with other key words.", it)}
		default:
			return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter %q: %q", name, value),
				Detail: fmt.Sprintf("Unrecognized key word: \"%s\".", it)}
		}
	}
	return nil
}

// restrictNonsystemRelationKindCheck is
// check_restrict_nonsystem_relation_kind (postgres.c).
func restrictNonsystemRelationKindCheck(value string) error {
	for _, it := range splitRelationKinds(value) {
		switch strings.ToLower(it) {
		case "view", "foreign-table":
		default:
			return &ValidationError{Msg: fmt.Sprintf("invalid value for parameter \"restrict_nonsystem_relation_kind\": \"%s\"", value),
				Detail: fmt.Sprintf("Unrecognized key word: \"%s\".", it)}
		}
	}
	return nil
}

// RestrictsRelationKind says whether the value of
// restrict_nonsystem_relation_kind lists kind.
func RestrictsRelationKind(value, kind string) bool {
	for _, it := range splitRelationKinds(value) {
		if strings.EqualFold(it, kind) {
			return true
		}
	}
	return false
}

func splitRelationKinds(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	items := strings.Split(value, ",")
	for i := range items {
		items[i] = strings.Trim(strings.TrimSpace(items[i]), "\"")
	}
	return items
}
