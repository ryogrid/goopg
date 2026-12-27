package postgresfdw

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"time"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/libpq/client"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/utils/activity"
)

// Port of connection.c: the connections of a session to foreign servers, and
// the remote transactions on them.

const moduleName = "postgres_fdw"

// The custom wait events.
const (
	weConnect       = "PostgresFdwConnect"
	weCleanupResult = "PostgresFdwCleanupResult"
	weGetResult     = "PostgresFdwGetResult"
)

// Variables so that a test need not wait that long.
var (
	// connectionCleanupTimeout limits the cancelling of a query and each
	// cleanup command. After it the connection counts as dead.
	connectionCleanupTimeout = 30 * time.Second
	// retryCancelTimeout is the time until the cancel request is repeated, in
	// case the first one arrived while the remote session was idle.
	retryCancelTimeout = time.Second
)

// PendingRequest is an asynchronous request whose result has not been read from
// the connection yet, pendingAreq of PgFdwConnState.
type PendingRequest interface {
	// Process is process_pending_request: it reads the result, so that the
	// connection can be used for something else.
	Process(ctx *executor.Context) error
}

// RemoteConn is a connection of the cache.
type RemoteConn struct {
	*client.Conn
	// PendingAreq is the request that has to be processed before another
	// command can be sent; nil if there is none.
	PendingAreq PendingRequest

	cache *connCache
}

// connEntry is ConnCacheEntry. The key is the OID of the user mapping, not
// server and user, so that all users of a PUBLIC mapping share a connection.
// The fields after conn mean nothing while conn is nil.
type connEntry struct {
	umid              uint32
	conn              *RemoteConn
	xactDepth         int  // 0: no transaction open, 1: main one, 2: one savepoint, ...
	havePrepStmt      bool // statements were prepared in this transaction
	haveError         bool // a subtransaction was aborted in this transaction
	changingXactState bool // a change of the transaction state is in progress
	parallelCommit    bool
	parallelAbort     bool
	invalidated       bool // reconnect as soon as possible
	keepConnections   bool
	unasked           bool // made for a remote estimate that upstream might not have asked for
	serverOID         uint32

	// The catalog rows the connection was made with.
	serverState, mappingState catalog.ForeignRowState

	cursors map[*remoteCursor]struct{}
}

// remoteCursor is a cursor open on a connection. The remote server closes it
// when the transaction it was declared in ends or is rolled back; the scan it
// belongs to can live longer here.
type remoteCursor struct {
	number uint32
	depth  int // of the remote transaction it was declared in
	open   bool
}

func (e *connEntry) dropCursors(depth int) {
	for c := range e.cursors {
		if c.depth >= depth {
			c.open = false
			delete(e.cursors, c)
		}
	}
}

// connCache is the ConnectionHash of a session with the static variables of
// connection.c.
type connCache struct {
	info executor.SessionInfo
	xact *executor.XactCallbacks
	im   *catalog.InMemory

	entries           []*connEntry // in the order of hash_seq_search
	maxBucket         uint32       // of the hash table that ConnectionHash is
	cursorNumber      uint32
	prepStmtNumber    uint32
	xactGotConnection bool   // the callbacks have something to do
	epoch             uint64 // of the catalog when the entries were last checked
}

func internalError(format string, args ...any) error {
	return &executor.ExecError{Code: "XX000", Message: fmt.Sprintf(format, args...)}
}

// execError turns the errors of the optimizer's lookups into the executor's.
func execError(err error) error {
	var pe *optimizer.PlanError
	if errors.As(err, &pe) {
		return &executor.ExecError{Code: pe.Code, Message: pe.Message}
	}
	return err
}

func isDone(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func stmtContext(ctx *executor.Context) context.Context {
	if ctx.Ctx == nil {
		return context.Background()
	}
	return ctx.Ctx
}

// existingCache returns the session's cache, or nil if it has none yet.
func existingCache(ctx *executor.Context) *connCache {
	cc, _ := ctx.SessionModules.State(moduleName).(*connCache)
	return cc
}

func sessionCache(ctx *executor.Context) (*connCache, error) {
	if cc := existingCache(ctx); cc != nil {
		return cc, nil
	}
	// A parallel worker has neither; using the leader's connection from there
	// would mix up the protocol.
	if ctx.SessionModules == nil || ctx.XactCallbacks == nil {
		return nil, internalError("postgres_fdw connections can only be used in a client session")
	}
	im, ok := executor.UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, internalError("postgres_fdw needs the session's catalog")
	}
	for _, e := range []string{weConnect, weCleanupResult, weGetResult} {
		activity.RegisterExtensionWaitEvent(e)
	}
	cc := &connCache{info: ctx.SessionModules.SessionInfo, xact: ctx.XactCallbacks, im: im, epoch: im.ForeignRowEpoch()}
	cc.xact.Register(cc.xactCallback, cc.subxactCallback)
	ctx.SessionModules.AddState(moduleName, cc)
	return cc, nil
}

// wait marks the session as waiting until the returned function is called.
func (cc *connCache) wait(event string) func() {
	if cc.info.Activity == nil {
		return func() {}
	}
	cc.info.Activity.WaitEventStart(cc.info.ProcNum, activity.WaitTypeExtension, event)
	return func() { cc.info.Activity.WaitEventEnd(cc.info.ProcNum) }
}

// MessageStart closes the connections whose server or user mapping has changed,
// also those the statement does not use.
func (cc *connCache) MessageStart() { cc.processInvalidations() }

// Close closes all connections.
func (cc *connCache) Close() {
	for _, e := range cc.entries {
		e.disconnect()
	}
}

