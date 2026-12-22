# 03 — Outbound client `internal/libpq/client`

- Status: accepted
- Date: 2026-12-22

Oracle: `postgres/src/interfaces/libpq/{fe-connect,fe-auth,fe-auth-scram,fe-exec,fe-protocol3,fe-secure*,fe-cancel}.c`.

## 1. Why a new package

goopg's replication clients speak trust-only TCP and one CopyBoth stream.
`lib/pq` is not linked into the server, closes the connection when a query is
cancelled (`connection.c` must keep using it for `ROLLBACK TO` / `ABORT`), and exposes neither
transaction status, backend PID, "password was used", `require_auth` nor SCRAM
key pass-through. The new package uses the standard library only.

## 2. API

Shaped after what `CONTRIB/connection.c` and `postgres_fdw.c` call:

```go
func ConnDefaults() []Option                       // PQconndefaults: keyword, envvar, compiled, dispchar
func Connect(ctx context.Context, params []KV) (*Conn, error)      // PQconnectdbParams
func ConnectPoll(ctx context.Context, params []KV) (*Conn, error)  // the same without connect_timeout; for the FDW

func (c *Conn) Status() Status                     // OK / Bad
func (c *Conn) TransactionStatus() TxStatus        // Idle Active InTrans InError Unknown
func (c *Conn) ServerVersion() int
func (c *Conn) BackendPID() int
func (c *Conn) UsedPassword() bool
func (c *Conn) ParameterStatus(name string) string
func (c *Conn) SSLInUse() bool
func (c *Conn) ErrorMessage() string               // PQerrorMessage: all text since the last command started
func (c *Conn) SetNoticeHandler(func(*Fields))

func (c *Conn) SendQuery(sql string) error         // simple protocol, may return several results
func (c *Conn) SendQueryParams(sql string, types []uint32, vals []*string) error  // text format
func (c *Conn) SendPrepare(name, sql string, types []uint32) error
func (c *Conn) SendQueryPrepared(name string, vals []*string) error
func (c *Conn) GetResult(ctx context.Context) (*Result, error)     // libpqsrv_get_result; nil,nil when the command is over
func (c *Conn) GetResultLast(ctx context.Context) (*Result, error) // libpqsrv_get_result_last
func (c *Conn) Exec(ctx context.Context, sql string) (*Result, error)
func (c *Conn) IsBusy() bool                       // PQisBusy
func (c *Conn) ConsumeInput() error                // PQconsumeInput
func (c *Conn) Ready() <-chan struct{}             // input available: async append, parallel commit
func (c *Conn) PeerClosed() bool                   // pgfdw_conn_check
func (c *Conn) Cancel(ctx context.Context) error   // separate connection, same address and TLS mode
func (c *Conn) Close()
```

There is no COPY data API, since `postgres_fdw` never uses COPY; COPY results are reported and discarded as `PQexec` does.

`ConnectPoll` exists because `postgres_fdw` accepts `connect_timeout` but has no
effect from it: `libpqsrv_connect_params` drives `PQconnectPoll` itself, and only
`PQconnectdbParams` looks at the option (verified against 18.3, where even `connect_timeout 'abc'` connects).

An error returned by `GetResult` means only that the context ended. Server errors and a lost connection
are results with status `FatalError`; the latter have no `Fields`, and `ErrorMessage()` has the text.

`Result` keeps rows as `[][]byte` cells with nil for NULL, the column descriptions, the command tag and
`Fields` (severity, SQLSTATE, message, detail, hint, context, position, schema/table/column/constraint).
libpq-generated errors carry libpq's exact text, since it reaches the user as DETAIL.

## 3. Reading and cancellation

