// Package main is the goopg command-line entrypoint. It plays the combined
// role that PostgreSQL splits across initdb, postmaster, and pg_ctl: data
// directory initialization, server lifecycle, and the operator-facing
// commands that PostgreSQL drives via signals.
//
// See .ralph/specs/GOAL_AND_REQUIREMENTS.md §3.3 and §7.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/common/fileperm"
	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/catalog"
	_ "github.com/goopg/goopg/internal/contrib/postgresfdw" // its functions
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/utils/misc"
	"github.com/goopg/goopg/internal/access/transam/control"
	"github.com/goopg/goopg/internal/initdb"
	"github.com/goopg/goopg/internal/access/transam/multixact"
	"github.com/goopg/goopg/internal/postmaster"
	"github.com/goopg/goopg/internal/postmaster/autovacuum"
	"github.com/goopg/goopg/internal/postmaster/syslogger"
	"github.com/goopg/goopg/internal/postmaster/walsummarizer"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/access/transam/xlog"
)

const usage = `goopg — a Go reimplementation of PostgreSQL.

Usage:
  goopg <command> [arguments]

Commands:
  init       Initialize a data directory.
  start      Run the server in the foreground.
  stop       Request a graceful shutdown of a running server.
  restart    Stop the server and start it again.
  reload     Reload configuration without restarting.
  checkpoint Trigger a synchronous IMMEDIATE-speed checkpoint.
  promote    Promote a running standby to primary.
  status     Report whether a server is running and its high-level state.
  check-partitions
             Find, and with --move and --convert repair, what older versions
             did wrong in partitioned tables. The server must be stopped.
  version    Print the goopg version and exit.

Use "goopg <command> -h" for command-specific flags.
`

type subcommand struct {
	name string
	run  func(args []string, stdout, stderr io.Writer) int
}

var subcommands = []subcommand{
	{"init", runInit},
	{"start", runStart},
	{"stop", runStop},
	{"restart", runRestart},
	{"reload", runReload},
	{"checkpoint", runCheckpoint},
	{"promote", runPromote},
	{"check-partitions", runCheckPartitions},
	{"status", runStatus},
	{"version", runVersion},
}

func main() {
	// Invoked as `postgres` (pg_ctl execs the postgres beside it): answer as
	// PostgreSQL's postmaster. M0095-0004b1.
	if invokedAsPostgres(os.Args[0]) {
		os.Exit(runAsPostgres(os.Args[1:], os.Stdout, os.Stderr))
	}
	// Invoked as `initdb` (pg_ctl initdb runs the initdb beside it).
	// M0095-0004f1.
	if invokedAsInitdb(os.Args[0]) {
		os.Exit(runAsInitdb(os.Args[1:], os.Stdout, os.Stderr))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	for _, c := range subcommands {
		if c.name == args[0] {
			return c.run(args[1:], stdout, stderr)
		}
	}
	fmt.Fprintf(stderr, "goopg: unknown command %q\n\n", args[0])
	fmt.Fprint(stderr, usage)
	return 2
}

// notImplemented is the temporary handler for subcommands whose
// implementation is still pending. Each subcommand defines its own flag
// set up front so that "-h" already gives operators a stable surface to
// script against, and so that future loops only need to fill in the body.
func notImplemented(name string, fs *flag.FlagSet, args []string, stderr io.Writer) int {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fmt.Fprintf(stderr, "goopg %s: not yet implemented\n", name)
	return 1
}

// gucFlag collects repeated -c/--set NAME=VALUE options for `goopg init`,
// mirroring upstream initdb's -c/--set (initdb.c case 'c'). A value lacking
// an '=' is recorded as an error and surfaced after parsing, matching
// initdb's "-c %s requires a value".
type gucFlag struct {
	settings []initdb.GUCSetting
	err      string
}

func (g *gucFlag) String() string { return "" }

func (g *gucFlag) Set(v string) error {
	name, value, ok := strings.Cut(v, "=")
	if !ok {
		// Defer reporting so the error message matches initdb's wording
		// and we don't abort flag parsing mid-stream.
		g.err = fmt.Sprintf("-c %s requires a value", v)
		return nil
	}
	g.settings = append(g.settings, initdb.GUCSetting{Name: name, Value: value})
	return nil
}

func runInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory to initialize (required)")
	// Bootstrap superuser name (upstream initdb -U/--username). Both the
	// short and long forms bind to the same variable; empty means the
	// initdb default ("postgres").
	username := fs.String("U", "", "name of the bootstrap superuser (default \"postgres\")")
	fs.StringVar(username, "username", "", "name of the bootstrap superuser (default \"postgres\")")
	// External WAL directory (upstream initdb -X/--waldir). Both forms
	// bind to the same variable; empty means pg_wal lives under -D.
	walDir := fs.String("X", "", "location for the write-ahead log directory (absolute path)")
	fs.StringVar(walDir, "waldir", "", "location for the write-ahead log directory (absolute path)")
	// Fsync control (upstream initdb -N/--no-sync and -S/--sync-only).
	// Both forms of each option bind to the same variable.
	noSync := fs.Bool("N", false, "do not wait for changes to be written safely to disk")
	fs.BoolVar(noSync, "no-sync", false, "do not wait for changes to be written safely to disk")
	syncOnly := fs.Bool("S", false, "only sync an existing data directory to disk, then exit")
	fs.BoolVar(syncOnly, "sync-only", false, "only sync an existing data directory to disk, then exit")
	// Sync method + data-file exclusion (upstream initdb --sync-method and
	// --no-sync-data-files). --sync-method accepts "fsync" (default) or
	// "syncfs"; --no-sync-data-files skips the base/ subtree. Both are
	// long-form only, matching upstream (no short forms).
	syncMethod := fs.String("sync-method", "", "set method for syncing files to disk (fsync or syncfs)")
	noSyncDataFiles := fs.Bool("no-sync-data-files", false, "do not sync files within database directories")
	// Default text search configuration (upstream initdb -T/--text-search-config).
	// Both forms bind to the same variable; empty leaves the template default.
	tsConfig := fs.String("T", "", "default text search configuration")
	fs.StringVar(tsConfig, "text-search-config", "", "default text search configuration")
	// Default database encoding (upstream initdb -E/--encoding). Both forms
	// bind to the same variable; empty means the default (UTF8).
	encoding := fs.String("E", "", "set default encoding for new databases")
	fs.StringVar(encoding, "encoding", "", "set default encoding for new databases")
	// Group access (upstream initdb -g/--allow-group-access). Both forms
	// bind to the same variable; relaxes the cluster to mode 0750/0640.
	allowGroupAccess := fs.Bool("g", false, "allow group read/execute on the data directory")
	fs.BoolVar(allowGroupAccess, "allow-group-access", false, "allow group read/execute on the data directory")
	// Data-page checksums (upstream initdb -k/--data-checksums and its
	// negation --no-data-checksums). -k/--data-checksums stamps a pd_checksum
	// into every data page and sets pg_control's data_checksum_version=1.
	// Matching upstream PG 18 (commit 04bec894 made initdb default to data
	// checksums ON), goopg now defaults ON: both validation gates passed —
	// gate (a) crash-recovery/FPI replay and gate (b) cross-impl standby read
	// (a checksummed goopg primary streaming to a real PG standby that verifies
	// pd_checksum byte-for-byte) — see M0102-0010 / docs/design/0102-0019.
	// --no-data-checksums disables and overrides -k.
	dataChecksums := fs.Bool("k", true, "use data page checksums")
	fs.BoolVar(dataChecksums, "data-checksums", true, "use data page checksums")
	noDataChecksums := fs.Bool("no-data-checksums", false, "do not use data page checksums")
	// --wal-segsize (initdb): the WAL segment size in megabytes.
	walSegSize := fs.Int("wal-segsize", 0, "size of WAL segments, in megabytes")
	// Authentication methods written into pg_hba.conf (upstream initdb
	// -A/--auth, --auth-host, --auth-local) and the superuser password file
	// (--pwfile). -A/--auth sets both host and local; the per-side flags
	// override one side. Empty defaults to "trust".
	authMethod := fs.String("A", "", "default authentication method for local and host connections")
	fs.StringVar(authMethod, "auth", "", "default authentication method for local and host connections")
	authHost := fs.String("auth-host", "", "authentication method for local TCP/IP connections")
	authLocal := fs.String("auth-local", "", "authentication method for local-socket connections")
	pwFile := fs.String("pwfile", "", "read password for the new superuser from file")
	// Locale provider + locale settings (upstream initdb --locale-provider,
	// --locale, --lc-*, --builtin-locale, --icu-locale, --icu-rules). All are
	// long-form only, matching upstream (no short forms). goopg runs with a
	// fixed C/UTF8 locale, so these affect the on-disk pg_database catalog
	// (datlocprovider/datcollate/datctype/datlocale) and the seeded lc_* GUCs.
	localeProvider := fs.String("locale-provider", "", "set default locale provider for new databases (libc or builtin)")
	locale := fs.String("locale", "", "set default locale for new databases")
	lcCollate := fs.String("lc-collate", "", "set default locale for string sorting")
	lcCtype := fs.String("lc-ctype", "", "set default locale for character classification")
	lcMessages := fs.String("lc-messages", "", "set default locale for message display")
	lcMonetary := fs.String("lc-monetary", "", "set default locale for monetary formatting")
	lcNumeric := fs.String("lc-numeric", "", "set default locale for number formatting")
	lcTime := fs.String("lc-time", "", "set default locale for time formatting")
	builtinLocale := fs.String("builtin-locale", "", "set builtin provider locale for new databases")
	icuLocale := fs.String("icu-locale", "", "set ICU locale ID for new databases")
	icuRules := fs.String("icu-rules", "", "set additional ICU collation rules for new databases")
	// GUC overrides seeded into postgresql.conf (upstream initdb -c/--set).
	// Repeatable; each value is NAME=VALUE.
	var extraGUC gucFlag
	fs.Var(&extraGUC, "c", "set NAME=VALUE in generated postgresql.conf (may be repeated)")
	fs.Var(&extraGUC, "set", "set NAME=VALUE in generated postgresql.conf (may be repeated)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg init: -D <data-directory> is required")
		return 2
	}
	if extraGUC.err != "" {
		fmt.Fprintf(stderr, "goopg init: %s\n", extraGUC.err)
		return 2
	}
	// -A/--auth sets both host and local; the per-side flags override one
	// side (matching upstream initdb's option handling).
	resolvedAuthHost, resolvedAuthLocal := *authMethod, *authMethod
	if *authHost != "" {
		resolvedAuthHost = *authHost
	}
	if *authLocal != "" {
		resolvedAuthLocal = *authLocal
	}
	// -k/--data-checksums enables; --no-data-checksums overrides it back off
	// (and is the current goopg default).
	useDataChecksums := *dataChecksums && !*noDataChecksums
	if err := initdb.Init(initdb.Options{DataDir: *dataDir, WALSegSizeMB: *walSegSize, SuperuserName: *username, WALDir: *walDir, NoSync: *noSync, SyncOnly: *syncOnly, SyncMethod: *syncMethod, NoSyncDataFiles: *noSyncDataFiles, TextSearchConfig: *tsConfig, Encoding: *encoding, AllowGroupAccess: *allowGroupAccess, DataChecksums: useDataChecksums, AuthMethodHost: resolvedAuthHost, AuthMethodLocal: resolvedAuthLocal, PwFile: *pwFile, ExtraGUC: extraGUC.settings, LocaleProvider: *localeProvider, Locale: *locale, LCCollate: *lcCollate, LCCtype: *lcCtype, LCMessages: *lcMessages, LCMonetary: *lcMonetary, LCNumeric: *lcNumeric, LCTime: *lcTime, BuiltinLocale: *builtinLocale, ICULocale: *icuLocale, ICURules: *icuRules}); err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}
	if *syncOnly {
		fmt.Fprintf(stdout, "goopg init: synced data directory at %s\n", *dataDir)
	} else {
		fmt.Fprintf(stdout, "goopg init: created data directory at %s\n", *dataDir)
	}
	return 0
}

