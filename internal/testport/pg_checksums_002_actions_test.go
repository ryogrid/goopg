package testport

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/goopg/goopg/internal/testutil/tapnode"
)

// pgChecksums002Assertions is the number of assertions
// postgres/src/bin/pg_checksums/t/002_actions.pl makes: command_like 3 +
// enable/fails-if-enabled 2 + command_like 3 + disable/fails-if-disabled 2 +
// command_like 3 + enable 1 + command_like 3 = 17; check and default action
// 2 = 19; the two --filenode command_fails = 21; pg_ctl -C
// command_checks_all 3 = 24; fails with online cluster = 25;
// check_relation_corruption twice, each command_ok 1 + command_checks_all 3
// + command_checks_all 3 + command_ok 1 = 8, = 41; foreign tablespace = 42;
// fail_corrupt eight times, each command_checks_all 3, = 66.
const pgChecksums002Assertions = 66

// TestPort_PgChecksums002Actions is the faithful port of
// postgres/src/bin/pg_checksums/t/002_actions.pl: the node is a goopg
// tapnode (Cluster.pm init with no_data_checksums), and every command the
// .pl runs is looked up on a PATH whose first directory holds `postgres`
// and `initdb` as goopg personalities next to a copy of the PG 18.3 pg_ctl
// (pg_ctl resolves its own symlink before finding its sibling postgres), so
// `pg_ctl start -o '-C data_checksums'` runs goopg's postgres; pg_checksums
// and pg_controldata come from postgres/local_install/bin. Every assertion
// is made in the .pl's order with its test name and counted
// ("tap pg_checksums 002: a/n").
func TestPort_PgChecksums002Actions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping client-tool TAP port in short mode")
	}
	repo := repoRoot(t)
	tapnode.Available(t, repo)

	bin := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "goopg"), "./cmd/goopg")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	for _, name := range []string{"postgres", "initdb"} {
		if err := os.Symlink(filepath.Join(bin, "goopg"), filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	pgCtl, err := os.ReadFile(filepath.Join(tapnode.BinDir(repo), "pg_ctl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "pg_ctl"), pgCtl, 0o755); err != nil {
		t.Fatal(err)
	}

	p := &pgb001{t: t, repo: repo, env: map[string]string{}}
	p.setEnv("PATH", bin+string(os.PathListSeparator)+tapnode.BinDir(repo)+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.setEnv("LD_LIBRARY_PATH", filepath.Join(repo, "postgres", "local_install", "lib"))
	p.setEnv("LC_ALL", "C")
	p.setEnv("LANG", "C")
	p.setEnv("LC_MESSAGES", "C")
	p.setEnv("PGAPPNAME", "002_actions.pl")

	defer func() {
		t.Logf("tap pg_checksums 002 %s: %d/%d assertions passed (%d reached)", t.Name(), p.passed, pgChecksums002Assertions, p.seen)
		if !t.Failed() && p.seen != pgChecksums002Assertions {
			t.Errorf("reached %d assertions, the .pl makes %d", p.seen, pgChecksums002Assertions)
		}
	}()
	mkdir := func(dir string) {
		// Perl mkdir: mode 0777 & ~umask; a failure is ignored by the .pl.
		if err := os.Mkdir(dir, 0o777); err != nil {
			t.Logf("mkdir %s: %v", dir, err)
		}
	}

	// .pl 93-95
	node := tapnode.NewGoopg(t, repo, "node_checksum", "--no-data-checksums")
	p.node = node
	p.basedir = filepath.Dir(node.DataDir())
	pgdata := node.DataDir()

	// nodeEnv is `local %ENV = $self->_get_env()` around a Cluster.pm
	// command_* method: the node's PGHOST and PGPORT on top of %ENV.
	nodeEnv := func(f func()) {
		t.Helper()
		saved := map[string]string{}
		had := map[string]bool{}
		for _, k := range []string{"PGHOST", "PGPORT"} {
			saved[k], had[k] = p.env[k]
		}
		p.setEnv("PGHOST", node.Host())
		p.setEnv("PGPORT", node.Port())
		defer func() {
			for _, k := range []string{"PGHOST", "PGPORT"} {
				if had[k] {
					p.setEnv(k, saved[k])
				} else {
					p.unsetEnv(k)
				}
			}
		}()
		f()
	}
	// $node->corrupt_page_checksum($file, $page_offset): invert the
	// pd_checksum field (bytes 8-9 of the page header) only.
	corruptPageChecksum := func(file string, pageOffset int64) {
		t.Helper()
		fh, err := os.OpenFile(pgdata+"/"+file, os.O_RDWR, 0)
		if err != nil {
			t.Fatalf("open(%s) failed: %v", file, err)
		}
		defer fh.Close()
		pageheader := make([]byte, 24)
		n, err := fh.ReadAt(pageheader, pageOffset)
		if n == 0 {
			t.Fatalf("sysread failed: %v", err)
		}
		pageheader = pageheader[:n]
		// $pageheader ^= "\0\0\0\0\0\0\0\0\xff\xff": Perl's string xor is as
		// long as the longer operand (24 bytes read).
		pageheader[8] ^= 0xff
		pageheader[9] ^= 0xff
		if _, err := fh.WriteAt(pageheader, pageOffset); err != nil {
			t.Fatalf("syswrite failed: %v", err)
		}
	}

	// .pl 20-90: check_relation_corruption($node, $table, $tablespace).
	checkRelationCorruption := func(table, tablespace string) {
		t.Helper()
		// .pl 25
		pgdata := node.DataDir()

		// .pl 28-31
		node.SafePSQL("postgres",
			"CREATE TABLE "+table+" AS SELECT a FROM generate_series(1,10000) AS a;\n\t\tALTER TABLE "+table+" SET (autovacuum_enabled=false);")

		// .pl 33-34
		node.SafePSQL("postgres",
			"ALTER TABLE "+table+" SET TABLESPACE "+tablespace+";")

		// .pl 36-39
		fileCorrupted := node.SafePSQL("postgres", "SELECT pg_relation_filepath('"+table+"');")
		relfilenodeCorrupted := node.SafePSQL("postgres",
			"SELECT relfilenode FROM pg_class WHERE relname = '"+table+"';")

		// .pl 41
		node.Stop(tapnode.StopFast)

		// .pl 45-53
		p.commandOK(
			[]string{
				"pg_checksums",
				"--check",
				"--pgdata", pgdata,
				"--filenode", relfilenodeCorrupted,
			},
			"succeeds for single relfilenode on tablespace "+tablespace+" with offline cluster")

		// .pl 56
		corruptPageChecksum(fileCorrupted, 0)

		// .pl 59-70
		nodeEnv(func() {
			p.utilsCommandChecksAll(
				[]string{
					"pg_checksums",
					"--check",
					"--pgdata", pgdata,
					"--filenode", relfilenodeCorrupted,
				},
				1,
				[]string{`Bad checksums:.*1`},
				[]string{`checksum verification failed`},
				"fails with corrupted data for single relfilenode on tablespace "+tablespace)
		})

		// .pl 73-78
		nodeEnv(func() {
			p.utilsCommandChecksAll(
				[]string{"pg_checksums", "--check", "--pgdata", pgdata},
				1,
				[]string{`Bad checksums:.*1`},
				[]string{`checksum verification failed`},
				"fails with corrupted data on tablespace "+tablespace)
		})

		// .pl 81-86
		node.Start()
		node.SafePSQL("postgres", "DROP TABLE "+table+";")
		node.Stop(tapnode.StopFast)
		nodeEnv(func() {
			p.commandOK(
				[]string{"pg_checksums", "--check", "--pgdata", pgdata},
				"succeeds again after table drop on tablespace "+tablespace)
		})

		// .pl 88
		node.Start()
	}

	// .pl 98-101
	p.commandLike(
		[]string{"pg_controldata", pgdata},
		`Data page checksum version:.*0`,
		"checksums disabled in control file")

	// .pl 104-111
	p.appendToFile(pgdata+"/global/99999", "")
	p.appendToFile(pgdata+"/global/99999.123", "")
	p.appendToFile(pgdata+"/global/99999_fsm", "")
	p.appendToFile(pgdata+"/global/99999_init", "")
	p.appendToFile(pgdata+"/global/99999_vm", "")
	p.appendToFile(pgdata+"/global/99999_init.123", "")
	p.appendToFile(pgdata+"/global/99999_fsm.123", "")
	p.appendToFile(pgdata+"/global/99999_vm.123", "")

	// .pl 115-119
	p.appendToFile(pgdata+"/global/pgsql_tmp_123", "foo")
	mkdir(pgdata + "/global/pgsql_tmp")
	p.appendToFile(pgdata+"/global/pgsql_tmp/1.1", "foo")
	p.appendToFile(pgdata+"/global/pg_internal.init", "foo")
	p.appendToFile(pgdata+"/global/pg_internal.init.123", "foo")

	// .pl 124-125
	if runtime.GOOS != "darwin" {
		p.appendToFile(pgdata+"/global/.DS_Store", "foo")
	}

	// .pl 128-129
	p.commandOK([]string{"pg_checksums", "--enable", "--no-sync", "--pgdata", pgdata},
		"checksums successfully enabled in cluster")

	// .pl 132-134
	p.commandFails(
		[]string{"pg_checksums", "--enable", "--no-sync", "--pgdata", pgdata},
		"enabling checksums fails if already enabled")

	// .pl 137-140
	p.commandLike(
		[]string{"pg_controldata", pgdata},
		`Data page checksum version:.*1`,
		"checksums enabled in control file")

	// .pl 143-145
	p.commandOK(
		[]string{"pg_checksums", "--disable", "--pgdata", pgdata},
		"checksums successfully disabled in cluster")

	// .pl 148-150
	p.commandFails(
		[]string{"pg_checksums", "--disable", "--no-sync", "--pgdata", pgdata},
		"disabling checksums fails if already disabled")

	// .pl 153-156
	p.commandLike(
		[]string{"pg_controldata", pgdata},
		`Data page checksum version:.*0`,
		"checksums disabled in control file")

	// .pl 159-160
	p.commandOK([]string{"pg_checksums", "--enable", "--no-sync", "--pgdata", pgdata},
		"checksums successfully enabled in cluster")

	// .pl 163-166
	p.commandLike(
		[]string{"pg_controldata", pgdata},
		`Data page checksum version:.*1`,
		"checksums enabled in control file")

	// .pl 169-170
	p.commandOK([]string{"pg_checksums", "--check", "--pgdata", pgdata},
		"succeeds with offline cluster")

	// .pl 173-175
	p.commandOK(
		[]string{"pg_checksums", "--pgdata", pgdata},
		"verifies checksums as default action")

	// .pl 179-186
	p.commandFails(
		[]string{
			"pg_checksums",
			"--disable",
			"--filenode", "1234",
			"--pgdata", pgdata,
		},
		"fails when relfilenodes are requested and action is --disable")
	// .pl 187-194
	p.commandFails(
		[]string{
			"pg_checksums",
			"--enable",
			"--filenode", "1234",
			"--pgdata", pgdata,
		},
		"fails when relfilenodes are requested and action is --enable")

	// .pl 202-212
	p.utilsCommandChecksAll(
		[]string{
			"pg_ctl", "start",
			"--silent",
			"--pgdata", pgdata,
			"-o", "-C data_checksums -c log_min_messages=fatal",
		},
		1,
		[]string{`^on$`},
		[]string{`could not start server`},
		"data_checksums=on is reported on an offline cluster")

	// .pl 215-217
	node.Start()
	p.commandFails([]string{"pg_checksums", "--check", "--pgdata", pgdata},
		"fails with online cluster")

	// .pl 220
	checkRelationCorruption("corrupt1", "pg_default")

	// .pl 223-228
	basedir := p.basedir
	tablespaceDir := basedir + "/ts_corrupt_dir"
	mkdir(tablespaceDir)
	node.SafePSQL("postgres",
		"CREATE TABLESPACE ts_corrupt LOCATION '"+tablespaceDir+"';")
	checkRelationCorruption("corrupt2", "ts_corrupt")

	// .pl 232-252: fail_corrupt($node, $file).
	failCorrupt := func(file string) {
		t.Helper()
		// .pl 236
		pgdata := node.DataDir()

		// .pl 239-240
		fileName := pgdata + "/global/" + file
		p.appendToFile(fileName, "foo")

		// .pl 242-247
		nodeEnv(func() {
			p.utilsCommandChecksAll(
				[]string{"pg_checksums", "--check", "--pgdata", pgdata},
				1,
				[]string{`^$`},
				[]string{`could not read block 0 in file.*` + file + `\":`},
				"fails for corrupted data in "+file)
		})

		// .pl 250
		if err := os.Remove(fileName); err != nil {
			t.Logf("unlink %s: %v", fileName, err)
		}
	}

	// .pl 255
	node.Stop(tapnode.StopFast)

	// .pl 259-262
	mkdir(tablespaceDir + "/PG_99_999999991/")
	p.appendToFile(tablespaceDir+"/PG_99_999999991/foo", "123")
	p.commandOK([]string{"pg_checksums", "--check", "--pgdata", pgdata},
		"succeeds with foreign tablespace")

	// .pl 267-274
	failCorrupt("99990")
	failCorrupt("99990.123")
	failCorrupt("99990_fsm")
	failCorrupt("99990_init")
	failCorrupt("99990_vm")
	failCorrupt("99990_init.123")
	failCorrupt("99990_fsm.123")
	failCorrupt("99990_vm.123")
}
