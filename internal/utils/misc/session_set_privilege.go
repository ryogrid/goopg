package misc

import (
	"fmt"
	"strings"
)

// SetPrivilegeHook installs set_config_option's PGC_SUSET check (guc.c):
// a PGC_SUSET parameter may be SET, SET LOCAL, RESET or applied from a
// routine's SET clause only by a superuser, or by a role holding SET on it
// (pg_parameter_acl). currentRole returns the session's effective role, ""
// when it is a superuser; mayGrant reports whether a role is a superuser or
// holds SET on the parameter. With no hook installed (embedded sessions,
// tests) nothing is checked. M0146-0158.
func (s *SessionRegistry) SetPrivilegeHook(currentRole func() string, mayGrant func(role, name string) bool) {
	s.currentRole, s.mayGrant = currentRole, mayGrant
}

// PushRole makes role the effective role for the privilege check until the
// matching PopRole: a SECURITY DEFINER routine runs, and applies its SET
// clauses, with its owner's rights (fmgr_security_definer switches the user
// before ProcessGUCArray). "" stands for a superuser owner.
func (s *SessionRegistry) PushRole(role string) {
	s.roleStack = append(s.roleStack, role)
}

// PopRole undoes the latest PushRole.
func (s *SessionRegistry) PopRole() {
	if n := len(s.roleStack); n > 0 {
		s.roleStack = s.roleStack[:n-1]
	}
}

// CheckSetPrivilege is the privilege check of validate_option_array_item, for a
// setting that is stored: in a routine, or for a role or database. Besides the
// PGC_SUSET parameters it covers names that no loaded library has defined: such
// a name can turn out to be a PGC_SUSET parameter later.
func (s *SessionRegistry) CheckSetPrivilege(name string) error {
	lname := strings.ToLower(name)
	if mapped, ok := mapOldGUCNames[lname]; ok {
		lname = mapped
	}
	v, ok := s.global.Get(lname)
	if !ok {
		v, ok = s.lookupModuleVar(lname)
	}
	switch pg, isPG := pgGUCs[lname]; {
	case isPG:
		v = &Variable{Name: pg.Name, Context: pg.Context}
	case !ok:
		v = &Variable{Name: name, Context: ContextSuset}
	}
	return s.checkSetPrivilege(v)
}

func (s *SessionRegistry) checkSetPrivilege(v *Variable) error {
	if v.Context != ContextSuset || s.currentRole == nil {
		return nil
	}
	role := s.currentRole()
	if n := len(s.roleStack); n > 0 {
		role = s.roleStack[n-1]
	}
	if role == "" || (s.mayGrant != nil && s.mayGrant(role, v.Name)) {
		return nil
	}
	return &ValidationError{Code: "42501", Msg: fmt.Sprintf("permission denied to set parameter %q", v.Name)}
}
