// Command jit-bench is the measuring client of scripts/jit-bench.sh. It runs
// the TPC-H or TPC-DS queries over ONE persistent connection and compares the
// JIT settings ("arms") with each other: the arms alternate per run in the
// same session, so that server age, cache and session state are equal.
//
// Per query: one warm-up run (arm off, not counted; two for short queries), then -runs rounds of all
// arms in rotating order, then one EXPLAIN (ANALYZE, FORMAT JSON) per arm for
// the JIT block. Only the query itself is timed, from sending it until the last
// row has been read; SET statements, sorting and hashing are outside.
//
// Exit codes: 0 fine, 1 result mismatch or query error, 2 usage, 4 connection
// lost or setup failed.
package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/goopg/goopg/internal/testutil/tpch"
)

// armSettings are applied completely before every run, so no arm inherits
// anything from the previous one.
var armSettings = map[string]string{
	"off":         "SET jit = off; RESET jit_above_cost; RESET jit_inline_above_cost; RESET jit_optimize_above_cost",
	"on":          "SET jit = on; RESET jit_above_cost; RESET jit_inline_above_cost; RESET jit_optimize_above_cost",
	"force":       "SET jit = on; SET jit_above_cost = 0; SET jit_inline_above_cost = 0; SET jit_optimize_above_cost = 0",
	"force-wait":  "SET jit = on; SET jit_above_cost = 0; SET jit_inline_above_cost = 0; SET jit_optimize_above_cost = 0",
	"force-noopt": "SET jit = on; SET jit_above_cost = 0; SET jit_inline_above_cost = -1; SET jit_optimize_above_cost = -1",
}

type statement struct {
	sql string
	// noLimit is the statement without its final LIMIT, or "" if it has none.
	noLimit string
}

type query struct {
	name  string
	stmts []statement
}

type armResult struct {
	ms        []float64
	functions int64
	jitMS     float64
	explained bool
	kernels   int    // that ran, over all runs (newKernels)
	failed    string // TIMEOUT or ERROR
}

type queryResult struct {
	name  string
	arms  map[string]*armResult
	notes []string
	// skipped is set when the warm-up run failed: there is nothing to compare.
	skipped string
}

func (r *queryResult) note(format string, args ...any) {
	n := fmt.Sprintf(format, args...)
	for _, have := range r.notes {
		if have == n {
			return
		}
	}
	r.notes = append(r.notes, n)
}

type bench struct {
	db         *sql.DB
	conn       *sql.Conn
	timeout    time.Duration
	serial     bool
	arms       []string
	runs       int
	explainDir string
	tsv        *os.File
	serverLog  *os.File // for counting kernels, or nil
	mismatch   int
	queryError int
}

// errLost reports that the connection is unusable and the benchmark cannot go on.
var errLost = errors.New("connection lost")

