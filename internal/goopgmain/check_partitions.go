package goopgmain

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
)

// runCheckPartitions looks for partitioned tables whose bounds or rows older
// versions left in a bad state, see docs/reference/partition-upgrade.md. It runs
// a server for the data directory that only it can connect to. The exit status
// is 0 if nothing is wrong (any more), 1 if something is, 2 for a failure.
func runCheckPartitions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("check-partitions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("D", "", "data directory of a stopped server (required)")
	user := fs.String("U", "postgres", "superuser to work as")
	c := &partitionChecker{out: stdout}
	fs.BoolVar(&c.move, "move", false, "move rows to the partitions they belong into")
	fs.BoolVar(&c.convert, "convert", false, "write the bounds of older versions in PostgreSQL's form")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *dataDir == "" || fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: goopg check-partitions -D <data-directory> [--move] [--convert] [-U user]")
		return 2
	}
	for _, f := range []string{"standby.signal", "recovery.signal"} {
		if fileExists(filepath.Join(*dataDir, f)) {
			fmt.Fprintf(stderr, "goopg check-partitions: \"%s\" is a standby or being recovered; check its primary\n", *dataDir)
			return 2
		}
	}
	if err := c.run(*dataDir, *user); err != nil {
		fmt.Fprintf(stderr, "goopg check-partitions: %v\n", err)
		return 2
	}
	switch {
	case c.bad > 0:
		fmt.Fprintf(stdout, "%d partitioned tables have problems\n", c.bad)
		return 1
	case c.old > 0:
		fmt.Fprintf(stdout, "no misplaced rows; %d tables are in an old form, which --convert changes\n", c.old)
	default:
		fmt.Fprintln(stdout, "no problems found")
	}
	return 0
}

// logBuffer keeps what the server logs, for the case that it does not start.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type partitionChecker struct {
	out           io.Writer
	move, convert bool
	bad, old      int

	ctx  context.Context
	conn *client.Conn
	db   string
}