func runStart(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory (created via 'goopg init'; when empty, the server runs without storage handles and only the protocol-only paths are reachable)")
	confPath := fs.String("config", "", "path to postgresql.conf (default: built-in defaults)")
	addr := fs.String("listen", "127.0.0.1:5432", "TCP listen address (host:port)")
	hbaPath := fs.String("hba", "", "path to pg_hba.conf (default: built-in loopback-trust policy)")
	// postgres -c NAME=VALUE / --cluster-name=NAME: command-line settings,
	// applied over postgresql.conf and postgresql.auto.conf (PGC_S_ARGV
	// outranks PGC_S_FILE). Cluster.pm starts every node with
	// --cluster-name=<node> (M0149-0014).
	var argGUC gucFlag
	fs.Var(&argGUC, "c", "set run-time parameter NAME=VALUE (may be repeated)")
	fs.Func("cluster-name", "set cluster_name", func(v string) error {
		argGUC.settings = append(argGUC.settings, initdb.GUCSetting{Name: "cluster_name", Value: v})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if argGUC.err != "" {
		fmt.Fprintf(stderr, "goopg start: %s\n", argGUC.err)
		return 2
	}

	// serverLogLevel follows log_min_messages (applyLogMinMessages): a
	// debugN setting enables the server's debug messages.
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: serverLogLevel}))

	// M0054-0004: optional mutex / block profile activation. The
	// goroutine, heap, and CPU profiles work without runtime
	// configuration, but `/debug/pprof/mutex` and `/debug/pprof/block`
	// return empty samples unless `runtime.SetMutexProfileFraction(N)`
	// and `runtime.SetBlockProfileRate(N)` have been called. These
	// profiles add a small per-event overhead (~1-2% under contention)
	// so they stay off by default; operators opt in via env vars when
	// running the M0054-0004 bottleneck survey:
	//
	//   GOOPG_MUTEX_PROFILE_RATE=1   — sample every contention event
	//   GOOPG_BLOCK_PROFILE_RATE=1   — sample every blocking event
	//
	// Higher integer values reduce sample rate (1 in N events). The
	// pprof endpoint itself is always on so cpu / heap / goroutine
	// captures need no configuration.
	if v := os.Getenv("GOOPG_MUTEX_PROFILE_RATE"); v != "" {
		if r, err := strconv.Atoi(v); err == nil && r > 0 {
			runtime.SetMutexProfileFraction(r)
			logger.Info("mutex profiling enabled", "rate", r)
		}
	}
	if v := os.Getenv("GOOPG_BLOCK_PROFILE_RATE"); v != "" {
		if r, err := strconv.Atoi(v); err == nil && r > 0 {
			runtime.SetBlockProfileRate(r)
			logger.Info("block profiling enabled", "rate", r)
		}
	}

	// M0098-0007: GC tuning knobs for OLTP workloads.
	//
	// GOGC: default 200 (vs Go runtime default of 100) unless overridden
	// by the GOGC environment variable. Higher GOGC means GC runs half as
	// often, trading heap headroom for fewer STW pauses. Under pgbench at
	// -c 100, GC was ~20% of CPU (M0092 profile); GOGC=200 targets < 10%.
	//
	// GOMEMLIMIT: if set in the environment, pass through to the runtime.
	// Prevents the Go runtime from aggressively scavenging pages the OS
	// kernel would cache anyway. Operators should set to ~90% of RAM:
	//   GOMEMLIMIT=7372800000  # 6.9 GiB for an 8 GiB machine
	//
	// Both respect the standard Go environment variables (GOGC, GOMEMLIMIT)
	// set externally — this code only applies the default when the env
	// var is absent.
	if os.Getenv("GOGC") == "" {
		old := debug.SetGCPercent(200)
		logger.Info("GC tuning applied", "GOGC", 200, "previous", old)
	}
	if v := os.Getenv("GOMEMLIMIT"); v != "" {
		// Go runtime already reads GOMEMLIMIT at startup, but log it
		// so operators know it was applied. A negative argument reads the
		// currently-set limit without changing it (the previous double-swap
		// logged the temporary max-int sentinel, not the real limit).
		cur := debug.SetMemoryLimit(-1)
		logger.Info("GOMEMLIMIT applied", "bytes", cur)
	}

	// Start pprof HTTP endpoint on 127.0.0.1:6060 (default) for CPU/heap profiling.
	// Override the bind address with GOOPG_PPROF_ADDR (e.g. "127.0.0.1:6160")
	// when running side-by-side with another goopg instance.
	// Available endpoints:
	//   /debug/pprof/profile?seconds=30  — CPU profile (download with go tool pprof)
	//   /debug/pprof/heap               — heap profile
	//   /debug/pprof/goroutine          — goroutine dump
	//   /debug/pprof/mutex              — mutex contention (needs GOOPG_MUTEX_PROFILE_RATE>0)
	//   /debug/pprof/block              — blocking events  (needs GOOPG_BLOCK_PROFILE_RATE>0)
	go func() {
		pprofAddr := "127.0.0.1:6060"
		if v := os.Getenv("GOOPG_PPROF_ADDR"); v != "" {
			pprofAddr = v
		}
		ln, err := net.Listen("tcp", pprofAddr)
		if err != nil {
			logger.Debug("pprof listener not available", "addr", pprofAddr, "err", err)
			return
		}
		logger.Info("pprof endpoint", "addr", pprofAddr)
		if err := http.Serve(ln, nil); err != nil {
			logger.Debug("pprof server stopped", "err", err)
		}
	}()

	// Auto-discover postgresql.conf inside the data directory when the
	// operator didn't pass an explicit -config. Mirrors upstream
	// pg_ctl, which always reads `<datadir>/postgresql.conf`. Without
	// this default, a postgresql.conf entry the operator wrote (e.g.
	// `primary_conninfo` for a standby) is silently ignored — which
	// is the worst kind of "it just doesn't work."
	if *confPath == "" && *dataDir != "" {
		candidate := filepath.Join(*dataDir, "postgresql.conf")
		if _, err := os.Stat(candidate); err == nil {
			*confPath = candidate
		}
	}

	// SIGINT and SIGTERM both translate into the same internal shutdown
	// path (see docs/design/0001-architecture-overview.md §3). Other
	// operator-driven shutdowns will arrive over the control socket via
	// `goopg stop` once milestone 7 builds it.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// PostmasterMain: pqsignal(SIGPIPE, SIG_IGN). A server started by
	// pg_ctl without -l inherits pg_ctl's stdout and stderr. If the reader
	// goes away, a later log write must fail with EPIPE. Without this, Go
	// kills the process on a broken-pipe write to fd 1 or 2, and
	// postmaster.pid is left behind. M0095-0004f2.
	signal.Ignore(syscall.SIGPIPE)
	// SIGHUP is caught from here on, as the postmaster's handler is
	// installed before the startup process runs: until the server's own
	// reload handler is live, a SIGHUP (pg_ctl reload finds the pid in the
	// lock file taken below) only flags a reload that the startup phase
	// processes at its next check — never Go's default terminate-on-SIGHUP.
	startupHup := newStartupReload(logger)
	defer startupHup.stop()
	// SIGQUIT is the immediate shutdown (pg_ctl stop -m immediate), caught
	// for the whole of goopg start.
	quit := newImmediateShutdown(logger, cancel)
	defer quit.stop()
	fatalShutdown = cancel

	cfg := postmaster.Config{
		Address: *addr,
		Logger:  logger,
		// The ERROR/STATEMENT server-log lines go to stderr, which the
		// logging collector redirects to its file (M0095-0004h2).
		ServerLog: stderr,
		// GOOPG_LOG_STATEMENT enables per-statement query logging
		// (none|ddl|mod|all), mirroring PostgreSQL's log_statement. Off by
		// default; used by the WordPress-on-goopg verification flow to
		// capture the SQL clients issue (see wp/verification/FLOW.md and
		// docs/design/root-0023-statement-query-logging.md). The server
		// parses and validates the value in server.New.
		LogStatement: os.Getenv("GOOPG_LOG_STATEMENT"),
	}

	// Build the GUC registry up front so server-context settings
	// (shared_buffers, etc.) are available before Open allocates the
	// buffer pool. Without a config file this is just the seeded
	// defaults; with one we apply the file's entries on top.
	registry := misc.BuildDefaultRegistry()

	// take2 P2-02c: none of the six planner-method GUCs bridges to a process
	// global; each of them used to let the most-recent SET win process-wide,
	// steering every other session's plans. (goopg.enable_nestloop_index, the
	// last of them, was retired with the legacy NLI post-pass at M0147-0051.)
	// `enable_memoize` NO LONGER bridges to a process global (take2 P2-02c).
	// It did, and that made `SET enable_memoize = off` in one session disable
	// Memoize for every other session on the server — the most-recent SET won
	// process-wide. It is now a per-statement planner input carried on
	// PlannerSettings, so a SET affects only the session that issued it.
	// (The process global it bridged to — optimizer.SetMemoizeEnabled and the
	// GOOPG_MEMOIZE env kill-switch — was retired at M0147-0044.)
	// take2 P2-02c: enable_presorted_aggregate, enable_hashagg, geqo and
	// geqo_threshold NO LONGER bridge to process globals. Each did, and each
	// therefore let one session's SET steer every other session's plans. All
	// four are per-statement planner inputs on PlannerSettings now. The
	// optimizer's Set*/Geqo* entry points survive as test hooks and as the
	// env-default seeds DefaultPlannerSettings reads.
	if *confPath != "" {
		entries, err := misc.ParseConfigFile(*confPath)
		if err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
		if err := registry.ApplyConfigEntries(entries); err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
		cfg.Registry = registry
		cfg.ConfigPath = *confPath
		logger.Info("loaded postgresql.conf", "path", *confPath, "entries", len(entries))
	}
	// postgresql.auto.conf (ALTER SYSTEM) is read after postgresql.conf so its
	// entries win, as ProcessConfigFileInternal does. A missing file is fine.
	if *dataDir != "" {
		autoEntries, err := misc.AutoConfEntries(*dataDir)
		if err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
		if len(autoEntries) > 0 {
			if err := registry.ApplyConfigEntries(autoEntries); err != nil {
				fmt.Fprintf(stderr, "goopg start: %v\n", err)
				return 1
			}
			cfg.Registry = registry
			logger.Info("loaded "+misc.AutoConfFileName, "entries", len(autoEntries))
		}
	}
	for _, g := range argGUC.settings {
		if err := registry.Set(g.Name, g.Value, misc.SourceCommandLine); err != nil {
			fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
			return 1
		}
		cfg.Registry = registry
	}
	// process_shared_preload_libraries
	if v, ok := registry.Get("shared_preload_libraries"); ok && v.Value != "" {
		names, ok := extension.PreloadList(v.Value, false)
		if !ok {
			logger.Error("invalid list syntax in parameter \"shared_preload_libraries\"")
		}
		var modules []string
		for _, n := range names {
			m, err := extension.Resolve(n, false)
			if err != nil {
				fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
				return 1
			}
			modules = append(modules, m.Name)
		}
		for _, w := range registry.SetSharedModules(modules) {
			logger.Warn(w.Msg, "detail", w.Detail)
		}
	}
	// --listen host:port is goopg's -h/-p: the port GUC (PGC_POSTMASTER) is
	// the port the server listens on, set from the command line as
	// postmaster's -p does (PGC_S_ARGV), so SHOW port and libpq's
	// target_session_attrs probes see it. M0149-0077c.
	if _, p, err := net.SplitHostPort(*addr); err == nil && p != "" && p != "0" {
		if err := registry.Set("port", p, misc.SourceCommandLine); err != nil {
			fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
			return 1
		}
		cfg.Registry = registry
	}
	// Client sockets: listen_addresses = '' turns TCP off, and every
	// unix_socket_directories entry gets a .s.PGSQL.<port> socket, as
	// PostmasterMain's StreamServerPort calls do. M0095-0004b2.
	if *dataDir != "" {
		cfg.UnixSocketDirs = postmaster.SplitSocketDirectories(stringGUC(registry, "unix_socket_directories", "/tmp"))
		perm, err := postmaster.ParseUnixSocketPermissions(stringGUC(registry, "unix_socket_permissions", "0777"))
		if err != nil {
			fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
			return 1
		}
		cfg.UnixSocketPermissions = perm
		cfg.UnixSocketGroup = stringGUC(registry, "unix_socket_group", "")
		// stringGUC folds an empty value into the fallback; an explicitly
		// empty listen_addresses is exactly the case that matters here.
		if v, ok := registry.Get("listen_addresses"); ok {
			cfg.NoTCP = strings.Trim(strings.TrimSpace(v.Display()), "'") == ""
		}
	}
	// CreateDataDirLockFile (PostmasterMain): postmaster.pid is created
	// before the data directory is touched — before crash or archive
	// recovery — so a second server on a directory a live one owns stops
	// here. A directory that does not exist is left to initdb.Open's error.
	if *dataDir != "" {
		if st, err := os.Stat(*dataDir); err == nil && st.IsDir() {
			// checkDataDir (miscinit.c): a group-readable (0750) data
			// directory widens the create modes to 0750/0640
			// (SetDataDirectoryCreatePerm), installs pg_mode_mask as the
			// umask, and data_directory_mode reports pg_dir_create_mode.
			// M0095-0004f2.
			fileperm.SetDataDirectoryCreatePerm(st.Mode())
			syscall.Umask(int(fileperm.ModeMask()))
			if registry != nil {
				_ = registry.Set("data_directory_mode", strconv.Itoa(int(fileperm.Dir())), misc.SourceDefault)
			}
			lockErr := control.CreateDataDirLockFile(*dataDir, control.PIDFile{
				PID:       os.Getpid(),
				DataDir:   *dataDir,
				StartedAt: time.Now(),
			})
			if lockErr != nil {
				fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", lockErr)
				var le *control.LockFileError
				if errors.As(lockErr, &le) && le.Hint != "" {
					fmt.Fprintf(stderr, "HINT: %s\n", le.Hint)
				}
				return 1
			}
			// The lock file's on_proc_exit unlink; the server's own teardown
			// removes it first on a normal run.
			defer func() { _ = control.RemoveDataDirLockFile(*dataDir) }()
		}
	}
	// PostmasterMain: remove a stale current_logfiles, then SysLogger_Start.
	// With logging_collector on, the server's stdout and stderr go to the
	// collector's log file from here on. M0095-0004h1.
	if *dataDir != "" {
		if err := syslogger.RemoveMetainfo(*dataDir); err != nil {
			logger.Warn(err.Error())
		}
		if boolGUC(registry, "logging_collector", false) {
			opts := syslogOptions(registry)
			fmt.Fprintf(stderr, "LOG:  redirecting log output to logging collector process\nHINT:  Future log output will appear in directory %q.\n", opts.Directory)
			collector, err := syslogger.Start(*dataDir, opts, time.Now())
			if err != nil {
				fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
				return 1
			}
			// csvlog/jsonlog records go to the collector (M0095-0004h3).
			cfg.LogRecords = collector
			// pg_ctl logrotate: the logrotate file plus SIGUSR1 to the
			// postmaster (process_pmsignal → CheckLogrotateSignal → the
			// syslogger's logfile_rotate). M0095-0004h5.
			rotateCh := make(chan os.Signal, 1)
			signal.Notify(rotateCh, syscall.SIGUSR1)
			defer signal.Stop(rotateCh)
			go func() {
				for range rotateCh {
					if syslogger.CheckLogrotateSignal(*dataDir) {
						if err := collector.Rotate(time.Now()); err != nil {
							logger.Warn("log rotation failed", "err", err)
						}
					}
				}
			}()
		}
	}
	var rt *initdb.Runtime
	if *dataDir != "" {
		poolSlots := poolSlotsFromGUC(registry)
		walInitZero := boolGUC(registry, "wal_init_zero", true)
		walSenderMemBuf := int64(intGUC(registry, misc.GoopgWalSenderMemoryBuffer, 16<<20))
		walBuffers := resolveWALBuffers(registry, poolSlots) * xlogBlockSize
		walSyncMethod := stringGUC(registry, "wal_sync_method", "fdatasync")
		// fsync=off (test harnesses only) turns every runtime durability
		// sync into a no-op; write ordering/content are unchanged.
		fsyncEnabled := boolGUC(registry, "fsync", true)
		// min_wal_size/max_wal_size are stored in MB (matching upstream);
		// wal.Config.MinWALSize/MaxWALSize want bytes.
		walMinSizeBytes := int64(intGUC(registry, "min_wal_size", 80)) * 1024 * 1024
		walMaxSizeBytes := int64(intGUC(registry, "max_wal_size", 1024)) * 1024 * 1024
		walWriterDelayMS := intGUC(registry, "wal_writer_delay", 200)
		bgwriterDelayMS := intGUC(registry, "bgwriter_delay", 200)
		bgwriterMaxPages := intGUC(registry, "bgwriter_lru_maxpages", 100)
		checkpointFlushAfter := intGUC(registry, "checkpoint_flush_after", 32)
		bgwriterFlushAfter := intGUC(registry, "bgwriter_flush_after", 64)
		backendFlushAfter := intGUC(registry, "backend_flush_after", 0)
		aioMethod := stringGUC(registry, "io_method", "")
		aioWorkers := intGUC(registry, "io_workers", 0)
		aioMax := intGUC(registry, "io_max_concurrency", 0)
		// M0092-0005: gate per-I/O activity hooks on track_io_timing.
		// PG-default off; flip on via postgresql.conf when wait-event
		// telemetry is needed.
		trackIOTiming := boolGUC(registry, "track_io_timing", false)
		// M0117-0006 Part B follow-up: honour an explicit transaction_buffers
		// override for the live CLOG SLRU pool. 0 (boot default) keeps the
		// auto-tuned 16-page floor; a non-zero value is clamped in
		// EffectiveCLOGBuffers. Unit-less integer count of BLCKSZ buffers.
		transactionBuffers := intGUC(registry, "transaction_buffers", 0)
		var err error
		// ArchiveRecoveryRequested: a standby.signal or recovery.signal
		// makes every WAL record replayed from here on — local WAL at Open
		// included — subject to archive recovery's checks (M0149-0020).
		xlog.SetArchiveRecoveryRequested(fileExists(filepath.Join(*dataDir, "standby.signal")) ||
			fileExists(filepath.Join(*dataDir, "recovery.signal")))
		rt, err = initdb.Open(initdb.OpenOptions{
			DataDir:  *dataDir,
			TimeZone: stringGUC(registry, "TimeZone", ""),
			// A shutdown request (SIGTERM/SIGINT/SIGQUIT cancel ctx) stops
			// crash replay at its next record.
			Interrupted:           func() bool { return ctx.Err() != nil },
			PoolSlots:             poolSlots,
			WALInitZero:           walInitZero,
			WALSenderMemoryBuffer: walSenderMemBuf,
			WALBuffers:            walBuffers,
			WALSyncMethod:         walSyncMethod,
			FsyncDisabled:         !fsyncEnabled,
			WALMinSize:            walMinSizeBytes,
			WALMaxSize:            walMaxSizeBytes,
			CommitDelayUs:         int64(intGUC(registry, "commit_delay", 0)),
			CommitSiblings:        intGUC(registry, "commit_siblings", 5),
			WalWriterDelay:        time.Duration(walWriterDelayMS) * time.Millisecond,
			WalWriterFlushAfter:   walWriterFlushAfterBytes(registry),
			BgwriterDelay:         time.Duration(bgwriterDelayMS) * time.Millisecond,
			BgwriterMaxPages:      bgwriterMaxPages,
			CheckpointFlushAfter:  checkpointFlushAfter,
			BgwriterFlushAfter:    bgwriterFlushAfter,
			BackendFlushAfter:     backendFlushAfter,
			AIOMethod:             aioMethod,
			AIOWorkers:            aioWorkers,
			AIOMaxConcurrency:     aioMax,
			TrackIOTiming:         trackIOTiming,
			TransactionBuffers:    transactionBuffers,
		})
		if err != nil && errors.Is(err, xlog.ErrRecoveryShutdown) {
			return endInterruptedCrashRecovery(*dataDir, quit.Requested(), logger, stderr)
		}
		if err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
		quit.setRuntime(rt)
		if quit.Requested() {
			// SIGQUIT during crash recovery: exit without a checkpoint.
			return 0
		}
		recordClusterStateGUCs(registry, *dataDir)
		// AIO engine startup line: surfaces the chosen method,
		// the worker count, and the in-flight cap so an operator
		// triaging an I/O-bound workload can verify the live
		// configuration without grepping through GUCs. Mirrors
		// the upstream "AIO method = ..." log line shape from
		// PostgreSQL 18.
		if rt.AIO != nil {
			// Probe-failure fallback line: io_uring on a kernel
			// that can't honour it (sysctl-disabled, ENOSYS,
			// EPERM under containerised seccomp) drops down to
			// worker silently inside aio.NewEngine. Surface it
			// here so an operator triaging a "but I asked for
			// io_uring" question can grep `event=aio_method_fallback`.
			if req, reason := rt.AIO.FallbackFrom(); req != "" {
				logger.Warn("aio method fallback",
					"event", "aio_method_fallback",
					"requested", req,
					"actual", rt.AIO.Method(),
					"reason", reason)
			}
			logger.Info("aio engine attached",
				"event", "aio_engine_attached",
				"method", rt.AIO.Method(),
				"workers", aioWorkers,
				"max_concurrency", aioMax)
		}
		// Walsender in-memory WAL handoff (M0010-0002): log ring
		// capacity at startup so an operator can verify the rollout.
		if rt.WAL != nil && rt.WAL.MemRing() != nil {
			logger.Info("wal sender memory buffer attached",
				"event", "wal_sender_memory_buffer_attached",
				"capacity_bytes", rt.WAL.MemRing().Cap())
		}
		// In-memory WAL buffer (M0013-0003): logged when
		// wal_buffers > 0 so an operator can grep
		// `event=wal_buffers_attached` to verify the rollout.
		// Suppressed when the buffer is disabled — there's
		// nothing to surface.
		if rt.WAL != nil {
			if cap := rt.WAL.WALBuffersCapacity(); cap > 0 {
				logger.Info("wal buffers attached",
					"event", "wal_buffers_attached",
					"capacity_bytes", cap)
			}
		}
		defer func() {
			// Persist the catalog before tearing down the pool.
			// If saving fails we surface a warning but still
			// close so file handles aren't leaked.
			if err := rt.SaveCatalog(); err != nil {
				logger.Warn("save catalog snapshot failed", "err", err)
			}
			// M0080-0003: persist the Visibility Map's in-memory
			// state so index-only scans don't lose their VM
			// bits across a clean restart. A failure here only
			// degrades performance (next VACUUM rebuilds the
			// bits), so we log a warning rather than aborting
			// shutdown.
			if err := rt.SaveVM(); err != nil {
				logger.Warn("save vm state failed", "err", err)
			}
			// M0080-0004: persist the Free-Space Map's in-memory
			// state so INSERTs after a clean restart don't always
			// extend the relation just because the FSM is empty.
			// Same warn-and-continue posture as SaveVM.
			if err := rt.SaveFSM(); err != nil {
				logger.Warn("save fsm state failed", "err", err)
			}
			_ = rt.Close()
		}()
		cfg.Catalog = rt.Catalog
		cfg.Pool = rt.Pool
		cfg.TxnMgr = rt.TxnMgr
		// Process-shared MultiXact member store (M0118-0003). One per server
		// process; the dispatch path plumbs it into every executor.Context so
		// concurrent row-lock holders combine into a MultiXactId.
		//
		// M0131-S20.4: the allocator is SEEDED from pg_control's
		// checkPointCopy.nextMulti (Runtime.NextMultiXact, read by
		// beginRecovery) instead of always restarting at
		// FirstMultiXactId. The NewStoreAt seam has existed since
		// M0118-0003 and had no caller, so every restart rewound the
		// counter and began re-issuing MultiXactIds that the previous
		// run had already stamped into tuple xmax fields — upstream
		// keeps the counter monotonic across restarts precisely because
		// those stamps outlive the process (MultiXactShmemInit /
		// StartupMultiXact seed from the same checkpoint field).
		// Membership itself is still in-memory and transient (the SLRU
		// is M0131-S24), so a seeded id resolves to an unknown member
		// set rather than a wrong one — which is the same answer a
		// truncated-away multixact gives upstream.
		cfg.MultiXact = multixact.NewStoreAt(multixact.MultiXactId(rt.NextMultiXact))

		// XLogLogicalInfoActive for the heap emitters: at wal_level logical a
		// catalog's prune / visible records carry isCatalogRel. M0149-0039a.
		xlog.SetWALLevelLogical(stringGUC(registry, "wal_level", "replica") == "logical")
		rt.Pool.SetWALLogHints(boolGUC(registry, "wal_log_hints", false))
		if im, ok := rt.Catalog.(*catalog.InMemory); ok && im != nil {
			// RelationIsUsedAsCatalogTable for user relations: a table with
			// user_catalog_table, found by its heap's relfilenode. M0149-0039.
			xlog.SetUserCatalogRelFunc(func(rel storage.RelFileNode) bool {
				return im.IsUserCatalogTableRelfilenode(rel.RelOid)
			})
		}

		// PostmasterMain's sanity check (postmaster.c): WAL written at
		// wal_level=minimal cannot be summarized.
		if boolGUC(registry, "summarize_wal", false) && stringGUC(registry, "wal_level", "replica") == "minimal" {
			fmt.Fprintln(stderr, `goopg start: WAL cannot be summarized when "wal_level" is "minimal"`)
			return 1
		}

		// Autovacuum launcher (vacuum parity bundle): started when the
		// `autovacuum` GUC is on (upstream default), sweeping every
		// autovacuum_naptime seconds and reading its trigger thresholds from
		// the same registry so SET/postgresql.conf take effect.
		if boolGUC(registry, "autovacuum", true) {
			napSec := intGUC(registry, "autovacuum_naptime", 60)
			l := autovacuum.NewLauncher(rt.Pool, rt.TxnMgr, rt.Catalog)
			l.FSM = rt.FSM
			l.VM = rt.VM
			l.MultiXact = cfg.MultiXact
			l.GUCs = registry
			l.NapInterval = time.Duration(napSec) * time.Second
			cfg.AutovacuumLauncher = l
			logger.Info("autovacuum launcher enabled",
				"event", "autovacuum_launcher_enabled", "naptime_s", napSec)
		}
		// M0131-S18.4: publish the allocator's next-to-assign MultiXactId
		// into every checkpoint (record + pg_control). Before this the
		// encoder wrote a literal 1, so a cluster that had combined row
		// locks still reported nextMulti = 1 and a PG resuming from that
		// checkpoint would re-hand-out MultiXactIds goopg already used.
		// oldest stays FirstMultiXactId: the store never truncates.
		if rt.Checkpointer != nil {
			mx := cfg.MultiXact
			rt.Checkpointer.SetNextMultiXactFn(func() (uint32, uint32, uint32) {
				return uint32(mx.Next()), 0, uint32(multixact.FirstMultiXactId)
			})
		}
		// Wire the storage-package vacuum/freeze/prune read paths to the
		// process-shared member store so they can resolve an updater-bearing
		// multixact xmax (a MultiXactId, not an xid) to its updater before
		// treating it as a deleter. storage cannot import internal/multixact
		// (cycle), hence this callback. Mirrors how mvcc.TupleVisible /
		// executor.isConcurrentlyUpdated take the Store directly. (M0118-0003.)
		mxStore := cfg.MultiXact
		storage.ResolveMultiUpdater = func(xmax storage.TransactionID) (storage.TransactionID, bool, bool) {
			members, ok := mxStore.Members(multixact.MultiXactId(xmax))
			if !ok {
				return storage.InvalidTransactionID, false, false
			}
			upd, hasUpdater := multixact.GetUpdateXid(members)
			return upd, hasUpdater, true
		}
		cfg.FSM = rt.FSM
		cfg.VM = rt.VM
		cfg.Checkpointer = rt.Checkpointer
		cfg.Slots = rt.Slots
		// M0110-0004 / RW-002 b: `goopg stop -mode immediate` arrives as the
		// control-plane STOPIMMEDIATE command. Flag the runtime so the
		// deferred rt.Close() above skips its final shutdown checkpoint,
		// leaving pg_control at DB_IN_PRODUCTION (an unclean cluster). This
		// reproduces upstream's immediate (SIGQUIT) shutdown for pg_resetwal
		// /pg_rewind/pg_controldata compatibility; the pidfile is still
		// removed by the normal control-plane teardown.
		cfg.OnStopImmediate = func() error {
			rt.SetImmediateShutdown()
			return nil
		}
		// M0102-0007: report the cluster's real system_identifier in
		// IDENTIFY_SYSTEM so a PG standby's walreceiver can verify
		// the primary's identity against its own pg_control.
		if sysID, err := initdb.LoadOrCreateSystemID(*dataDir); err == nil {
			cfg.SystemID = fmt.Sprintf("%d", sysID)
		}
		// M0130-S8: report the cluster's real TLI from pg_control in
		// IDENTIFY_SYSTEM and respect it in START_REPLICATION TIMELINE n.
		if tli, err := initdb.LoadOrCreateTimelineID(*dataDir); err == nil {
			cfg.Timeline = tli
		}
		cfg.SyncRep = rt.SyncRep
		cfg.RecoveredPrepared = rt.RecoveredPrepared
		// M0102-0005: prime the SyncRep rule from the GUC value so the
		// first commit on a freshly-started cluster sees the configured
		// synchronous_standby_names. A parse error is logged but does not
		// fail startup — upstream-parity: an invalid value disables sync
		// replication rather than refusing to come up.
		if names := stringGUC(registry, "synchronous_standby_names", ""); names != "" {
			if err := rt.SyncRep.SetStandbyNames(names); err != nil {
				logger.Warn("invalid synchronous_standby_names; disabling sync replication", "err", err)
			} else {
				logger.Info("sync replication configured", "synchronous_standby_names", names)
			}
		}
		cfg.WalSenders = rt.WalSenders
		cfg.WalSubscribers = rt.WalSubscribers
		cfg.WAL = rt.WAL
		cfg.Activity = rt.Activity
		cfg.PubSub = rt.PubSub
		cfg.WALDirPath = filepath.Join(rt.DataDir, "pg_wal")
		cfg.DataDir = rt.DataDir
		logger.Info("opened data directory", "path", rt.DataDir, "shared_buffers_slots", poolSlots)
	}
	// Resolve the HBA policy PostgreSQL-style: an explicit --hba wins, else
	// the data directory's pg_hba.conf (which initdb writes and operators
	// edit — upstream PG always reads it from the data directory, it has no
	// --hba flag at all), else the built-in loopback-trust policy. Before
	// root-0021 the datadir file was silently ignored without --hba, so
	// operator edits (e.g. adding a scram-sha-256 rule) never took effect.
	effectiveHBA := *hbaPath
	if effectiveHBA == "" && *dataDir != "" {
		candidate := filepath.Join(*dataDir, "pg_hba.conf")
		if _, statErr := os.Stat(candidate); statErr == nil {
			effectiveHBA = candidate
		}
	}
	if effectiveHBA != "" {
		policy, err := auth.ParseHBAFile(effectiveHBA)
		if err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
		cfg.Policy = policy
		logger.Info("loaded pg_hba.conf", "path", effectiveHBA, "rules", len(policy.Rules))
	}

	// Credential store (root-0021): always a mutable MapUserStore so
	// CREATE/ALTER ROLE ... PASSWORD can register credentials at runtime.
	// Seeded in two layers:
	//   1. Roles restored from the pg_authid heap + role WAL records by
	//      initdb.Open (including the bootstrap superuser's --pwfile
	//      verifier), so password/md5/scram logins keep working across a
	//      restart without any hand-maintained file.
	//   2. The optional hand-maintained pg_auth file (one "username:secret"
	//      per line; plaintext, md5<hex>, or SCRAM-SHA-256 verifier) is
	//      overlaid last, so an operator override always wins.
	userStore := auth.NewMapUserStore()
	if im, ok := cfg.Catalog.(*catalog.InMemory); ok && im != nil {
		seedCred := func(name, secret string) {
			if secret == "" {
				return
			}
			if cred, err := auth.CredentialFromSecret(secret); err == nil {
				userStore.Set(name, cred)
			}
		}
		for _, rs := range im.AllRoleStates() {
			seedCred(rs.Name, rs.Attrs.Secret)
		}
		if a, ok := im.LookupRoleAttrs("postgres"); ok {
			seedCred("postgres", a.Secret)
		}
	}
	if *dataDir != "" {
		pgAuthPath := filepath.Join(*dataDir, "pg_auth")
		if _, statErr := os.Stat(pgAuthPath); statErr == nil {
			fileStore, err := auth.LoadUsersFile(pgAuthPath)
			if err != nil {
				fmt.Fprintf(stderr, "goopg start: %v\n", err)
				return 1
			}
			for _, name := range fileStore.Users() {
				if cred, ok := fileStore.Lookup(name); ok {
					userStore.Set(name, cred)
				}
			}
			logger.Info("loaded pg_auth", "path", pgAuthPath)
		}
	}
	cfg.UserStore = userStore

	// Honour the checkpoint_timeout GUC (milestone 0002). Default of
	// 300s matches upstream; the prior hard-coded 10s was a
	// development convenience. A future reload path will reapply
	// this when the GUC changes — today the registry value is
	// frozen at startup.
	applyCheckpointGUCs := func() {
		// synchronous_standby_names is PGC_SIGHUP: every walsender re-reads
		// it on a reload (SyncRepInitConfig), so the sync priorities and the
		// set of standbys commits wait for follow the new value (M0149-0014).
		if rt != nil && rt.SyncRep != nil && cfg.Registry != nil {
			if err := rt.SyncRep.SetStandbyNames(stringGUC(cfg.Registry, "synchronous_standby_names", "")); err != nil {
				logger.Warn("invalid synchronous_standby_names; disabling sync replication", "err", err)
			}
		}
		if rt == nil || rt.Checkpointer == nil {
			return
		}
		registry := cfg.Registry
		if registry == nil {
			registry = misc.BuildDefaultRegistry()
		}
		if v, ok := registry.Get("checkpoint_timeout"); ok {
			if secs, err := strconv.Atoi(v.Display()); err == nil && secs > 0 {
				rt.Checkpointer.SetInterval(time.Duration(secs) * time.Second)
			}
		}
		// max_wal_size is stored in MB (matching upstream).
		// Convert to a byte threshold for the checkpointer's
		// volume-driven trigger.
		if v, ok := registry.Get("max_wal_size"); ok {
			if mb, err := strconv.Atoi(v.Display()); err == nil && mb > 0 {
				rt.Checkpointer.SetMaxWALBytes(uint64(mb) * 1024 * 1024)
			}
		}
		// archive_cleanup_command is PGC_SIGHUP: the restartpoint reads the
		// registry's current value each time it runs (M0122-0013).
		rt.Checkpointer.SetArchiveCleanupCommandSource(func() string {
			if v, ok := registry.Get("archive_cleanup_command"); ok {
				return v.Display()
			}
			return ""
		})
		if v, ok := registry.Get("checkpoint_completion_target"); ok {
			if f, err := strconv.ParseFloat(v.Display(), 64); err == nil {
				rt.Checkpointer.SetCompletionTarget(f)
			}
		}
		// log_checkpoints (PGC_SIGHUP): the checkpoint starting/complete
		// lines (LogCheckpointStart/End). M0149-0078i.
		if v, ok := registry.Get("log_checkpoints"); ok {
			rt.Checkpointer.SetLogCheckpoints(v.Display() == "on")
		}
		if v, ok := registry.Get("full_page_writes"); ok && rt.Pool != nil {
			want := v.Display() == "on"
			if want != rt.Pool.FullPageWrites() {
				// Parity bundle D-3: emit XLOG_FPW_CHANGE around the flip,
				// upstream ordering (xlog.c:8233-8267) — ON flips the flag
				// FIRST then logs; OFF logs FIRST then flips — so a crash
				// never leaves a logged state that disagrees with the flag
				// for records assembled after it.
				// UpdateFullPageWrites logs the record only when
				// XLogStandbyInfoActive() && !RecoveryInProgress(): a server
				// in recovery (standby.signal or recovery.signal) only flips
				// the flag. A standby that appended it wrote its own record
				// into the stream it was about to receive, so the walreceiver
				// treated the primary's first bytes of that segment as already
				// present and replay hit a spliced record (M0149-0029b,
				// 032_relfilenode_reuse runs with full_page_writes = off).
				payload, err := xlog.EncodeXLogFPWChangePG(want)
				if !logFPWChange(rt.Standby, rt.DataDir, stringGUC(registry, "wal_level", "replica")) {
					err = errSkipFPWChangeRecord
				}
				if err == nil {
					appendFirst := !want // OFF: record first, then flip
					if appendFirst {
						_, _, _ = rt.WAL.Append(payload)
					}
					rt.Pool.SetFullPageWrites(want)
					if !appendFirst {
						_, _, _ = rt.WAL.Append(payload)
					}
				} else {
					rt.Pool.SetFullPageWrites(want)
				}
			}
		}
		// The WAL-keeping settings in force, for pg_replication_slots
		// (wal_status, safe_wal_size) and the slot-aware WAL retention.
		if rt.Slots != nil && rt.TxnMgr != nil {
			// Logical slots' catalog_xmin advances to the oldest running
			// xid once decoding has caught up (M0149-0036).
			txnMgr := rt.TxnMgr
			rt.Slots.SetOldestSafeXidSource(func() uint64 { return uint64(txnMgr.OldestRunningXid()) })
		}
		if rt.Slots != nil {
			rt.Slots.SetKeepSettings(xlog.KeepSettings{
				MaxWALSizeMB:         int64(intGUC(registry, "max_wal_size", 1024)),
				WALKeepSizeMB:        int64(intGUC(registry, "wal_keep_size", 0)),
				MaxSlotWALKeepSizeMB: int64(intGUC(registry, "max_slot_wal_keep_size", -1)),
				IdleSlotTimeoutSec:   int64(intGUC(registry, "idle_replication_slot_timeout", 0)),
			})
		}
		// The walwriter and bgwriter re-read their PGC_SIGHUP settings on a
		// reload (M0122-0008); before this they were boot-time only.
		rt.ApplyWriterSettings(initdb.WriterSettings{
			WalWriterDelay:       time.Duration(intGUC(registry, "wal_writer_delay", 200)) * time.Millisecond,
			WalWriterFlushAfter:  walWriterFlushAfterBytes(registry),
			CommitDelayUs:        int64(intGUC(registry, "commit_delay", 0)),
			CommitSiblings:       intGUC(registry, "commit_siblings", 5),
			BgwriterDelay:        time.Duration(intGUC(registry, "bgwriter_delay", 200)) * time.Millisecond,
			BgwriterMaxPages:     intGUC(registry, "bgwriter_lru_maxpages", 100),
			CheckpointFlushAfter: intGUC(registry, "checkpoint_flush_after", 32),
			BgwriterFlushAfter:   intGUC(registry, "bgwriter_flush_after", 64),
		})
	}
	applyCheckpointGUCs()
	cfg.ApplyCheckpointGUCs = func() {
		applyCheckpointGUCs()
		applyLogMinMessages(cfg.Registry)
		// pgarch's SIGHUP sets its latch: a reload (a fixed archive_command)
		// retries the ready files at once, not at the next minute's wakeup.
		walArchiver.Wakeup()
	}

	// Slot-aware WAL retention. Wired here (rather than inside
	// initdb.Open) because the GUC values that govern its
	// behaviour — `max_slot_wal_keep_size` — only finish loading
	// once the postgresql.conf entries have been applied to the
	// registry. The retainer's own logger is the per-process
	// slog so retention events show up next to the rest of the
	// startup chatter.
	if rt != nil && rt.WAL != nil {
		retainer := &xlog.SlotAwareRetainer{
			Writer: rt.WAL,
			Slots:  rt.Slots,
			Logger: logger,
			// M0122-0009 follow-up: let RemoveOldSegmentsWithEstimate's
			// XLOGfileslop-style sizing grow past the min_wal_size
			// floor under sustained write volume (capped at
			// max_wal_size, wired into rt.WAL's Config above via
			// WALMaxSize).
			CheckPointDistanceEstimateFn: rt.Checkpointer.CheckPointDistanceEstimate,
		}
		// Reloads of wal_keep_size and max_slot_wal_keep_size apply at the
		// next checkpoint (M0149-0078b).
		if rt.Slots != nil {
			retainer.Settings = rt.Slots.KeepSettings
		}
		if v, ok := cfg.Registry.Get("checkpoint_completion_target"); ok {
			if f, err := strconv.ParseFloat(v.Display(), 64); err == nil {
				retainer.CompletionTarget = f
			}
		}
		if v, ok := cfg.Registry.Get("wal_keep_size"); ok {
			if mb, err := strconv.Atoi(v.Display()); err == nil && mb > 0 {
				retainer.KeepMB = int64(mb)
			}
		}
		if v, ok := cfg.Registry.Get("max_slot_wal_keep_size"); ok {
			// Stored in MB (matching upstream guc_tables.c). -1
			// is the unlimited sentinel.
			if mb, err := strconv.Atoi(v.Display()); err == nil {
				if mb > 0 {
					retainer.MaxSlotKeepBytes = int64(mb) * 1024 * 1024
				}
			}
		}
		// WAL summarizer (M0122-0009 S3b): runs while summarize_wal is on;
		// the server starts it, reconciles it on reload and stops it.
		// Retention keeps the WAL it has not summarized yet.
		ckpt := rt.Checkpointer
		cfg.WalSummarizer = walsummarizer.NewService(walsummarizer.ServiceConfig{
			DataDir: rt.DataDir,
			WALDir:  filepath.Join(rt.DataDir, "pg_wal"),
			WAL:     rt.WAL,
			RedoLSN: func() uint64 {
				// The checkpointer stores the redo point 1-based. Before
				// its first checkpoint in this run, pg_control holds the
				// redo point the server started from.
				if r := ckpt.LastCheckpointRedoLSN(); r > 0 {
					return r - 1
				}
				if ctl, err := control.ReadControlFile(rt.DataDir); err == nil && ctl != nil {
					return ctl.CheckPointCopyRedo
				}
				return 0
			},
			Logger: logger,
			FullPageWrites: func() bool {
				return rt.Pool == nil || rt.Pool.FullPageWrites()
			},
			// wal_summary_keep_time is PGC_SIGHUP and stored in minutes.
			KeepTime: func() time.Duration {
				return time.Duration(intGUC(cfg.Registry, "wal_summary_keep_time", 14400)) * time.Minute
			},
			// A pg_stat_activity row (backend_type walsummarizer) while
			// the summarizer runs, as for the bgwriter's slot.
			OnStart: func() {
				if rt.Activity != nil {
					rt.Activity.RegisterBackground(activity.WalSummarizerIdx, &activity.Backend{
						PID: "walsummarizer-0", BackendType: "walsummarizer", State: "active",
					})
				}
			},
			OnStop: func() {
				if rt.Activity != nil {
					rt.Activity.ReleaseBackground(activity.WalSummarizerIdx, "walsummarizer-0")
				}
			},
		})
		retainer.KeepLSNFn = cfg.WalSummarizer.KeepLSN
		rt.Checkpointer.SetRetainer(retainer)
	}

	// Run the periodic checkpointer alongside the server. SIGTERM /
	// SIGINT cancel `ctx` directly; a control-socket STOP makes
	// srv.Run return without cancelling ctx, so we drive the
	// checkpointer off a child context and cancel it on the way out
	// to avoid a stuck shutdown.
	cpCtx, cpCancel := context.WithCancel(ctx)
	cpDone := make(chan struct{})
	if rt != nil && rt.Checkpointer != nil {
		// The checkpointer's activity-registry background slot (its wait
		// events, e.g. writeback DataFileWrite) is now registered by
		// initdb.Open via RegisterBackground(CheckpointerIdx, ...) and
		// tracked per-goroutine by CheckpointerConfig's OnLoopStart/
		// OnLoopEnd hooks, invoked from inside Run() below — mirroring
		// how the WAL writer's walProcNum is tracked. Registering it here
		// too (as this used to) called the regular, numeric-PID-keyed
		// act.Register path, which silently collided with the WAL
		// writer's slot: procNumForPID treats every non-numeric PID as
		// bgBase, the same fixed slot RegisterBackground(WalWriterIdx, ...)
		// already claims (M0122-0003 writeback simplification 3 follow-up).
		go func() {
			defer close(cpDone)
			_ = rt.Checkpointer.Run(cpCtx)
		}()
	} else {
		close(cpDone)
	}

	// Archive recovery: when `<DataDir>/recovery.signal` was present
	// at Open time (and standby.signal is NOT), fetch missing WAL
	// segments from the archive via restore_command, replay them, and
	// promote to a new timeline. This is a one-shot boot-time pass;
	// it completes BEFORE the server starts accepting connections —
	// it does not spawn a background controller.
	//
	// M0130-S9: archive recovery mirrors upstream xlogrecovery.c's
	// recovery loop: restore_command fetches each segment, replay
	// applies it, and when the archive is exhausted the server
	// promotes.
	//
	// validateRecoveryParameters (xlogrecovery.c) runs first: archive
	// recovery without a standby needs restore_command — FATAL, and
	// recovery.signal stays — and a standby with neither primary_conninfo
	// nor restore_command only warns.
	if err := validateRecoveryParameters(rt, stringGUC(registry, "restore_command", ""), stringGUC(registry, "primary_conninfo", ""), logger); err != nil {
		fmt.Fprintf(stderr, "goopg start: FATAL: %v\n", err)
		return 1
	}
	// The recovery-target settings are checked when the configuration loads
	// (their assign hooks; validateRecoveryParameters' timestamptz_in), so a
	// bad combination stops any server — a standby as much as archive
	// recovery (M0149-0023a).
	targetErr := checkSingleRecoveryTarget(registry)
	if targetErr == nil {
		targetErr = recoveryTargetTimeError(registry)
	}
	if targetErr != nil {
		if rt != nil && rt.Recovery && !rt.Standby {
			return endInterruptedArchiveRecovery(rt, targetErr, quit.Requested(), logger, stderr)
		}
		reportStartupFatal(targetErr, logger, stderr)
		return 1
	}
	if rt != nil && rt.Recovery && !rt.Standby {
		logger.Info("archive recovery starting", "restore_command", stringGUC(registry, "restore_command", ""))
		// restore_command is PGC_SIGHUP: each fetch first processes a
		// pending reload (ProcessStartupProcInterrupts), then reads it.
		// ctx is the shutdown request (SIGTERM/SIGINT): it stops recovery
		// at the next fetch or segment and cancels a running restore_command.
		stop := recoveryStop(registry)
		// Crash replay in initdb.Open has already applied the local WAL; a
		// stop point inside it cannot be honoured.
		localEnd := uint64(0)
		if rt.WAL != nil {
			localEnd = rt.WAL.WrittenLSN()
		}
		recovered, err := xlog.RunArchiveRecoveryWith(ctx, rt.StorageMgr, rt.DataDir, func() string {
			startupHup.process(registry, cfg.ConfigPath, *dataDir)
			return stringGUC(registry, "restore_command", "")
		}, 0, recoveryTargetTimeline(registry), stop, archiveReplayHooks(rt, logger))
		if err == nil {
			err = checkRecoveryTargetReached(stop, recovered, localEnd)
		}
		if err != nil {
			return endInterruptedArchiveRecovery(rt, err, quit.Requested(), logger, stderr)
		}
		// Relations created after the backup started live only in the
		// replayed catalog heaps (M0149-0021).
		if rerr := rt.RefreshAllCatalogsAfterReplay(); rerr != nil {
			logger.Warn("archive recovery: catalog refresh failed", "err", rerr)
		}
		// backup_label has done its job: it is renamed so a later start
		// recovers from pg_control (StartupXLOG, BACKUP_LABEL_OLD).
		if _, serr := os.Stat(filepath.Join(rt.DataDir, xlog.BackupLabelFile)); serr == nil {
			if rerr := os.Rename(filepath.Join(rt.DataDir, xlog.BackupLabelFile), filepath.Join(rt.DataDir, xlog.BackupLabelOld)); rerr != nil {
				fmt.Fprintf(stderr, "goopg start: FATAL:  could not rename file \"%s\" to \"%s\": %v\n", xlog.BackupLabelFile, xlog.BackupLabelOld, rerr)
				return 1
			}
		}
		if recovered.ReachedTarget {
			logger.Info(recovered.StopMessage())
			// recovery_target_action: shutdown ends here, leaving recovery
			// unfinished; pause becomes shutdown without hot_standby.
			if action := recoveryTargetAction(registry); action != "promote" {
				return shutdownAtRecoveryTarget(rt, action, logger, stderr)
			}
		}
		// RecoverPreparedTransactions: prepared transactions archive replay
		// left open survive into the promoted server (M0149-0024).
		cfg.RecoveredPrepared = append(cfg.RecoveredPrepared, restoreReplayedPrepared(rt, logger, cfg.RecoveredPrepared)...)
		logger.Info("archive recovery complete; promoting to primary")
		// The promotion's history file and the new timeline's segments are
		// archived (M0149-0027).
		attachWALArchiver(rt, registry, logger)
		// Promote: bump TLI, write history, update pg_control,
		// and remove recovery.signal. Mirrors finalizePromotion
		// in standby.go but without the standby controller.
		if err := promoteAfterRecovery(rt, archiveRecoveryEnd{
			Recovery:           recovered,
			RecoveryEndCommand: stringGUC(registry, "recovery_end_command", ""),
			WalLevel:           walLevelEnum(stringGUC(registry, "wal_level", "replica")),
		}, logger); err != nil {
			fmt.Fprintf(stderr, "goopg start: promote after recovery: %v\n", err)
			return 1
		}
	}
	// XLogReportParameters (end of StartupXLOG): a primary whose settings
	// differ from pg_control's WAL-logs the change and updates pg_control
	// (M0149-0020).
	if rt != nil && !rt.Standby {
		if err := reportParameters(rt, registry, logger); err != nil {
			fmt.Fprintf(stderr, "goopg start: %v\n", err)
			return 1
		}
	}

	// Standby mode: when `<DataDir>/standby.signal` was present at
	// Open time, dial the configured `primary_conninfo` and spawn a
	// walreceiver + continuous-replay pair in the background. The
	// receiver streams WAL into the local writer (`<DataDir>/pg_wal`
	// ends up byte-identical to the primary's) and a streaming
	// `wal.StreamReplayer` consumes from a `RecordIterator` to apply
	// each record into data files as soon as it lands. Apply is
	// idempotent via `pd_lsn`, so on restart the iterator can safely
	// re-read the durable tail without bookkeeping a separate
	// apply cursor.
	//
	// The standbyController exposes a Promote method for the
	// control-plane PROMOTE command. It must be wired into
	// server.Config BEFORE srv.Run begins so the very first PROMOTE
	// after startup has a handler.
	// hot_standby (PGC_POSTMASTER): off refuses every connection while the
	// server is a standby (canAcceptConnections, CAC_NOTHOTSTANDBY).
	cfg.HotStandbyDisabled = !boolGUC(registry, "hot_standby", true)
	cfg.WalLevel = stringGUC(registry, "wal_level", "replica")
	// RestoreSlotFromDisk (slot.c) refuses slots the configuration cannot
	// honour while loading pg_replslot, before any startup work: a logical
	// slot under wal_level < logical or, on a standby, hot_standby = off.
	// M0149-0039.
	if rt != nil && rt.Slots != nil {
		var serr *xlog.SlotStartupError
		if err := rt.Slots.CheckStartupRequirements(stringGUC(registry, "wal_level", "replica"),
			rt.Standby, !cfg.HotStandbyDisabled); errors.As(err, &serr) {
			logger.Log(context.Background(), xlog.LogLevelFatal, serr.Msg, "hint", serr.Hint)
			return 1
		}
	}
	var sc *standbyController
	if rt != nil && rt.Standby {
		sc = startStandby(ctx, rt, registry, logger)
		cfg.Promote = boundPromoteToServer(sc)
		cfg.IsStandby = func() bool { return sc.rt.Standby }
		cfg.HotStandbyConsistent = sc.Consistent
		cfg.RecoveryLSNs = sc.recoveryLSNs
		cfg.RecoveryPause = sc.recoveryPause
	}

	// The WAL archiver (pgarch.c): completed segments and new timeline
	// history files become .ready, and archive_command copies them out.
	// With archive_mode = on it waits out recovery (M0149-0018a).
	if rt != nil && rt.WAL != nil && rt.DataDir != "" {
		attachWALArchiver(rt, registry, logger)
		archCtx, archCancel := context.WithCancel(ctx)
		archDone := make(chan struct{})
		go func() {
			defer close(archDone)
			walArchiver.Run(archCtx)
		}()
		// The archiver's last pass and shutdown message happen before the
		// server process exits, as pgarch exits before the postmaster.
		stopArchiver = func() {
			archCancel()
			select {
			case <-archDone:
			case <-time.After(30 * time.Second):
			}
		}
	}
	applyLogMinMessages(registry)

	// A reload that arrived during startup is applied before the server
	// starts; the server's own SIGHUP handler takes over from here.
	startupHup.process(registry, cfg.ConfigPath, *dataDir)
	if rt != nil {
		// A primary writes its shutdown checkpoint before its walsenders
		// finish, so standbys receive it (M0149-0015). A standby keeps the
		// restartpoint in Close, after its replay has stopped.
		cfg.ShutdownCheckpoint = func() {
			if !rt.Standby {
				// ShutdownXLOG: with archiving active the last segment is
				// rotated first, so all the remaining records are archived;
				// the shutdown checkpoint goes to the next segment
				// (RequestXLogSwitch, M0149-0027).
				if walArchiver.Enabled() && rt.WAL != nil {
					if _, err := rt.WAL.SwitchSegment(); err != nil {
						logger.Warn("shutdown: could not switch WAL segment for archiving", "err", err)
					}
				}
				rt.ShutdownCheckpoint()
			}
		}
	}
	srv := postmaster.New(cfg)
	if sc != nil {
		add := srv.AddRecoveredPrepared
		sc.onRecoveredPrepared.Store(&add)
		resolveDB := srv.ResolveRecoveryConflictWithDatabase
		sc.onDatabaseConflict.Store(&resolveDB)
		signal := srv.SignalRecoveryConflict
		sc.onSignalConflict.Store(&signal)
		resolveSnap := srv.ResolveRecoveryConflictWithSnapshot
		sc.onSnapshotConflict.Store(&resolveSnap)
		walLevelInval := srv.InvalidateSlotsForWalLevel
		sc.onParameterChange.Store(&walLevelInval)
		resolvePin := srv.ResolveRecoveryConflictWithBufferPin
		sc.onBufferPinConflict.Store(&resolvePin)
		resolveTblspc := srv.ResolveRecoveryConflictWithTablespace
		sc.onTablespaceConflict.Store(&resolveTblspc)
	}
	quit.setServer(srv)
	if quit.Requested() {
		return 0
	}
	runErr := srv.Run(ctx)
	stopArchiver()
	cpCancel()
	if sc != nil {
		sc.Close()
	}
	<-cpDone
	if runErr != nil {
		fmt.Fprintf(stderr, "goopg start: %v\n", runErr)
		return 1
	}
	return 0
}

