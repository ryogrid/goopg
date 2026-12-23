package postmaster

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// The option-list forms of CREATE / ALTER ROLE, USER and GROUP (gram.y
// CreateRoleStmt, AlterRoleStmt, AlterGroupStmt), and the permission rules of
// commands/user.c for all role statements.

// roleOptions is the DefElem list of a role statement. A nil field was not
// named, which AlterRole tells apart from one that was named and set to false.
type roleOptions struct {
	superuser, inherit, createRole, createDB, canLogin, replication, bypassRLS *bool

	password   *string // "" with passwordNull for PASSWORD NULL
	passNull   bool
	connLimit  *int32
	validUntil *string

	addRoleTo, roleMembers, adminMembers []string
}

type roleStmt struct {
	alter   bool
	isUser  bool // CREATE USER: LOGIN by default
	name    string
	opts    roleOptions
	members int // ALTER GROUP: +1 ADD USER, -1 DROP USER; ALTER ROLE ... USER list: +1
}

type roleStmtParser struct {
	toks []parser.Token
	i    int
}

func (p *roleStmtParser) peek() parser.Token { return p.toks[p.i] }

func (p *roleStmtParser) next() parser.Token {
	t := p.toks[p.i]
	if t.Kind != parser.TokenEOF {
		p.i++
	}
	return t
}

// word reports whether the next token is the unquoted word w, and skips it.
func (p *roleStmtParser) word(w string) bool {
	if t := p.peek(); (t.Kind == parser.TokenKeyword || t.Kind == parser.TokenIdent) && t.Value == w {
		p.i++
		return true
	}
	return false
}

func (p *roleStmtParser) syntaxErr() error {
	t := p.peek()
	if t.Kind == parser.TokenEOF {
		return &roleError{code: errcodes.SyntaxError, msg: "syntax error at end of input", pos: t.Pos + 1}
	}
	return &roleError{code: errcodes.SyntaxError, msg: fmt.Sprintf("syntax error at or near %q", t.Value), pos: t.Pos + 1}
}

func (p *roleStmtParser) str() (string, error) {
	if p.peek().Kind != parser.TokenStringLit {
		return "", p.syntaxErr()
	}
	return p.next().Value, nil
}

// roleSpec is gram.y's RoleSpec. special is set for CURRENT_ROLE,
// CURRENT_USER, SESSION_USER and PUBLIC.
func (p *roleStmtParser) roleSpec() (name, special string, err error) {
	t := p.peek()
	switch t.Kind {
	case parser.TokenQuotedIdent:
		p.i++
		return strings.ToLower(t.Value), "", nil
	case parser.TokenIdent, parser.TokenKeyword:
		p.i++
		switch t.Value {
		case "current_role", "current_user", "session_user", "public":
			return t.Value, t.Value, nil
		case "none":
			return "", "", &roleError{code: errcodes.ReservedName, msg: `role name "none" is reserved`, pos: t.Pos + 1}
		}
		return t.Value, "", nil
	}
	return "", "", p.syntaxErr()
}

// roleList is gram.y's role_list, resolved to names.
func (p *roleStmtParser) roleList(who roleActor) ([]string, error) {
	var out []string
	for {
		name, special, err := p.roleSpec()
		if err != nil {
			return nil, err
		}
		out = append(out, who.resolve(name, special))
		if t := p.peek(); t.Value != "," || t.Kind == parser.TokenStringLit || t.Kind == parser.TokenQuotedIdent {
			return out, nil
		}
		p.i++
	}
}

// roleActor is who runs a role statement.
type roleActor struct {
	acting  string // the effective role, "" for the bootstrap superuser
	session string // the session user, "" when not known
}

func (a roleActor) name() string {
	if a.acting == "" {
		return "postgres"
	}
	return strings.ToLower(a.acting)
}

func (a roleActor) resolve(name, special string) string {
	switch special {
	case "current_role", "current_user":
		return a.name()
	case "session_user":
		if a.session != "" {
			return strings.ToLower(a.session)
		}
		return a.name()
	}
	return name
}

