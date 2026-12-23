package postmaster

import (
	"strconv"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/activity"
)

func (s *Server) newLockID() lmgr.BackendID { return lmgr.BackendID(s.nextBackendID.Add(1)) }

// openApplyProc is what InitProcess and pgstat_bestart do for a logical
// replication worker.
func (s *Server) openApplyProc(sub catalog.Subscription, typ xlog.SubscriberWorkerType, pid uint32) *executor.ApplyProc {
	p := &executor.ApplyProc{LockID: s.newLockID(), NewLockID: s.newLockID, PID: pid,
		WAL: s.cfg.WAL, VM: s.cfg.VM, FSM: s.cfg.FSM, MultiXact: s.cfg.MultiXact}
	if s.cfg.Activity == nil {
		return p
	}
	// bgw_type of logicalrep_worker_launch.
	backendType := "logical replication apply worker"
	switch typ {
	case xlog.SubscriberWorkerParallelApply:
		backendType = "logical replication parallel worker"
	case xlog.SubscriberWorkerTablesync:
		backendType = "logical replication tablesync worker"
	}
	b := &activity.Backend{
		PID:          strconv.FormatUint(uint64(pid), 10),
		BackendStart: time.Now().UTC().Format(time.RFC3339Nano),
		State:        "idle",
		BackendType:  backendType,
	}
	if im, ok := s.cfg.Catalog.(*catalog.InMemory); ok {
		db := sub.DBOid
		if db == 0 || db == catalog.DefaultDBOid {
			db = catalog.PostgresDBOid
		}
		b.DatName, _ = im.DatabaseNameByDisplayOID(db)
		b.UserName, _ = im.RoleNameAtOID(sub.Owner)
	}
	if n, ok := s.cfg.Activity.RegisterLogicalWorker(b); ok {
		p.Activity, p.ProcNum = s.cfg.Activity, n
	}
	return p
}
