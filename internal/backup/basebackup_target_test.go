package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/goopg/goopg/internal/utils/errcodes"
)

// TestCompressSpecification pins the parse_compress_specification /
// validate_compress_specification port (common/compression.c) for a build
// with libz and without lz4/zstd, the PG 18.3 oracle build. M0095-0005h.
func TestCompressSpecification(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		alg    string
		detail *string
		level  int
		err    string
	}{
		{alg: "gzip", level: -1},
		{alg: "gzip", detail: str("5"), level: 5},
		{alg: "gzip", detail: str("level=9"), level: 9},
		{alg: "gzip", detail: str("10"), err: `compression algorithm "gzip" expects a compression level between 1 and 9 (default at -1)`},
		{alg: "gzip", detail: str("workers=2"), err: `compression algorithm "gzip" does not accept a worker count`},
		{alg: "gzip", detail: str("long"), err: `compression algorithm "gzip" does not support long-distance mode`},
		{alg: "gzip", detail: str("level"), err: `compression option "level" requires a value`},
		{alg: "gzip", detail: str("level=x"), err: `value for compression option "level" must be an integer`},
		{alg: "gzip", detail: str("level=1,"), err: `found empty string where a compression option was expected`},
		{alg: "gzip", detail: str("speed=1"), err: `unrecognized compression option: "speed"`},
		{alg: "lz4", err: `this build does not support compression with LZ4`},
		{alg: "zstd", detail: str("level=1,long"), err: `this build does not support compression with ZSTD`},
		{alg: "none"},
		{alg: "none", detail: str("1"), err: `compression algorithm "none" does not accept a compression level`},
	} {
		spec, msg := parseCompressSpecification(tc.alg, tc.detail)
		if msg != tc.err || (tc.err == "" && spec.level != tc.level) {
			t.Errorf("%s %v: level %d err %q, want level %d err %q", tc.alg, tc.detail, spec.level, msg, tc.level, tc.err)
		}
	}
}

// TestResolveTargetAndCompression pins the TARGET / TARGET_DETAIL checks of
// parse_basebackup_options and basebackup_target.c, and bbsink_server_new's
// own checks. M0095-0005h.
func TestResolveTargetAndCompression(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, tc := range []struct {
		opts   baseBackupOptions
		client bool
		dir    string
		code   errcodes.Code
		msg    string
	}{
		{opts: baseBackupOptions{}, client: true},
		{opts: baseBackupOptions{Target: "client"}, client: true},
		{opts: baseBackupOptions{Target: "blackhole"}},
		{opts: baseBackupOptions{Target: "server", TargetDetail: str("/x")}, dir: "/x"},
		{opts: baseBackupOptions{TargetDetail: str("/x")}, code: errcodes.SyntaxError, msg: "target detail cannot be used without target"},
		{opts: baseBackupOptions{Target: "client", TargetDetail: str("/x")}, code: errcodes.SyntaxError, msg: `target "client" does not accept a target detail`},
		{opts: baseBackupOptions{Target: "blackhole", TargetDetail: str("/x")}, code: errcodes.SyntaxError, msg: `target "blackhole" does not accept a target detail`},
		{opts: baseBackupOptions{Target: "server"}, code: errcodes.SyntaxError, msg: `target "server" requires a target detail`},
		{opts: baseBackupOptions{Target: "tape"}, code: errcodes.FeatureNotSupported, msg: `unrecognized target: "tape"`},
		{opts: baseBackupOptions{CompressionDetail: str("5")}, code: errcodes.SyntaxError, msg: "compression detail cannot be specified unless compression is enabled"},
		{opts: baseBackupOptions{Compression: "gzip", CompressionDetail: str("0")}, code: errcodes.SyntaxError,
			msg: `invalid compression specification: compression algorithm "gzip" expects a compression level between 1 and 9 (default at -1)`},
	} {
		client, dir, _, err := resolveTargetAndCompression(tc.opts)
		switch {
		case tc.msg != "":
			if err == nil || err.code != tc.code || err.msg != tc.msg {
				t.Errorf("%+v: got %+v, want %s %q", tc.opts, err, tc.code, tc.msg)
			}
		case err != nil || client != tc.client || dir != tc.dir:
			t.Errorf("%+v: got client=%v dir=%q err=%+v", tc.opts, client, dir, err)
		}
	}

	if _, err := parseBaseBackupOptions("(TARGET 'server', COMPRESSION 'brotli')"); err == nil || err.Error() != `unrecognized compression algorithm: "brotli"` {
		t.Errorf("unknown compression algorithm: %v", err)
	}

	// bbsink_server_new.
	allow := WithHasPrivsOfRole(context.Background(), func(uint32) bool { return true })
	deny := WithHasPrivsOfRole(context.Background(), func(uint32) bool { return false })
	base := t.TempDir()
	if err := newServerSink(deny, filepath.Join(base, "a")); err == nil || err.code != errcodes.InsufficientPrivilege {
		t.Errorf("unprivileged: %+v", err)
	}
	if err := newServerSink(context.Background(), filepath.Join(base, "a")); err == nil || err.code != errcodes.InsufficientPrivilege {
		t.Errorf("no privilege check attached: %+v", err)
	}
	if err := newServerSink(allow, "rel/dir"); err == nil || err.code != errcodes.InvalidName {
		t.Errorf("relative path: %+v", err)
	}
	if err := newServerSink(allow, filepath.Join(base, "a")); err != nil {
		t.Errorf("new directory: %+v", err)
	}
	if err := newServerSink(allow, filepath.Join(base, "a")); err != nil {
		t.Errorf("empty directory: %+v", err)
	}
	if err := os.WriteFile(filepath.Join(base, "a", "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := newServerSink(allow, filepath.Join(base, "a")); err == nil || err.code != errcodes.DuplicateFile {
		t.Errorf("non-empty directory: %+v", err)
	}
}
