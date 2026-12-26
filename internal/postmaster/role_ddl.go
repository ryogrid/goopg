package postmaster

// role_ddl.go runs CREATE / ALTER ROLE (role_stmt.go reads them); DROP ROLE is
// the executor's (execDropCompat). A role is in the catalog's registry and in
// its pg_authid row; its credential is also in the UserStore that logins look at.
//
// Passwords are never stored in cleartext: PASSWORD 'x' becomes a verifier as
// password_encryption says, and what is a verifier already is stored as it is
// (encrypt_password, libpq/crypt.c).

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/parser"
	"github.com/goopg/goopg/internal/utils/errcodes"
	"github.com/goopg/goopg/internal/utils/misc"
)

// roleDDL runs a role statement in c's transaction.
func (s *Server) roleDDL(c *executor.Context, st *parser.RoleStmt, sess *misc.SessionRegistry) error {
	resolve := currentGUCResolver(func(name string) (string, bool) {
		if sess == nil {
			return "", false
		}
		_, eff, ok := sess.GetDisplay(name)
		return eff, ok
	})
	r := &roleRun{s: s, ectx: c, who: roleActor{acting: c.ActingRole(), session: c.SessionUserName()}, resolve: resolve}
	err := r.run(st.Text)
	var re *roleError
	if errors.As(err, &re) {
		ee := &executor.ExecError{Code: string(roleErrorSQLState(err)), Message: re.msg, Detail: re.detail, Hint: re.hint}
		if re.pos > 0 {
			ee.Pos = st.Pos() + re.pos - 1
		}
		return ee
	}
	return err
}

// roleRun is one role statement.
type roleRun struct {
	s       *Server
	ectx    *executor.Context // its catalog records what ROLLBACK reverses
	who     roleActor
	resolve currentGUCResolver
}

func (r *roleRun) catalog() catalog.Catalog { return r.ectx.Catalog }

func (r *roleRun) run(sql string) error {
	if op, ok := parseAlterRoleConfig(sql); ok {
		return r.applyAlterRoleConfig(op)
	}
	if oldName, newName, ok := roleRenameFromAlter(normalizeCompatSQL(sql)); ok {
		return r.renameRole(oldName, newName)
	}
	st, err := parseRoleStmt(sql, r.who)
	if err != nil {
		return err
	}
	if st.alter {
		return r.alterRole(&st)
	}
	return r.createRole(&st)
}

// runCatalogHeapTxn runs fn, which writes catalogs of database dbOid, in a
// transaction of its own.
func (s *Server) runCatalogHeapTxn(dbOid uint32, fn func(*executor.Context) error) error {
	if s.cfg.Pool == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	ectx := s.newExecContext()
	ectx.CurrentDatabaseOid = dbOid
	if !executor.CatalogHeapSyncAvailable(ectx) {
		return nil
	}
	tx, err := s.cfg.TxnMgr.Begin(transam.IsolationReadCommitted)
	if err != nil {
		return fmt.Errorf("begin catalog sync transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = s.cfg.TxnMgr.Rollback(tx)
		}
	}()
	snap, err := s.cfg.TxnMgr.SnapshotFor(tx)
	if err != nil {
		return fmt.Errorf("snapshot for catalog sync transaction: %w", err)
	}
	ectx.Tx = tx
	ectx.Snap = snap
	if err := fn(ectx); err != nil {
		return err
	}
	if err := s.cfg.TxnMgr.Commit(tx); err != nil {
		return fmt.Errorf("commit catalog sync transaction: %w", err)
	}
	committed = true
	return nil
}

