package postmaster

import (
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/postmaster/autovacuum"
	"github.com/goopg/goopg/internal/utils/activity"
)

// wireAutovacuum gives the launcher and its workers what a backend has: contexts
// with the server's stores, a PID, and an entry in pg_stat_activity.
func (s *Server) wireAutovacuum(l *autovacuum.Launcher) {
	l.SetLogger(s.cfg.Logger)
	l.NewContext = s.newExecContext
	if s.cfg.Activity != nil {
		pid := strconv.FormatUint(uint64(s.nextPID.Add(1)), 10)
		l.OnRunStart = func() {
			s.cfg.Activity.RegisterBackground(activity.AutovacuumIdx, &activity.Backend{
				PID: pid, BackendType: "autovacuum launcher", State: activity.StateUndefined})
		}
		l.OnRunEnd = func() { s.cfg.Activity.ReleaseBackground(activity.AutovacuumIdx, pid) }
	}
	l.OnWorkerStart = s.autovacuumWorker
}

func (s *Server) autovacuumWorker(dbName string) autovacuum.WorkerEntry {
	lockID, pid := s.newLockID(), s.nextPID.Add(1)
	procNum, listed := int32(-1), false
	if s.cfg.Activity != nil {
		procNum, listed = s.cfg.Activity.RegisterLogicalWorker(&activity.Backend{
			PID: strconv.FormatUint(uint64(pid), 10), DatName: dbName, BackendType: "autovacuum worker",
			State: "idle", BackendStart: time.Now().UTC().Format(time.RFC3339Nano)})
	}
	executor.RegisterLockBackendPID(lockID, pid)
	return autovacuum.WorkerEntry{
		Wire: func(ctx *executor.Context) {
			ctx.BackendID = lockID
			if listed {
				ctx.Activity, ctx.ProcNum = s.cfg.Activity, procNum
			}
		},
		Activity: func(query string) {
			if !listed {
				return
			}
			state := "active"
			if query == "" {
				state = "idle"
			}
			s.cfg.Activity.UpdateState(procNum, state, query)
		},
		End: func() {
			executor.UnregisterLockBackendPID(lockID)
			if listed {
				s.cfg.Activity.Unregister(strconv.FormatUint(uint64(pid), 10))
			}
		},
	}
}
