package postmaster

import (
	"strconv"
	"sync"
	"time"

	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage/lmgr"
	"github.com/goopg/goopg/internal/utils/activity"
	"github.com/goopg/goopg/internal/utils/misc"
)

func (s *Server) newLockID() lmgr.BackendID { return lmgr.BackendID(s.nextBackendID.Add(1)) }

// openApplyProc is what InitProcess and pgstat_bestart do for a logical
// replication worker.
func (s *Server) openApplyProc(sub catalog.Subscription, typ xlog.SubscriberWorkerType, pid uint32) *executor.ApplyProc {
	p := &executor.ApplyProc{LockID: s.newLockID(), NewLockID: s.newLockID, PID: pid,
		WAL: s.cfg.WAL, VM: s.cfg.VM, FSM: s.cfg.FSM, MultiXact: s.cfg.MultiXact, SyncRep: s.cfg.SyncRep}
	p.Settings = func(ectx *executor.Context) { ectx.GetSetting = executor.ApplySetting(nil) }
	if s.cfg.Registry != nil {
		sess := s.workerSession(sub)
		p.Settings = func(ectx *executor.Context) {
			sess.AcceptReload()
			ectx.GetSetting = func(name string) (string, bool) {
				_, v, ok := sess.Get(name)
				return v, ok
			}
			ectx.EnableOpportunisticPrune = sessionOpportunisticPrune(sess)
			ectx.SessionLimits = func() *executor.ExecLimits { return sessionLimits(sess) }
			ectx.PlannerSettings = func() optimizer.PlannerSettings { return sessionPlannerSettings(sess) }
			ectx.GetSettingDisplay = func(name string) (string, bool) {
				_, v, ok := sess.GetDisplay(name)
				return v, ok
			}
			ectx.PushFunctionConfig = sessionPushFunctionConfig(sess)
		}
	}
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
	b.DatName, b.UserName = s.workerIdentity(sub)
	if n, ok := s.cfg.Activity.RegisterLogicalWorker(b); ok {
		p.Activity, p.ProcNum = s.cfg.Activity, n
	}
	return p
}

// workerIdentity is the database of a subscription and its owner.
func (s *Server) workerIdentity(sub catalog.Subscription) (db, user string) {
	im, ok := s.cfg.Catalog.(*catalog.InMemory)
	if !ok {
		return "", ""
	}
	oid := sub.DBOid
	if oid == 0 || oid == catalog.DefaultDBOid {
		oid = catalog.PostgresDBOid
	}
	db, _ = im.DatabaseNameByDisplayOID(oid)
	user, _ = im.RoleNameAtOID(sub.Owner)
	return db, user
}

// workerSession has the settings of a logical replication worker:
// InitializeLogRepWorker logs in as the subscription's owner, and sets some that
// nobody can change.
func (s *Server) workerSession(sub catalog.Subscription) *misc.SessionRegistry {
	sess := misc.NewSessionRegistry(s.cfg.Registry)
	db, user := s.workerIdentity(sub)
	s.applyDbRoleSettings(sess, db, user)
	_ = sess.SetStartup("session_replication_role", "replica")
	_ = sess.SetStartup("search_path", "")
	_ = sess.SetStartup("synchronous_commit", sub.SubSyncCommit())
	return sess
}

// workerSetting is workerSession for the worker's own loop and that of its parallel
// workers. They see a reload at once: LogicalRepApplyLoop takes it before each
// message and while it waits, LogicalParallelApplyLoop too.
func (s *Server) workerSetting(sub catalog.Subscription) func(name string) (string, bool) {
	if s.cfg.Registry == nil {
		return nil
	}
	sess := s.workerSession(sub)
	var mu sync.Mutex // the parallel workers have the function as well
	return func(name string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		sess.AcceptReload()
		_, v, ok := sess.Get(name)
		return v, ok
	}
}