One reader goroutine per connection owns the socket's read side and passes
whole, uninterpreted messages through a queue bounded by bytes (1 MiB). Reasons: a deadline that cuts a
frame in half would lose synchronisation; the queue gives `Ready`
and parallel commit without polling; and `GetResult(ctx)` can
return on cancellation while leaving the protocol state intact. A queue instead of a channel, because a bound on
the number of messages says nothing about memory, and because the session takes all that is there at once. Contract:
payloads are read straight into memory that is not reused (`FrameReader.PayloadBuffer`);
`Close` closes the queue so that a reader waiting for space exits; until `AuthenticationOk` the
connecting goroutine reads by itself; the
notice handler runs inside `GetResult` on the session's goroutine, never on the reader's;
`PeerClosed` does not rely on the reader but polls the socket (`POLLRDHUP`, as `pgfdw_conn_check` does).
The frame cap is raised from
goopg's 16 MiB to the protocol's own limit (int32) for this reader only; libpq has no lower cap.

Memory: the queue is bounded and a result is materialised as libpq does
(the FDW limits it with cursor `FETCH n`).

## 4. Connection parameters

- The option table was generated from `PQconninfoOptions[]` in `fe-connect.c`, including
  keyword, environment variable, compiled default and `dispchar`, and a test compares the two; `option.c`
  derives its valid-option list from it (secret `*` options and `user` belong to user mappings, `D` options are hidden, `oauth_*` excluded).
  The oracle is built without some features; an option that is always present in the table is accepted regardless.
- Supported: `host` (list), `hostaddr`, `port` (list), Unix sockets, `dbname`,
  `user`, `password`, `passfile`, `service` (`servicefile` is not an option in 18), `connect_timeout`, keepalives,
  `application_name`, `fallback_application_name`, `client_encoding`, `options`,
  `sslmode` … `ssl_max_protocol_version`, `channel_binding`, `require_auth`,
  `target_session_attrs`, `load_balance_hosts`, `scram_client_key`, `scram_server_key`.
- Refused with libpq's error: `gssencmode=require`. `replication` is sent as libpq does; `option.c` keeps it from users.
- The compiled defaults and messages are those of a libpq with OpenSSL and without GSSAPI (`sslmode` prefer, `gssencmode` disable).
- Environment variables are read from the server process, as libpq does.

## 5. Authentication and TLS

- `AuthenticationOk`, cleartext, MD5, SCRAM-SHA-256 and SCRAM-SHA-256-PLUS
  (`tls-server-end-point`). GSS/SSPI requests fail as in a libpq built without them.
- The primitives in `internal/libpq/auth` (`pbkdf2HMACSHA256`, SASLprep, MD5) are exported and shared.
- `scram_client_key`/`scram_server_key` replace the password in proof
  computation and server-signature verification.
- `require_auth` is enforced as in `check_expected_areq`; the server signature is always verified.
- TLS through `crypto/tls`: SSLRequest negotiation and `sslnegotiation=direct`,
  `prefer`/`allow` fallback, `verify-ca` versus `verify-full` host checking, client certificates, CRLs.
- Go limits: `crypto/x509` has no CommonName fallback for host names, so that is implemented as in
  `fe-secure-common.c`; the standard library cannot read encrypted PKCS#8 client keys (`sslpassword`), so PBES2 with
  PBKDF2 and AES-CBC or 3DES, what `openssl` writes, is implemented here; other schemes raise an error, as do OpenSSL engines.
- `crypto/tls` errors are translated to the reason strings of OpenSSL 3.0 where there is a counterpart.
  Certificates with SHA-1 signatures, and others that `crypto/x509` rejects, fail the verification (a difference).
- OAUTHBEARER ends with the error of a libpq without the `libpq-oauth` module.
- Passwords and keys never appear in logs or error texts.

## 6. Tests

Unit tests against scripted byte streams for every message, plus live tests against
PostgreSQL 18.3 (`postgres/local_install`) for each `pg_hba` method, cancellation followed by reuse, multiple results, a row larger than 16 MiB, a server restart
in mid-session, and error texts compared with `psql` on the same conninfo.
`postgres/local_install` is built without OpenSSL, so the TLS modes are tested with a throwaway CA against a scripted
server on `crypto/tls`; the expected texts were taken from an 18.3 libpq with OpenSSL 3.0.13.