// renameRole implements `ALTER ROLE/USER <name> RENAME TO <newname>`,
// mirroring PostgreSQL's RenameRole (postgres/src/backend/commands/user.c):
// role-exists (42704), reserved-"pg_"-prefix on the new name (42939), and
// new-name-already-exists (42710) checks, then re-keys the catalog role
// registry (preserving the OID), the connection-time role set, the live auth
// credential. root-0021 follow-up (M0119-0004).
func (run *roleRun) renameRole(name, newName string) error {
	r, err := run.rights()
	if err != nil {
		return err
	}
	who := run.who
	oid, exists := r.im.RoleOID(name)
	if !exists {
		return roleDoesNotExistErr(name)
	}
	if strings.EqualFold(name, who.resolve("", "session_user")) {
		return &roleError{code: errcodes.FeatureNotSupported, msg: "session user cannot be renamed"}
	}
	if strings.EqualFold(name, who.name()) {
		return &roleError{code: errcodes.FeatureNotSupported, msg: "current user cannot be renamed"}
	}
	isBootstrap := oid == catalog.BootstrapSuperuserOID
	if isReservedRoleName(name) {
		return reservedRoleNameErr(name)
	}
	if isReservedRoleName(newName) {
		return reservedRoleNameErr(newName)
	}
	if _, taken := r.im.RoleOID(newName); taken {
		return roleAlreadyExistsErr(newName)
	}
	if err := r.checkRename(name, oid); err != nil {
		return err
	}
	if isBootstrap {
		// The bootstrap superuser is the literal name "postgres" in many places.
		return &roleError{code: errcodes.FeatureNotSupported, msg: "cannot rename the bootstrap superuser"}
	}
	r.im.RenameRole(name, newName)
	attrs := catalog.RoleAttrs{Inherit: true, ConnLimit: -1}
	if a, ok := r.im.LookupRoleAttrs(newName); ok {
		attrs = a
	}
	if attrs.CredType == 2 {
		// An MD5 verifier is salted with the name of the role.
		attrs.CredType, attrs.Secret = 0, ""
		run.ectx.AddNotice("MD5 password cleared because of role rename")
	}
	run.s.changeCredential(run.ectx, name, nil)
	return run.store(r.im, newName, attrs)
}

// isReservedRoleName mirrors PostgreSQL's IsReservedName (postgres/src/
// backend/commands/user.c): role names starting with "pg_" are reserved for
// system roles.
func isReservedRoleName(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "pg_")
}

// encryptRolePassword mirrors PostgreSQL's encrypt_password (postgres/src/
// backend/libpq/crypt.c): a secret that already LOOKS like a real MD5 or
// SCRAM-SHA-256 verifier (classifyPasswordSecret validates the exact shape,
// not just a prefix) cannot be reversed, so it is stored verbatim regardless
// of the target encryption; anything else is freshly hashed to whatever
// password_encryption currently names. The over-512-byte guard mirrors
// crypt.c's MAX_ENCRYPTED_PASSWORD_LEN check (out-of-line TOAST storage
// would break pre-database-selection authentication).
func encryptRolePassword(role, password string, resolveCurrent currentGUCResolver) (secret string, credType byte, err error) {
	switch classifyPasswordSecret(password) {
	case rolePasswordMD5:
		secret, credType = password, 2
	case rolePasswordSCRAM:
		secret, credType = password, 3
	default:
		if strings.EqualFold(resolvePasswordEncryption(resolveCurrent), "md5") {
			secret = auth.MD5Shadow(password, role)
			credType = 2
		} else {
			sec, serr := auth.NewSCRAMSecretWithIterations(password, resolveScramIterations(resolveCurrent))
			if serr != nil {
				return "", 0, serr
			}
			secret = sec.String()
			credType = 3
		}
	}
	// The length cap applies uniformly — including to an already-encrypted
	// secret stored verbatim — matching crypt.c's encrypt_password, which
	// checks strlen(encrypted_password) AFTER either branch, not just the
	// freshly-hashed one (out-of-line TOAST storage would break
	// pre-database-selection authentication).
	if len(secret) > 512 {
		return "", 0, &roleError{
			code:   errcodes.ProgramLimitExceeded,
			msg:    "encrypted password is too long",
			detail: "Encrypted passwords must be no longer than 512 bytes.",
		}
	}
	return secret, credType, nil
}