// startStandbyReplayer launches the continuous-replay goroutine that
// drains the local WAL writer into the storage manager. The standby
// runs both this and `replication.StartWalReceiver` together: the receiver
// produces WAL records (Append'ing into `rt.WAL`), and the replayer
// consumes from a streaming `wal.RecordIterator` and applies each
// record via `wal.ApplyRecord`. Apply is idempotent via `pd_lsn`, so
// the iterator anchors at the writer's current `WrittenLSN` (which
// equals the durable tail right after `initdb.Open`'s crash-recovery
// pass) and any record already on disk + applied is silently
// skipped.
//
// On a per-record apply error the goroutine logs and exits — a
// divergence between primary WAL and standby data files is
// unrecoverable without a fresh base backup, and continuing to apply
// would compound the corruption. The goroutine also exits when the
// supplied context is cancelled (clean shutdown) or the writer
// closes (process tear-down).
// opts configure the replayer before its goroutine starts (a recovery
// target must be in place before the first record).
func startStandbyReplayer(ctx context.Context, done chan struct{}, rt *initdb.Runtime, logger *slog.Logger, opts ...func(*xlog.StreamReplayer)) *xlog.StreamReplayer {
	// WrittenLSN() is the LSN of the last byte already written. The
	// iterator's startLSN argument is the LSN of the next record's
	// first byte (= writer's "tail" position). Anchoring at WrittenLSN
	// itself would try to read a record header starting at the last
	// written byte and fail with "bad xlog total length 0".
	writtenLSN := rt.WAL.WrittenLSN()
	iterStartLSN := writtenLSN + 1
	walDir := filepath.Join(rt.DataDir, "pg_wal")
	sr := xlog.NewStreamReplayer(rt.StorageMgr, writtenLSN)
	// Wire MVCC visibility for hot-standby reads: when the primary
	// commits a transaction, advance the standby's nextXID past the
	// committed XID so snapshots taken on the standby see replayed
	// tuples as committed (xmin < snap.Xmax). Without this hook the
	// snapshot's Xmax equals the committed XID, making every replayed
	// tuple invisible ("xid >= Xmax → future").
	txnMgr := rt.TxnMgr
	sr.SetXactReplayHook(func(xid storage.TransactionID, committed bool) {
		if committed {
			txnMgr.ReplayXactCommit(xid)
		} else {
			txnMgr.ReplayXactAbort(xid)
		}
	})
	// M0149-0015b: a replayed PREPARE leaves a prepared transaction the
	// standby keeps (PrepareRedoAdd), so after promotion it can still be
	// committed or rolled back; COMMIT/ABORT PREPARED replay drops it
	// (PrepareRedoRemove). Its xid stays unknown in clog, so hot-standby
	// snapshots keep treating it as in progress.
	sr.SetTwoPhaseReplayHooks(func(endLSN uint64, state []byte) {
		st, err := xlog.ParseTwoPhaseState(state)
		if err != nil {
			logger.Warn("standby replay: unreadable prepare record", "err", err)
			return
		}
		txnMgr.RegisterPrepared(transam.PreparedXact{
			XID: st.XID, Subxacts: st.Subxacts, GID: st.GID, State: state, PrepareEndLSN: endLSN,
		})
	}, func(xid storage.TransactionID) {
		if txnMgr.TakeTwoPhase(xid) {
			txnMgr.RemoveTwoPhaseFile(xid)
		}
	})
	// M0149-0010a: a replayed commit that changed a database's system
	// catalogs refreshes the standby's catalog (PG's relcache invalidation),
	// so relations the primary creates become visible while it streams.
	sr.SetSequenceReplayHook(rt.RefreshSequenceAfterReplay)
	// M0149-0032c: a replayed commit/abort's dropped-stats items drop the
	// standby's stats entries (pgstat_execute_transactional_drops).
	sr.SetStatsDropReplayHook(executor.ExecuteTransactionalStatsDrops)
	// M0149-0032c: a replayed DROP discards the relation's buffers before
	// its files go (DropRelationFiles → DropRelationsAllBuffers).
	if rt.Pool != nil {
		sr.SetRelDropReplayHook(rt.Pool.InvalidateRelForTruncate)
		rt.Pool.SetHotStandby(true)
		sr.SetAppliedHook(rt.Pool.RefreshStaleBlocks)
	}
	sr.SetCatalogReplayHook(func(dbOid uint32) {
		if err := rt.RefreshCatalogAfterReplay(dbOid); err != nil {
			logger.Warn("standby replay: catalog refresh failed", "db", dbOid, "err", err)
		}
	})
	for _, o := range opts {
		o(sr)
	}
	go func() {
		defer close(done)
		iter, err := xlog.NewRecordIterator(rt.WAL, walDir, 0, iterStartLSN)
		if err != nil {
			logger.Error("standby replay: iterator init failed", "err", err)
			return
		}
		defer func() { _ = iter.Close() }()
		// ReadRecord: an invalid record is where the available WAL ends
		// for now; the standby waits for more (M0149-0028).
		iter.SetEndOfWALAtInvalidRecord()
		logger.Info("standby mode: starting continuous WAL replay",
			"start_lsn", iterStartLSN)
		if err := sr.Run(ctx, iter); err != nil {
			// A FATAL during replay stops the server, as the postmaster
			// shuts down when the startup process fails (M0149-0020).
			var fatal *xlog.RecoveryFatalError
			if errors.As(err, &fatal) {
				logger.Log(context.Background(), xlog.LogLevelFatal, fatal.Msg, "detail", fatal.Detail, "hint", fatal.Hint)
				fatalShutdown()
				return
			}
			logger.Error("standby replay: stopped on error",
				"event", xlog.EventStandbyReplayError,
				"apply_lsn", sr.ApplyLSN(), "err", err)
			return
		}
		logger.Info("standby replay: stopped",
			"event", xlog.EventStandbyReplayStopped,
			"apply_lsn", sr.ApplyLSN())
	}()
	return sr
}

