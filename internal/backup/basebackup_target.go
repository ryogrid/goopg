package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/storage/file"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// BASE_BACKUP targets and server-side compression (M0095-0005h).
//
// PG builds a chain of bbsinks (basebackup.c SendBaseBackup): copystream
// (send_to_client only for TARGET 'client') ← target sink (server /
// blackhole, basebackup_target.c) ← throttle ← compression (gzip / lz4 /
// zstd) ← progress. goopg's baseBackupStreamer plays the progress and
// copystream roles; this file adds the target and compression stages.

// pg_write_server_files' OID (pg_authid.dat).
const roleOIDPgWriteServerFiles uint32 = 4570

type privsKey struct{}

// WithHasPrivsOfRole attaches the session's has_privs_of_role(GetUserId(),
// role) check to a replication command's context. bbsink_server_new needs it;
// a context without one is refused as unprivileged.
func WithHasPrivsOfRole(ctx context.Context, f func(roleOID uint32) bool) context.Context {
	return context.WithValue(ctx, privsKey{}, f)
}

func hasPrivsOfRole(ctx context.Context, roleOID uint32) bool {
	if ctx == nil {
		return false
	}
	f, _ := ctx.Value(privsKey{}).(func(uint32) bool)
	return f != nil && f(roleOID)
}

// bbError is an ereport(ERROR) raised while setting up the backup, before any
// result is sent.
type bbError struct {
	code errcodes.Code
	msg  string
	// detail is errdetail; "" for none.
	detail string
}

func (e *bbError) Error() string { return e.msg }

// compressionSpec is pg_compress_specification for the algorithms goopg
// knows (common/compression.c).
type compressionSpec struct {
	algorithm string // "none", "gzip", "lz4", "zstd"
	level     int
}

// gzip reports whether the archives are gzip-compressed on the server.
func (c compressionSpec) gzip() bool { return c.algorithm == "gzip" }

// zDefaultCompression is zlib's Z_DEFAULT_COMPRESSION.
const zDefaultCompression = -1

// parseCompressSpecification ports parse_compress_specification and
// validate_compress_specification for a build with libz and without lz4 /
// zstd (the PG 18.3 oracle build). It returns the error detail, "" when the
// specification is valid.
func parseCompressSpecification(algorithm string, detail *string) (compressionSpec, string) {
	spec := compressionSpec{algorithm: algorithm}
	parseError := ""
	options := map[string]bool{}
	switch algorithm {
	case "gzip":
		spec.level = zDefaultCompression
	case "lz4", "zstd":
		// The message names the library ("LZ4", "ZSTD"), not the algorithm.
		parseError = fmt.Sprintf("this build does not support compression with %s", strings.ToUpper(algorithm))
	}
	if detail != nil {
		s := *detail
		if n, err := strconv.ParseInt(strings.TrimLeft(s, " \t\n\r\f\v"), 10, 64); err == nil && strings.TrimLeft(s, " \t\n\r\f\v") != "" {
			spec.level = int(n)
		} else {
			for {
				kwend := strings.IndexAny(s, ",=")
				if kwend < 0 {
					kwend = len(s)
				}
				keyword := s[:kwend]
				var value *string
				rest := s[kwend:]
				if strings.HasPrefix(rest, "=") {
					v := rest[1:]
					vend := strings.IndexByte(v, ',')
					if vend < 0 {
						vend = len(v)
					}
					val := v[:vend]
					value = &val
					rest = v[vend:]
				}
				if keyword == "" {
					parseError = "found empty string where a compression option was expected"
					break
				}
				switch keyword {
				case "level":
					spec.level = expectIntegerValue(keyword, value, &parseError)
				case "workers":
					expectIntegerValue(keyword, value, &parseError)
					options["workers"] = true
				case "long":
					expectBooleanValue(keyword, value, &parseError)
					options["long"] = true
				default:
					parseError = fmt.Sprintf("unrecognized compression option: \"%s\"", keyword)
				}
				if parseError != "" || rest == "" {
					break
				}
				s = rest[1:] // past the ','
			}
		}
	}
	if parseError != "" {
		return spec, parseError
	}
	minLevel, maxLevel, defaultLevel := 1, 1, 0
	switch algorithm {
	case "gzip":
		maxLevel, defaultLevel = 9, zDefaultCompression
	case "none":
		if spec.level != 0 {
			return spec, fmt.Sprintf("compression algorithm \"%s\" does not accept a compression level", algorithm)
		}
	}
	if (spec.level < minLevel || spec.level > maxLevel) && spec.level != defaultLevel {
		return spec, fmt.Sprintf("compression algorithm \"%s\" expects a compression level between %d and %d (default at %d)",
			algorithm, minLevel, maxLevel, defaultLevel)
	}
	if options["workers"] && algorithm != "zstd" {
		return spec, fmt.Sprintf("compression algorithm \"%s\" does not accept a worker count", algorithm)
	}
	if options["long"] && algorithm != "zstd" {
		return spec, fmt.Sprintf("compression algorithm \"%s\" does not support long-distance mode", algorithm)
	}
	return spec, ""
}

