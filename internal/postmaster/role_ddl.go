package postmaster

// role_ddl.go — in-process CREATE/ALTER/DROP ROLE handler (M0095-0006;
// restart persistence + credentials root-0021).
//
// goopg's parser does not yet include a full CREATE/DROP ROLE grammar, so
// these statements reach the wire layer as parse failures. tryHandleRoleDDL
// intercepts them before the generic compatNoopCommandTag path so that:
//   - CREATE ROLE / CREATE USER / CREATE GROUP: registers the role in the
//     server's in-memory role set (Server.roles) and the catalog role
//     registry, applies the option list (role_stmt.go), and mirrors the credential into the live auth
//     UserStore so password/md5/scram logins authenticate immediately.
//   - ALTER ROLE / ALTER USER (attribute form), ALTER GROUP: the same for an
//     existing role.
//   - ALTER ROLE / ALTER USER ... RENAME TO: re-keys the role registry entry
//     (preserving its OID) and the live auth credential (root-0021 follow-up).
//   - DROP ROLE / DROP USER / DROP GROUP: unregisters everywhere.
//
// Persistence mirrors PostgreSQL's pg_authid model (base store + WAL tail):
// each mutation (a) appends a RecordKindRoleState/DropRole WAL record — the
// crash-recovery tail — and (b) rebuilds the pg_authid heap file
// (global/1260) via initdb.SyncPgAuthidFile — the durable base that survives
// checkpoint-driven WAL segment pruning. Startup loads the heap base first
// (LoadRolesFromAuthidHeap), then replays newer WAL records on top.
//
// Passwords are never persisted in cleartext: `PASSWORD 'x'` becomes an
// upstream-format SCRAM-SHA-256 verifier (auth.NewSCRAMSecret — the same
// generator initdb uses for the bootstrap superuser's rolpassword),
// mirroring PG's encrypt_password (postgres/src/backend/libpq/crypt.c) under
// the default password_encryption = 'scram-sha-256'. A pre-computed
// SCRAM-SHA-256$… or md5<hex> secret is stored verbatim, exactly like PG.

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/goopg/goopg/internal/libpq/auth"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/libpq"
	"github.com/goopg/goopg/internal/utils/errcodes"
)