// GetConnectionFor is GetConnection with GetUserMapping: checkAsUser is the user
// whose mapping counts.
func GetConnectionFor(ctx *executor.Context, serverOID, checkAsUser uint32, willPrepStmt bool) (*RemoteConn, error) {
	user, err := userMapping(ctx, serverOID, checkAsUser)
	if err != nil {
		return nil, err
	}
	return GetConnection(ctx, user, willPrepStmt)
}

func userMapping(ctx *executor.Context, serverOID, checkAsUser uint32) (*optimizer.UserMapping, error) {
	im, ok := executor.UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, internalError("postgres_fdw needs the session's catalog")
	}
	user, err := optimizer.GetUserMapping(im, checkAsUser, serverOID)
	return user, execError(err)
}

// GetConnection returns a connection to the server of the user mapping, made
// with the user's authorization, on which a remote transaction is open at the
// nesting depth of the local one. A connection that exists is reused.
//
// willPrepStmt must be true if the caller is going to prepare statements: they
// do not go away at the end of the transaction, so they need a manual cleanup.
//
// It must be called within a transaction, which ends the remote one.
func GetConnection(ctx *executor.Context, user *optimizer.UserMapping, willPrepStmt bool) (*RemoteConn, error) {
	return getConnection(ctx, user, willPrepStmt, false)
}

// getConnection is GetConnection. With later, a new connection (pendingConnect) or
// START TRANSACTION (pendingStart) may be the pending request of the connection
// returned, instead of being waited for: the caller has to process it before the
// statement that begins its scans returns.
func getConnection(ctx *executor.Context, user *optimizer.UserMapping, willPrepStmt, later bool) (*RemoteConn, error) {
	cc, err := sessionCache(ctx)
	if err != nil {
		return nil, err
	}
	if !cc.xact.InTransaction() {
		return nil, internalError("postgres_fdw connection requested outside a transaction")
	}
	cc.xactGotConnection = true
	cc.processInvalidations()

	e := cc.enterEntry(user.OID)

	if err := cc.rejectIncompleteXactStateChange(e); err != nil {
		return nil, err
	}
	if e.conn != nil && e.invalidated && e.xactDepth == 0 {
		e.disconnect()
	}
	if e.conn == nil {
		if later {
			return cc.startConnect(ctx, e, user)
		}
		if err := cc.makeNewConnection(ctx, e, user); err != nil {
			return nil, err
		}
	}
	if p, ok := e.conn.PendingAreq.(*pendingConnect); ok {
		if later && p.level == nestLevel(ctx) {
			return e.conn, nil
		}
		if err := p.Process(ctx); err != nil {
			return nil, err
		}
	}

	if !later {
		e.unasked = false
	}
	later = later && nestLevel(ctx) == 1
	if p, ok := e.conn.PendingAreq.(*pendingStart); ok {
		if later {
			return e.conn, nil
		}
		if err := p.Process(ctx); err != nil {
			return nil, err
		}
	}
	err = nil
	if e.conn.PendingAreq != nil {
		err = e.conn.PendingAreq.Process(ctx)
	}
	if err == nil && later && e.xactDepth <= 0 {
		if err = e.startBegin(ctx, user); err == nil {
			return e.conn, nil
		}
	}
	if err == nil {
		err = cc.beginRemoteXact(ctx, e)
	}
	if err != nil {
		// Reconnect if the cached connection turns out to be broken, and nothing
		// has been done on it in this transaction. Both conditions are needed:
		// 08006 is also what other libpq errors are reported as.
		var ee *executor.ExecError
		if !errors.As(err, &ee) || ee.Code != "08006" || e.conn.Status() != client.StatusBad || e.xactDepth > 0 {
			return nil, err
		}
		e.disconnect()
		if err := cc.makeNewConnection(ctx, e, user); err != nil {
			return nil, err
		}
		if err := cc.beginRemoteXact(ctx, e); err != nil {
			return nil, err
		}
	}
	e.havePrepStmt = e.havePrepStmt || willPrepStmt
	return e.conn, nil
}

// enterEntry finds or makes the entry of a user mapping. The entries are kept in
// the order in which PostgreSQL walks through its hash table (dynahash.c), since
// that is the order of the remote COMMITs: which servers have committed when one
// of them fails is visible to users.
func (cc *connCache) enterEntry(umid uint32) *connEntry {
	cc.maxBucket = max(cc.maxBucket, 7) // made for 8 entries
	if len(cc.entries) > int(cc.maxBucket) {
		cc.maxBucket++ // expand_table; also when the entry exists
	}
	i := slices.IndexFunc(cc.entries, func(e *connEntry) bool { return e.umid == umid })
	var e *connEntry
	if i < 0 {
		e = &connEntry{umid: umid}
		cc.entries = append(cc.entries, e)
	} else {
		e = cc.entries[i]
	}
	// A bucket is a list in order of creation, and a split keeps that order.
	slices.SortStableFunc(cc.entries, func(a, b *connEntry) int {
		return cmp.Compare(hashBucket(a.umid, cc.maxBucket), hashBucket(b.umid, cc.maxBucket))
	})
	return e
}

// hashBucket is calc_bucket for a key hashed with hash_bytes_uint32.
func hashBucket(key, maxBucket uint32) uint32 {
	a := uint32(0x9e3779b9) + 4 + 3923095
	b, c := a, a
	a += key
	rot := bits.RotateLeft32
	c = (c ^ b) - rot(b, 14)
	a = (a ^ c) - rot(c, 11)
	b = (b ^ a) - rot(a, 25)
	c = (c ^ b) - rot(b, 16)
	a = (a ^ c) - rot(c, 4)
	b = (b ^ a) - rot(a, 14)
	c = (c ^ b) - rot(b, 24)

	highMask := uint32(1)<<bits.Len32(maxBucket) - 1
	if bucket := c & highMask; bucket <= maxBucket {
		return bucket
	}
	return c & (highMask >> 1)
}