func expectIntegerValue(keyword string, value *string, parseError *string) int {
	if value == nil {
		*parseError = fmt.Sprintf("compression option \"%s\" requires a value", keyword)
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimLeft(*value, " \t\n\r\f\v"), 10, 64)
	if err != nil {
		*parseError = fmt.Sprintf("value for compression option \"%s\" must be an integer", keyword)
		return -1
	}
	return int(n)
}

func expectBooleanValue(keyword string, value *string, parseError *string) bool {
	if value == nil {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(*value)) {
	case "t", "tr", "tru", "true", "y", "ye", "yes", "on", "1":
		return true
	case "f", "fa", "fal", "fals", "false", "n", "no", "of", "off", "0":
		return false
	}
	*parseError = fmt.Sprintf("value for compression option \"%s\" must be a Boolean value", keyword)
	return false
}

// resolveTargetAndCompression is the tail of parse_basebackup_options: the
// TARGET / TARGET_DETAIL checks (BaseBackupGetTargetHandle and the target's
// check_detail) and the compression specification. sendToClient is
// opt->send_to_client; serverDir is the server target's directory ("" for
// none).
func resolveTargetAndCompression(opts baseBackupOptions) (sendToClient bool, serverDir string, spec compressionSpec, err *bbError) {
	switch {
	case opts.Target == "":
		if opts.TargetDetail != nil {
			return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: "target detail cannot be used without target"}
		}
		sendToClient = true
	case opts.Target == "client":
		if opts.TargetDetail != nil {
			return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: fmt.Sprintf("target \"%s\" does not accept a target detail", opts.Target)}
		}
		sendToClient = true
	case opts.Target == "blackhole":
		if opts.TargetDetail != nil {
			return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: fmt.Sprintf("target \"%s\" does not accept a target detail", opts.Target)}
		}
	case opts.Target == "server":
		if opts.TargetDetail == nil {
			return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: fmt.Sprintf("target \"%s\" requires a target detail", opts.Target)}
		}
		serverDir = *opts.TargetDetail
	default:
		return false, "", spec, &bbError{code: errcodes.FeatureNotSupported, msg: fmt.Sprintf("unrecognized target: \"%s\"", opts.Target)}
	}
	if opts.CompressionDetail != nil && opts.Compression == "" {
		return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: "compression detail cannot be specified unless compression is enabled"}
	}
	spec = compressionSpec{algorithm: "none"}
	if opts.Compression != "" {
		var msg string
		spec, msg = parseCompressSpecification(opts.Compression, opts.CompressionDetail)
		if msg != "" {
			return false, "", spec, &bbError{code: errcodes.SyntaxError, msg: "invalid compression specification: " + msg}
		}
	}
	return sendToClient, serverDir, spec, nil
}

// parseCompressAlgorithm is parse_compress_algorithm.
func parseCompressAlgorithm(name string) (string, bool) {
	switch name {
	case "none", "gzip", "lz4", "zstd":
		return name, true
	}
	return "", false
}

// newServerSink is bbsink_server_new's checks: the pg_write_server_files
// privilege, an absolute path, and a directory that is absent (created
// with the data directory's mode) or empty.
func newServerSink(ctx context.Context, pathname string) *bbError {
	if !hasPrivsOfRole(ctx, roleOIDPgWriteServerFiles) {
		return &bbError{code: errcodes.InsufficientPrivilege,
			msg:    "permission denied to create backup stored on server",
			detail: "Only roles with privileges of the \"pg_write_server_files\" role may create a backup stored on the server."}
	}
	if !filepath.IsAbs(pathname) {
		return &bbError{code: errcodes.InvalidName, msg: "relative path not allowed for backup stored on server"}
	}
	ents, err := os.ReadDir(pathname)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if err := os.Mkdir(pathname, 0o700); err != nil {
			return &bbError{code: errcodes.InternalError, msg: fmt.Sprintf("could not create directory \"%s\": %v", pathname, err)}
		}
	case err != nil:
		return &bbError{code: errcodes.InternalError, msg: fmt.Sprintf("could not access directory \"%s\": %v", pathname, err)}
	case len(ents) > 0:
		return &bbError{code: errcodes.DuplicateFile, msg: fmt.Sprintf("directory \"%s\" exists but is not empty", pathname)}
	}
	return nil
}

// writeServerManifest is bbsink_server_begin/manifest_contents/end_manifest:
// the manifest is written as backup_manifest.tmp, fsynced, then renamed into
// place, so a backup_manifest under its own name means a completed backup.
func writeServerManifest(dir string, manifest []byte) error {
	tmp := filepath.Join(dir, "backup_manifest.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("could not create file \"%s\": %w", tmp, err)
	}
	if _, err := f.Write(manifest); err != nil {
		f.Close()
		return fmt.Errorf("could not write file \"%s\": %w", tmp, err)
	}
	if err := file.Sync(f); err != nil {
		f.Close()
		return fmt.Errorf("could not fsync file \"%s\": %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "backup_manifest"))
}

// rawArchiveWriter is the stage below compression: the target sink and the
// copystream sink (see baseBackupStreamer.writeRaw).
type rawArchiveWriter struct{ s *baseBackupStreamer }

func (r rawArchiveWriter) Write(p []byte) (int, error) {
	if err := r.s.writeRaw(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

var _ io.Writer = rawArchiveWriter{}
