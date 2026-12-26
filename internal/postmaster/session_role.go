package postmaster

import (
	"errors"
	"fmt"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// This file holds the session's role identity: who logged in, what SET
// SESSION AUTHORIZATION and SET ROLE made of it, and whether the result is a
// superuser. All protocol paths (the simple and extended SET fast paths and
// both executor dispatchers) go through it. M0146-0162.

// roleCatalog returns the role registry, or nil on an embedded or
// protocol-only server, where roles are not checked.
func (s *Server) roleCatalog() *catalog.InMemory {
	im, _ := s.cfg.Catalog.(*catalog.InMemory)
	return im
}

// roleIsSuperuser is superuser_arg (superuser.c) by name: the bootstrap
// superuser or a role with the SUPERUSER attribute. A role the catalog does
// not know is not a superuser.
func (s *Server) roleIsSuperuser(role string) bool {
	if isSuperuserRoleName(role) {
		return true
	}
	im := s.roleCatalog()
	if im == nil {
		return false
	}
	oid, found := im.RoleOID(role)
	return found && im.IsSuperuser(oid)
}

// effectiveRoleName is GetUserId() by name: the SET ROLE target while one is
// active, else the session user.
func (c *connTxState) effectiveRoleName() string {
	if !c.SetRoleIsActive {
		return c.SessionUser
	}
	switch {
	case c.ActiveRole != "":
		return c.ActiveRole
	case c.NonSuperuserRole != "":
		return c.NonSuperuserRole
	}
	return "postgres"
}

// actingRole is the role to record as an owner or grantor, or to check
// against role attributes; "" stands for the bootstrap superuser. Unlike
// NonSuperuserRole it also names a superuser other than the bootstrap one.
func (c *connTxState) actingRole() string {
	if name := c.effectiveRoleName(); !isSuperuserRoleName(name) {
		return name
	}
	return ""
}

// nonSuperuserRole derives connTx.NonSuperuserRole: the effective role's
// name, or "" when it is a superuser. Without a role catalog a direct login
// is not checked, but a role taken on by SET still counts as a non-superuser.
func (s *Server) nonSuperuserRole(c *connTxState) string {
	name := c.effectiveRoleName()
	if name == "" {
		return c.NonSuperuserRole
	}
	if s.roleCatalog() == nil && !c.SetRoleIsActive && name == c.LoginUser {
		return ""
	}
	if s.roleIsSuperuser(name) {
		return ""
	}
	return name
}

// refreshSessionRole recomputes NonSuperuserRole before each client message.
// superuser() looks the role up on every call, so an ALTER ROLE ...
// [NO]SUPERUSER by another session takes effect in sessions already running.
func (s *Server) refreshSessionRole(c *connTxState) {
	if im := s.roleCatalog(); im != nil && im.Version() != c.rolesVersion {
		c.rolesVersion = im.Version()
		for _, name := range []*string{&c.LoginUser, &c.SessionUser, &c.ActiveRole} {
			*name = c.currentRoleName(im, *name)
		}
	}
	c.NonSuperuserRole = s.nonSuperuserRole(c)
}

// noteRole remembers which role name stands for.
func (c *connTxState) noteRole(im *catalog.InMemory, name string) {
	if oid, ok := im.RoleOID(name); ok {
		if c.roleOIDs == nil {
			c.roleOIDs = map[string]uint32{}
		}
		c.roleOIDs[name] = oid
	}
}

// currentRoleName is the present name of the role that the session knows as
// name. The name of a dropped role stays, unless a new role has it.
func (c *connTxState) currentRoleName(im *catalog.InMemory, name string) string {
	oid, known := c.roleOIDs[name]
	if now, found := im.RoleOID(name); !known || found && now == oid || oid == catalog.BootstrapSuperuserOID {
		return name
	} else if renamed, ok := im.RoleNameAtOID(oid); ok {
		c.roleOIDs[renamed] = oid
		return renamed
	} else if found {
		return im.RoleNameForOIDOrUnknown(oid)
	}
	return name
}

// syncRoleTo copies the connection's role state into a statement's context.
func (c *connTxState) syncRoleTo(ectx *executor.Context) {
	ectx.SessionUser = c.SessionUser
	ectx.NonSuperuserRole = c.NonSuperuserRole
	ectx.SetRoleIsActive = c.SetRoleIsActive
	ectx.ActiveRole = c.ActiveRole
}

// setSessionAuthorization implements SET [LOCAL] / RESET SESSION
// AUTHORIZATION (check_session_authorization, commands/variable.c). An empty
// role (or DEFAULT) restores the login user. Any other role needs to exist,
// and only a login role that is a superuser may take on a role other than
// itself — whatever the session user is now. It also clears an active SET
// ROLE (guc.c: SET SESSION AUTHORIZATION implies SET ROLE NONE).
func (s *Server) setSessionAuthorization(sess *misc.SessionRegistry, c *connTxState, role string, local bool) error {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "", "DEFAULT", "RESET":
		role = c.LoginUser
	default:
		if im := s.roleCatalog(); im != nil {
			oid, found := im.RoleOID(role)
			if !found {
				return &executor.ExecError{Code: string(errcodes.InvalidParameterValue), Message: fmt.Sprintf("role %q does not exist", role)}
			}
			login, _ := im.RoleOID(c.LoginUser)
			if oid != login && !s.roleIsSuperuser(c.LoginUser) {
				return &executor.ExecError{Code: string(errcodes.InsufficientPrivilege), Message: fmt.Sprintf("permission denied to set session authorization %q", role)}
			}
		}
	}
	c.SnapshotLocalRoleIfNeeded(local)
	if im := s.roleCatalog(); im != nil {
		c.noteRole(im, role)
	}
	c.SessionUser = role
	c.SetRoleIsActive, c.ActiveRole = false, ""
	c.NonSuperuserRole = s.nonSuperuserRole(c)
	setIsSuperuserGUC(sess, c.NonSuperuserRole == "")
	return nil
}