// errSkipFPWChangeRecord makes the full_page_writes startup arm flip the
// flag without logging XLOG_FPW_CHANGE (in recovery, or wal_level minimal).
var errSkipFPWChangeRecord = errors.New("XLOG_FPW_CHANGE not logged")

// logFPWChange is UpdateFullPageWrites' condition for logging
// XLOG_FPW_CHANGE: XLogStandbyInfoActive() (wal_level replica or logical)
// and not RecoveryInProgress() — neither a standby (standby.signal) nor
// archive recovery (recovery.signal). M0149-0029b.
func logFPWChange(standby bool, dataDir, walLevel string) bool {
	if standby || walLevelEnum(walLevel) < walLevelEnum("replica") {
		return false
	}
	if dataDir != "" {
		if _, err := os.Stat(filepath.Join(dataDir, initdb.RecoverySignalFile)); err == nil {
			return false
		}
	}
	return true
}

// boolGUC reads a boolean GUC by name, returning fallback when the
// registry is nil, the variable isn't registered, or the value
// can't be parsed.
// syslogOptions reads the logging collector's GUCs: log_destination,
// log_directory, log_filename, log_file_mode and log_timezone.
func syslogOptions(registry *misc.Registry) syslogger.Options {
	opts := syslogger.Options{
		Enabled:   true,
		Directory: stringGUC(registry, "log_directory", "log"),
		Filename:  stringGUC(registry, "log_filename", "postgresql-%Y-%m-%d_%H%M%S.log"),
		FileMode:  0o600,
		Location:  time.UTC,
	}
	if items, ok := misc.SplitIdentifierList(stringGUC(registry, "log_destination", "stderr")); ok {
		opts.Destinations = items
	}
	if m, err := strconv.ParseUint(stringGUC(registry, "log_file_mode", "0600"), 0, 32); err == nil {
		opts.FileMode = os.FileMode(m) & 0o777
	}
	if loc, err := time.LoadLocation(stringGUC(registry, "log_timezone", "GMT")); err == nil {
		opts.Location = loc
	}
	return opts
}