// makeNewConnection connects to the server of user for e.
func (cc *connCache) makeNewConnection(ctx *executor.Context, e *connEntry, user *optimizer.UserMapping) error {
	k, err := cc.newConnector(ctx, e, user)
	if err != nil {
		return err
	}
	conn, err := k.connect(stmtContext(ctx), cc)
	if err != nil {
		return err
	}
	e.conn, e.invalidated = &RemoteConn{Conn: conn, cache: cc}, k.invalidated
	return nil
}

// newConnector resets e and does what comes before the server is asked: the options,
// and the check that a password is given if one is needed.
func (cc *connCache) newConnector(ctx *executor.Context, e *connEntry, user *optimizer.UserMapping) (*connector, error) {
	*e = connEntry{umid: user.OID, serverOID: user.Server.OID, keepConnections: true}
	// The state is taken before the options are read, so that a change made
	// meanwhile is noticed later on.
	e.serverState, e.mappingState = cc.im.ForeignServerState(e.serverOID), cc.im.UserMappingState(e.umid)
	server, err := optimizer.GetForeignServerByID(cc.im, e.serverOID)
	if err != nil {
		return nil, execError(err)
	}
	options := optimizer.ForeignOptions(server.Options)
	for _, o := range options {
		var dst *bool
		switch o.Name {
		case "keep_connections":
			dst = &e.keepConnections
		case "parallel_commit":
			dst = &e.parallelCommit
		case "parallel_abort":
			dst = &e.parallelAbort
		default:
			continue
		}
		if *dst, err = optionBool(o.Name, o.Value); err != nil {
			return nil, err
		}
	}
	params, err := cc.connectionParams(ctx, options, user)
	if err != nil {
		return nil, err
	}
	if err := cc.checkConnParams(params, user); err != nil {
		return nil, err
	}
	return &connector{
		serverName: server.Name, params: params,
		invalidated:   !slices.Equal(user.Options, optimizer.ForeignOptions(e.mappingState.Options)),
		checkPassword: cc.securityCheck(params, user),
	}, nil
}

// connectionParams puts the options for libpq together. Of a repeated keyword
// the last value counts.
func (cc *connCache) connectionParams(ctx *executor.Context, serverOptions []optimizer.ForeignOption, user *optimizer.UserMapping) ([]client.KV, error) {
	params := append(ExtractConnectionOptions(serverOptions), ExtractConnectionOptions(user.Options)...)
	encoding := "UTF8"
	if ctx.GetSetting != nil {
		if name, ok := ctx.GetSetting("postgres_fdw.application_name"); ok && name != "" {
			params = append(params, client.KV{Key: "application_name", Value: name})
		}
		if v, ok := ctx.GetSetting("server_encoding"); ok && v != "" {
			encoding = v
		}
	}
	// The last application_name that is not empty after the replacement of its
	// escapes is used.
	for i := len(params) - 1; i >= 0; i-- {
		if params[i].Key == "application_name" && params[i].Value != "" {
			if params[i].Value = processAppName(ctx, params[i].Value); params[i].Value != "" {
				break
			}
		}
	}
	params = append(params,
		client.KV{Key: "fallback_application_name", Value: moduleName},
		client.KV{Key: "client_encoding", Value: encoding})

	if cc.info.SCRAMKeys != nil {
		use, err := useSCRAMPassthrough(serverOptions, user)
		if err != nil {
			return nil, err
		}
		if use {
			clientKey, serverKey := cc.info.SCRAMKeys.Reveal()
			params = append(params,
				client.KV{Key: "scram_client_key", Value: base64.StdEncoding.EncodeToString(clientKey)},
				client.KV{Key: "scram_server_key", Value: base64.StdEncoding.EncodeToString(serverKey)},
				// No other method may be used with these keys around.
				client.KV{Key: "require_auth", Value: "scram-sha-256"})
		}
	}
	return params, nil
}

func (e *connEntry) disconnect() {
	e.dropCursors(0)
	e.dropConnect(0)
	if e.conn != nil {
		e.conn.Close()
		e.conn = nil
	}
}

func userMappingPasswordRequired(user *optimizer.UserMapping) (bool, error) {
	for _, o := range user.Options {
		if o.Name == "password_required" {
			return optionBool(o.Name, o.Value)
		}
	}
	return true, nil
}

func useSCRAMPassthrough(serverOptions []optimizer.ForeignOption, user *optimizer.UserMapping) (bool, error) {
	for _, opts := range [][]optimizer.ForeignOption{serverOptions, user.Options} {
		for _, o := range opts {
			if o.Name == "use_scram_passthrough" {
				return optionBool(o.Name, o.Value)
			}
		}
	}
	return false, nil
}

func hasPassword(params []client.KV) bool {
	return slices.ContainsFunc(params, func(p client.KV) bool { return p.Key == "password" && p.Value != "" })
}

// hasRequiredSCRAMOptions is pgfdw_has_required_scram_options: the options of
// the pass-through are there, and the user has not overridden them.
func (cc *connCache) hasRequiredSCRAMOptions(params []client.KV) bool {
	var clientKey, serverKey, requireAuth bool
	for _, p := range params {
		switch p.Key {
		case "scram_client_key":
			clientKey = p.Value != ""
		case "scram_server_key":
			serverKey = p.Value != ""
		case "require_auth":
			requireAuth = p.Value == "scram-sha-256"
		}
	}
	return clientKey && serverKey && requireAuth && cc.info.SCRAMKeys != nil
}