func main() {
	host := flag.String("host", "127.0.0.1", "server host")
	port := flag.Int("port", 0, "server port")
	db := flag.String("db", "", "database")
	user := flag.String("user", "postgres", "user")
	password := flag.String("password", "", "password")
	workload := flag.String("workload", "", "tpch or tpcds")
	queryDir := flag.String("query-dir", "", "directory of the TPC-DS query<N>.sql files")
	queries := flag.String("queries", "", "query numbers, e.g. 1,6,10-12 (empty = all)")
	runs := flag.Int("runs", 5, "measured runs per query and arm")
	arms := flag.String("arms", "off,on,force", "arms; must contain off")
	serial := flag.Bool("serial", false, "SET max_parallel_workers_per_gather = 0")
	timeout := flag.Duration("timeout", 120*time.Second, "statement_timeout")
	out := flag.String("out", "", "output directory")
	title := flag.String("title", "", "title of the markdown report")
	minKernels := flag.String("min-kernels", "", "count the kernels that run, from server.log in -out; at least \"queries,kernels\" of force-wait must have some")
	checkOnly := flag.Bool("check", false, "only check the arguments")
	var info multiFlag
	flag.Var(&info, "info", "line for the header of the report (repeatable)")
	flag.Parse()

	b := &bench{runs: *runs, serial: *serial, timeout: *timeout, arms: strings.Split(*arms, ",")}
	seen := map[string]bool{}
	for _, a := range b.arms {
		if armSettings[a] == "" || seen[a] {
			usage("unknown or repeated arm %q", a)
		}
		seen[a] = true
	}
	if !seen["off"] || *runs < 1 || *timeout < time.Second || *out == "" {
		usage("need arm off, runs >= 1, timeout >= 1s and -out")
	}
	var minQueries, minRuns int
	if *minKernels != "" {
		if _, err := fmt.Sscanf(*minKernels, "%d,%d", &minQueries, &minRuns); err != nil {
			usage("-min-kernels %q: %v", *minKernels, err)
		}
	}
	list, err := loadQueries(*workload, *queryDir, *queries)
	if err != nil {
		usage("%v", err)
	}
	if *checkOnly {
		return
	}

	if *minKernels != "" {
		if b.serverLog, err = os.Open(filepath.Join(*out, "server.log")); err != nil {
			fatal("%v", err)
		}
		defer b.serverLog.Close()
	}
	b.explainDir = filepath.Join(*out, "explain")
	if err := os.MkdirAll(b.explainDir, 0o755); err != nil {
		fatal("%v", err)
	}
	if b.tsv, err = os.Create(filepath.Join(*out, "raw.tsv")); err != nil {
		fatal("%v", err)
	}
	defer b.tsv.Close()
	fmt.Fprintln(b.tsv, "query\tkind\tarm\trun\tposition\tstatus\tclient_ms\trows\tdigest\tplanning_ms\texecution_ms\tjit_functions\tjit_ms\tjit_generation_ms\tjit_inlining_ms\tjit_optimization_ms\tjit_emission_ms\tdetail")

	dsn := fmt.Sprintf("host=%s port=%d dbname=%s user=%s password='%s' sslmode=disable application_name=jit-bench connect_timeout=30",
		*host, *port, *db, *user, *password)
	if b.db, err = sql.Open("postgres", dsn); err != nil {
		fatal("%v", err)
	}
	b.db.SetMaxOpenConns(1)
	if err := b.connect(); err != nil {
		fatal("connect: %v", err)
	}
	if err := b.exec("RESET jit; RESET jit_above_cost; RESET jit_inline_above_cost; RESET jit_optimize_above_cost"); err != nil {
		fatal("RESET: %v", err)
	}
	var settings []string
	for _, s := range []string{"server_version", "shared_buffers", "work_mem", "max_parallel_workers_per_gather", "jit",
		"jit_above_cost", "jit_inline_above_cost", "jit_optimize_above_cost", "autovacuum"} {
		v := "?"
		_ = b.conn.QueryRowContext(context.Background(), "SHOW "+s).Scan(&v)
		settings = append(settings, s+" = "+v)
	}
	info = append(info, "server defaults: "+strings.Join(settings, ", "))

	needView := false
	for _, q := range list {
		needView = needView || (*workload == "tpch" && q.name == "Q15")
	}
	if needView {
		if err := b.exec(tpch.Queries()[15]); err != nil {
			fatal("create view for Q15: %v", err)
		}
	}

	var results []*queryResult
	lost := false
	for i, q := range list {
		r, err := b.runQuery(i, q)
		results = append(results, r)
		b.progress(i, len(list), r)
		if err != nil {
			fmt.Fprintf(os.Stderr, "jit-bench: %s: %v\n", q.name, err)
			lost = true
			break
		}
	}
	if needView && !lost {
		_ = b.exec("DROP VIEW IF EXISTS revenue0")
	}

	md := b.report(*title, info, results)
	if lost {
		md += "\n**INCOMPLETE: the connection to the server was lost.**\n"
	}
	tooFew := false
	if b.serverLog != nil {
		queries, kernels := 0, 0
		for _, r := range results {
			if ar := r.arms["force-wait"]; ar.kernels > 0 {
				queries, kernels = queries+1, kernels+ar.kernels
			}
		}
		kernels /= b.runs
		tooFew = queries < minQueries || kernels < minRuns
		md += fmt.Sprintf("\n- Kernels that ran in the queries themselves, without EXPLAIN: %d per run, in %d of %d queries; required %d in %d\n",
			kernels, queries, len(results), minRuns, minQueries)
	}
	if err := os.WriteFile(filepath.Join(*out, "report.md"), []byte(md), 0o644); err != nil {
		fatal("%v", err)
	}
	fmt.Print(md)
	switch {
	case lost:
		os.Exit(4)
	case b.mismatch > 0 || b.queryError > 0:
		fmt.Fprintf(os.Stderr, "jit-bench: FAILED: %d result mismatch(es), %d query error(s)\n", b.mismatch, b.queryError)
		os.Exit(1)
	case tooFew:
		fmt.Fprintln(os.Stderr, "jit-bench: FAILED: too few kernels ran, equal results prove little")
		os.Exit(1)
	}
}

