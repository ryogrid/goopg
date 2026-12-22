package postmaster

import (
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// wireModules gives a statement's context the session's loaded libraries.
func wireModules(ctx *executor.Context, sess *misc.SessionRegistry) {
	ctx.LoadModule = sess.LoadModule
	ctx.LoadedModules = sess.LoadedModules
	ctx.CheckSettingName = sess.CheckAssignableName
}