// parseRoleStmt parses the forms with an option list. ok is false for every
// other statement, among them ALTER ROLE ... RENAME / SET / RESET.
func parseRoleStmt(sql string, who roleActor) (st roleStmt, ok bool, err error) {
	toks, lexErr := parser.Lex(sql)
	if lexErr != nil {
		return st, false, nil
	}
	p := &roleStmtParser{toks: toks}
	switch {
	case p.word("create"):
	case p.word("alter"):
		st.alter = true
	default:
		return st, false, nil
	}
	group := false
	switch {
	case p.word("role"):
	case p.word("user"):
		st.isUser = true
	case p.word("group"):
		group = true
	default:
		return st, false, nil
	}
	namePos := p.peek().Pos + 1
	name, special, err := p.roleSpec()
	if err != nil {
		return st, true, err
	}
	if !st.alter && special != "" {
		msg := strings.ToUpper(special) + " cannot be used as a role name here"
		if special == "public" {
			msg = `role name "public" is reserved`
		}
		return st, true, &roleError{code: errcodes.ReservedName, msg: msg, pos: namePos}
	}
	st.name = who.resolve(name, special)
	if st.alter {
		// The other ALTER forms have handlers of their own.
		switch t := p.peek(); t.Value {
		case "rename", "set", "reset", "in":
			if t.Kind != parser.TokenStringLit && t.Kind != parser.TokenQuotedIdent {
				return st, false, nil
			}
		}
	}
	if st.alter && group {
		switch {
		case p.word("add"):
			st.members = 1
		case p.word("drop"):
			st.members = -1
		default:
			return st, true, p.syntaxErr()
		}
		if !p.word("user") {
			return st, true, p.syntaxErr()
		}
		if st.opts.roleMembers, err = p.roleList(who); err != nil {
			return st, true, err
		}
		return st, true, p.end()
	}
	st.members = 1
	p.word("with")
	for {
		t := p.peek()
		if t.Kind == parser.TokenEOF || t.Value == ";" && t.Kind != parser.TokenStringLit && t.Kind != parser.TokenQuotedIdent {
			return st, true, p.end()
		}
		if err := p.option(&st, who); err != nil {
			return st, true, err
		}
	}
}

// end accepts trailing semicolons only.
func (p *roleStmtParser) end() error {
	for p.peek().Value == ";" && p.peek().Kind != parser.TokenStringLit && p.peek().Kind != parser.TokenQuotedIdent {
		p.i++
	}
	if p.peek().Kind != parser.TokenEOF {
		return p.syntaxErr()
	}
	return nil
}

