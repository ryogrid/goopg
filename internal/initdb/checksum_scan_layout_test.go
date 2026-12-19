package initdb

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// pgChecksumsSkip is pg_checksums.c's skip[] list (plus its prefix entries):
// the only non-relation files it tolerates under global/, base/<db>/ and the
// tablespaces. Every other regular file there is read as relation pages.
var pgChecksumsSkip = regexp.MustCompile(`^(pg_control|pg_filenode\.map|PG_VERSION|pg_internal\.init.*|config_exec_params.*)$`)

// relFileName is a relation segment: <filenode>[_fsm|_vm|_init][.<segno>].
var relFileName = regexp.MustCompile(`^\d+(_(fsm|vm|init))?(\.\d+)?$`)

// TestInitLeavesOnlyRelationFilesForPgChecksums pins the layout PG's
// pg_checksums (and basebackup's checksum verification) relies on: a fresh
// cluster has no goopg-private file under global/ or base/<db>/, where
// pg_checksums would fail with "could not read block 0". M0095-0004l1.
func TestInitLeavesOnlyRelationFilesForPgChecksums(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := Init(Options{DataDir: dir, NoSync: true}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	dirs := []string{filepath.Join(dir, "global")}
	dbs, _ := filepath.Glob(filepath.Join(dir, "base", "*"))
	dirs = append(dirs, dbs...)
	for _, d := range dirs {
		ents, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if !e.Type().IsRegular() {
				continue
			}
			if n := e.Name(); !pgChecksumsSkip.MatchString(n) && !relFileName.MatchString(n) {
				t.Errorf("%s/%s: pg_checksums would read it as a relation file", filepath.Base(d), n)
			}
		}
	}
	for _, f := range []string{systemIdentifierFile, goopgFeaturesFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// TestLegacyPrivateFilesStillRead: a cluster created before M0095-0004l1
// keeps its marker and flat system identifier under global/; both are still
// read, and a new capability is written to the new location with the old
// ones kept.
func TestLegacyPrivateFilesStillRead(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "global"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, legacyGoopgFeaturesFile), []byte("old-cap\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var id [8]byte
	binary.LittleEndian.PutUint64(id[:], 4242)
	if err := os.WriteFile(filepath.Join(dir, legacySystemIdentifierFile), id[:], 0o600); err != nil {
		t.Fatal(err)
	}
	if !readGoopgFeatures(dir)["old-cap"] {
		t.Fatal("legacy marker not read")
	}
	if got, err := readSystemIDFile(dir); err != nil || got != 4242 {
		t.Fatalf("legacy system identifier: %d, %v", got, err)
	}
	if err := addGoopgFeature(dir, "new-cap"); err != nil {
		t.Fatal(err)
	}
	have := readGoopgFeatures(dir)
	if !have["old-cap"] || !have["new-cap"] {
		t.Fatalf("after add: %v", have)
	}
	if _, err := os.Stat(filepath.Join(dir, goopgFeaturesFile)); err != nil {
		t.Fatalf("new marker not written: %v", err)
	}
}