// resolvePasswordEncryption reads the calling session's live
// password_encryption GUC (postgres/src/backend/commands/user.c CreateRole/
// AlterRole read Password_encryption when hashing a plaintext PASSWORD),
// falling back to PG's own default ("scram-sha-256") whenever no
// session/GUC is available.
func resolvePasswordEncryption(resolveCurrent currentGUCResolver) string {
	if resolveCurrent == nil {
		return "scram-sha-256"
	}
	val, ok := resolveCurrent("password_encryption")
	if !ok || val == "" {
		return "scram-sha-256"
	}
	return val
}

// passwordVerifiesEmpty mirrors plain_crypt_verify(role, password, "", …)
// as used by CreateRole/AlterRole's empty-password guard (postgres/src/
// backend/libpq/crypt.c): it decides whether a user-supplied PASSWORD value
// — plaintext OR already pre-encrypted — actually represents an empty
// password, which PG refuses to store in any form.
func passwordVerifiesEmpty(role, password string) bool {
	switch classifyPasswordSecret(password) {
	case rolePasswordMD5:
		return password == auth.MD5Shadow("", role)
	case rolePasswordSCRAM:
		secret, err := auth.ParseSCRAMSecret(password)
		if err != nil {
			return false
		}
		return secret.VerifySCRAMSecretFromPassword("")
	default:
		return password == ""
	}
}

// classifyPasswordSecret mirrors get_password_type (postgres/src/backend/
// libpq/crypt.c): a secret is only "already encrypted" if it is a REAL MD5
// hash (exactly "md5" + 32 lowercase-hex chars — a shape check, not a
// prefix check) or a REAL SCRAM-SHA-256 verifier that fully parses
// (iteration count, salt, and both 32-byte keys all well-formed). Anything
// that merely looks like one of those shapes without actually being valid
// (garbage trailing an "md5..." prefix, an "SCRAM-SHA-256$…" string with a
// malformed body) is PLAINTEXT and gets freshly hashed, exactly like
// upstream re-hashes a bogus lookalike instead of storing it verbatim.
func classifyPasswordSecret(secret string) rolePasswordKind {
	if isValidMD5PasswordHash(secret) {
		return rolePasswordMD5
	}
	if _, err := auth.ParseSCRAMSecret(secret); err == nil {
		return rolePasswordSCRAM
	}
	return rolePasswordPlain
}

