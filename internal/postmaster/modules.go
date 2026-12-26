package postmaster

import (
	"fmt"
	"log/slog"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/extension"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// wireModules gives a statement's context the session's loaded libraries.
func wireModules(ctx *executor.Context, sess *misc.SessionRegistry) {
	ctx.LoadModule = sess.LoadModule
	ctx.LoadedModules = sess.LoadedModules
	ctx.CheckSettingName = sess.CheckAssignableName
}

// preloadSessionModules is process_session_preload_libraries.
func (s *Server) preloadSessionModules(w *libpq.FrameWriter, sess *misc.SessionRegistry, logger *slog.Logger) bool {
	for _, p := range []struct {
		name       string
		restricted bool
	}{{"session_preload_libraries", false}, {"local_preload_libraries", true}} {
		_, value, _ := sess.Get(p.name)
		names, ok := extension.PreloadList(value, p.restricted)
		if !ok {
			logger.Error(fmt.Sprintf("LOG: invalid list syntax in parameter \"%s\"", p.name))
			continue
		}
		for _, n := range names {
			m, err := extension.Resolve(n, p.restricted)
			if err != nil {
				code := errcodes.Code(err.(*extension.LibraryError).Code)
				logger.Error("FATAL: " + err.Error())
				s.writeFatal(w, code, err.Error())
				return false
			}
			for _, warning := range sess.LoadModule(m.Name) {
				_ = w.WriteNoticeResponse(warningFields(warning))
			}
		}
	}
	return true
}

func warningFields(v *misc.ValidationError) []libpq.ErrorField {
	fields := []libpq.ErrorField{
		{Code: libpq.FieldSeverity, Value: "WARNING"},
		{Code: libpq.FieldSeverityNonLocal, Value: "WARNING"},
		{Code: libpq.FieldSQLState, Value: v.SQLState()},
		{Code: libpq.FieldMessage, Value: v.Msg},
	}
	if v.Detail != "" {
		fields = append(fields, libpq.ErrorField{Code: libpq.FieldDetail, Value: v.Detail})
	}
	return fields
}