// tryHandleRoleDDL returns (handled, err). dbName is the calling
// connection's own database (connTx.DBName) — needed only for the ALTER
// ROLE ... [IN DATABASE ...] SET/RESET branch, mirroring
// tryHandleDatabaseDDL's liveDBName parameter.
//   - handled=true, err=nil:   statement was handled successfully
//   - handled=true, err!=nil:  statement was handled but failed (e.g. role not found)
//   - handled=false, err=nil:  not a role DDL statement; caller should continue
// actingRole is variadic (not a plain trailing string) so the ~30 existing
// direct-call test sites that predate the M0134-0114 privilege-attribute
// checks below keep compiling unchanged — omitting it defaults to "", the
// connTx.NonSuperuserRole convention for "the bootstrap superuser", which
// bypasses every check exactly as those tests' pre-existing behavior
// assumed. Only the wire-dispatch call sites (dispatch.go,
// dispatch_extended.go) pass the caller's real effective role.
func (s *Server) tryHandleRoleDDL(sql string, dbName string, resolveCurrent currentGUCResolver, actingRole ...string) (bool, error) {
	var who roleActor
	if len(actingRole) > 0 {
		who.acting = actingRole[0]
	}
	if len(actingRole) > 1 {
		who.session = actingRole[1]
	}
	norm := normalizeCompatSQL(sql)
	if isUserMappingDDL(norm) {
		return false, nil
	}
	// CREATE / ALTER / DROP ROLE are not read-only commands
	// (ClassifyUtilityCommandAsReadOnly): a standby refuses them.
	// M0149-0009a.
	if tag := roleDDLReadOnlyTag(norm); tag != "" && s.cfg.IsStandby != nil && s.cfg.IsStandby() {
		return true, &roleError{code: errcodes.ReadOnlySQLTransaction, msg: "cannot execute " + tag + " in a read-only transaction"}
	}
	switch {
	case strings.HasPrefix(norm, "create role "), strings.HasPrefix(norm, "create user "),
		strings.HasPrefix(norm, "create group "):
		st, ok, err := parseRoleStmt(sql, who)
		if !ok || err != nil {
			return ok, err
		}
		return true, s.createRole(&st, who, resolveCurrent)

	case strings.HasPrefix(norm, "alter role "), strings.HasPrefix(norm, "alter user "),
		strings.HasPrefix(norm, "alter group "):
		if op, ok := parseAlterRoleConfig(sql); ok {
			return s.applyAlterRoleConfig(op, dbName, resolveCurrent, who)
		}
		if oldName, newName, ok := roleRenameFromAlter(norm); ok {
			return true, s.renameRole(oldName, newName, who)
		}
		st, ok, err := parseRoleStmt(sql, who)
		if !ok || err != nil {
			return ok, err
		}
		return true, s.alterRole(&st, who, resolveCurrent)

	case strings.HasPrefix(norm, "drop role "), strings.HasPrefix(norm, "drop user "),
		strings.HasPrefix(norm, "drop group "):
		name, ifExists := roleNameFromDrop(norm)
		if name == "" {
			return false, nil // malformed; let caller handle
		}
		// Capture the OID before the registry removal — the heap DELETE
		// (B4.5) stamps the pg_authid row by oid.
		//
		// NOTE: this "drop role/user/group" arm is dead for the actual
		// wire-protocol DROP ROLE/USER/GROUP statement — that parses as a
		// generic parser.DropCompatStmt and is handled entirely by
		// executor's execDropCompat (operators_ddl.go), which is also
		// where RoleDropDependencyDescriptions is wired in (see there for
		// the live dependency-check call site; root-0021's dispatch.go
		// comment documents the same bypass for OnRoleDropped). This arm
		// only still fires for tests that call tryHandleRoleDDL directly.
		var oid uint32
		if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
			oid, _ = im.RoleOID(name)
		}
		if err := s.unregisterRole(name, ifExists); err != nil {
			return true, err
		}
		// Also unregister from catalog.
		if s.cfg.Catalog != nil {
			s.cfg.Catalog.UnregisterRole(name)
		}
		s.removeRoleCredential(name)
		if err := s.deleteAuthidHeapRow(oid); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, nil
}

// syncAuthidHeapRow re-syncs the single pg_authid row for a role (CREATE/ALTER/
// RENAME) from its own short-lived transaction, mirroring B4.2's
// syncDbRoleSettingHeap. pg_authid is SHARED (global/1260); the executor writer
// stamps the old row + writes the current state + maintains the 2676/2677
// indexes.
func (s *Server) syncAuthidHeapRow(rolname string, oid uint32, attrs catalog.RoleAttrs) error {
	if oid == 0 {
		return nil
	}
	secret := ""
	if attrs.CredType != 0 {
		secret = attrs.Secret
	}
	return s.runAuthidHeapTxn(func(ectx *executor.Context) error {
		return executor.SyncAuthidRow(ectx, oid, rolname, attrs.Superuser, attrs.CanLogin,
			attrs.Inherit, attrs.CreateDB, attrs.CreateRole, attrs.Replication,
			attrs.BypassRLS, attrs.ConnLimit, secret, attrs.ValidUntil)
	})
}

// deleteAuthidHeapRow stamps the pg_authid row for oid deleted (DROP ROLE) from
// its own short-lived transaction (a real XLOG_HEAP_DELETE on global/1260).
func (s *Server) deleteAuthidHeapRow(oid uint32) error {
	if oid == 0 {
		return nil
	}
	return s.runAuthidHeapTxn(func(ectx *executor.Context) error {
		return executor.DeleteAuthidRow(ectx, oid)
	})
}