func (c *partitionChecker) run(dataDir, user string) (err error) {
	// Its permissions keep others from the socket.
	dir, err := os.MkdirTemp("", "goopg-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	hba := filepath.Join(dir, "hba")
	if err := os.WriteFile(hba, []byte("local all all trust\n"), 0o600); err != nil {
		return err
	}
	const port = "5432" // part of the name of the socket only
	log := &logBuffer{}
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	os.Setenv("GOOPG_PPROF_ADDR", "none")
	executor.PartitionMaintenance = true
	exited := make(chan int, 1)
	go func() {
		exited <- runStart([]string{"-D", dataDir, "-listen", "127.0.0.1:" + port, "-hba", hba,
			"-c", "listen_addresses=", "-c", "unix_socket_directories=" + dir, "-c", "unix_socket_permissions=0700",
			"-c", "autovacuum=off", "-c", "max_logical_replication_workers=0", "-c", "logging_collector=off"}, log, log)
	}()

	var cancel context.CancelFunc
	c.ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	connect := func(db string) (*client.Conn, error) {
		return client.Connect(c.ctx, []client.KV{{Key: "host", Value: dir}, {Key: "port", Value: port}, {Key: "user", Value: user},
			{Key: "dbname", Value: db}, {Key: "application_name", Value: "goopg check-partitions"}})
	}
	socket := filepath.Join(dir, ".s.PGSQL."+port)
	for !fileExists(socket) {
		select {
		case <-exited:
			return fmt.Errorf("the server did not start:\n%s", log)
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer func() {
		// The same shutdown as for "goopg stop", with its checkpoint.
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
		if code := <-exited; code != 0 && err == nil {
			err = fmt.Errorf("the server did not shut down cleanly:\n%s", log)
		}
	}()

	if c.conn, err = connect("postgres"); err != nil {
		return err
	}
	dbs, err := c.query("SELECT datname FROM pg_database WHERE datallowconn ORDER BY 1")
	c.conn.Close()
	if err != nil {
		return err
	}
	for _, row := range dbs {
		c.db = row[0]
		if c.conn, err = connect(c.db); err != nil {
			return err
		}
		err := c.checkDatabase()
		c.conn.Close()
		if err != nil {
			return fmt.Errorf("database \"%s\": %w", c.db, err)
		}
	}
	return nil
}

// query returns the rows of a statement as text, "" for NULL.
func (c *partitionChecker) query(sql string) ([][]string, error) {
	res, err := c.conn.Exec(c.ctx, sql)
	if err != nil {
		return nil, err
	}
	if res.Status == client.FatalError {
		return nil, errors.New(strings.TrimSpace(res.ErrMsg))
	}
	rows := make([][]string, res.NumRows())
	for i := range rows {
		for _, v := range res.Row(i) {
			rows[i] = append(rows[i], string(v))
		}
	}
	return rows, nil
}

func (c *partitionChecker) exec(sqls ...string) error {
	for _, sql := range sqls {
		if _, err := c.query(sql); err != nil {
			return err
		}
	}
	return nil
}

func (c *partitionChecker) report(table, format string, args ...any) {
	fmt.Fprintf(c.out, "%s: %s: %s\n", c.db, table, fmt.Sprintf(format, args...))
}

func (c *partitionChecker) checkDatabase() error {
	// Pruning would leave out the partition that has the misplaced rows, and
	// neither triggers nor foreign keys shall see a row that only moves.
	if err := c.exec("SELECT pg_catalog.set_config('search_path', '', false)", "SET constraint_exclusion = off",
		"SET enable_partition_pruning = off", "SET session_replication_role = replica"); err != nil {
		return err
	}
	roots, err := c.query("SELECT oid, oid::regclass FROM pg_catalog.pg_class WHERE relkind = 'p' AND NOT relispartition ORDER BY 2")
	if err != nil {
		return err
	}
	for _, root := range roots {
		if err := c.exec("BEGIN"); err != nil {
			return err
		}
		t := &partitionTree{partitionChecker: c, oid: root[0], name: root[1]}
		ok, err := t.check()
		if err != nil {
			t.report(t.name, "%v", err)
		}
		if !ok || err != nil {
			c.bad++
			err = c.exec("ROLLBACK")
		} else if err = c.exec("COMMIT"); err != nil {
			return err
		} else if t.done != "" {
			t.report(t.name, "%s", strings.TrimPrefix(t.done, ", "))
		}
		if err != nil {
			return err
		}
		if ok && t.old && !c.convert {
			c.old++
		}
	}
	return c.checkInheritance()
}

// catalogStates says what goopg_partition_state found in the catalogs, and what
// was done about it.
var catalogStates = map[string][2]string{
	"renamed":    {"the catalog has old names for columns that were renamed in its parent", "wrote the names of renamed columns"},
	"depend":     {"PostgreSQL would leave parts of it behind when it drops it", "noted for PostgreSQL what belongs to it"},
	"primarykey": {"PostgreSQL does not know its primary key as a constraint", "noted its primary key as a constraint for PostgreSQL"},
	"index":      {"PostgreSQL would not find all of its rows through an index", "built its indexes anew"},
	"children":   {"PostgreSQL does not see the rows of its child tables", "noted for PostgreSQL that it has child tables"},
}

func (c *partitionChecker) reportStates(table string, states []string, done bool) {
	for _, state := range states {
		if text, ok := catalogStates[state]; !ok {
			continue
		} else if done {
			c.report(table, "%s", text[1])
		} else {
			c.report(table, "%s; --convert corrects it", text[0])
		}
	}
}

// checkInheritance writes the column names of tables in plain inheritance trees,
// see repairRenamedColumns.
func (c *partitionChecker) checkInheritance() error {
	tables, err := c.query("SELECT oid, oid::regclass, goopg_partition_state(oid) FROM pg_catalog.pg_class WHERE relkind IN ('r', 'f') AND NOT relispartition" +
		" AND goopg_partition_state(oid) <> '' ORDER BY 2")
	if err != nil {
		return err
	}
	for _, t := range tables {
		if c.convert {
			if err := c.exec("SELECT goopg_partition_convert(" + t[0] + ")"); err != nil {
				return err
			}
		} else {
			c.old++
		}
		c.reportStates(t[1], strings.Split(t[2], "\n"), c.convert)
	}
	return nil
}

// partitionTree is a partitioned table that is no partition.
type partitionTree struct {
	*partitionChecker
	oid, name string
	old       bool
	done      string // what was changed

	parents, leaves []partitionMember
	column          string // any column that UPDATE may set to itself
}

type partitionMember struct{ oid, name string }

// check looks at one tree in a transaction, which is to be rolled back if it
// returns false.
func (t *partitionTree) check() (bool, error) {
	rows, err := t.query("SELECT c.oid, c.oid::regclass, c.relkind, coalesce(goopg_partition_state(c.oid), ''), p.partstrat" +
		" FROM pg_catalog.pg_partition_tree(" + t.oid + ") AS t JOIN pg_catalog.pg_class AS c ON c.oid = t.relid" +
		" LEFT JOIN pg_catalog.pg_partitioned_table AS p ON p.partrelid = c.oid ORDER BY t.level, 2")
	if err != nil {
		return false, err
	}
	ok, hash, foreign := true, false, ""
	var write []string // tables whose catalog rows are to be written
	states := map[string][]string{}
	for _, r := range rows {
		m := partitionMember{r[0], r[1]}
		switch r[2] {
		case "p":
			t.parents = append(t.parents, m)
		case "f":
			foreign = m.name
			t.report(m.name, "is a foreign table, its rows were not checked")
		default:
			t.leaves = append(t.leaves, m)
		}
		for _, line := range strings.Split(r[3], "\n") {
			if _, is := catalogStates[line]; is {
				states[m.name] = append(states[m.name], line)
			}
			if problem, is := strings.CutPrefix(line, "problem: "); is {
				t.report(m.name, "%s", problem)
				ok = false
			} else if line != "" {
				t.old = true
				hash = hash || line == "old" && r[4] == "h"
				if len(write) == 0 || write[len(write)-1] != m.oid {
					write = append(write, m.oid)
				}
			}
		}
	}
	converted := false
	defer func() {
		for _, name := range slices.Sorted(maps.Keys(states)) {
			t.reportStates(name, states[name], converted)
		}
	}()
	if !ok {
		return false, nil
	}
	column, err := t.query("SELECT pg_catalog.quote_ident(attname) FROM pg_catalog.pg_attribute WHERE attrelid = " + t.oid +
		" AND attnum > 0 AND NOT attisdropped AND attgenerated = '' AND attidentity <> 'a' ORDER BY attnum LIMIT 1")
	if err != nil {
		return false, err
	}
	if len(column) > 0 {
		t.column = column[0][0]
	}
	if ok, err = t.strayRows(); err != nil {
		return false, err
	}
	placed, err := t.misplacedRows(t.move, true)
	if err != nil || !ok || !placed {
		return false, err
	}
	if !t.convert || len(write) == 0 {
		return true, nil
	}
	if hash && foreign != "" {
		t.report(t.name, "cannot be converted: its rows in the foreign table %s would have to move", foreign)
		return false, nil
	}
	if err := t.exec("SELECT goopg_partition_convert(oid) FROM unnest('{" + strings.Join(write, ",") + "}'::pg_catalog.oid[]) AS oid"); err != nil {
		return false, err
	}
	if hash {
		// It has PostgreSQL's hash function now.
		if placed, err = t.misplacedRows(true, false); err != nil || !placed {
			return false, err
		}
	}
	converted = true
	t.done += ", converted"
	return true, nil
}

// strayRows moves the rows that are in the partitioned tables themselves.
func (t *partitionTree) strayRows() (bool, error) {
	ok := true
	for _, p := range t.parents {
		n, err := t.query("SELECT goopg_partition_stray(" + p.oid + ")")
		if err != nil {
			return false, err
		}
		if n[0][0] == "0" {
			continue
		}
		if !t.move {
			t.report(p.name, "%s rows are stored in the partitioned table itself, where queries do not find them", n[0][0])
			ok = false
			continue
		}
		cols, err := t.query("SELECT pg_catalog.string_agg(pg_catalog.quote_ident(attname), ', ' ORDER BY attnum) FROM pg_catalog.pg_attribute" +
			" WHERE attrelid = " + p.oid + " AND attnum > 0 AND NOT attisdropped AND attgenerated = ''")
		if err != nil {
			return false, err
		}
		list := cols[0][0]
		if err := t.exec(fmt.Sprintf("WITH stray AS (DELETE FROM ONLY %s RETURNING %s) INSERT INTO %s (%s) OVERRIDING SYSTEM VALUE SELECT %s FROM stray",
			p.name, list, t.name, list, list)); err != nil {
			return false, err
		}
		if left, err := t.query("SELECT goopg_partition_stray(" + p.oid + ")"); err != nil || left[0][0] != "0" {
			return false, errors.Join(err, fmt.Errorf("rows are left in \"%s\"", p.name))
		}
		t.done += fmt.Sprintf(", moved %s rows out of %s itself", n[0][0], p.name)
	}
	return ok, nil
}

// misplacedRows counts the rows that do not meet the constraint of their
// partition, and moves them. An UPDATE that changes nothing does that, since it
// looks for the partition of the row.
func (t *partitionTree) misplacedRows(move, tell bool) (bool, error) {
	count := func(m partitionMember) (string, string, error) {
		def, err := t.query("SELECT pg_catalog.pg_get_partition_constraintdef(" + m.oid + ")")
		if err != nil || def[0][0] == "" {
			return "0", "", err
		}
		n, err := t.query("SELECT pg_catalog.count(*) FROM ONLY " + m.name + " WHERE NOT (" + def[0][0] + ")")
		if err != nil {
			return "", "", err
		}
		return n[0][0], def[0][0], nil
	}
	ok := true
	var moved []partitionMember
	for _, m := range t.leaves {
		n, def, err := count(m)
		if err != nil {
			return false, err
		}
		if n == "0" {
			continue
		}
		if !move {
			t.report(m.name, "%s rows belong into other partitions", n)
			ok = false
			continue
		}
		if t.column == "" {
			return false, errors.New("cannot move rows: every column is generated")
		}
		if err := t.exec(fmt.Sprintf("UPDATE %s SET %s = %s WHERE tableoid = %s AND NOT (%s)", t.name, t.column, t.column, m.oid, def)); err != nil {
			return false, err
		}
		moved = append(moved, m)
		if tell {
			t.done += fmt.Sprintf(", moved %s rows out of %s", n, m.name)
		}
	}
	if len(moved) == 0 {
		return ok, nil
	}
	for _, m := range t.leaves {
		if n, _, err := count(m); err != nil {
			return false, err
		} else if n != "0" {
			return false, fmt.Errorf("%s rows in \"%s\" are still misplaced", n, m.name)
		}
	}
	return ok, nil
}