// option parses one AlterOptRoleElem or CreateOptRoleElem.
func (p *roleStmtParser) option(st *roleStmt, who roleActor) error {
	o := &st.opts
	t := p.peek()
	pos := t.Pos + 1
	redundant := &roleError{code: errcodes.SyntaxError, msg: "conflicting or redundant options", pos: pos}
	flag := func(dst **bool, v bool) error {
		if *dst != nil {
			return redundant
		}
		*dst = &v
		return nil
	}
	list := func(dst *[]string) error {
		l, err := p.roleList(who)
		if err != nil {
			return err
		}
		if *dst != nil {
			return redundant
		}
		*dst = l
		return nil
	}
	if t.Kind != parser.TokenKeyword && t.Kind != parser.TokenIdent && t.Kind != parser.TokenQuotedIdent {
		return p.syntaxErr()
	}
	p.i++
	switch t.Value {
	case "superuser":
		return flag(&o.superuser, true)
	case "nosuperuser":
		return flag(&o.superuser, false)
	case "createrole":
		return flag(&o.createRole, true)
	case "nocreaterole":
		return flag(&o.createRole, false)
	case "replication":
		return flag(&o.replication, true)
	case "noreplication":
		return flag(&o.replication, false)
	case "createdb":
		return flag(&o.createDB, true)
	case "nocreatedb":
		return flag(&o.createDB, false)
	case "login":
		return flag(&o.canLogin, true)
	case "nologin":
		return flag(&o.canLogin, false)
	case "bypassrls":
		return flag(&o.bypassRLS, true)
	case "nobypassrls":
		return flag(&o.bypassRLS, false)
	case "inherit":
		return flag(&o.inherit, true)
	case "noinherit":
		return flag(&o.inherit, false)
	case "unencrypted":
		if !p.word("password") {
			return p.syntaxErr()
		}
		if _, err := p.str(); err != nil {
			return err
		}
		return &roleError{code: errcodes.FeatureNotSupported, msg: "UNENCRYPTED PASSWORD is no longer supported",
			hint: "Remove UNENCRYPTED to store the password in encrypted form instead.", pos: pos}
	case "encrypted", "password":
		if t.Value == "encrypted" {
			if !p.word("password") {
				return p.syntaxErr()
			}
		}
		pw, isNull := "", t.Value == "password" && p.word("null")
		if !isNull {
			var err error
			if pw, err = p.str(); err != nil {
				return err
			}
		}
		if o.password != nil {
			return redundant
		}
		o.password, o.passNull = &pw, isNull
		return nil
	case "connection":
		if !p.word("limit") {
			return p.syntaxErr()
		}
		sign := ""
		if v := p.peek(); v.Value == "-" || v.Value == "+" {
			sign = v.Value
			p.i++
		}
		if p.peek().Kind != parser.TokenIntLit {
			return p.syntaxErr()
		}
		n, err := strconv.ParseInt(sign+p.peek().Value, 10, 32)
		if err != nil {
			return p.syntaxErr()
		}
		p.i++
		if o.connLimit != nil {
			return redundant
		}
		v := int32(n)
		o.connLimit = &v
		return nil
	case "valid":
		if !p.word("until") {
			return p.syntaxErr()
		}
		v, err := p.str()
		if err != nil {
			return err
		}
		if o.validUntil != nil {
			return redundant
		}
		o.validUntil = &v
		return nil
	case "user":
		return list(&o.roleMembers)
	}
	if !st.alter {
		switch t.Value {
		case "sysid":
			if p.peek().Kind != parser.TokenIntLit {
				return p.syntaxErr()
			}
			p.i++
			return nil
		case "admin":
			return list(&o.adminMembers)
		case "role":
			return list(&o.roleMembers)
		case "in":
			if !p.word("role") && !p.word("group") {
				return p.syntaxErr()
			}
			return list(&o.addRoleTo)
		}
	}
	if t.Kind == parser.TokenKeyword {
		p.i--
		return p.syntaxErr()
	}
	return &roleError{code: errcodes.SyntaxError, msg: fmt.Sprintf("unrecognized role option %q", t.Value), pos: pos}
}

// apply folds the named options into attrs.
func (o *roleOptions) apply(role string, attrs *catalog.RoleAttrs, resolveCurrent currentGUCResolver) error {
	for _, f := range []struct {
		from *bool
		to   *bool
	}{
		{o.superuser, &attrs.Superuser}, {o.inherit, &attrs.Inherit}, {o.createRole, &attrs.CreateRole},
		{o.createDB, &attrs.CreateDB}, {o.canLogin, &attrs.CanLogin}, {o.replication, &attrs.Replication},
		{o.bypassRLS, &attrs.BypassRLS},
	} {
		if f.from != nil {
			*f.to = *f.from
		}
	}
	if o.connLimit != nil {
		attrs.ConnLimit = *o.connLimit
	}
	if o.validUntil != nil {
		v, err := executor.NormalizeValidUntilText(*o.validUntil)
		if err != nil {
			return roleErrFrom(err)
		}
		attrs.ValidUntil = v
	}
	if o.password == nil {
		return nil
	}
	// A password that resolves to the empty string is never stored: libpq
	// takes it for no password at all.
	if o.passNull || passwordVerifiesEmpty(role, *o.password) {
		attrs.CredType, attrs.Secret = 0, ""
		return nil
	}
	secret, credType, err := encryptRolePassword(role, *o.password, resolveCurrent)
	if err != nil {
		return err
	}
	attrs.CredType, attrs.Secret = credType, secret
	return nil
}

