package postmaster

import (
	"errors"
	"testing"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// sessionRoleFixture: plain (a member of grp), boss (SUPERUSER), other.
func sessionRoleFixture() (*Server, *catalog.InMemory) {
	im := catalog.NewInMemory()
	for _, r := range []string{"plain", "grp", "other", "boss"} {
		im.RegisterRole(r)
	}
	im.SetRoleAttrs("boss", catalog.RoleAttrs{Superuser: true})
	plain, _ := im.RoleOID("plain")
	grp, _ := im.RoleOID("grp")
	yes := true
	im.GrantRoleMembership(grp, plain, catalog.BootstrapSuperuserOID, nil, &yes, &yes)
	return &Server{cfg: Config{Catalog: im}}, im
}

func loginAs(s *Server, role string) (*connTxState, *misc.SessionRegistry) {
	c := &connTxState{LoginUser: role, SessionUser: role}
	s.refreshSessionRole(c)
	return c, misc.NewSessionRegistry(misc.BuildDefaultRegistry())
}

func wantRoleErr(t *testing.T, what string, err error, code, msg string) {
	t.Helper()
	var ee *executor.ExecError
	if !errors.As(err, &ee) || ee.Code != code || ee.Message != msg {
		t.Errorf("%s: %v, want %s %s", what, err, code, msg)
	}
}

// TestDirectLoginIsNotSuperuser: a non-superuser that connects runs with its
// own rights, RESET brings it back to them and not to a superuser's, and it
// cannot take on a role it is not a member of. M0146-0162.
func TestDirectLoginIsNotSuperuser(t *testing.T) {
	s, im := sessionRoleFixture()
	c, sess := loginAs(s, "plain")
	if c.NonSuperuserRole != "plain" {
		t.Fatalf("after login: NonSuperuserRole=%q, want plain", c.NonSuperuserRole)
	}
	wantRoleErr(t, "SET ROLE postgres", s.setRole(sess, c, "postgres", false),
		"42501", `permission denied to set role "postgres"`)
	wantRoleErr(t, "SET ROLE other", s.setRole(sess, c, "other", false),
		"42501", `permission denied to set role "other"`)
	wantRoleErr(t, "SET ROLE ghost", s.setRole(sess, c, "ghost", false),
		"22023", `role "ghost" does not exist`)
	wantRoleErr(t, "SET SESSION AUTHORIZATION postgres", s.setSessionAuthorization(sess, c, "postgres", false),
		"42501", `permission denied to set session authorization "postgres"`)
	if c.NonSuperuserRole != "plain" || c.SetRoleIsActive {
		t.Fatalf("a refused SET changed the role: %q active=%v", c.NonSuperuserRole, c.SetRoleIsActive)
	}
	if err := s.setRole(sess, c, "grp", false); err != nil || c.NonSuperuserRole != "grp" {
		t.Fatalf("SET ROLE grp: err=%v role=%q", err, c.NonSuperuserRole)
	}
	for _, reset := range []func() error{
		func() error { return s.setRole(sess, c, "", false) },
		func() error { return s.setSessionAuthorization(sess, c, "", false) },
		func() error { return s.setSessionAuthorization(sess, c, "plain", false) },
	} {
		if err := reset(); err != nil || c.NonSuperuserRole != "plain" || c.SessionUser != "plain" {
			t.Fatalf("reset: err=%v role=%q session=%q, want plain", err, c.NonSuperuserRole, c.SessionUser)
		}
	}
	// superuser() follows the catalog, not the state at login.
	im.SetRoleAttrs("plain", catalog.RoleAttrs{Superuser: true})
	s.refreshSessionRole(c)
	if c.NonSuperuserRole != "" {
		t.Errorf("after ALTER ROLE plain SUPERUSER: %q, want superuser", c.NonSuperuserRole)
	}
}

// TestSuperuserAttributeRole: a role with the SUPERUSER attribute has a
// superuser's rights after a login and after SET, and keeps its own name.
func TestSuperuserAttributeRole(t *testing.T) {
	s, _ := sessionRoleFixture()
	check := func(what string, c *connTxState) {
		t.Helper()
		ectx := &executor.Context{}
		c.syncRoleTo(ectx)
		if ectx.NonSuperuserRole != "" || ectx.EffectiveUserName() != "boss" || ectx.ActingRole() != "boss" || c.actingRole() != "boss" {
			t.Errorf("%s: check=%q current_user=%q acting=%q/%q, want superuser boss", what,
				ectx.NonSuperuserRole, ectx.EffectiveUserName(), ectx.ActingRole(), c.actingRole())
		}
	}
	c, sess := loginAs(s, "boss")
	check("login", c)
	// The login role stays a superuser's whatever the session user is.
	if err := s.setSessionAuthorization(sess, c, "plain", false); err != nil || c.NonSuperuserRole != "plain" {
		t.Fatalf("SET SESSION AUTHORIZATION plain: err=%v role=%q", err, c.NonSuperuserRole)
	}
	// SET ROLE is checked against the session user.
	wantRoleErr(t, "SET ROLE other as plain", s.setRole(sess, c, "other", false),
		"42501", `permission denied to set role "other"`)
	if err := s.setSessionAuthorization(sess, c, "other", false); err != nil {
		t.Fatalf("SET SESSION AUTHORIZATION other: %v", err)
	}
	c, sess = loginAs(s, "postgres")
	if c.actingRole() != "" {
		t.Errorf("bootstrap superuser: actingRole=%q, want empty", c.actingRole())
	}
	if err := s.setRole(sess, c, "boss", false); err != nil {
		t.Fatal(err)
	}
	check("SET ROLE", c)
}

func TestSetRoleNameText(t *testing.T) {
	for in, want := range map[string]string{" Alice ": "alice", `"Alice"`: "Alice", "'bob'": "bob", "": ""} {
		if got := setRoleNameText(in); got != want {
			t.Errorf("setRoleNameText(%q) = %q, want %q", in, got, want)
		}
	}
}