func boolGUC(registry *misc.Registry, name string, fallback bool) bool {
	if registry == nil {
		return fallback
	}
	v, ok := registry.Get(name)
	if !ok {
		return fallback
	}
	switch strings.ToLower(strings.TrimSpace(v.Display())) {
	case "on", "true", "yes", "1":
		return true
	case "off", "false", "no", "0":
		return false
	}
	return fallback
}

// stringGUC reads a string-shaped GUC by name, returning fallback
// when the registry is nil, the variable isn't registered, or its
// Display value is empty.
// attachWALArchiver constructs the WAL archiver and attaches it to the WAL
// writer, once. Start-time archive recovery attaches it before its
// promotion, so the new timeline's history file and the segments the new
// timeline completes get their .ready (XLogArchiveNotify writes the status
// file whether or not the archiver process runs yet); runStart starts it.
func attachWALArchiver(rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger) {
	if walArchiver != nil || rt == nil || rt.WAL == nil || rt.DataDir == "" {
		return
	}
	walArchiver = xlog.NewArchiver(xlog.ArchiverConfig{
		DataDir:    rt.DataDir,
		WALDir:     walDirFor(rt),
		Mode:       func() string { return stringGUC(registry, "archive_mode", "off") },
		Command:    func() string { return stringGUC(registry, "archive_command", "") },
		InRecovery: func() bool { return rt.Standby },
		Logger:     logger,
		// A pg_stat_activity row (backend_type archiver) while the
		// archiver runs, as for the WAL summarizer's slot.
		OnStart: func() {
			if rt.Activity != nil {
				rt.Activity.RegisterBackground(activity.ArchiverIdx, &activity.Backend{
					PID: "archiver-0", BackendType: "archiver", State: "active",
				})
			}
		},
		OnStop: func() {
			if rt.Activity != nil {
				rt.Activity.ReleaseBackground(activity.ArchiverIdx, "archiver-0")
			}
		},
	})
	rt.WAL.SetArchiver(walArchiver)
}