// setRole implements SET [LOCAL] / RESET ROLE (check_role,
// commands/variable.c). An empty role (or NONE / DEFAULT) goes back to the
// session user. Any other role needs to exist, and the session user must be
// able to SET ROLE to it (member_can_set_role). session_user() is unchanged.
func (s *Server) setRole(sess *misc.SessionRegistry, c *connTxState, role string, local bool) error {
	active := true
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "", "DEFAULT", "NONE":
		role, active = "", false
	default:
		if im := s.roleCatalog(); im != nil {
			oid, found := im.RoleOID(role)
			if !found {
				return &executor.ExecError{Code: string(errcodes.InvalidParameterValue), Message: fmt.Sprintf("role %q does not exist", role)}
			}
			su, known := im.RoleOID(c.SessionUser)
			if !known || !im.MemberCanSetRole(su, oid) {
				return &executor.ExecError{Code: string(errcodes.InsufficientPrivilege), Message: fmt.Sprintf("permission denied to set role %q", role)}
			}
		}
	}
	c.SnapshotLocalRoleIfNeeded(local)
	if im := s.roleCatalog(); im != nil && active {
		c.noteRole(im, role)
	}
	c.SetRoleIsActive, c.ActiveRole = active, role
	c.NonSuperuserRole = s.nonSuperuserRole(c)
	setIsSuperuserGUC(sess, c.NonSuperuserRole == "")
	return nil
}

// wireSetRole installs SET SESSION AUTHORIZATION / SET ROLE for statements
// that reach them through the executor.
func (s *Server) wireSetRole(sess *misc.SessionRegistry, c *connTxState, ectx *executor.Context) {
	c.syncRoleTo(ectx)
	ectx.SetSessionAuthorization = func(role string, local bool) error {
		err := s.setSessionAuthorization(sess, c, role, local)
		c.syncRoleTo(ectx)
		return err
	}
	ectx.SetRole = func(role string, local bool) error {
		err := s.setRole(sess, c, role, local)
		c.syncRoleTo(ectx)
		return err
	}
}

// wireSubxacts keeps the connection's settings, role and notifications in step
// with the subtransactions a statement begins and ends.
func wireSubxacts(sess *misc.SessionRegistry, c *connTxState, ectx *executor.Context) {
	ectx.BeginSubxact = func() {
		if sess != nil {
			sess.BeginSubxact()
		}
		c.beginSubxact()
	}
	ectx.EndSubxacts = func(depth int, committed bool) {
		if sess != nil {
			sess.EndSubxacts(depth, committed)
		}
		if c.endSubxacts(depth, committed) {
			c.syncRoleTo(ectx)
		}
	}
}

// setRoleNameText reads the role name of a SET ROLE / SET SESSION
// AUTHORIZATION the fast paths match as text: a quoted name is taken as it
// is, a bare one is folded to lower case.
func setRoleNameText(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, `"`) || strings.HasPrefix(s, `'`) {
		return strings.Trim(s, `"'`)
	}
	return strings.ToLower(s)
}

// setRoleError splits a setRole / setSessionAuthorization error for the wire.
func setRoleError(err error) (errcodes.Code, string) {
	var ee *executor.ExecError
	if errors.As(err, &ee) {
		return errcodes.Code(ee.Code), ee.Message
	}
	return errcodes.InvalidParameterValue, err.Error()
}