// connect opens the one session of the benchmark.
func (b *bench) connect() error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var err error
	if b.conn, err = b.db.Conn(ctx); err != nil {
		return err
	}
	if err := b.exec(fmt.Sprintf("SET statement_timeout = %d", b.timeout.Milliseconds())); err != nil {
		return err
	}
	if b.serial {
		if err := b.exec("SET max_parallel_workers_per_gather = 0"); err != nil {
			return err
		}
	}
	// Load the JIT library of this backend now, not in the first measured run.
	if err := b.exec(armSettings["force"]); err != nil {
		return err
	}
	_, err = b.fetch("SELECT count(*) FROM pg_class WHERE relpages > 1")
	return err
}

func (b *bench) exec(stmt string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := b.conn.ExecContext(ctx, stmt)
	return err
}

type resultSet struct {
	ms   float64
	rows []string
}

// fetch runs one statement and reads all rows. The time ends with the last row.
func (b *bench) fetch(stmt string) (resultSet, error) {
	var rs resultSet
	// The server ends the statement itself; this is only for a server that hangs.
	ctx, cancel := context.WithTimeout(context.Background(), b.timeout+60*time.Second)
	defer cancel()
	start := time.Now()
	rows, err := b.conn.QueryContext(ctx, stmt)
	if err != nil {
		return rs, classify(ctx, err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return rs, err
	}
	isFloat := make([]bool, len(types))
	raw := make([]sql.RawBytes, len(types))
	ptr := make([]any, len(types))
	for i, t := range types {
		n := t.DatabaseTypeName()
		isFloat[i] = n == "FLOAT8" || n == "FLOAT4"
		ptr[i] = &raw[i]
	}
	var sb strings.Builder
	for rows.Next() {
		if err := rows.Scan(ptr...); err != nil {
			return rs, err
		}
		sb.Reset()
		for i, v := range raw {
			switch {
			case v == nil:
				sb.WriteString("\x00NULL")
			case isFloat[i]:
				sb.WriteString(canonFloat(string(v)))
			default:
				sb.Write(v)
			}
			sb.WriteByte(0x1f)
		}
		rs.rows = append(rs.rows, sb.String())
	}
	if err := rows.Err(); err != nil {
		return rs, classify(ctx, err)
	}
	rs.ms = float64(time.Since(start).Microseconds()) / 1000
	return rs, nil
}

// canonFloat rounds to 12 digits: the order of additions in a parallel plan
// changes the last ones. Numeric values are exact and are compared exactly.
func canonFloat(s string) string {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	return strconv.FormatFloat(f, 'g', 12, 64)
}

var errTimeout = errors.New("TIMEOUT")

func classify(ctx context.Context, err error) error {
	var pe *pq.Error
	if errors.As(err, &pe) {
		if ctx.Err() != nil {
			return fmt.Errorf("%w: statement_timeout did not end the statement", errLost)
		}
		if pe.Code == "57014" {
			return errTimeout
		}
		return err
	}
	return fmt.Errorf("%w: %v", errLost, err)
}

// runArm runs all statements of q under one arm; noLimit removes the final LIMITs.
func (b *bench) runArm(q query, arm string, noLimit bool) (ms float64, rows int, digest string, err error) {
	if err := b.exec(armSettings[arm]); err != nil {
		return 0, 0, "", fmt.Errorf("%w: SET: %v", errLost, err)
	}
	var sets []resultSet
	for _, s := range q.stmts {
		text := s.sql
		if noLimit && s.noLimit != "" {
			text = s.noLimit
		}
		rs, err := b.fetch(text)
		if err != nil {
			return 0, 0, "", err
		}
		ms += rs.ms
		rows += len(rs.rows)
		sets = append(sets, rs)
	}
	h := sha256.New()
	for _, rs := range sets {
		sort.Strings(rs.rows)
		for _, r := range rs.rows {
			h.Write([]byte(r))
			h.Write([]byte{0x1e})
		}
		h.Write([]byte{0x1d})
	}
	return ms, rows, hex.EncodeToString(h.Sum(nil))[:16], nil
}

func statusOf(err error) string {
	switch {
	case err == nil:
		return "OK"
	case errors.Is(err, errTimeout):
		return "TIMEOUT"
	default:
		return "ERROR"
	}
}

func oneLine(err error) string {
	if err == nil {
		return ""
	}
	return strings.Join(strings.Fields(err.Error()), " ")
}

func (b *bench) logRun(q, kind, arm string, run, pos int, ms float64, rows int, digest string, err error) {
	fmt.Fprintf(b.tsv, "%s\t%s\t%s\t%d\t%d\t%s\t%.3f\t%d\t%s\t\t\t\t\t\t\t\t\t%s\n", q, kind, arm, run, pos, statusOf(err), ms, rows, digest, oneLine(err))
}

// runQuery measures one query. An error is returned only if the session is lost.
func (b *bench) runQuery(index int, q query) (*queryResult, error) {
	r := &queryResult{name: q.name, arms: map[string]*armResult{}}
	for _, a := range b.arms {
		r.arms[a] = &armResult{}
	}
	ms, rows, want, err := b.runArm(q, "off", false)
	b.logRun(q.name, "warmup", "off", 0, 0, ms, rows, want, err)
	if err != nil {
		r.skipped = statusOf(err)
		r.note("warm-up: %s", oneLine(err))
		if errors.Is(err, errLost) {
			return r, err
		}
		if !errors.Is(err, errTimeout) {
			b.queryError++
		}
		return r, nil
	}
	if ms < 2000 {
		// goopg caches a plan at the second execution of a text. Without this, the
		// arm that comes first in round 1 would pay for planning, which matters
		// for short queries; in long ones it is lost in the noise.
		ms, rows, digest, err := b.runArm(q, "off", false)
		b.logRun(q.name, "warmup", "off", 0, 0, ms, rows, digest, err)
		if errors.Is(err, errLost) {
			return r, err
		}
	}

	differs := map[string]bool{}
	for run := 1; run <= b.runs; run++ {
		for pos := range b.arms {
			arm := b.arms[(index+run+pos)%len(b.arms)]
			ar := r.arms[arm]
			if ar.failed != "" {
				continue
			}
			b.newKernels()
			ms, rows, digest, err := b.runArm(q, arm, false)
			ar.kernels += b.newKernels()
			b.logRun(q.name, "run", arm, run, pos+1, ms, rows, digest, err)
			if err != nil {
				ar.failed = statusOf(err)
				r.note("%s: %s", arm, oneLine(err))
				if errors.Is(err, errLost) {
					return r, err
				}
				if !errors.Is(err, errTimeout) {
					b.queryError++
				}
				continue
			}
			ar.ms = append(ar.ms, ms)
			if digest != want {
				differs[arm] = true
			}
		}
	}
	if len(differs) > 0 {
		if err := b.judgeDifference(q, r, differs); err != nil {
			return r, err
		}
	}
	for _, arm := range b.arms {
		if r.arms[arm].failed != "" {
			continue
		}
		if err := b.explain(q, r, arm); err != nil {
			return r, err
		}
	}
	return r, nil
}

// newKernels is the number of operators that have ended since the last call and had a
// kernel, from the messages of scanJit and nlJit in the server's log.
func (b *bench) newKernels() int {
	if b.serverLog == nil {
		return 0
	}
	text, err := io.ReadAll(b.serverLog) // from where the last call stopped
	if err != nil {
		fatal("server.log: %v", err)
	}
	return strings.Count(string(text), "\"JIT kernel of a ")
}

// judgeDifference decides whether different digests are wrong results. A LIMIT
// that cuts through equal sort keys may return any of the tied rows; then the
// results without the LIMIT must be equal. Everything else is a mismatch, also
// if that check cannot be completed.
func (b *bench) judgeDifference(q query, r *queryResult, differs map[string]bool) error {
	names := make([]string, 0, len(differs))
	for a := range differs {
		names = append(names, a)
	}
	sort.Strings(names)
	limited := false
	for _, s := range q.stmts {
		limited = limited || s.noLimit != ""
	}
	if !limited {
		b.mismatch++
		r.note("**MISMATCH** (%s)", strings.Join(names, ", "))
		return nil
	}
	want := ""
	for _, arm := range b.arms {
		ms, rows, digest, err := b.runArm(q, arm, true)
		b.logRun(q.name, "nolimit", arm, 0, 0, ms, rows, digest, err)
		if errors.Is(err, errLost) {
			return err
		}
		if want == "" {
			want = digest
		}
		if err != nil || digest != want {
			b.mismatch++
			r.note("**MISMATCH** (%s; without LIMIT: %s %s)", strings.Join(names, ", "), arm, statusOf(err))
			return nil
		}
	}
	r.note("ties at LIMIT, equal without it")
	return nil
}

type explainDoc struct {
	Planning  float64 `json:"Planning Time"`
	Execution float64 `json:"Execution Time"`
	JIT       *struct {
		Functions int64 `json:"Functions"`
		Timing    struct {
			Generation   json.RawMessage `json:"Generation"`
			Inlining     float64         `json:"Inlining"`
			Optimization float64         `json:"Optimization"`
			Emission     float64         `json:"Emission"`
			Total        float64         `json:"Total"`
		} `json:"Timing"`
	} `json:"JIT"`
}

// generationMS reads "Generation", an object {Deform, Total} since PG 17.
func generationMS(raw json.RawMessage) float64 {
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return f
	}
	var o struct{ Total float64 }
	_ = json.Unmarshal(raw, &o)
	return o.Total
}

