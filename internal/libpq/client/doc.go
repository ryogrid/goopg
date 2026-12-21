// Package client is goopg's outbound PostgreSQL client: a port of the parts of
// libpq that contrib/postgres_fdw uses (docs/design/postgres-fdw/03-libpq-client.md).
//
// The behaviour, including every message libpq itself generates, follows
// postgres/src/interfaces/libpq of PostgreSQL 18.3 as built with OpenSSL and
// without GSSAPI, because those messages reach users as error details.
//
// A Conn belongs to one goroutine at a time. Two methods may be called from
// any goroutine: Cancel and PeerClosed. Behind each Conn a reader goroutine
// owns the read side of the socket and queues whole messages; nothing is
// interpreted, and no callback runs, on that goroutine.
package client