func stringGUC(registry *misc.Registry, name string, fallback string) string {
	if registry == nil {
		return fallback
	}
	v, ok := registry.Get(name)
	if !ok {
		return fallback
	}
	if d := strings.TrimSpace(v.Display()); d != "" {
		return d
	}
	return fallback
}

// intGUC reads an int-shaped GUC by name, returning fallback when
// the registry is nil, the variable isn't registered, or its
// Display value isn't a valid integer.
// recordClusterStateGUCs sets the PGC_INTERNAL parameters that describe the
// running cluster rather than a compile-time constant, the way PG's startup
// stores them with SetConfigOption(..., PGC_S_DYNAMIC_DEFAULT):
// data_checksums from pg_control's data_checksum_version (xlog.c
// ReadControlFile), and huge_pages_status, which is "off" because goopg never
// maps its shared state into huge pages (PG sets it in
// CreateSharedMemoryAndSemaphores).
func recordClusterStateGUCs(registry *misc.Registry, dataDir string) {
	if registry == nil {
		return
	}
	checksums := "off"
	ctl, err := control.ReadControlFile(dataDir)
	if err == nil && ctl != nil && ctl.DataChecksumVersion != 0 {
		checksums = "on"
	}
	_ = registry.Set("data_checksums", checksums, misc.SourceDefault)
	// wal_segment_size from pg_control's xlog_seg_size (ReadControlFile),
	// shown in its largest whole unit as SHOW does (M0149-0022a).
	if err == nil && ctl != nil && xlog.IsValidWalSegSize(int64(ctl.XLogSegSize)) {
		size := fmt.Sprintf("%dMB", ctl.XLogSegSize>>20)
		if ctl.XLogSegSize%(1<<30) == 0 {
			size = fmt.Sprintf("%dGB", ctl.XLogSegSize>>30)
		}
		_ = registry.Set("wal_segment_size", size, misc.SourceDefault)
	}
	_ = registry.Set("huge_pages_status", "off", misc.SourceDefault)
}