// isValidMD5PasswordHash checks the exact MD5_PASSWD_LEN/MD5_PASSWD_CHARSET
// shape from postgres/src/include/common/md5.h: "md5" followed by exactly
// 32 lowercase hex digits. A prefix-only check (as this file used before)
// misclassifies e.g. "md5012345678901234567890123456789zz" (trailing
// garbage) as an already-encrypted secret instead of re-hashing it.
func isValidMD5PasswordHash(secret string) bool {
	if len(secret) != 35 || !strings.HasPrefix(secret, "md5") {
		return false
	}
	for _, c := range secret[3:] {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// resolveScramIterations reads the calling session's live scram_iterations
// GUC (postgres/src/backend/commands/user.c CreateRole/AlterRole read the
// same setting when hashing a plaintext PASSWORD) so SET scram_iterations =
// N actually changes newly-derived verifiers' PBKDF2 cost, matching
// upstream. Falls back to auth's own default whenever no session/GUC is
// available or the stored value doesn't parse (auth.NewSCRAMSecretWithIterations
// applies the same non-positive fallback, so 0 here is safe).
func resolveScramIterations(resolveCurrent currentGUCResolver) int {
	if resolveCurrent == nil {
		return 0
	}
	val, ok := resolveCurrent("scram_iterations")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return 0
	}
	return n
}

type rolePasswordKind int

const (
	rolePasswordPlain rolePasswordKind = iota
	rolePasswordNull
	rolePasswordMD5
	rolePasswordSCRAM
)

// changeCredential gives a role the credential of attrs in the store that
// logins look at, or none, until ctx's transaction is rolled back.
func (s *Server) changeCredential(ctx *executor.Context, name string, attrs *catalog.RoleAttrs) {
	store, ok := s.cfg.UserStore.(*auth.MapUserStore)
	if !ok || store == nil {
		return
	}
	name = strings.ToLower(name)
	if old, had := store.Lookup(name); had {
		ctx.OnRollback(func() { store.Set(name, old) })
	} else {
		ctx.OnRollback(func() { store.Remove(name) })
	}
	store.Remove(name)
	if attrs == nil || attrs.CredType == 0 {
		return
	}
	if cred, err := auth.CredentialFromSecret(attrs.Secret); err == nil {
		store.Set(name, cred)
	}
}

// alterRoleConfigOp is the result of a successful parseAlterRoleConfig
// classification: an `ALTER ROLE <name> [IN DATABASE <dbname>] SET <config>
// = <value>` / `RESET <config>` / `RESET ALL` statement. Mirrors
// parseAlterDatabaseConfig (internal/server/database_ddl.go) — same
// string-prefix wire-dispatch bypass, complementary setrole != 0 half of
// pg_db_role_setting. M0119-0004-ACLHEAP (ALTER ROLE ... SET follow-up).
type alterRoleConfigOp struct {
	roleName    string
	allRoles    bool // true for "ALTER ROLE ALL SET/RESET ..." (role_specification = ALL, an unquoted keyword — roleName is meaningless when this is set)
	hasDatabase bool // true when an "IN DATABASE <dbname>" clause was present
	dbName      string
	configName  string // empty when resetAll
	configValue string // meaningful only when !reset && !resetAll && !fromCurrent
	valueErr    error  // flatten_set_variable_args failure, raised at apply time
	reset       bool   // RESET <name>
	resetAll    bool   // RESET ALL
	fromCurrent bool   // SET <name> FROM CURRENT — configValue resolved at apply time
}

// parseAlterRoleConfig recognises the SET/RESET forms of ALTER ROLE/USER
// described on alterRoleConfigOp, with an optional "IN DATABASE <dbname>"
// clause between the role name and SET/RESET. Returns ok=false for any
// other SQL (including the attribute/RENAME forms tryHandleRoleDDL handles
// elsewhere), leaving the caller to fall through to its existing behaviour.
//
// "ALTER ROLE ALL SET ..." (PG grammar: `ALTER ROLE ALL opt_in_database
// SetResetClause`, gram.y ~line 1377 — a distinct production from the
// RoleSpec-carrying form, not `RoleSpec: ALL`; AlterRoleSet, user.c ~line
// 1000, leaves `roleid = InvalidOid` (0) when `stmt->role == NULL`) is
// recognised below as op.allRoles when the bare, UNQUOTED keyword ALL
// follows ALTER ROLE/USER — a quoted `"ALL"`/`"all"` names a real role and
// must still resolve via RoleOID, exactly like real PG's grammar only
// matches the bare ALL keyword token.
func parseAlterRoleConfig(sql string) (alterRoleConfigOp, bool) {
	s := strings.TrimSpace(sql)
	for strings.HasSuffix(s, ";") {
		s = strings.TrimSpace(strings.TrimSuffix(s, ";"))
	}
	lower := strings.ToLower(s)
	var stripped string
	switch {
	case strings.HasPrefix(lower, "alter role "):
		stripped = s[len("alter role "):]
	case strings.HasPrefix(lower, "alter user "):
		stripped = s[len("alter user "):]
	default:
		return alterRoleConfigOp{}, false
	}
	quoted := strings.HasPrefix(strings.TrimLeft(stripped, " \t\r\n"), `"`)
	roleName, rest, ok := splitLeadingSQLToken(stripped)
	if !ok || roleName == "" {
		return alterRoleConfigOp{}, false
	}
	op := alterRoleConfigOp{roleName: roleName}
	if !quoted && strings.EqualFold(roleName, "all") {
		op.allRoles = true
		op.roleName = ""
	}
	lowerRest := strings.ToLower(rest)
	if strings.HasPrefix(lowerRest, "in database ") {
		dbName, r2, ok := splitLeadingSQLToken(rest[len("in database "):])
		if !ok || dbName == "" {
			return alterRoleConfigOp{}, false
		}
		op.hasDatabase = true
		op.dbName = dbName
		rest = r2
		lowerRest = strings.ToLower(rest)
	}
	switch {
	case strings.HasPrefix(lowerRest, "set "):
		rest = strings.TrimSpace(rest[len("set "):])
		if name, value, reset, matched := parseSetRestSpecialForm(rest); matched {
			op.configName = name
			if reset {
				op.reset = true
			} else {
				op.configValue = value
			}
			return op, true
		}
		configName, rest, ok := splitLeadingConfigName(rest)
		if !ok || configName == "" {
			return alterRoleConfigOp{}, false
		}
		// "var_name FROM CURRENT" — see parseAlterDatabaseConfig's identical
		// branch for the grammar citation; resolved at apply time.
		if strings.EqualFold(strings.TrimSpace(rest), "from current") {
			op.configName = configName
			op.fromCurrent = true
			return op, true
		}
		switch lr := strings.ToLower(rest); {
		case strings.HasPrefix(lr, "to "):
			rest = strings.TrimSpace(rest[len("to "):])
		case strings.HasPrefix(rest, "="):
			rest = strings.TrimSpace(rest[1:])
		default:
			return alterRoleConfigOp{}, false
		}
		if strings.EqualFold(rest, "default") {
			op.configName = configName
			op.reset = true
			return op, true
		}
		value, ok, valueErr := flattenConfigValueList(configName, rest)
		if !ok {
			return alterRoleConfigOp{}, false
		}
		op.configName = configName
		op.configValue = value
		op.valueErr = valueErr
		return op, true
	case strings.HasPrefix(lowerRest, "reset "):
		rest = strings.TrimSpace(rest[len("reset "):])
		if strings.EqualFold(rest, "all") {
			op.resetAll = true
			return op, true
		}
		configName, _, ok := splitLeadingConfigName(rest)
		if !ok || configName == "" {
			return alterRoleConfigOp{}, false
		}
		op.configName = configName
		op.reset = true
		return op, true
	}
	return alterRoleConfigOp{}, false
}

// applyAlterRoleConfig applies ALTER ROLE ... SET / RESET.
func (run *roleRun) applyAlterRoleConfig(op alterRoleConfigOp) error {
	r, err := run.rights()
	if err != nil {
		return err
	}
	who := run.who
	var roleOid uint32
	roleName := strings.Trim(op.roleName, `"`)
	if !op.allRoles {
		if isReservedRoleName(roleName) {
			return alterReservedRoleErr(roleName)
		}
		switch special := strings.ToLower(op.roleName); special {
		case "current_role", "current_user", "session_user":
			roleName = who.resolve(roleName, special)
		}
		var found bool
		roleOid, found = r.im.RoleOID(roleName)
		if !found {
			return roleDoesNotExistErr(roleName)
		}
	}
	// op.allRoles ("ALTER ROLE ALL ...") leaves roleOid at its zero value —
	// real PG's AlterRoleSet does the same (roleid stays InvalidOid/0 when
	// stmt->role == NULL), so it lands in the same setrole=0 row as any
	// other cluster-wide override; see parseAlterRoleConfig's doc comment.
	if roleOid != 0 || !op.hasDatabase {
		if err := r.checkAlterSetting(roleName, roleOid); err != nil {
			return err
		}
	}
	var dbOid uint32
	if op.hasDatabase {
		// IN DATABASE names any database; the row is keyed by its own
		// pg_database oid (AlterRoleSet, commands/user.c). M0122-0008a.
		oid, found := run.s.settingDatabaseOid(op.dbName)
		if !found {
			return &roleError{code: errcodes.UndefinedDatabase,
				msg: fmt.Sprintf("database %q does not exist", strings.Trim(op.dbName, `"`))}
		}
		if roleOid == 0 {
			// The same as ALTER DATABASE ... SET, with the same check.
			if err := run.s.checkDatabaseOwner(run.s.settingDatabaseName(op.dbName), who.acting); err != nil {
				return &roleError{code: databaseDDLErrorSQLState(err), msg: err.Error()}
			}
		}
		dbOid = oid
	}
	if op.fromCurrent {
		// Resolve the live session's CURRENT effective value now — see
		// applyAlterDatabaseConfig's identical branch for the rationale
		// (only reached once any "IN DATABASE <other>" no-op has already
		// returned above).
		val, ok := run.setting(op.configName)
		if !ok {
			return &roleError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("unrecognized configuration parameter %q", op.configName)}
		}
		op.configValue = val
	}
	if op.valueErr != nil {
		return &roleError{code: errcodes.InvalidParameterValue, msg: op.valueErr.Error()}
	}
	checks := settingChecks{name: run.ectx.CheckSettingName, privilege: run.ectx.CheckSetPrivilege}
	if err := alterSetting(r.im.RoleConfigEntries(roleOid, dbOid), op.configName, op.configValue, op.reset, op.resetAll, checks, settingStore{
		set:      func(name, value string) { r.im.SetRoleConfig(roleOid, dbOid, name, value) },
		reset:    func(name string) { r.im.ResetRoleConfig(roleOid, dbOid, name) },
		resetAll: func() { r.im.ResetAllRoleConfig(roleOid, dbOid) },
	}); err != nil {
		return &roleError{code: err.Code, msg: err.Message, detail: err.Detail, hint: err.Hint}
	}
	if !executor.CatalogHeapSyncAvailable(run.ectx) {
		return nil
	}
	return executor.SyncDbRoleSettingRow(run.ectx, dbOid, roleOid, r.im.RoleConfigEntries(roleOid, dbOid))
}