func (b *bench) explain(q query, r *queryResult, arm string) error {
	if err := b.exec(armSettings[arm]); err != nil {
		return fmt.Errorf("%w: SET: %v", errLost, err)
	}
	ar := r.arms[arm]
	var functions int64
	var plan, exe, total, gen, inl, opt, emit float64
	var text strings.Builder
	fail := func(err error) error {
		fmt.Fprintf(b.tsv, "%s\texplain\t%s\t0\t0\t%s\t\t\t\t\t\t\t\t\t\t\t\t%s\n", q.name, arm, statusOf(err), oneLine(err))
		r.note("EXPLAIN %s: %s", arm, oneLine(err))
		if errors.Is(err, errLost) {
			return err
		}
		return nil
	}
	for _, s := range q.stmts {
		rs, err := b.fetch("EXPLAIN (ANALYZE, FORMAT JSON) " + s.sql)
		if err != nil {
			return fail(err)
		}
		var one strings.Builder
		for _, line := range rs.rows {
			one.WriteString(strings.TrimSuffix(line, "\x1f"))
			one.WriteByte('\n')
		}
		text.WriteString(one.String())
		var docs []explainDoc
		if err := json.Unmarshal([]byte(one.String()), &docs); err != nil || len(docs) != 1 {
			return fail(fmt.Errorf("cannot read the JSON plan: %v", err))
		}
		d := docs[0]
		plan += d.Planning
		exe += d.Execution
		if d.JIT != nil {
			functions += d.JIT.Functions
			total += d.JIT.Timing.Total
			gen += generationMS(d.JIT.Timing.Generation)
			inl += d.JIT.Timing.Inlining
			opt += d.JIT.Timing.Optimization
			emit += d.JIT.Timing.Emission
		}
	}
	ar.explained, ar.functions, ar.jitMS = true, functions, total
	fmt.Fprintf(b.tsv, "%s\texplain\t%s\t0\t0\tOK\t\t\t\t%.3f\t%.3f\t%d\t%.3f\t%.3f\t%.3f\t%.3f\t%.3f\t\n",
		q.name, arm, plan, exe, functions, total, gen, inl, opt, emit)
	return os.WriteFile(filepath.Join(b.explainDir, q.name+"-"+arm+".json"), []byte(text.String()), 0o644)
}