func (o *roleOptions) checkConnLimit() error {
	if o.connLimit != nil && *o.connLimit < -1 {
		return &roleError{code: errcodes.InvalidParameterValue, msg: fmt.Sprintf("invalid connection limit: %d", *o.connLimit)}
	}
	return nil
}

func rolePermissionErr(verb, detail string) error {
	return &roleError{code: errcodes.InsufficientPrivilege, msg: "permission denied to " + verb + " role", detail: detail}
}

// roleRights answers the questions user.c asks about the current user.
type roleRights struct {
	im    *catalog.InMemory
	oid   uint32
	super bool
	attrs catalog.RoleAttrs
}

// rights returns nil when there is no role catalog to check against.
func (s *Server) rights(who roleActor) *roleRights {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return nil
	}
	r := &roleRights{im: im}
	// An unknown role has no attributes, so every check below refuses it.
	r.oid, _ = im.RoleOID(who.name())
	r.attrs, _ = im.LookupRoleAttrs(who.name())
	r.super = who.acting == "" || r.attrs.Superuser
	return r
}

func (r *roleRights) adminOf(role uint32) bool {
	return r.super || r.oid != 0 && r.im.IsAdminOfRole(r.oid, role)
}

// manages is have_createrole_privilege() && is_admin_of_role().
func (r *roleRights) manages(role uint32) bool {
	return r.super || r.attrs.CreateRole && r.adminOf(role)
}

// checkCreate ports CreateRole's "check some permissions first".
func (r *roleRights) checkCreate(o *roleOptions) error {
	if r.super {
		return nil
	}
	if !r.attrs.CreateRole {
		return rolePermissionErr("create", "Only roles with the CREATEROLE attribute may create roles.")
	}
	want := func(b *bool) bool { return b != nil && *b }
	for _, a := range []struct {
		named, held bool
		attr        string
	}{
		{want(o.superuser), false, "SUPERUSER"},
		{want(o.createDB), r.attrs.CreateDB, "CREATEDB"},
		{want(o.replication), r.attrs.Replication, "REPLICATION"},
		{want(o.bypassRLS), r.attrs.BypassRLS, "BYPASSRLS"},
	} {
		if a.named && !a.held {
			return rolePermissionErr("create", fmt.Sprintf("Only roles with the %s attribute may create roles with the %s attribute.", a.attr, a.attr))
		}
	}
	return nil
}

// checkAlter ports the permission checks of AlterRole.
func (r *roleRights) checkAlter(name string, oid uint32, targetSuper bool, st *roleStmt) error {
	o := &st.opts
	if !r.super && targetSuper {
		return rolePermissionErr("alter", "Only roles with the SUPERUSER attribute may alter roles with the SUPERUSER attribute.")
	}
	if !r.super && o.superuser != nil {
		return rolePermissionErr("alter", "Only roles with the SUPERUSER attribute may change the SUPERUSER attribute.")
	}
	if !r.manages(oid) {
		if o.inherit != nil || o.createRole != nil || o.createDB != nil || o.canLogin != nil || o.connLimit != nil ||
			o.validUntil != nil || o.replication != nil || o.bypassRLS != nil {
			return rolePermissionErr("alter", fmt.Sprintf("Only roles with the CREATEROLE attribute and the ADMIN option on role %q may alter this role.", name))
		}
		// An unprivileged user can change their own password.
		if o.password != nil && oid != r.oid {
			return rolePermissionErr("alter", "To change another role's password, the current user must have the CREATEROLE attribute and the ADMIN option on the role.")
		}
	} else if !r.super {
		for _, a := range []struct {
			named *bool
			held  bool
			attr  string
		}{
			{o.createDB, r.attrs.CreateDB, "CREATEDB"},
			{o.replication, r.attrs.Replication, "REPLICATION"},
			{o.bypassRLS, r.attrs.BypassRLS, "BYPASSRLS"},
		} {
			if a.named != nil && !a.held {
				return rolePermissionErr("alter", fmt.Sprintf("Only roles with the %s attribute may change the %s attribute.", a.attr, a.attr))
			}
		}
	}
	if o.roleMembers != nil && !r.adminOf(oid) {
		return rolePermissionErr("alter", fmt.Sprintf("Only roles with the ADMIN option on role %q may add or drop members.", name))
	}
	return nil
}