// xlogBlockSize is XLOG_BLCKSZ, the page size of the XBLOCKS-valued WAL GUCs.
const xlogBlockSize = 8192

// walWriterFlushAfterBytes reads wal_writer_flush_after, which PG stores in
// XLOG_BLCKSZ pages (GUC_UNIT_XBLOCKS, default 128 = 1MB), as the byte count
// the WAL writer takes.
func walWriterFlushAfterBytes(registry *misc.Registry) int64 {
	return int64(intGUC(registry, "wal_writer_flush_after", 128)) * xlogBlockSize
}

// resolveWALBuffers returns wal_buffers in XLOG_BLCKSZ pages, resolved the
// way PG resolves it before sizing XLogCtl (check_wal_buffers and
// XLOGChooseNumBuffers, xlog.c): -1 auto-tunes to shared_buffers/32 pages,
// capped at one WAL segment and raised to at least 8; a manual value below 4
// becomes 4. The resolved count is written back with the default source, as
// XLOGShmemSize's SetConfigOption(PGC_S_DYNAMIC_DEFAULT) does, so SHOW
// wal_buffers and pg_settings report it while the boot value stays -1.
// sharedBufferSlots is NBuffers (0 = the registry could not size it: the
// 128MB default's 16384).
func resolveWALBuffers(registry *misc.Registry, sharedBufferSlots int) int64 {
	n := intGUC(registry, "wal_buffers", -1)
	if n == -1 {
		nbuffers := sharedBufferSlots
		if nbuffers <= 0 {
			nbuffers = 16384
		}
		n = nbuffers / 32
		if segPages := int(xlog.WALSegmentSize() / xlogBlockSize); n > segPages {
			n = segPages
		}
		if n < 8 {
			n = 8
		}
		if registry != nil {
			if v, ok := registry.Get("wal_buffers"); ok {
				// An explicit -1 in the file outranks the dynamic default,
				// so PG retries with PGC_S_OVERRIDE.
				src := misc.SourceDefault
				if v.Source != misc.SourceDefault {
					src = misc.SourceOverride
				}
				_ = registry.Set("wal_buffers", strconv.Itoa(n), src)
			}
		}
	}
	if n < 4 {
		n = 4
		if registry != nil {
			if v, ok := registry.Get("wal_buffers"); ok {
				_ = registry.Set("wal_buffers", "4", v.Source)
			}
		}
	}
	return int64(n)
}

func intGUC(registry *misc.Registry, name string, fallback int) int {
	if registry == nil {
		return fallback
	}
	v, ok := registry.Get(name)
	if !ok {
		return fallback
	}
	n, err := strconv.Atoi(strings.TrimSpace(v.Display()))
	if err != nil {
		return fallback
	}
	return n
}

// poolSlotsFromGUC reads the shared_buffers GUC (canonical KB) and
// converts it to a buffer-pool slot count. shared_buffers/8 because
// each slot is BlockSize=8 KB. Returns 0 (which Open treats as "use
// default") if the GUC isn't present, isn't parseable, or yields a
// non-positive count — the registry guarantees a value at boot, so
// the fallback is purely defensive.
func poolSlotsFromGUC(registry *misc.Registry) int {
	if registry == nil {
		return 0
	}
	v, ok := registry.Get("shared_buffers")
	if !ok {
		return 0
	}
	kb, err := strconv.Atoi(v.Display())
	if err != nil || kb <= 0 {
		return 0
	}
	slots := kb / 8
	if slots <= 0 {
		return 0
	}
	return slots
}

func runStop(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of the server to stop (required)")
	mode := fs.String("mode", "fast", "shutdown mode: smart|fast (graceful, DB_SHUTDOWNED) | immediate (no checkpoint, DB_IN_PRODUCTION)")
	timeoutSec := fs.Int("t", 30, "seconds to wait for shutdown to complete")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg stop: -D <data-directory> is required")
		return 2
	}
	pf, err := control.ParsePIDFile(*dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "goopg stop: server not running (no postmaster.pid)")
			return 1
		}
		fmt.Fprintf(stderr, "goopg stop: %v\n", err)
		return 1
	}
	// smart/fast both run a graceful shutdown (final checkpoint →
	// pg_control State = DB_SHUTDOWNED). immediate skips the shutdown
	// checkpoint so the cluster is left at DB_IN_PRODUCTION (recovered via
	// WAL replay on the next start), mirroring upstream's immediate
	// (SIGQUIT) shutdown — see runStart's cfg.OnStopImmediate wiring and
	// the control-plane STOPIMMEDIATE handler. (M0110-0004 / RW-002 b.)
	stopCmd := "STOP"
	if strings.EqualFold(*mode, "immediate") {
		stopCmd = "STOPIMMEDIATE"
	}
	if pf.SocketPath == "" {
		// The server is still in its startup phase (crash or archive
		// recovery): the lock file exists but the control socket is not
		// bound yet. Signal it, as pg_ctl stop always does — SIGTERM for
		// smart, SIGINT for fast, SIGQUIT for immediate.
		sig := syscall.SIGINT
		switch {
		case strings.EqualFold(*mode, "smart"):
			sig = syscall.SIGTERM
		case stopCmd == "STOPIMMEDIATE":
			sig = syscall.SIGQUIT
		}
		if err := syscall.Kill(pf.PID, sig); err != nil {
			fmt.Fprintf(stderr, "goopg stop: could not send stop signal (PID: %d): %v\n", pf.PID, err)
			return 1
		}
	} else {
		reply, err := control.Send(pf.SocketPath, stopCmd, time.Duration(*timeoutSec)*time.Second)
		if err != nil {
			fmt.Fprintf(stderr, "goopg stop: %v\n", err)
			return 1
		}
		if reply != "OK" {
			fmt.Fprintf(stderr, "goopg stop: unexpected reply %q\n", reply)
			return 1
		}
	}
	// Wait for the process to actually exit so a follow-up
	// `goopg start` doesn't race with the previous incarnation.
	deadline := time.Now().Add(time.Duration(*timeoutSec) * time.Second)
	for time.Now().Before(deadline) {
		if !control.ProcessAlive(pf.PID) {
			fmt.Fprintln(stdout, "goopg stop: server stopped")
			return 0
		}
		time.Sleep(50 * time.Millisecond)
	}
	fmt.Fprintf(stderr, "goopg stop: server did not exit within %ds\n", *timeoutSec)
	return 1
}

// runRestart is runRestartWithStarter wired to the real runStart. Split out
// so tests can inject a fake starter and verify the stop-then-start
// orchestration without blocking on a real foreground server.
func runRestart(args []string, stdout, stderr io.Writer) int {
	return runRestartWithStarter(args, stdout, stderr, runStart)
}

// runRestartWithStarter stops whatever instance owns -D's postmaster.pid (if
// any is actually alive), waits for it to exit, then hands off to start,
// exactly like the real runStart. Since v0's server always runs in the
// foreground (no postmaster fork/daemonize), a "restart" cannot spawn a
// background replacement the way pg_ctl does — instead the CLI process
// itself becomes the new server, matching the `stop` then `start` sequence
// an operator would otherwise run by hand.
func runRestartWithStarter(args []string, stdout, stderr io.Writer, start func([]string, io.Writer, io.Writer) int) int {
	fs := flag.NewFlagSet("restart", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory (required)")
	confPath := fs.String("config", "", "path to postgresql.conf (default: <datadir>/postgresql.conf, then built-in defaults)")
	addr := fs.String("listen", "", "TCP listen address (host:port); default: the stopped instance's own address, else 127.0.0.1:5432")
	hbaPath := fs.String("hba", "", "path to pg_hba.conf (default: <datadir>/pg_hba.conf, then built-in loopback-trust policy)")
	mode := fs.String("mode", "fast", "shutdown mode for the running instance, if any: smart|fast (graceful) | immediate")
	timeoutSec := fs.Int("t", 30, "seconds to wait for the running instance to stop")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg restart: -D <data-directory> is required")
		return 2
	}

	pf, err := control.ParsePIDFile(*dataDir)
	switch {
	case err == nil && control.ProcessAlive(pf.PID):
		stopCmd := "STOP"
		if strings.EqualFold(*mode, "immediate") {
			stopCmd = "STOPIMMEDIATE"
		}
		reply, sendErr := control.Send(pf.SocketPath, stopCmd, time.Duration(*timeoutSec)*time.Second)
		if sendErr != nil {
			fmt.Fprintf(stderr, "goopg restart: stop failed: %v\n", sendErr)
			return 1
		}
		if reply != "OK" {
			fmt.Fprintf(stderr, "goopg restart: stop failed: unexpected reply %q\n", reply)
			return 1
		}
		deadline := time.Now().Add(time.Duration(*timeoutSec) * time.Second)
		for time.Now().Before(deadline) && control.ProcessAlive(pf.PID) {
			time.Sleep(50 * time.Millisecond)
		}
		if control.ProcessAlive(pf.PID) {
			fmt.Fprintf(stderr, "goopg restart: server did not stop within %ds\n", *timeoutSec)
			return 1
		}
		if *addr == "" {
			*addr = pf.ListenAddr
		}
		fmt.Fprintln(stdout, "goopg restart: server stopped")
	case err == nil, errors.Is(err, os.ErrNotExist):
		// Either no postmaster.pid at all, or a stale one left behind by a
		// process that's already gone — nothing to stop, matches pg_ctl
		// restart's behavior when the server isn't running.
	default:
		fmt.Fprintf(stderr, "goopg restart: %v\n", err)
		return 1
	}
	if *addr == "" {
		*addr = "127.0.0.1:5432"
	}

	fmt.Fprintln(stdout, "goopg restart: starting new instance")
	startArgs := []string{"-D", *dataDir, "-listen", *addr}
	if *confPath != "" {
		startArgs = append(startArgs, "-config", *confPath)
	}
	if *hbaPath != "" {
		startArgs = append(startArgs, "-hba", *hbaPath)
	}
	return start(startArgs, stdout, stderr)
}