// roleRenameFromAlter recognises the `ALTER ROLE/USER <name> RENAME TO
// <newname>` form and extracts both names. ok is false for any other ALTER
// ROLE/USER shape (attribute form, SET/RESET, IN DATABASE).
func roleRenameFromAlter(norm string) (name, newName string, ok bool) {
	var rest string
	switch {
	case strings.HasPrefix(norm, "alter role "):
		rest = strings.TrimSpace(norm[len("alter role "):])
	case strings.HasPrefix(norm, "alter user "):
		rest = strings.TrimSpace(norm[len("alter user "):])
	case strings.HasPrefix(norm, "alter group "):
		rest = strings.TrimSpace(norm[len("alter group "):])
	default:
		return "", "", false
	}
	name = extractFirstSQLIdent(norm, rest)
	if name == "" {
		return "", "", false
	}
	pos := strings.Index(rest, name)
	if pos < 0 {
		return "", "", false
	}
	tail := strings.TrimSpace(rest[pos+len(name):])
	if !strings.HasPrefix(tail, "rename to ") {
		return "", "", false
	}
	tail = strings.TrimSpace(tail[len("rename to "):])
	newName = extractFirstSQLIdent(norm, tail)
	if newName == "" {
		return "", "", false
	}
	return name, newName, true
}