// checkConnParams insists that a non-superuser has given a password. Otherwise
// one might be taken from the environment, .pgpass or a service file, which
// belong to the user the server runs as.
func (cc *connCache) checkConnParams(params []client.KV, user *optimizer.UserMapping) error {
	if cc.im.IsSuperuser(user.UserOID) || hasPassword(params) {
		return nil
	}
	required, err := userMappingPasswordRequired(user)
	if err != nil {
		return err
	}
	if !required || cc.hasRequiredSCRAMOptions(params) {
		return nil
	}
	return &executor.ExecError{Code: "2F003", Message: "password or GSSAPI delegated credentials required",
		Detail: "Non-superusers must delegate GSSAPI credentials, provide a password, or enable SCRAM pass-through in user mapping."}
}

// securityCheck returns the check that the password of a non-superuser was really
// used: a server that did not ask for one has let in the user this server runs as.
func (cc *connCache) securityCheck(params []client.KV, user *optimizer.UserMapping) func(usedPassword bool) error {
	superuser, given := cc.im.IsSuperuser(user.UserOID), hasPassword(params)
	required, err := userMappingPasswordRequired(user)
	passThrough := cc.hasRequiredSCRAMOptions(params)
	return func(usedPassword bool) error {
		switch {
		case superuser:
			return nil
		case err != nil:
			return err
		case !required || usedPassword && given || passThrough:
			return nil
		}
		return &executor.ExecError{Code: "2F003", Message: "password or GSSAPI delegated credentials required",
			Detail: "Non-superuser cannot connect if the server does not request a password or use GSSAPI with delegated credentials.",
			Hint:   "Target server's authentication method must be changed or password_required=false set in the user mapping attributes."}
	}
}

