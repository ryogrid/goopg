package postmaster

import (
	"errors"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// compatDDLInFunction is executor.Context.CompatDDL: the text-dispatched DDL
// of the two wire protocols for a statement a function runs, under the role
// that is current in the function.
func (s *Server) compatDDLInFunction(c *executor.Context, sql string, sess *misc.SessionRegistry) (bool, error) {
	resolve := currentGUCResolver(func(name string) (string, bool) {
		if sess == nil {
			return "", false
		}
		_, eff, ok := sess.GetDisplay(name)
		return eff, ok
	})
	acting, session := c.ActingRole(), c.SessionUserName()
	switch tag := databaseDDLCommandTag(sql); tag {
	case "CREATE DATABASE", "DROP DATABASE":
		return true, &executor.ExecError{Code: string(errcodes.ActiveSQLTransaction),
			Message: tag + " cannot be executed from a function"}
	}
	if handled, notice, err := s.tryHandleDatabaseDDLWith(&ddlCallState{ctx: c.Ctx, session: session}, sql, c.CurrentDatabase, acting, resolve); handled {
		if notice != "" {
			c.AddNotice(notice)
		}
		var de *databaseDDLError
		if errors.As(err, &de) {
			return true, &executor.ExecError{Code: string(de.code), Message: de.msg, Detail: de.detail, Hint: de.hint}
		}
		return true, err
	}
	if handled, err := s.tryHandleRoleDDL(sql, c.CurrentDatabase, resolve, acting, session); handled {
		var re *roleError
		if errors.As(err, &re) {
			return true, &executor.ExecError{Code: string(roleErrorSQLState(err)), Message: re.msg, Detail: re.detail, Hint: re.hint}
		}
		return true, err
	}
	if tag, ok := compatNoopCommandTag(sql); ok && tag == "CREATE SCHEMA" {
		if err := s.registerCompatNoopSchema(sql, c.CurrentDatabase, acting, session); err != nil {
			return true, &executor.ExecError{Code: string(compatNoopSchemaErrorCode(err)), Message: err.Error()}
		}
		return true, nil
	}
	return false, nil
}