// checkAlterSetting ports the permission checks of AlterRoleSet for a role;
// oid 0 is ALTER ROLE ALL without a database.
func (r *roleRights) checkAlterSetting(name string, oid uint32) error {
	if oid == 0 {
		if !r.super {
			return &roleError{code: errcodes.InsufficientPrivilege, msg: "permission denied to alter setting",
				detail: "Only roles with the SUPERUSER attribute may alter settings globally."}
		}
		return nil
	}
	if r.im.IsSuperuser(oid) {
		if !r.super {
			return rolePermissionErr("alter", "Only roles with the SUPERUSER attribute may alter roles with the SUPERUSER attribute.")
		}
		return nil
	}
	if !r.manages(oid) && oid != r.oid {
		return rolePermissionErr("alter", fmt.Sprintf("Only roles with the CREATEROLE attribute and the ADMIN option on role %q may alter this role.", name))
	}
	return nil
}

// checkRename ports the permission checks of RenameRole.
func (r *roleRights) checkRename(name string, oid uint32) error {
	if r.im.IsSuperuser(oid) {
		if !r.super {
			return rolePermissionErr("rename", "Only roles with the SUPERUSER attribute may rename roles with the SUPERUSER attribute.")
		}
		return nil
	}
	if !r.manages(oid) {
		return rolePermissionErr("rename", fmt.Sprintf("Only roles with the CREATEROLE attribute and the ADMIN option on role %q may rename this role.", name))
	}
	return nil
}

// createRole implements CreateRole (commands/user.c).
func (s *Server) createRole(st *roleStmt, who roleActor, resolveCurrent currentGUCResolver) error {
	o := &st.opts
	if err := o.checkConnLimit(); err != nil {
		return err
	}
	r := s.rights(who)
	if r != nil {
		if err := r.checkCreate(o); err != nil {
			return err
		}
	}
	if isReservedRoleName(st.name) {
		return reservedRoleNameErr(st.name)
	}
	if exists := s.roleExists(st.name) || strings.EqualFold(st.name, "postgres"); exists {
		return roleAlreadyExistsErr(st.name)
	} else if r != nil {
		if _, exists := r.im.RoleOID(st.name); exists {
			return roleAlreadyExistsErr(st.name)
		}
	}
	attrs := catalog.RoleAttrs{CanLogin: st.isUser, Inherit: true, ConnLimit: -1}
	if err := o.apply(st.name, &attrs, resolveCurrent); err != nil {
		return err
	}
	s.registerRole(st.name)
	if s.cfg.Catalog != nil {
		s.cfg.Catalog.RegisterRole(st.name)
	}
	if r != nil {
		r.im.SetRoleAttrs(st.name, attrs)
	}
	s.applyRoleCredential(st.name, attrs)
	err := s.runRoleTxn(func(ectx *executor.Context) error {
		if r == nil {
			return nil
		}
		if err := syncRoleRow(ectx, r.im, st.name, attrs); err != nil {
			return err
		}
		var selfInherit, selfSet bool
		if resolveCurrent != nil {
			v, _ := resolveCurrent("createrole_self_grant")
			selfInherit, selfSet, _ = misc.RoleSelfGrant(v)
		}
		return executor.CreateRoleMemberships(ectx, executor.NewRoleMemberships{
			Role: st.name, Creator: r.oid, CreatorIsSuperuser: r.super, CreatorName: who.name(), SelfInherit: selfInherit, SelfSet: selfSet,
			AddTo: o.addRoleTo, Members: o.roleMembers, Admins: o.adminMembers,
		})
	})
	if err != nil {
		// Memory and disk must agree. This also drops the memberships.
		_ = s.unregisterRole(st.name, true)
		if s.cfg.Catalog != nil {
			s.cfg.Catalog.UnregisterRole(st.name)
		}
		s.removeRoleCredential(st.name)
	}
	return err
}