func (b *bench) progress(i, n int, r *queryResult) {
	line := fmt.Sprintf("[%d/%d] %s", i+1, n, r.name)
	if r.skipped != "" {
		line += " " + r.skipped
	}
	for _, a := range b.arms {
		if ar := r.arms[a]; len(ar.ms) > 0 && ar.failed == "" {
			line += fmt.Sprintf(" %s=%.1fms", a, minOf(ar.ms))
		}
	}
	if len(r.notes) > 0 {
		line += " (" + strings.Join(r.notes, "; ") + ")"
	}
	fmt.Fprintln(os.Stderr, line)
}

func minOf(v []float64) float64 {
	m := v[0]
	for _, x := range v {
		m = math.Min(m, x)
	}
	return m
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if n := len(s); n%2 == 0 {
		return (s[n/2-1] + s[n/2]) / 2
	}
	return s[len(s)/2]
}

func (b *bench) report(title string, info []string, results []*queryResult) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# %s\n\n", title)
	for _, l := range info {
		fmt.Fprintf(&sb, "- %s\n", l)
	}
	mode := "parallel (server default)"
	if b.serial {
		mode = "serial (max_parallel_workers_per_gather = 0)"
	}
	fmt.Fprintf(&sb, "- mode = %s, runs = %d, statement_timeout = %s\n", mode, b.runs, b.timeout)
	sb.WriteString("- times are client-side in ms, with planning (goopg reuses its cached plan); ratio = min / min off; functions and JIT ms are from one extra\n" +
		"  EXPLAIN ANALYZE and are sums over leader and workers\n")
	for _, arm := range b.arms {
		if arm != "off" {
			b.armTable(&sb, arm, results)
		}
	}
	return sb.String()
}

