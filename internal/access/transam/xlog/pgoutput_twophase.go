package xlog

// pgoutput_twophase.go — pgoutput's two-phase messages (pgoutput.c
// pgoutput_begin_prepare_txn / pgoutput_prepare_txn /
// pgoutput_commit_prepared_txn / pgoutput_rollback_prepared_txn; proto.c
// logicalrep_write_begin_prepare / _prepare / _commit_prepared /
// _rollback_prepared). Sent when the subscriber asked for "two_phase".
// M0149-0068a.

import "github.com/goopg/goopg/internal/storage"

const (
	pgoBeginPrepare     = 'b'
	pgoPrepare          = 'P'
	pgoCommitPrepared   = 'K'
	pgoRollbackPrepared = 'r'
	pgoStreamPrepare    = 'p'
	pgoOrigin           = 'O'
)

// SetTwoPhase sets pgoutput's "two_phase" option.
func (p *PgOutput) SetTwoPhase(on bool) { p.twoPhase = on }

// BeginPrepare is 'b' prepare_lsn end_lsn prepare_time xid gid.
func (p *PgOutput) BeginPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	buf := make([]byte, 0, 30+len(gid))
	buf = append(buf, pgoBeginPrepare)
	buf = appendUint64(buf, prepareLSN)
	buf = appendUint64(buf, endLSN)
	buf = appendUint64(buf, uint64(prepareTime))
	buf = appendUint32(buf, uint32(xid))
	buf = appendCString(buf, gid)
	_, err := p.w.Write(buf)
	return err
}

// Prepare is 'P' flags prepare_lsn end_lsn prepare_time xid gid.
func (p *PgOutput) Prepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	buf := make([]byte, 0, 31+len(gid))
	buf = append(buf, pgoPrepare, 0)
	buf = appendUint64(buf, prepareLSN)
	buf = appendUint64(buf, endLSN)
	buf = appendUint64(buf, uint64(prepareTime))
	buf = appendUint32(buf, uint32(xid))
	buf = appendCString(buf, gid)
	_, err := p.w.Write(buf)
	return err
}

// CommitPrepared is 'K' flags commit_lsn end_lsn commit_time xid gid.
func (p *PgOutput) CommitPrepared(xid storage.TransactionID, commitLSN, endLSN uint64, commitTime int64, gid string) error {
	buf := make([]byte, 0, 31+len(gid))
	buf = append(buf, pgoCommitPrepared, 0)
	buf = appendUint64(buf, commitLSN)
	buf = appendUint64(buf, endLSN)
	buf = appendUint64(buf, uint64(commitTime))
	buf = appendUint32(buf, uint32(xid))
	buf = appendCString(buf, gid)
	_, err := p.w.Write(buf)
	return err
}

// RollbackPrepared is 'r' flags prepare_end_lsn rollback_end_lsn
// prepare_time rollback_time xid gid.
func (p *PgOutput) RollbackPrepared(xid storage.TransactionID, prepareEndLSN, endLSN uint64, prepareTime, rollbackTime int64, gid string) error {
	buf := make([]byte, 0, 39+len(gid))
	buf = append(buf, pgoRollbackPrepared, 0)
	buf = appendUint64(buf, prepareEndLSN)
	buf = appendUint64(buf, endLSN)
	buf = appendUint64(buf, uint64(prepareTime))
	buf = appendUint64(buf, uint64(rollbackTime))
	buf = appendUint32(buf, uint32(xid))
	buf = appendCString(buf, gid)
	_, err := p.w.Write(buf)
	return err
}

// StreamPrepare is 'p' flags prepare_lsn end_lsn prepare_time xid gid
// (logicalrep_write_stream_prepare): a streamed transaction is prepared.
func (p *PgOutput) StreamPrepare(xid storage.TransactionID, prepareLSN, endLSN uint64, prepareTime int64, gid string) error {
	buf := make([]byte, 0, 31+len(gid))
	buf = append(buf, pgoStreamPrepare, 0)
	buf = appendUint64(buf, prepareLSN)
	buf = appendUint64(buf, endLSN)
	buf = appendUint64(buf, uint64(prepareTime))
	buf = appendUint32(buf, uint32(xid))
	buf = appendCString(buf, gid)
	_, err := p.w.Write(buf)
	return err
}