func runReload(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reload", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of the server to reload (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg reload: -D <data-directory> is required")
		return 2
	}
	pf, err := control.ParsePIDFile(*dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "goopg reload: server not running (no postmaster.pid)")
			return 1
		}
		fmt.Fprintf(stderr, "goopg reload: %v\n", err)
		return 1
	}
	// A server still in its startup phase (crash or archive recovery) has
	// written the lock file but not yet bound the control socket, so its
	// SocketPath line is empty: signal it directly, as pg_ctl reload always
	// does (kill(pid, SIGHUP)). Its startup-phase handler applies the reload.
	if pf.SocketPath == "" {
		if err := syscall.Kill(pf.PID, syscall.SIGHUP); err != nil {
			fmt.Fprintf(stderr, "goopg reload: could not send reload signal (PID: %d): %v\n", pf.PID, err)
			return 1
		}
		fmt.Fprintln(stdout, "goopg reload: configuration reload signalled")
		return 0
	}
	reply, err := control.Send(pf.SocketPath, "RELOAD", 5*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "goopg reload: %v\n", err)
		return 1
	}
	if reply != "OK" {
		fmt.Fprintf(stderr, "goopg reload: unexpected reply %q\n", reply)
		return 1
	}
	fmt.Fprintln(stdout, "goopg reload: configuration reload signalled")
	return 0
}

// runCheckpoint sends a CHECKPOINT request over the control
// socket. Same semantics as the SQL `CHECKPOINT` verb — a
// synchronous IMMEDIATE-speed checkpoint that returns once the
// marker is durable. The default 5-min timeout matches the upper
// end of typical bgwriter cycles; operators can extend it for
// big buffer pools.
func runCheckpoint(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("checkpoint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of the server to checkpoint (required)")
	timeoutSec := fs.Int("t", 300, "seconds to wait for the checkpoint to complete")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg checkpoint: -D <data-directory> is required")
		return 2
	}
	pf, err := control.ParsePIDFile(*dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "goopg checkpoint: server not running (no postmaster.pid)")
			return 1
		}
		fmt.Fprintf(stderr, "goopg checkpoint: %v\n", err)
		return 1
	}
	reply, err := control.Send(pf.SocketPath, "CHECKPOINT", time.Duration(*timeoutSec)*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "goopg checkpoint: %v\n", err)
		return 1
	}
	if reply != "OK" {
		fmt.Fprintf(stderr, "goopg checkpoint: %s\n", reply)
		return 1
	}
	fmt.Fprintln(stdout, "goopg checkpoint: complete")
	return 0
}

// runPromote sends a PROMOTE request over the control socket and
// blocks until the server confirms the standby has been drained,
// `standby.signal` removed, and the runtime flipped to primary
// mode. Default 5-min timeout matches `runCheckpoint`'s — promotion
// is bounded by `drainTimeout` (5s server-side), but the operator
// may have a deeper queue of WAL still in flight from the primary,
// so a generous client-side timeout is the safe default.
func runPromote(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("promote", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of the standby to promote (required)")
	timeoutSec := fs.Int("t", 300, "seconds to wait for the promotion to complete")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg promote: -D <data-directory> is required")
		return 2
	}
	pf, err := control.ParsePIDFile(*dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stderr, "goopg promote: server not running (no postmaster.pid)")
			return 1
		}
		fmt.Fprintf(stderr, "goopg promote: %v\n", err)
		return 1
	}
	reply, err := control.Send(pf.SocketPath, "PROMOTE", time.Duration(*timeoutSec)*time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "goopg promote: %v\n", err)
		return 1
	}
	if reply != "OK" {
		fmt.Fprintf(stderr, "goopg promote: %s\n", reply)
		return 1
	}
	fmt.Fprintln(stdout, "goopg promote: complete")
	return 0
}

func runStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of the server to inspect (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" {
		fmt.Fprintln(stderr, "goopg status: -D <data-directory> is required")
		return 2
	}
	pf, err := control.ParsePIDFile(*dataDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(stdout, "goopg status: not running")
			// Match pg_ctl status's "exit 3 = not running" semantics
			// so shell scripts can branch on the exit code.
			return 3
		}
		fmt.Fprintf(stderr, "goopg status: %v\n", err)
		return 1
	}
	if !control.ProcessAlive(pf.PID) {
		fmt.Fprintf(stdout, "goopg status: not running (stale postmaster.pid for pid %d)\n", pf.PID)
		return 3
	}
	// Best-effort liveness ping over the control socket. A failure
	// here means the process is up but unresponsive — distinguish
	// from "stopped" so operators can act differently.
	if reply, err := control.Send(pf.SocketPath, "PING", 2*time.Second); err == nil && reply == "OK" {
		fmt.Fprintf(stdout, "goopg status: running (pid %d, listen %s, started %s)\n",
			pf.PID, pf.ListenAddr, pf.StartedAt.Format(time.RFC3339))
		return 0
	}
	fmt.Fprintf(stdout, "goopg status: process %d alive but control socket %s not responding\n",
		pf.PID, pf.SocketPath)
	return 4
}

// version is the human-readable build tag for the goopg binary. The reported
// PostgreSQL-compatibility wire version is a separate concern and lives in
// the protocol layer (see docs/design/0001-architecture-overview.md).
const version = "0.0.0-dev"

func runVersion(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	fmt.Fprintf(stdout, "goopg %s\n", version)
	return 0
}

// walArchiver is the server's WAL archiver (nil before startup and in
// tools); its methods tolerate nil. M0149-0018a.
var walArchiver *xlog.Archiver

// stopArchiver ends the WAL archiver and waits for its final pass; a no-op
// until the archiver starts (M0149-0019a).
var stopArchiver = func() {}

// serverLogLevel is the server log's threshold.
var serverLogLevel = new(slog.LevelVar)

// applyLogMinMessages maps log_min_messages onto the server log's level:
// debug5..debug1 show the server's debug messages (elog DEBUG1..5), anything
// else keeps them hidden. goopg's INFO lines are PG's LOG messages, which
// every non-debug setting shows. M0149-0019a.
func applyLogMinMessages(registry *misc.Registry) {
	if strings.HasPrefix(strings.ToLower(stringGUC(registry, "log_min_messages", "warning")), "debug") {
		serverLogLevel.Set(slog.LevelDebug)
		return
	}
	serverLogLevel.Set(slog.LevelInfo)
}

// fatalShutdown stops the server after a FATAL during standby replay, as the
// postmaster shuts down when the startup process fails; set by goopg start.
var fatalShutdown = func() {}

// fileExists reports whether path names an existing file.
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// gucParameters reads the settings pg_control echoes.
func gucParameters(registry *misc.Registry) xlog.GUCParameters {
	return xlog.GUCParameters{
		MaxConnections:       int32(intGUC(registry, "max_connections", 100)),
		MaxWorkerProcesses:   int32(intGUC(registry, "max_worker_processes", 8)),
		MaxWalSenders:        int32(intGUC(registry, "max_wal_senders", 10)),
		MaxPreparedXacts:     int32(intGUC(registry, "max_prepared_transactions", 0)),
		MaxLocksPerXact:      int32(intGUC(registry, "max_locks_per_transaction", 64)),
		WalLevel:             walLevelEnum(stringGUC(registry, "wal_level", "replica")),
		WalLogHints:          boolGUC(registry, "wal_log_hints", false),
		TrackCommitTimestamp: boolGUC(registry, "track_commit_timestamp", false),
	}
}

// reportParameters is XLogReportParameters (xlog.c): when the server's
// settings differ from the ones pg_control records, the change is
// WAL-logged as XLOG_PARAMETER_CHANGE — always when wal_level changed,
// otherwise only when wal_level is above minimal (XLogIsNeeded) — and
// pg_control is updated. Standbys and archive recovery read the record:
// WAL generated with wal_level=minimal stops archive recovery. The
// checkpointer echoes the same values at every checkpoint. M0149-0020.
func reportParameters(rt *initdb.Runtime, registry *misc.Registry, logger *slog.Logger) error {
	p := gucParameters(registry)
	if rt.Checkpointer != nil {
		rt.Checkpointer.SetGUCParams(p)
	}
	if rt.DataDir == "" || rt.WAL == nil {
		return nil
	}
	cd, err := control.ReadControlFile(rt.DataDir)
	if err != nil || cd == nil {
		return nil
	}
	same := cd.WalLevel == uint32(p.WalLevel) && cd.WalLogHints == p.WalLogHints &&
		cd.MaxConnections == uint32(p.MaxConnections) && cd.MaxWorkerProcesses == uint32(p.MaxWorkerProcesses) &&
		cd.MaxWalSenders == uint32(p.MaxWalSenders) && cd.MaxPreparedXacts == uint32(p.MaxPreparedXacts) &&
		cd.MaxLocksPerXact == uint32(p.MaxLocksPerXact) && cd.TrackCommitTimestamp == p.TrackCommitTimestamp
	if same {
		return nil
	}
	if cd.WalLevel != uint32(p.WalLevel) || p.WalLevel >= 1 {
		rec, err := xlog.EncodeParameterChangePG(p)
		if err != nil {
			return fmt.Errorf("encode parameter change record: %w", err)
		}
		_, end, err := rt.WAL.Append(rec)
		if err != nil {
			return fmt.Errorf("write parameter change record: %w", err)
		}
		if err := rt.WAL.FlushUpTo(end); err != nil {
			return fmt.Errorf("flush parameter change record: %w", err)
		}
	}
	if err := control.UpdateControlFile(rt.DataDir, func(c *control.ControlFileData) {
		c.WalLevel = uint32(p.WalLevel)
		c.WalLogHints = p.WalLogHints
		c.MaxConnections = uint32(p.MaxConnections)
		c.MaxWorkerProcesses = uint32(p.MaxWorkerProcesses)
		c.MaxWalSenders = uint32(p.MaxWalSenders)
		c.MaxPreparedXacts = uint32(p.MaxPreparedXacts)
		c.MaxLocksPerXact = uint32(p.MaxLocksPerXact)
		c.TrackCommitTimestamp = p.TrackCommitTimestamp
	}); err != nil {
		return fmt.Errorf("update pg_control parameters: %w", err)
	}
	logger.Debug("parameter change WAL-logged", "wal_level", p.WalLevel)
	return nil
}

// archiveReplayHooks is archive recovery's xact_redo side: commit/abort
// stamping (archiveXactHook) and the two-phase bookkeeping the standby's
// replayer does — a replayed PREPARE leaves a prepared transaction
// (PrepareRedoAdd) that the promoted server can still commit or roll back,
// and COMMIT/ABORT PREPARED replay drops it (PrepareRedoRemove). M0149-0024.
func archiveReplayHooks(rt *initdb.Runtime, logger *slog.Logger) xlog.ArchiveReplayHooks {
	h := xlog.ArchiveReplayHooks{Xact: archiveXactHook(rt)}
	if rt == nil || rt.TxnMgr == nil {
		return h
	}
	txnMgr := rt.TxnMgr
	h.Prepare = func(endLSN uint64, state []byte) {
		st, err := xlog.ParseTwoPhaseState(state)
		if err != nil {
			logger.Warn("archive recovery: unreadable prepare record", "err", err)
			return
		}
		txnMgr.RegisterPrepared(transam.PreparedXact{
			XID: st.XID, Subxacts: st.Subxacts, GID: st.GID, State: state, PrepareEndLSN: endLSN,
		})
	}
	h.PreparedFinish = func(xid storage.TransactionID) {
		if txnMgr.TakeTwoPhase(xid) {
			txnMgr.RemoveTwoPhaseFile(xid)
		}
	}
	return h
}

// archiveXactHook stamps archive recovery's replayed commits and aborts into
// the live transaction manager, as the standby's replay hook does: initdb.Open
// swept every xid below pg_control's nextXid it had no outcome for to aborted,
// and a low-level backup's pg_control can be later than the WAL it replays
// (M0149-0021).
func archiveXactHook(rt *initdb.Runtime) func(xid storage.TransactionID, committed bool) {
	if rt == nil || rt.TxnMgr == nil {
		return nil
	}
	txnMgr := rt.TxnMgr
	return func(xid storage.TransactionID, committed bool) {
		if committed {
			txnMgr.ReplayXactCommit(xid)
		} else {
			txnMgr.ReplayXactAbort(xid)
		}
	}
}

// reportStartupFatal logs a startup FATAL (with its DETAIL when it has one)
// to the server log and stderr.
func reportStartupFatal(err error, logger *slog.Logger, stderr io.Writer) {
	msg, detail := err.Error(), ""
	var fatal *xlog.RestoreFatalError
	if errors.As(err, &fatal) {
		msg, detail = fatal.Msg, fatal.Detail
	}
	if detail != "" {
		logger.Log(context.Background(), xlog.LogLevelFatal, msg, "detail", detail)
		fmt.Fprintf(stderr, "goopg start: FATAL:  %s\nDETAIL:  %s\n", msg, detail)
		return
	}
	logger.Log(context.Background(), xlog.LogLevelFatal, msg)
	fmt.Fprintf(stderr, "goopg start: FATAL:  %s\n", msg)
}