func (b *bench) armTable(sb *strings.Builder, arm string, results []*queryResult) {
	fmt.Fprintf(sb, "\n## `%s` against `off`\n\n", arm)
	fmt.Fprintf(sb, "| Query | off min | off median | %s min | ratio | functions | JIT ms | Notes |\n|---|---:|---:|---:|---:|---:|---:|---|\n", arm)
	var offSum, armSum, jitSum, logSum float64
	var functions int64
	var n, withJIT int
	var slower, faster, left []string
	for _, r := range results {
		off, on := r.arms["off"], r.arms[arm]
		notes := strings.ReplaceAll(strings.Join(r.notes, "; "), "|", "\\|")
		fn, jm := "-", "-"
		if on.explained {
			fn, jm = strconv.FormatInt(on.functions, 10), fmt.Sprintf("%.1f", on.jitMS)
		}
		cell := func(a *armResult, f func([]float64) float64) string {
			switch {
			case r.skipped != "":
				return r.skipped
			case a.failed != "":
				return a.failed
			case len(a.ms) == 0:
				return "-"
			}
			return fmt.Sprintf("%.1f", f(a.ms))
		}
		ratio := "-"
		if r.skipped == "" && off.failed == "" && on.failed == "" && len(off.ms) > 0 && len(on.ms) > 0 {
			o, a := minOf(off.ms), minOf(on.ms)
			q := a / math.Max(o, 0.001)
			ratio = fmt.Sprintf("%.3f", q)
			offSum += o
			armSum += a
			logSum += math.Log(math.Max(q, 1e-6))
			jitSum += on.jitMS
			functions += on.functions
			n++
			if on.functions > 0 {
				withJIT++
			}
			if q > 1.05 {
				slower = append(slower, fmt.Sprintf("%s (%.2f)", r.name, q))
			}
			if q < 0.95 {
				faster = append(faster, fmt.Sprintf("%s (%.2f)", r.name, q))
			}
		} else {
			left = append(left, r.name)
		}
		fmt.Fprintf(sb, "| %s | %s | %s | %s | %s | %s | %s | %s |\n",
			r.name, cell(off, minOf), cell(off, median), cell(on, minOf), ratio, fn, jm, notes)
	}
	list := func(v []string) string {
		if len(v) == 0 {
			return "none"
		}
		return strconv.Itoa(len(v)) + ": " + strings.Join(v, ", ")
	}
	sb.WriteString("\n")
	if n > 0 {
		fmt.Fprintf(sb, "- Total of %d queries (sum of min): off %.1f ms, %s %.1f ms, ratio %.3f; %d functions, JIT %.1f ms\n",
			n, offSum, arm, armSum, armSum/math.Max(offSum, 0.001), functions, jitSum)
		fmt.Fprintf(sb, "- Geometric mean of the ratios: %.3f\n", math.Exp(logSum/float64(n)))
	}
	fmt.Fprintf(sb, "- Slower than 1.05x: %s\n", list(slower))
	fmt.Fprintf(sb, "- Faster than 0.95x: %s\n", list(faster))
	fmt.Fprintf(sb, "- Not in the totals (timeout or error): %s\n", list(left))
	fmt.Fprintf(sb, "- Queries that used JIT: %d of %d\n", withJIT, n)
	if withJIT == 0 {
		fmt.Fprintf(sb, "- **No query used JIT in this arm: this table says nothing about JIT.**\n")
	}
}