// runAuthidHeapTxn opens a short-lived internal transaction wired for catalog
// heap writes and runs fn against it, committing on success. Mirrors B4.2's
// syncDbRoleSettingHeap scaffolding (own Begin/Snapshot/Commit). A missing
// Pool/TxnMgr (or a catalog with no on-disk pg_attribute, e.g. an in-memory
// test harness) is a no-op — the registry already holds the runtime truth.
func (s *Server) runAuthidHeapTxn(fn func(*executor.Context) error) error {
	return s.runCatalogHeapTxn(catalog.DefaultDBOid, fn) // resolve pg_attribute for the heap-sync guard
}

// runCatalogHeapTxn is runAuthidHeapTxn for the catalogs of database dbOid.
func (s *Server) runCatalogHeapTxn(dbOid uint32, fn func(*executor.Context) error) error {
	if s.cfg.Pool == nil || s.cfg.TxnMgr == nil {
		return nil
	}
	ectx := executor.NewContext()
	ectx.Pool = s.cfg.Pool
	ectx.Catalog = s.cfg.Catalog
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
	ectx.TxnMgr = s.cfg.TxnMgr
	ectx.Tx = tx
	ectx.Snap = snap
	ectx.WAL = s.cfg.WAL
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
func (s *Server) renameRole(name, newName string, who roleActor) error {
	isBootstrap := strings.EqualFold(name, "postgres")
	if !s.roleExists(name) && !isBootstrap {
		return roleDoesNotExistErr(name)
	}
	if strings.EqualFold(name, who.resolve("", "session_user")) {
		return &roleError{code: errcodes.FeatureNotSupported, msg: "session user cannot be renamed"}
	}
	if strings.EqualFold(name, who.name()) {
		return &roleError{code: errcodes.FeatureNotSupported, msg: "current user cannot be renamed"}
	}
	if r := s.rights(who); isBootstrap && r != nil && !r.super {
		return r.checkRename(name, catalog.BootstrapSuperuserOID)
	}
	if isBootstrap {
		// The bootstrap superuser's identity is hardcoded to the literal
		// name "postgres" in several places (RoleOID, initdb's pg_authid
		// seeding); renaming it away is a structural change out of this
		// slice's scope, not just a persistence gap.
		return &roleError{code: errcodes.FeatureNotSupported, msg: "cannot rename the bootstrap superuser"}
	}
	if isReservedRoleName(newName) {
		return reservedRoleNameErr(newName)
	}
	if s.roleExists(newName) || strings.EqualFold(newName, "postgres") {
		return roleAlreadyExistsErr(newName)
	}
	im, isInMem := s.cfg.Catalog.(*catalog.InMemory)
	if r := s.rights(who); r != nil {
		oid, _ := im.RoleOID(name)
		if err := r.checkRename(name, oid); err != nil {
			return err
		}
	}
	// MD5 secrets are salted with the role name (pg_md5_encrypt(password +
	// rolname)), so a rename invalidates the stored verifier outright — PG
	// clears rolpassword whenever the pre-rename secret is MD5-shaped
	// (postgres/src/backend/commands/user.c RenameRole, "MD5 password
	// cleared because of role rename" NOTICE — the NOTICE text itself is not
	// yet wired to the wire protocol from this call site; ledgered
	// M0134-0148, same gap as encryptRolePassword's WARNING).
	clearMD5OnRename := isInMem
	if clearMD5OnRename {
		if a, ok := im.LookupRoleAttrs(name); !ok || a.CredType != 2 {
			clearMD5OnRename = false
		}
	}
	if isInMem && !im.RenameRole(name, newName) {
		return roleDoesNotExistErr(name)
	}
	s.rolesMu.Lock()
	delete(s.roles, name)
	s.roles[strings.ToLower(newName)] = struct{}{}
	s.rolesMu.Unlock()
	if clearMD5OnRename {
		if a, ok := im.LookupRoleAttrs(newName); ok {
			a.CredType = 0
			a.Secret = ""
			im.SetRoleAttrs(newName, a)
		}
	}
	if store, ok := s.cfg.UserStore.(*auth.MapUserStore); ok && store != nil {
		if clearMD5OnRename {
			store.Remove(strings.ToLower(name))
		} else if cred, found := store.Lookup(strings.ToLower(name)); found {
			store.Set(strings.ToLower(newName), cred)
			store.Remove(strings.ToLower(name))
		}
	}
	// Re-sync the pg_authid row by its (preserved) OID: the writer stamps the
	// old-name row and writes the row under the new rolname (B4.5). A RENAME is
	// just an attribute change that happens to touch rolname, so it rides the
	// same per-row path as CREATE/ALTER.
	var oid uint32
	attrs := catalog.RoleAttrs{Inherit: true, ConnLimit: -1}
	if isInMem {
		oid, _ = im.RoleOID(newName)
		if a, ok := im.LookupRoleAttrs(newName); ok {
			attrs = a
		}
	}
	return s.syncAuthidHeapRow(strings.ToLower(newName), oid, attrs)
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
// would break pre-database-selection authentication). The MD5-deprecation
// WARNING crypt.c also emits here is not yet wired to the wire protocol from
// this call site — ledgered M0134-0148, same NOTICE-plumbing gap as the
// empty-password case above.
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

// applyRoleCredential mirrors the role's credential into the live auth
// UserStore so password/md5/scram logins authenticate immediately (the
// exchange in internal/auth consults cfg.UserStore). No-ops when the store
// is absent or not the mutable map implementation.
func (s *Server) applyRoleCredential(name string, attrs catalog.RoleAttrs) {
	store, ok := s.cfg.UserStore.(*auth.MapUserStore)
	if !ok || store == nil {
		return
	}
	if attrs.CredType == 0 || attrs.Secret == "" {
		store.Remove(strings.ToLower(name))
		return
	}
	if cred, err := auth.CredentialFromSecret(attrs.Secret); err == nil {
		store.Set(strings.ToLower(name), cred)
	}
}

// removeRoleCredential drops the role's credential from the live UserStore.
func (s *Server) removeRoleCredential(name string) {
	if store, ok := s.cfg.UserStore.(*auth.MapUserStore); ok && store != nil {
		store.Remove(strings.ToLower(name))
	}
}

// roleConfigRegistry is the subset of catalog.Catalog the ALTER ROLE ...
// SET/RESET handler needs beyond RoleOID (already exposed directly on the
// catalog.Catalog interface). catalog.InMemory satisfies this interface.
// M0119-0004-ACLHEAP (ALTER ROLE ... SET follow-up).
type roleConfigRegistry interface {
	SetRoleConfig(roleOid, dbOid uint32, name, value string)
	ResetRoleConfig(roleOid, dbOid uint32, name string)
	ResetAllRoleConfig(roleOid, dbOid uint32)
	// RoleConfigEntries returns (roleOid, dbOid)'s current setconfig list,
	// read after a mutation to re-sync the pg_db_role_setting heap row (B4.2).
	RoleConfigEntries(roleOid, dbOid uint32) []string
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

// applyAlterRoleConfig applies a parsed ALTER ROLE ... SET/RESET operation,
// mirroring applyAlterDatabaseConfig's shape (role DDL has no notice-string
// channel, unlike database DDL's IF EXISTS-drop notice, so this returns
// (handled, err) rather than (handled, notice, err)). Naming any database
// other than the connection's own liveDBName via IN DATABASE is a silent
// no-op — see applyAlterDatabaseConfig's doc comment for why (goopg v0 has
// no GUC-override storage for a database it isn't connected to).
func (s *Server) applyAlterRoleConfig(op alterRoleConfigOp, liveDBName string, resolveCurrent currentGUCResolver, who roleActor) (bool, error) {
	if s.cfg.Catalog == nil {
		return false, nil
	}
	var roleOid uint32
	roleName := strings.Trim(op.roleName, `"`)
	if !op.allRoles {
		if isReservedRoleName(roleName) {
			return true, alterReservedRoleErr(roleName)
		}
		switch special := strings.ToLower(op.roleName); special {
		case "current_role", "current_user", "session_user":
			roleName = who.resolve(roleName, special)
		}
		var found bool
		roleOid, found = s.cfg.Catalog.RoleOID(roleName)
		if !found {
			return true, roleDoesNotExistErr(roleName)
		}
	}
	// op.allRoles ("ALTER ROLE ALL ...") leaves roleOid at its zero value —
	// real PG's AlterRoleSet does the same (roleid stays InvalidOid/0 when
	// stmt->role == NULL), so it lands in the same setrole=0 row as any
	// other cluster-wide override; see parseAlterRoleConfig's doc comment.
	reg, ok := s.cfg.Catalog.(roleConfigRegistry)
	if !ok {
		return false, nil
	}
	r := s.rights(who)
	if r != nil && (roleOid != 0 || !op.hasDatabase) {
		if err := r.checkAlterSetting(roleName, roleOid); err != nil {
			return true, err
		}
	}
	var dbOid uint32
	if op.hasDatabase {
		// IN DATABASE names any database; the row is keyed by its own
		// pg_database oid (AlterRoleSet, commands/user.c). M0122-0008a.
		oid, found := s.settingDatabaseOid(op.dbName)
		if !found {
			return true, &roleError{code: errcodes.UndefinedDatabase,
				msg: fmt.Sprintf("database %q does not exist", strings.Trim(op.dbName, `"`))}
		}
		if roleOid == 0 {
			// The same as ALTER DATABASE ... SET, with the same check.
			if err := s.checkDatabaseOwner(s.settingDatabaseName(op.dbName), who.acting); err != nil {
				return true, &roleError{code: databaseDDLErrorSQLState(err), msg: err.Error()}
			}
		}
		dbOid = oid
	}
	if op.fromCurrent {
		// Resolve the live session's CURRENT effective value now — see
		// applyAlterDatabaseConfig's identical branch for the rationale
		// (only reached once any "IN DATABASE <other>" no-op has already
		// returned above).
		if resolveCurrent == nil {
			return true, &roleError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("unrecognized configuration parameter %q", op.configName)}
		}
		val, ok := resolveCurrent(op.configName)
		if !ok {
			return true, &roleError{code: errcodes.UndefinedObject, msg: fmt.Sprintf("unrecognized configuration parameter %q", op.configName)}
		}
		op.configValue = val
	}
	if op.valueErr != nil {
		return true, &roleError{code: errcodes.InvalidParameterValue, msg: op.valueErr.Error()}
	}
	if !op.resetAll {
		name, code, msg, detail := configArrayItem(op.configName, op.configValue, op.reset)
		if code != "" {
			return true, &roleError{code: code, msg: msg, detail: detail}
		}
		op.configName = name
	}
	switch {
	case op.resetAll:
		reg.ResetAllRoleConfig(roleOid, dbOid)
	case op.reset:
		reg.ResetRoleConfig(roleOid, dbOid, op.configName)
	default:
		reg.SetRoleConfig(roleOid, dbOid, op.configName, op.configValue)
	}
	// B4.2: re-sync the (dbOid, roleOid) pg_db_role_setting heap row from the
	// current registry state — replaces RecordKindAlterRoleSetConfig(76)/
	// ResetConfig(77)/ResetAllConfig(78).
	if err := s.syncDbRoleSettingHeap(dbOid, roleOid, reg.RoleConfigEntries(roleOid, dbOid)); err != nil {
		return true, err
	}
	return true, nil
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

// roleNameFromDrop extracts (name, ifExists) from a normalised DROP ROLE/USER statement.
func roleNameFromDrop(norm string) (name string, ifExists bool) {
	var rest string
	switch {
	case strings.HasPrefix(norm, "drop role "):
		rest = strings.TrimSpace(norm[len("drop role "):])
	case strings.HasPrefix(norm, "drop user "):
		rest = strings.TrimSpace(norm[len("drop user "):])
	case strings.HasPrefix(norm, "drop group "):
		rest = strings.TrimSpace(norm[len("drop group "):])
	default:
		return "", false
	}
	if strings.HasPrefix(rest, "if exists ") {
		ifExists = true
		rest = strings.TrimSpace(rest[len("if exists "):])
	}
	name = extractFirstSQLIdent(norm, rest)
	return name, ifExists
}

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

// splitLeadingRoleDDL splits a multi-statement batch whose FIRST statement is a
// CREATE/DROP ROLE/USER/GROUP command — the forms the parser does not yet
// recognise, so the whole batch reaches the parse-failure recovery path. It
// returns (firstStmt, remainder, true) when the leading statement is role DDL
// AND there is at least one more statement after it; otherwise (… , false).
//
// Without this, dispatch's single-statement role-DDL intercept handles the
// WHOLE batch (e.g. "CREATE ROLE x; CREATE TABLE y") as just the CREATE ROLE
// and silently drops the trailing CREATE TABLE — the failure the *-conflict
// isolation specs' setup blocks hit (their setup is one batch). M0118-0008.
func splitLeadingRoleDDL(sql string) (first, rest string, ok bool) {
	end := firstTopLevelSemicolon(sql)
	if end < 0 {
		return "", "", false // single statement; let the normal intercept handle it
	}
	first = sql[:end]
	rest = strings.TrimSpace(sql[end+1:])
	if rest == "" {
		return "", "", false // trailing ';' only — not a real second statement
	}
	norm := normalizeCompatSQL(first)
	if isUserMappingDDL(norm) {
		return "", "", false
	}
	switch {
	case strings.HasPrefix(norm, "create role "), strings.HasPrefix(norm, "create user "),
		strings.HasPrefix(norm, "create group "),
		strings.HasPrefix(norm, "drop role "), strings.HasPrefix(norm, "drop user "),
		strings.HasPrefix(norm, "drop group "):
		return first, rest, true
	}
	return "", "", false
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

// roleErrorDetailFields returns the wire ErrorField(s) carrying a role
// error's errdetail, if any (e.g. reservedRoleNameErr's fixed pg_-prefix
// detail text). Empty for role errors with no PG errdetail counterpart.
func roleErrorDetailFields(err error) []libpq.ErrorField {
	var out []libpq.ErrorField
	if re, ok := err.(*roleError); ok {
		for _, f := range []libpq.ErrorField{
			{Code: libpq.FieldDetail, Value: re.detail}, {Code: libpq.FieldHint, Value: re.hint},
		} {
			if f.Value != "" {
				out = append(out, f)
			}
		}
		if re.pos > 0 {
			out = append(out, libpq.ErrorField{Code: libpq.FieldPosition, Value: strconv.Itoa(re.pos)})
		}
	}
	return out
}

// roleErrorDetail returns a role error's bare errdetail text (the
// extended-protocol counterpart of roleErrorDetailFields, whose wire-field
// wrapping is simple-query-only). "" when err carries no PG errdetail.
func roleErrorDetail(err error) string {
	if re, ok := err.(*roleError); ok {
		return re.detail
	}
	return ""
}

// isUserMappingDDL tells CREATE / ALTER / DROP USER MAPPING from the statements
// on a role called mapping. The parser handles them, so one that comes here
// has a syntax error.
func isUserMappingDDL(norm string) bool {
	w := strings.Fields(norm)
	return len(w) > 3 && w[1] == "user" && w[2] == "mapping" && (w[3] == "for" || w[3] == "if")
}

// roleDDLReadOnlyTag is the command tag of the role statement norm starts
// with (CREATE / ALTER / DROP ROLE | USER | GROUP), or "". M0149-0009a.
func roleDDLReadOnlyTag(norm string) string {
	for _, verb := range []string{"create", "alter", "drop"} {
		for _, obj := range []string{"role ", "user ", "group "} {
			if strings.HasPrefix(norm, verb+" "+obj) {
				return strings.ToUpper(verb) + " ROLE"
			}
		}
	}
	return ""
}

func roleErrorHint(err error) string {
	if re, ok := err.(*roleError); ok {
		return re.hint
	}
	return ""
}

func roleErrorPos(err error) int {
	if re, ok := err.(*roleError); ok {
		return re.pos
	}
	return 0
}