// alterRole implements AlterRole (commands/user.c), ALTER GROUP included.
func (s *Server) alterRole(st *roleStmt, who roleActor, resolveCurrent currentGUCResolver) error {
	o := &st.opts
	if isReservedRoleName(st.name) {
		return alterReservedRoleErr(st.name)
	}
	if err := o.checkConnLimit(); err != nil {
		return err
	}
	isBootstrap := strings.EqualFold(st.name, "postgres")
	if !s.roleExists(st.name) && !isBootstrap {
		return roleDoesNotExistErr(st.name)
	}
	// Start from the recorded attributes: an ALTER only changes what it names.
	attrs := catalog.RoleAttrs{CanLogin: isBootstrap, Superuser: isBootstrap, Inherit: true, ConnLimit: -1}
	r := s.rights(who)
	var oid uint32
	if r != nil {
		if cur, found := r.im.LookupRoleAttrs(st.name); found {
			attrs = cur
		}
		oid, _ = r.im.RoleOID(st.name)
		if err := r.checkAlter(st.name, oid, attrs.Superuser, st); err != nil {
			return err
		}
	}
	if isBootstrap && o.superuser != nil && !*o.superuser {
		return &roleError{code: errcodes.FeatureNotSupported, msg: "permission denied to alter role",
			detail: "The bootstrap superuser must have the SUPERUSER attribute."}
	}
	if err := o.apply(st.name, &attrs, resolveCurrent); err != nil {
		return err
	}
	if o.roleMembers != nil && r != nil {
		err := s.runRoleTxn(func(ectx *executor.Context) error {
			return executor.AlterRoleMembers(ectx, st.name, r.oid, o.roleMembers, st.members < 0)
		})
		if err != nil {
			return err
		}
	}
	if r != nil {
		r.im.SetRoleAttrs(st.name, attrs)
	}
	s.applyRoleCredential(st.name, attrs)
	return s.syncAuthidHeapRow(st.name, oid, attrs)
}

// runRoleTxn runs fn in a transaction of its own, and also when there are no
// catalog heaps, where only the registries change.
func (s *Server) runRoleTxn(fn func(*executor.Context) error) error {
	ran := false
	err := s.runAuthidHeapTxn(func(ectx *executor.Context) error {
		ran = true
		return fn(ectx)
	})
	if err == nil && !ran && s.cfg.Catalog != nil {
		ectx := executor.NewContext()
		ectx.Catalog = s.cfg.Catalog
		err = fn(ectx)
	}
	return roleErrFrom(err)
}

// roleErrFrom keeps the fields of an executor error.
func roleErrFrom(err error) error {
	var ee *executor.ExecError
	if errors.As(err, &ee) && ee.Code != "" {
		return &roleError{code: errcodes.Code(ee.Code), msg: ee.Message, detail: ee.Detail, hint: ee.Hint}
	}
	return err
}

func syncRoleRow(ectx *executor.Context, im *catalog.InMemory, name string, a catalog.RoleAttrs) error {
	oid, ok := im.RoleOID(name)
	if !ok || !executor.CatalogHeapSyncAvailable(ectx) {
		return nil
	}
	secret := ""
	if a.CredType != 0 {
		secret = a.Secret
	}
	return executor.SyncAuthidRow(ectx, oid, name, a.Superuser, a.CanLogin, a.Inherit, a.CreateDB, a.CreateRole,
		a.Replication, a.BypassRLS, a.ConnLimit, secret, a.ValidUntil)
}

// alterReservedRoleErr is check_rolespec_name's error (acl.c).
func alterReservedRoleErr(name string) error {
	return &roleError{code: errcodes.ReservedName, msg: fmt.Sprintf("role name %q is reserved", name),
		detail: "Cannot alter reserved roles."}
}