// roleDoesNotExistErr builds PG's 42704-shaped role error text (the
// "does not exist" phrasing routes through roleErrorSQLState below).
func roleDoesNotExistErr(name string) error {
	return &roleError{code: errcodes.UndefinedObject, msg: "role \"" + name + "\" does not exist"}
}

// roleAlreadyExistsErr builds PG's 42710-shaped "role already exists" error
// (RenameRole's "make sure the new name doesn't exist" check, user.c).
func roleAlreadyExistsErr(name string) error {
	return &roleError{code: errcodes.DuplicateObject, msg: "role \"" + name + "\" already exists"}
}


// reservedRoleNameErr builds PG's 42939-shaped "reserved role name" error
// (RenameRole's IsReservedName check, user.c: names starting with "pg_" are
// reserved for the system). PG pairs this errmsg with a fixed errdetail at
// all three call sites (user.c:356,1388,1395), not a per-name one.
func reservedRoleNameErr(name string) error {
	return &roleError{
		code:   errcodes.ReservedName,
		msg:    "role name \"" + name + "\" is reserved",
		detail: "Role names starting with \"pg_\" are reserved.",
	}
}

type roleError struct {
	code   errcodes.Code
	msg    string
	detail string
	hint   string
	pos    int // 1-based byte offset, 0 for none
}

func (e *roleError) Error() string { return e.msg }