// configureRemoteSession makes sure that names are looked up and values are
// printed the way the deparser and the input functions here expect.
func (c *RemoteConn) configureRemoteSession(ctx context.Context) error {
	version := c.ServerVersion()
	cmds := []string{
		"SET search_path = pg_catalog",
		"SET timezone = 'GMT'", // known to every server
		"SET datestyle = ISO",
	}
	if version >= 80400 {
		cmds = append(cmds, "SET intervalstyle = postgres")
	}
	if version >= 90000 {
		cmds = append(cmds, "SET extra_float_digits = 3")
	} else {
		cmds = append(cmds, "SET extra_float_digits = 2")
	}
	for _, sql := range cmds {
		if err := c.doSQLCommand(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

// DoSQLCommand is do_sql_command: it executes a command that returns no data.
func (c *RemoteConn) DoSQLCommand(ctx *executor.Context, sql string) error {
	return c.doSQLCommand(stmtContext(ctx), sql)
}

func (c *RemoteConn) doSQLCommand(ctx context.Context, sql string) error {
	if err := c.doSQLCommandBegin(sql); err != nil {
		return err
	}
	return c.doSQLCommandEnd(ctx, sql, false)
}

func (c *RemoteConn) doSQLCommandBegin(sql string) error {
	if c.SendQuery(sql) != nil {
		return c.ReportError(nil, sql)
	}
	return nil
}

func (c *RemoteConn) doSQLCommandEnd(ctx context.Context, sql string, consumeInput bool) error {
	if consumeInput && c.ConsumeInput() != nil {
		return c.ReportError(nil, sql)
	}
	res, err := c.lastResult(ctx)
	if err != nil {
		return err
	}
	if res == nil || res.Status != client.CommandOK {
		return c.ReportError(res, sql)
	}
	return nil
}

func (cc *connCache) beginRemoteXact(ctx *executor.Context, e *connEntry) error {
	step := func() error {
		sql := beginCommand(ctx, e.xactDepth)
		e.changingXactState = true
		if err := e.conn.DoSQLCommand(ctx, sql); err != nil {
			return err
		}
		e.xactDepth++
		e.changingXactState = false
		return nil
	}
	// At least REPEATABLE READ, so that the scans of a query see the same data.
	if e.xactDepth <= 0 {
		if err := step(); err != nil {
			return err
		}
	}
	// A savepoint for each local level, so that the abort of a subtransaction
	// undoes just what belongs to it.
	for level := nestLevel(ctx); e.xactDepth < level; {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

// beginCommand takes a remote transaction from depth to the next level.
func beginCommand(ctx *executor.Context, depth int) string {
	if depth <= 0 {
		return startCommand(ctx)
	}
	return fmt.Sprintf("SAVEPOINT s%d", depth+1)
}

func startCommand(ctx *executor.Context) string {
	if ctx.Tx.Isolation == transam.IsolationSerializable {
		return "START TRANSACTION ISOLATION LEVEL SERIALIZABLE"
	}
	return "START TRANSACTION ISOLATION LEVEL REPEATABLE READ"
}

// nestLevel is GetCurrentTransactionNestLevel.
func nestLevel(ctx *executor.Context) int {
	if s, ok := ctx.Session.(interface{ NestLevel() int }); ok {
		return s.NestLevel()
	}
	return 1
}

// GetCursorNumber assigns a number for a cursor, unique in the transaction.
func (c *RemoteConn) GetCursorNumber() uint32 {
	c.cache.cursorNumber++
	return c.cache.cursorNumber
}

// GetPrepStmtNumber assigns a number for a prepared statement. It is unique in
// the session, since statements may be left over from earlier transactions.
func (c *RemoteConn) GetPrepStmtNumber() uint32 {
	c.cache.prepStmtNumber++
	return c.cache.prepStmtNumber
}

// ExecQuery is pgfdw_exec_query: it sends a query and returns its last result,
// which may be an error, or be nil if the query could not be sent; see
// ReportError. The error is that of a pending request, or that the statement was
// cancelled.
func (c *RemoteConn) ExecQuery(ctx *executor.Context, sql string) (*client.Result, error) {
	if err := c.ProcessPending(ctx); err != nil {
		return nil, err
	}
	if c.SendQuery(sql) != nil {
		return nil, nil
	}
	return c.LastResult(ctx)
}

// ProcessPending processes the pending request, if any. It has to be called
// before one of the Send functions.
func (c *RemoteConn) ProcessPending(ctx *executor.Context) error {
	if c.PendingAreq != nil {
		return c.PendingAreq.Process(ctx)
	}
	return nil
}

// LastResult is pgfdw_get_result: it waits for the results of the command sent
// and returns the last one, which may be an error. The error returned is that
// the statement was cancelled; the abort then also cancels the remote command.
func (c *RemoteConn) LastResult(ctx *executor.Context) (*client.Result, error) {
	return c.lastResult(stmtContext(ctx))
}

func (c *RemoteConn) lastResult(ctx context.Context) (*client.Result, error) {
	if c.IsBusy() {
		defer c.cache.wait(weGetResult)()
	}
	res, err := c.GetResultLast(ctx)
	if err != nil {
		return nil, executor.StatementCanceled(err)
	}
	return res, nil
}

// ReportError is pgfdw_report_error(ERROR): the error for a result that is not
// what was expected, or for nil if a command could not be sent. sql is the
// remote command, or empty. A caller that does not return it as the error of the
// statement must have the connection marked: see MarkError.
func (c *RemoteConn) ReportError(res *client.Result, sql string) *executor.ExecError {
	e := &executor.ExecError{Code: "08006"}
	if res != nil && res.Err != nil {
		f := res.Err
		if f.SQLState != "" {
			e.Code = f.SQLState
		}
		e.Message, e.Detail, e.Hint, e.Context = f.Message, f.Detail, f.Hint, f.Context
	}
	if e.Message == "" {
		e.Message = c.ErrorMessage()
	}
	if e.Message == "" {
		e.Message = "could not obtain message string for remote error"
	}
	if sql != "" {
		if e.Context != "" {
			e.Context += "\n"
		}
		e.Context += "remote SQL command: " + sql
	}
	return e
}

// ReportWarning is pgfdw_report_error(WARNING) within a statement.
func (c *RemoteConn) ReportWarning(ctx *executor.Context, res *client.Result, sql string) {
	e := c.ReportError(res, sql)
	ctx.AddWarningFields(e.Code, e.Message, e.Detail, e.Hint, e.Context)
}

func (c *RemoteConn) entry() *connEntry {
	for _, e := range c.cache.entries {
		if e.conn == c {
			return e
		}
	}
	return nil
}

func (c *RemoteConn) addCursor(cur *remoteCursor) {
	if e := c.entry(); e != nil {
		cur.depth, cur.open = e.xactDepth, true
		if e.cursors == nil {
			e.cursors = map[*remoteCursor]struct{}{}
		}
		e.cursors[cur] = struct{}{}
	}
}

func (c *RemoteConn) removeCursor(cur *remoteCursor) {
	cur.open = false
	if e := c.entry(); e != nil {
		delete(e.cursors, cur)
	}
}

// usable reports that a command can be sent without an error coming from what
// happened before it.
func (c *RemoteConn) usable() bool {
	e := c.entry()
	return e != nil && !e.changingXactState && c.Status() == client.StatusOK && c.TransactionStatus() == client.TxInTrans
}

// MarkError sets have_error of the connection's cache entry.
func (c *RemoteConn) MarkError() {
	if e := c.entry(); e != nil {
		e.haveError = true
	}
}

// ---- transaction end ----

func (cc *connCache) xactCallback(ctx context.Context, event executor.XactEvent) error {
	if !cc.xactGotConnection {
		return nil
	}
	cc.processInvalidations()
	var pending, cancelled []*connEntry
	for _, e := range cc.entries {
		if e.conn == nil || e.dropConnect(0) || e.dropUnasked(0) {
			continue
		}
		if event == executor.XactAbort && e.startLost() {
			continue
		}
		if e.xactDepth > 0 {
			switch event {
			case executor.XactPreCommit:
				if err := cc.rejectIncompleteXactStateChange(e); err != nil {
					return err
				}
				if p, ok := e.conn.PendingAreq.(*pendingStart); ok {
					if lost, err := p.end(ctx); lost {
						e.disconnect() // nothing was done on it
						e.xactDepth = 0
						continue
					} else if err != nil {
						return err
					}
				}
				if err := e.conn.finishPending(ctx); err != nil {
					return err
				}
				e.changingXactState = true
				if e.parallelCommit {
					if err := e.conn.doSQLCommandBegin("COMMIT TRANSACTION"); err != nil {
						return err
					}
					pending = append(pending, e)
					continue
				}
				if err := e.conn.doSQLCommand(ctx, "COMMIT TRANSACTION"); err != nil {
					return err
				}
				e.changingXactState = false
				// If a subtransaction failed we may have lost track of prepared
				// statements. Errors are ignored, but not a cancel.
				if e.havePrepStmt && e.haveError && e.conn.SendQuery("DEALLOCATE ALL") == nil {
					if _, err := e.conn.lastResult(ctx); err != nil {
						return err
					}
				}
				e.havePrepStmt, e.haveError = false, false
			case executor.XactPrePrepare:
				return &executor.ExecError{Code: "0A000", Message: "cannot PREPARE a transaction that has operated on postgres_fdw foreign tables"}
			case executor.XactCommit, executor.XactPrepare:
				// Pre-commit has closed the transaction, so this does not happen.
				// It is too late for an error; have the connection closed.
				e.changingXactState = true
			case executor.XactAbort:
				if e.parallelAbort {
					if cc.abortCleanupBegin(e, true, &pending, &cancelled) {
						continue
					}
				} else {
					cc.abortCleanup(e, true)
				}
			}
		}
		e.resetXactState(true)
	}

	if event == executor.XactPreCommit {
		if err := cc.finishPreCommitCleanup(ctx, pending); err != nil {
			return err
		}
	} else {
		cc.finishAbortCleanup(pending, cancelled, true)
	}
	cc.xactGotConnection = false
	cc.cursorNumber = 0
	return nil
}

func (cc *connCache) subxactCallback(ctx context.Context, event executor.SubXactEvent, level int) error {
	if !cc.xactGotConnection {
		return nil
	}
	var pending, cancelled []*connEntry
	release := fmt.Sprintf("RELEASE SAVEPOINT s%d", level)
	for _, e := range cc.entries {
		if e.conn == nil || e.dropConnect(level) || e.dropUnasked(level) || e.xactDepth < level {
			continue
		}
		if e.xactDepth > level {
			// Does not happen; the remote state is unknown then.
			e.changingXactState = true
			if event == executor.SubXactPreCommit {
				return internalError("missed cleaning up remote subtransaction at level %d", e.xactDepth)
			}
			e.xactDepth = level
		}
		if event == executor.SubXactPreCommit {
			if err := cc.rejectIncompleteXactStateChange(e); err != nil {
				return err
			}
			if err := e.conn.finishPending(ctx); err != nil {
				return err
			}
			e.changingXactState = true
			if e.parallelCommit {
				if err := e.conn.doSQLCommandBegin(release); err != nil {
					return err
				}
				pending = append(pending, e)
				continue
			}
			if err := e.conn.doSQLCommand(ctx, release); err != nil {
				return err
			}
			e.changingXactState = false
		} else if e.parallelAbort {
			if cc.abortCleanupBegin(e, false, &pending, &cancelled) {
				continue
			}
		} else {
			cc.abortCleanup(e, false)
		}
		e.resetXactState(false)
	}

	if event != executor.SubXactPreCommit {
		cc.finishAbortCleanup(pending, cancelled, false)
		return nil
	}
	for _, e := range pending {
		if err := e.conn.doSQLCommandEnd(ctx, release, true); err != nil {
			return err
		}
		e.changingXactState = false
		e.resetXactState(false)
	}
	return nil
}

// processInvalidations is pgfdw_inval_callback for all changes since the last
// call. A connection that is in use is closed at the end of the transaction.
func (cc *connCache) processInvalidations() {
	epoch := cc.im.ForeignRowEpoch()
	if epoch == cc.epoch {
		return
	}
	cc.epoch = epoch
	for _, e := range cc.entries {
		if e.conn == nil ||
			e.serverState.Equal(cc.im.ForeignServerState(e.serverOID)) &&
				e.mappingState.Equal(cc.im.UserMappingState(e.umid)) {
			continue
		}
		if e.xactDepth == 0 {
			e.disconnect()
		} else {
			e.invalidated = true
		}
	}
}

// rejectIncompleteXactStateChange fails if an earlier change of the transaction
// state was interrupted: nobody knows the remote state then, and a new
// connection would have lost what was written on this one.
func (cc *connCache) rejectIncompleteXactStateChange(e *connEntry) error {
	if e.conn == nil || !e.changingXactState {
		return nil
	}
	e.disconnect()
	server, err := optimizer.GetForeignServerByID(cc.im, e.serverOID)
	if err != nil {
		return execError(err)
	}
	return &executor.ExecError{Code: "08000", Message: fmt.Sprintf("connection to server \"%s\" was lost", server.Name)}
}

// resetXactState records that a transaction or a subtransaction is over. At the
// end of the transaction a connection that is not to be used again is closed.
func (e *connEntry) resetXactState(toplevel bool) {
	if !toplevel {
		e.xactDepth--
		for c := range e.cursors {
			c.depth = min(c.depth, e.xactDepth)
		}
		return
	}
	e.dropCursors(0)
	e.xactDepth = 0
	if e.conn.Status() != client.StatusOK || e.conn.TransactionStatus() != client.TxIdle ||
		e.changingXactState || e.invalidated || !e.keepConnections {
		e.disconnect()
	}
}

// ---- abort cleanup ----
//
// It runs while the local transaction is aborted. It cannot fail, only warn, and
// it does not use the context of the statement, which may have been cancelled.

func (cc *connCache) warn(e *executor.ExecError) {
	if cc.xact.Warning != nil {
		cc.xact.Warning(e.Code, e.Message, e.Detail, e.Hint, e.Context)
	}
}

func (cc *connCache) warnf(code, format string, args ...any) {
	cc.warn(&executor.ExecError{Code: code, Message: fmt.Sprintf(format, args...)})
}

func (e *connEntry) abortCommand(toplevel bool) string {
	if toplevel {
		return "ABORT TRANSACTION"
	}
	return fmt.Sprintf("ROLLBACK TO SAVEPOINT s%d; RELEASE SAVEPOINT s%d", e.xactDepth, e.xactDepth)
}

func (cc *connCache) cancelQueryBegin(conn *RemoteConn, end time.Time) bool {
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	if err := conn.Cancel(ctx); err != nil {
		cc.warnf("08006", "could not send cancel request: %s", err)
		return false
	}
	return true
}

func (cc *connCache) cancelQueryEnd(conn *RemoteConn, end, retryCancel time.Time, consumeInput bool) bool {
	failed, timedOut := consumeInput && conn.ConsumeInput() != nil, false
	if !failed {
		_, failed, timedOut = cc.getCleanupResult(conn, end, retryCancel)
	}
	switch {
	case timedOut:
		cc.warnf("01000", "could not get result of cancel request due to timeout")
	case failed:
		if _, starting := conn.PendingAreq.(*pendingStart); starting && conn.Status() == client.StatusBad {
			break // nothing was done on it (startLost)
		}
		cc.warnf("08006", "could not get result of cancel request: %s", conn.ErrorMessage())
	}
	return !failed
}

func (cc *connCache) execCleanupQuery(conn *RemoteConn, sql string, ignoreErrors bool) bool {
	end := time.Now().Add(connectionCleanupTimeout)
	return cc.execCleanupQueryBegin(conn, sql) && cc.execCleanupQueryEnd(conn, sql, end, false, ignoreErrors)
}

func (cc *connCache) execCleanupQueryBegin(conn *RemoteConn, sql string) bool {
	if conn.SendQuery(sql) != nil {
		cc.warn(conn.ReportError(nil, sql))
		return false
	}
	return true
}

func (cc *connCache) execCleanupQueryEnd(conn *RemoteConn, sql string, end time.Time, consumeInput, ignoreErrors bool) bool {
	if consumeInput && conn.ConsumeInput() != nil {
		cc.warn(conn.ReportError(nil, sql))
		return false
	}
	res, failed, timedOut := cc.getCleanupResult(conn, end, end)
	switch {
	case timedOut:
		cc.warn(&executor.ExecError{Code: "01000", Message: "could not get query result due to timeout", Context: "remote SQL command: " + sql})
		return false
	case failed:
		cc.warn(conn.ReportError(nil, sql))
		return false
	case res == nil || res.Status != client.CommandOK:
		cc.warn(conn.ReportError(res, sql))
		return ignoreErrors
	}
	return true
}

// getCleanupResult waits until end for the last result of the command in
// progress. From retryCancel on it repeats the cancel request, at growing
// intervals; if that is not wanted, retryCancel is end.
func (cc *connCache) getCleanupResult(conn *RemoteConn, end, retryCancel time.Time) (last *client.Result, failed, timedOut bool) {
	defer cc.wait(weCleanupResult)()
	delta := 2 * retryCancelTimeout
	for {
		for conn.IsBusy() {
			now := time.Now()
			if !now.Before(end) {
				return nil, true, true
			}
			if !now.Before(retryCancel) {
				ctx, cancel := context.WithDeadline(context.Background(), end)
				_ = conn.Cancel(ctx)
				cancel()
				now = time.Now()
				retryCancel = now.Add(delta)
				delta *= 2
			}
			until := end
			if retryCancel.Before(end) {
				until = retryCancel
			}
			timer := time.NewTimer(until.Sub(now))
			select {
			case <-conn.Ready():
				timer.Stop()
				if conn.ConsumeInput() != nil {
					return nil, true, false
				}
			case <-timer.C:
			}
		}
		res, err := conn.GetResult(context.Background()) // does not wait
		if err != nil || res == nil {
			if err == nil && conn.NextCommand() {
				continue
			}
			return last, false, false
		}
		last = res
	}
}

// abortCleanup aborts the remote transaction or subtransaction. If that fails
// changingXactState stays set, which makes the connection unusable.
func (cc *connCache) abortCleanup(e *connEntry, toplevel bool) {
	if e.changingXactState {
		return
	}
	e.changingXactState = true
	e.dropCursors(e.xactDepth)
	e.haveError = true // we may have lost track of prepared statements

	e.conn.dropAnswered()
	e.conn.forgetDeclare()
	if e.conn.TransactionStatus() == client.TxActive {
		now := time.Now()
		end := now.Add(connectionCleanupTimeout)
		if !cc.cancelQueryBegin(e.conn, end) || !cc.cancelQueryEnd(e.conn, end, now.Add(retryCancelTimeout), false) {
			return
		}
	}
	if !cc.execCleanupQuery(e.conn, e.abortCommand(toplevel), false) {
		return
	}
	if toplevel {
		if e.havePrepStmt && !cc.execCleanupQuery(e.conn, "DEALLOCATE ALL", true) {
			return
		}
		e.havePrepStmt, e.haveError = false, false
	}
	e.conn.PendingAreq = nil
	e.changingXactState = false
}

// abortCleanupBegin sends the abort command or a cancel request and does not
// wait for the result. It adds the entry to the list of those that wait for one
// or the other, and returns false if nothing could be sent.
func (cc *connCache) abortCleanupBegin(e *connEntry, toplevel bool, pending, cancelled *[]*connEntry) bool {
	if e.changingXactState {
		return false
	}
	e.changingXactState = true
	e.dropCursors(e.xactDepth)
	e.haveError = true

	e.conn.dropAnswered()
	e.conn.forgetDeclare()
	if e.conn.TransactionStatus() == client.TxActive {
		if !cc.cancelQueryBegin(e.conn, time.Now().Add(connectionCleanupTimeout)) {
			return false
		}
		*cancelled = append(*cancelled, e)
		return true
	}
	if !cc.execCleanupQueryBegin(e.conn, e.abortCommand(toplevel)) {
		return false
	}
	*pending = append(*pending, e)
	return true
}

func (cc *connCache) finishPreCommitCleanup(ctx context.Context, pending []*connEntry) error {
	var deallocs []*connEntry
	for _, e := range pending {
		if err := e.conn.doSQLCommandEnd(ctx, "COMMIT TRANSACTION", true); err != nil {
			return err
		}
		e.changingXactState = false
		if e.havePrepStmt && e.haveError && e.conn.SendQuery("DEALLOCATE ALL") == nil {
			deallocs = append(deallocs, e)
			continue
		}
		e.havePrepStmt, e.haveError = false, false
		e.resetXactState(true)
	}
	for _, e := range deallocs {
		if _, err := e.conn.lastResult(ctx); err != nil {
			return err
		}
		e.havePrepStmt, e.haveError = false, false
		e.resetXactState(true)
	}
	return nil
}

// finishAbortCleanup waits for what abortCleanupBegin has sent. Each entry gets
// the full time limit from the moment it is looked at, so that slow ones do not
// use up the time of the others.
func (cc *connCache) finishAbortCleanup(pending, cancelled []*connEntry, toplevel bool) {
	for _, e := range cancelled {
		now := time.Now()
		if cc.cancelQueryEnd(e.conn, now.Add(connectionCleanupTimeout), now.Add(retryCancelTimeout), true) &&
			cc.execCleanupQueryBegin(e.conn, e.abortCommand(toplevel)) {
			pending = append(pending, e)
		} else {
			e.resetXactState(toplevel)
		}
	}

	finish := func(e *connEntry) {
		if toplevel {
			e.havePrepStmt, e.haveError = false, false
		}
		e.conn.PendingAreq = nil
		e.changingXactState = false
		e.resetXactState(toplevel)
	}
	var deallocs []*connEntry
	for _, e := range pending {
		end := time.Now().Add(connectionCleanupTimeout)
		switch {
		case !cc.execCleanupQueryEnd(e.conn, e.abortCommand(toplevel), end, true, false):
			e.resetXactState(toplevel)
		case toplevel && e.havePrepStmt && e.haveError:
			if cc.execCleanupQueryBegin(e.conn, "DEALLOCATE ALL") {
				deallocs = append(deallocs, e)
			} else {
				e.resetXactState(toplevel)
			}
		default:
			finish(e)
		}
	}
	for _, e := range deallocs {
		if cc.execCleanupQueryEnd(e.conn, "DEALLOCATE ALL", time.Now().Add(connectionCleanupTimeout), true, true) {
			finish(e)
		} else {
			e.resetXactState(toplevel)
		}
	}
}

// ---- SQL functions ----

// GetConnections is postgres_fdw_get_connections of version 1.1, with the
// columns server_name and valid.
func GetConnections(ctx *executor.Context, _ []executor.Datum) ([]executor.Row, error) {
	var rows []executor.Row
	forEachConnection(ctx, func(cc *connCache, e *connEntry) {
		rows = append(rows, executor.Row{cc.serverName(e), executor.NewBoolDatum(!e.invalidated)})
	})
	return rows, nil
}

// GetConnections12 is postgres_fdw_get_connections_1_2(check_conn boolean), with
// the columns server_name, user_name, valid, used_in_xact, closed and
// remote_backend_pid.
func GetConnections12(ctx *executor.Context, args []executor.Datum) ([]executor.Row, error) {
	check := args[0].BoolValue() && client.CanDetectPeerClose
	var rows []executor.Row
	forEachConnection(ctx, func(cc *connCache, e *connEntry) {
		user, closed := executor.NullDatum, executor.NullDatum
		if m := cc.im.LookupUserMappingByOID(e.umid); m != nil {
			user = executor.NewStringDatum(cc.im.MappingUserName(m.UserOID))
		}
		if check {
			closed = executor.NewBoolDatum(e.conn.Status() != client.StatusOK || e.conn.PeerClosed())
		}
		rows = append(rows, executor.Row{
			cc.serverName(e), user, executor.NewBoolDatum(!e.invalidated),
			executor.NewBoolDatum(e.xactDepth > 0), closed,
			executor.NewIntDatum(int64(e.conn.BackendPID())),
		})
	})
	return rows, nil
}

func forEachConnection(ctx *executor.Context, f func(*connCache, *connEntry)) {
	cc := existingCache(ctx)
	if cc == nil {
		return
	}
	cc.processInvalidations()
	for _, e := range cc.entries {
		if e.conn == nil {
			continue
		}
		if _, connecting := e.conn.PendingAreq.(*pendingConnect); !connecting {
			f(cc, e)
		}
	}
}

// serverName is NULL for a server dropped in this transaction.
func (cc *connCache) serverName(e *connEntry) executor.Datum {
	if s := cc.im.LookupForeignServerByOID(e.serverOID); s != nil {
		return executor.NewStringDatum(s.Name)
	}
	return executor.NullDatum
}

// Disconnect is postgres_fdw_disconnect(server_name text): it closes the
// session's connections to the server and returns whether there was one.
func Disconnect(ctx *executor.Context, args []executor.Datum) (executor.Datum, error) {
	name := args[0].StringValue()
	im, ok := executor.UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return executor.NullDatum, internalError("postgres_fdw needs the session's catalog")
	}
	server, ok := im.LookupForeignServer(name, databaseOID(ctx))
	if !ok {
		return executor.NullDatum, &executor.ExecError{Code: "42704", Message: fmt.Sprintf("server \"%s\" does not exist", name)}
	}
	return disconnectCachedConnections(ctx, server.OID), nil
}

// DisconnectAll is postgres_fdw_disconnect_all().
func DisconnectAll(ctx *executor.Context, _ []executor.Datum) (executor.Datum, error) {
	return disconnectCachedConnections(ctx, 0), nil
}

func disconnectCachedConnections(ctx *executor.Context, serverOID uint32) executor.Datum {
	result := false
	forEachConnection(ctx, func(cc *connCache, e *connEntry) {
		switch {
		case serverOID != 0 && e.serverOID != serverOID:
		case e.xactDepth == 0:
			e.disconnect()
			result = true
		default:
			msg := "cannot close dropped server connection because it is still in use"
			if s := cc.im.LookupForeignServerByOID(e.serverOID); s != nil {
				msg = fmt.Sprintf("cannot close connection for server \"%s\" because it is still in use", s.Name)
			}
			ctx.AddWarningFields("01000", msg, "", "", "")
		}
	})
	return executor.NewBoolDatum(result)
}