// loadQueries returns the queries in numeric order.
func loadQueries(workload, dir, spec string) ([]query, error) {
	maxQ := map[string]int{"tpch": 22, "tpcds": 99}[workload]
	if maxQ == 0 {
		return nil, fmt.Errorf("unknown workload %q", workload)
	}
	numbers, err := parseSpec(spec, maxQ)
	if err != nil {
		return nil, err
	}
	bank := tpch.Queries()
	bank[15] = tpch.Q15MainSelect() // the view is created before the first run
	var out []query
	for _, n := range numbers {
		text := bank[n]
		if workload == "tpcds" {
			raw, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("query%d.sql", n)))
			if err != nil {
				return nil, err
			}
			text = string(raw)
		}
		q := query{name: fmt.Sprintf("Q%d", n)}
		for _, s := range splitStatements(text) {
			st := statement{sql: s}
			if loc := finalLimit.FindStringIndex(s); loc != nil {
				st.noLimit = s[:loc[0]]
			}
			q.stmts = append(q.stmts, st)
		}
		if len(q.stmts) == 0 {
			return nil, fmt.Errorf("Q%d: no statement", n)
		}
		out = append(out, q)
	}
	return out, nil
}

var finalLimit = regexp.MustCompile(`(?i)\s+limit\s+\d+\s*$`)

func parseSpec(spec string, maxQ int) ([]int, error) {
	if spec == "" {
		spec = fmt.Sprintf("1-%d", maxQ)
	}
	set := map[int]bool{}
	for _, part := range strings.Split(spec, ",") {
		lo, hi, isRange := strings.Cut(strings.TrimSpace(part), "-")
		if !isRange {
			hi = lo
		}
		a, err1 := strconv.Atoi(lo)
		z, err2 := strconv.Atoi(hi)
		if err1 != nil || err2 != nil || a < 1 || z > maxQ || a > z {
			return nil, fmt.Errorf("bad query list %q (1-%d)", spec, maxQ)
		}
		for ; a <= z; a++ {
			set[a] = true
		}
	}
	out := make([]int, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

// splitStatements splits at semicolons outside of quotes and drops -- comments.
func splitStatements(text string) []string {
	var out []string
	var sb strings.Builder
	flush := func() {
		if s := strings.TrimSpace(sb.String()); s != "" {
			out = append(out, s)
		}
		sb.Reset()
	}
	var quote byte
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == '-' && i+1 < len(text) && text[i+1] == '-':
			for i < len(text) && text[i] != '\n' {
				i++
			}
			c = '\n'
		case c == ';':
			flush()
			continue
		}
		sb.WriteByte(c)
	}
	flush()
	return out
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, "; ") }
func (m *multiFlag) Set(s string) error { *m = append(*m, s); return nil }

func usage(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "jit-bench: "+format+"\n", args...)
	os.Exit(2)
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "jit-bench: "+format+"\n", args...)
	os.Exit(4)
}