// extractFirstSQLIdent extracts the first SQL identifier (quoted or unquoted)
// from rest.  norm is used only for error context; it is not otherwise needed.
// Returns "" on failure.
func extractFirstSQLIdent(_ string, rest string) string {
	if rest == "" {
		return ""
	}
	// Double-quoted identifier: preserves internal case after lower-casing
	// by normalizeCompatSQL, so "RegresS" becomes "regress".
	if rest[0] == '"' {
		// A quoted identifier ends at the first '"' not followed by
		// another; a doubled "" is one literal quote (scan.l xdinside /
		// xddouble). Stopping at the first '"' cut "regress_""quoted" to
		// "regress_". M0149-0001h1a10.
		var b strings.Builder
		for i := 1; i < len(rest); i++ {
			if rest[i] == '"' {
				if i+1 < len(rest) && rest[i+1] == '"' {
					b.WriteByte('"')
					i++
					continue
				}
				return b.String()
			}
			b.WriteByte(rest[i])
		}
		return b.String() // unbalanced quote — take the rest
	}
	// Unquoted identifier: take up to first space/semicolon.
	end := strings.IndexAny(rest, " \t\n\r;,")
	if end < 0 {
		return rest
	}
	return rest[:end]
}

// firstTopLevelSemicolon returns the byte index of the first ';' that is not
// inside a single-/double-quoted string, a dollar-quoted string, or a comment.
// Returns -1 when there is no such separator.
func firstTopLevelSemicolon(sql string) int {
	i, n := 0, len(sql)
	for i < n {
		c := sql[i]
		switch {
		case c == ';':
			return i
		case c == '\'' || c == '"':
			// Skip a quoted string; doubled quote is an escaped quote.
			q := c
			i++
			for i < n {
				if sql[i] == q {
					if i+1 < n && sql[i+1] == q {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
		case c == '-' && i+1 < n && sql[i+1] == '-':
			// Line comment to end of line.
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			// Block comment (PostgreSQL block comments do not nest in this
			// simplified scan; role/DDL setup never relies on nesting).
			i += 2
			for i < n && !(sql[i] == '*' && i+1 < n && sql[i+1] == '/') {
				i++
			}
			i += 2
		case c == '$':
			// Dollar-quoted string: $tag$ … $tag$.
			if tag, after, isDollar := scanDollarTag(sql, i); isDollar {
				if rel := strings.Index(sql[after:], tag); rel >= 0 {
					i = after + rel + len(tag)
					continue
				}
				return -1 // unterminated dollar quote — no top-level separator
			}
			i++
		default:
			i++
		}
	}
	return -1
}

// scanDollarTag recognises a dollar-quote opening tag ($tag$ or $$) starting at
// sql[i]. On success it returns the full tag text, the index just past it, and
// true. Tags are $ + optional identifier chars + $.
func scanDollarTag(sql string, i int) (tag string, after int, ok bool) {
	n := len(sql)
	if i >= n || sql[i] != '$' {
		return "", 0, false
	}
	j := i + 1
	for j < n {
		ch := sql[j]
		if ch == '$' {
			return sql[i : j+1], j + 1, true
		}
		if ch != '_' && !(ch >= 'a' && ch <= 'z') && !(ch >= 'A' && ch <= 'Z') &&
			!(ch >= '0' && ch <= '9') {
			return "", 0, false
		}
		j++
	}
	return "", 0, false
}

// roleErrorSQLState returns the SQLSTATE for role-related errors.
// PostgreSQL uses 42704 (undefined_object) for "role does not exist".
func roleErrorSQLState(err error) errcodes.Code {
	if re, ok := err.(*roleError); ok && re.code != "" {
		return re.code
	}
	if err != nil && strings.Contains(err.Error(), "does not exist") {
		return errcodes.UndefinedObject
	}
	return errcodes.SystemError
}

// isUserMappingDDL tells CREATE / ALTER / DROP USER MAPPING from the statements
// on a role called mapping. The parser handles them, so one that comes here
// has a syntax error.
func isUserMappingDDL(norm string) bool {
	w := strings.Fields(norm)
	return len(w) > 3 && w[1] == "user" && w[2] == "mapping" && (w[3] == "for" || w[3] == "if")
}
