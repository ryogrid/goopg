package postmaster

import (
	"github.com/goopg/goopg/internal/access/transam/xlog"
	"github.com/goopg/goopg/internal/executor"
	"github.com/goopg/goopg/internal/utils/misc"
)

// execInputs are settings that each statement needs, as plannerInputs keeps them until a
// setting changes.
type execInputs struct {
	statsTarget                 int
	workMem                     int64
	maxParallelWorkersPerGather int
	maxParallelWorkers          int
	minParallelTableScanSize    int64
	parallelLeaderParticipation bool
	debugParallelQuery          string
	syncCommitMode              xlog.SyncRepMode
	lockTimeout                 int64
	statementTimeout            int64
	noSeqScan                   bool
	noIndexScan                 bool
	noBitmapScan                bool
	noIndexOnlyScan             bool
	restrictForeignTable        bool
}

func readExecInputs(sess *misc.SessionRegistry) execInputs {
	_, restrict, ok := sess.Get("restrict_nonsystem_relation_kind")
	return execInputs{
		statsTarget:                 readStatsTarget(sess),
		workMem:                     readWorkMem(sess),
		maxParallelWorkersPerGather: readMaxParallelWorkersPerGather(sess),
		maxParallelWorkers:          readMaxParallelWorkers(sess),
		minParallelTableScanSize:    readMinParallelTableScanSize(sess),
		parallelLeaderParticipation: readParallelLeaderParticipation(sess),
		debugParallelQuery:          readDebugParallelQuery(sess),
		syncCommitMode:              readSyncCommitMode(sess),
		lockTimeout:                 readLockTimeout(sess),
		statementTimeout:            readStatementTimeout(sess),
		noSeqScan:                   sessionScanToggleOff(sess, "enable_seqscan"),
		noIndexScan:                 sessionScanToggleOff(sess, "enable_indexscan"),
		noBitmapScan:                sessionScanToggleOff(sess, "enable_bitmapscan"),
		noIndexOnlyScan:             sessionScanToggleOff(sess, "enable_indexonlyscan"),
		restrictForeignTable:        ok && misc.RestrictsRelationKind(restrict, "foreign-table"),
	}
}

// sessionLimits is executor.Context.SessionLimits.
func sessionLimits(sess *misc.SessionRegistry) executor.ExecLimits {
	if sess == nil {
		return executor.ExecLimits{StatsTarget: readStatsTarget(nil), MinParallelTableScanBlocks: readMinParallelTableScanSize(nil),
			ParallelLeaderParticipation: readParallelLeaderParticipation(nil)}
	}
	in := plannerInputsOf(sess).exec
	return executor.ExecLimits{
		WorkMem:                     in.workMem,
		StatsTarget:                 in.statsTarget,
		MaxParallelWorkers:          in.maxParallelWorkers,
		MinParallelTableScanBlocks:  in.minParallelTableScanSize,
		ParallelLeaderParticipation: in.parallelLeaderParticipation,
	}
}

func sessionMaxParallelWorkersPerGather(sess *misc.SessionRegistry) int {
	if sess == nil {
		return readMaxParallelWorkersPerGather(nil)
	}
	return plannerInputsOf(sess).exec.maxParallelWorkersPerGather
}

func sessionMaxParallelWorkers(sess *misc.SessionRegistry) int {
	if sess == nil {
		return readMaxParallelWorkers(nil)
	}
	return plannerInputsOf(sess).exec.maxParallelWorkers
}

func sessionMinParallelTableScanSize(sess *misc.SessionRegistry) int64 {
	if sess == nil {
		return readMinParallelTableScanSize(nil)
	}
	return plannerInputsOf(sess).exec.minParallelTableScanSize
}

func sessionParallelLeaderParticipation(sess *misc.SessionRegistry) bool {
	if sess == nil {
		return readParallelLeaderParticipation(nil)
	}
	return plannerInputsOf(sess).exec.parallelLeaderParticipation
}

func sessionDebugParallelQuery(sess *misc.SessionRegistry) string {
	if sess == nil {
		return readDebugParallelQuery(nil)
	}
	return plannerInputsOf(sess).exec.debugParallelQuery
}

func sessionSyncCommitMode(sess *misc.SessionRegistry) xlog.SyncRepMode {
	if sess == nil {
		return readSyncCommitMode(nil)
	}
	return plannerInputsOf(sess).exec.syncCommitMode
}

func sessionLockTimeout(sess *misc.SessionRegistry) int64 {
	if sess == nil {
		return readLockTimeout(nil)
	}
	return plannerInputsOf(sess).exec.lockTimeout
}

func sessionStatementTimeout(sess *misc.SessionRegistry) int64 {
	if sess == nil {
		return readStatementTimeout(nil)
	}
	return plannerInputsOf(sess).exec.statementTimeout
}
