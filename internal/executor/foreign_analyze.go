package executor

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strconv"

	"github.com/goopg/goopg/internal/access/transam"
	"github.com/goopg/goopg/internal/catalog"
	"github.com/goopg/goopg/internal/commands/vacuum"
	"github.com/goopg/goopg/internal/optimizer"
	"github.com/goopg/goopg/internal/storage"
	"github.com/goopg/goopg/internal/storage/lmgr"
)

// The parts of analyze.c that foreign tables need: do_analyze_rel with an
// acquisition function, and acquire_inherited_sample_rows.

// FdwAnalyzeRoutine is implemented by wrappers whose tables can be analyzed.
type FdwAnalyzeRoutine interface {
	// AnalyzeForeignTable returns the function that takes the sample and the
	// size of the table in pages, or a nil function if it cannot be analyzed.
	AnalyzeForeignTable(ctx *Context, tbl *catalog.Table) (acquire AcquireSampleRowsFunc, pages uint32, err error)
}

// AcquireSampleRowsFunc fills the reservoir with rows of the table, which have
// a value for each entry of tbl.Columns, and returns the estimated number of
// rows in the table.
type AcquireSampleRowsFunc func(ctx *Context, tbl *catalog.Table, sample *SampleReservoir) (totalRows float64, err error)

// SampleReservoir is a random sample of a stream of rows, with Vitter's
// algorithm as in acquire_sample_rows.
type SampleReservoir struct {
	target int
	rows   []Row
	seen   float64
	skip   float64
	state  *reservoirState
}

func newSampleReservoir(target int, rng *rand.Rand) *SampleReservoir {
	return &SampleReservoir{target: target, skip: -1, state: newReservoirState(target, uint64(rng.Int63()))}
}

// Target is targrows.
func (s *SampleReservoir) Target() int { return s.target }

// Seen is the number of rows offered so far.
func (s *SampleReservoir) Seen() float64 { return s.seen }

// Len is the number of rows in the sample.
func (s *SampleReservoir) Len() int { return len(s.rows) }

// Offer counts a row of the stream, and calls read if it goes into the sample.
func (s *SampleReservoir) Offer(read func() (Row, error)) error {
	s.seen++
	pos := len(s.rows)
	if pos >= s.target {
		if s.skip < 0 {
			s.skip = s.state.getNextS(s.seen, s.target)
		}
		pos = -1
		if s.skip <= 0 {
			pos = int(float64(s.target) * samplerRandomFract(&s.state.rand))
		}
		s.skip--
	}
	if pos < 0 {
		return nil
	}
	row, err := read()
	if err != nil {
		return err
	}
	if pos == len(s.rows) {
		s.rows = append(s.rows, row)
	} else {
		s.rows[pos] = row
	}
	return nil
}

// analyzeRel is analyze_rel for a table that is locked.
func analyzeRel(ctx *Context, tbl *catalog.Table, verbose bool) error {
	if tbl.ForeignDroppedColumn {
		ctx.AddWarningFields("01000", fmt.Sprintf("skipping \"%s\" --- it has a column that a PostgreSQL server dropped", tbl.Name), "", "", "")
		return nil
	}
	if tbl.ForeignServerName != "" {
		acquire, pages, err := foreignAcquireFunc(ctx, tbl)
		if err != nil {
			return err
		}
		if acquire == nil {
			ctx.AddWarningFields("01000", fmt.Sprintf("skipping \"%s\" --- cannot analyze this foreign table", tbl.Name), "", "", "")
			return nil
		}
		if err := analyzeForeign(ctx, tbl, acquire, pages, verbose); err != nil {
			return err
		}
	} else if tbl.PartitionMethod == "" {
		if err := analyzeTableStats(ctx, tbl); err != nil {
			return err
		}
	}
	if tree := relationTree(ctx, tbl); len(tree) > 1 {
		return analyzeTree(ctx, tree, verbose)
	}
	return nil
}

// analyzeError is the error of a statement for one from analyzeRel.
func analyzeError(err error, pos int) error {
	var ee *ExecError
	if errors.As(err, &ee) {
		return err
	}
	return &ExecError{Code: "XX000", Pos: pos, Message: err.Error()}
}

func foreignAcquireFunc(ctx *Context, tbl *catalog.Table) (AcquireSampleRowsFunc, uint32, error) {
	if err := requireForeignRoutine(ctx, tbl); err != nil {
		return nil, 0, err
	}
	im, ok := UnderlyingInMemory(ctx.Catalog)
	if !ok {
		return nil, 0, nil
	}
	srv, ok := im.LookupForeignServer(tbl.ForeignServerName, catalog.NamespaceDBOid(tbl.DBOid))
	if !ok {
		return nil, 0, &ExecError{Code: "XX000", Message: fmt.Sprintf("cache lookup failed for foreign server \"%s\"", tbl.ForeignServerName)}
	}
	routine, err := optimizer.ServerRoutine(im, srv)
	if err != nil {
		return nil, 0, planErrorAsExec(err)
	}
	r, ok := routine.(FdwAnalyzeRoutine)
	if !ok {
		return nil, 0, nil
	}
	return r.AnalyzeForeignTable(ctx, tbl)
}

// foreignSampleSettings is the statistics target and the source of random
// numbers of one table.
func foreignSampleSettings(ctx *Context, tbl *catalog.Table) (target int, rng *rand.Rand) {
	target = ctx.StatsTarget
	if target <= 0 {
		target = upstreamDefaultStatsTarget
		if v, ok := ctx.FdwSetting("default_statistics_target"); ok {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				target = n
			}
		}
	}
	seed := ctx.AnalyzeRandSeed
	if seed == 0 {
		seed = analyzeSeedFor(tbl)
	}
	return target, rand.New(rand.NewSource(seed))
}

// sampleRowsWanted is targrows of do_analyze_rel.
func sampleRowsWanted(tbl *catalog.Table, target int) int {
	rows := 100
	for i := range tbl.Columns {
		if tbl.Columns[i].Dropped {
			continue
		}
		if t, ok := columnStatsTarget(&tbl.Columns[i], target); ok {
			rows = max(rows, t*upstreamSampleMultiplier)
		}
	}
	return rows
}

func analyzeInfo(ctx *Context, verbose bool, format string, args ...any) {
	if verbose && ctx.SendNotice != nil {
		ctx.SendNotice("INFO", "00000", fmt.Sprintf(format, args...), "", "", "")
	}
}

// analyzeForeign is do_analyze_rel for a foreign table.
func analyzeForeign(ctx *Context, tbl *catalog.Table, acquire AcquireSampleRowsFunc, pages uint32, verbose bool) error {
	analyzeInfo(ctx, verbose, "analyzing \"%s\"", schemaQualify(tbl.QualifiedName()))
	target, rng := foreignSampleSettings(ctx, tbl)
	sample := newSampleReservoir(sampleRowsWanted(tbl, target), rng)
	totalRows, err := acquire(ctx, tbl, sample)
	if err != nil {
		return err
	}
	analyzeInfo(ctx, verbose, "\"%s\": table contains %.0f rows, %d rows in sample", tbl.Name, totalRows, sample.Len())

	stats := &catalog.TableStats{}
	if tbl.Stats != nil {
		cp := *tbl.Stats
		stats = &cp
	}
	stats.RowCount, stats.Pages, stats.Analyzed = int64(totalRows), int(pages), true
	stats.AllVisible, stats.AllVisibleSet = 0, true
	// The statistics of the columns stay as they are if there are no rows.
	if sample.Len() > 0 {
		stats.Columns = computeSampleStats(tbl, sample.rows, target, stats.RowCount, false, ctx)
	}
	ctx.Catalog.SetTableStats(tbl, stats)
	if sample.Len() > 0 {
		_ = buildAndStoreExtStatistics(ctx, tbl, target, sample.rows, stats.RowCount)
		_ = persistStatsToPGStatistic(ctx, tbl, stats)
	} else {
		_ = persistRelSize(ctx, tbl, stats.RowCount, stats.Pages)
	}
	relStats.resetAnalyzeTriggers(tbl.OID)
	relStats.reportAnalyze(tbl.OID)
	return nil
}

// treeMember is one table to sample in acquire_inherited_sample_rows.
type treeMember struct {
	tbl     *catalog.Table
	acquire AcquireSampleRowsFunc
	pages   uint32
}

// analyzeTree is do_analyze_rel with inh: the statistics of the first table of
// tree with its children.
func analyzeTree(ctx *Context, tree []*catalog.Table, verbose bool) error {
	root := tree[0]
	stats, sampled, err := sampleTree(ctx, tree, verbose)
	if err != nil || stats == nil {
		return err
	}
	ctx.Catalog.SetTableStats(root, stats)
	if sampled {
		_ = persistInhStats(ctx, root, stats)
	}
	if root.PartitionMethod != "" {
		_ = persistRelSize(ctx, root, stats.RowCount, stats.Pages)
		relStats.resetAnalyzeTriggers(root.OID)
		relStats.reportAnalyze(root.OID)
	}
	return nil
}

// AnalyzeTreeSampled is AnalyzeRelationSampled for the statistics of tbl with
// its children. There are none if tbl has no children, if one is a foreign
// table, which needs a session, or if one is busy.
func AnalyzeTreeSampled(pool *storage.Pool, mgr *transam.Manager, cat catalog.Catalog, tbl *catalog.Table) ([]catalog.ColumnStats, error) {
	ctx := &Context{Pool: pool, TxnMgr: mgr, Catalog: cat}
	tree := relationTree(ctx, tbl)
	if len(tree) == 1 {
		return nil, nil
	}
	for _, t := range tree[1:] {
		if t.ForeignServerName != "" {
			return nil, nil
		}
		if t.PartitionMethod != "" {
			continue
		}
		rel := cat.RelFileNode(t)
		release, ok := vacuum.TryLockRelationForVacuum(rel)
		if !ok {
			return nil, nil
		}
		defer release()
		if cat.RelFileNode(t) != rel || RelationLockedExclusively(rel.DBOid, t.OID) {
			return nil, nil
		}
	}
	stats, sampled, err := sampleTree(ctx, tree, false)
	if err != nil || !sampled {
		return nil, err
	}
	return stats.InhColumns, nil
}

// sampleTree gives the statistics of the first table of tree new values for the
// tree. Those of the columns stay as they are without a row (sampled).
func sampleTree(ctx *Context, tree []*catalog.Table, verbose bool) (stats *catalog.TableStats, sampled bool, err error) {
	root := tree[0]
	analyzeInfo(ctx, verbose, "analyzing \"%s\" inheritance tree", schemaQualify(root.QualifiedName()))
	var members []treeMember
	var totalPages float64
	for _, t := range tree {
		if t.PartitionMethod != "" || t.Temp && t.TempOwner != "" && t.TempOwner != sessionTempOwner(ctx) {
			continue
		}
		rel := ctx.Catalog.RelFileNode(t)
		if t != root {
			// ANALYZE of several tables ends a transaction after each, and with it
			// these locks.
			if err := ctx.acquireRelLockHeld(rel, lmgr.AccessShareLock); err != nil {
				return nil, false, err
			}
			defer ctx.releaseStatementRelLock(rel, lmgr.AccessShareLock)
		}
		m := treeMember{tbl: t}
		if t.ForeignServerName != "" {
			var err error
			if m.acquire, m.pages, err = foreignAcquireFunc(ctx, t); err != nil {
				return nil, false, err
			}
			if m.acquire == nil {
				continue
			}
		} else {
			n, err := ctx.Pool.NBlocks(rel)
			if err != nil {
				return nil, false, err
			}
			m.pages, m.acquire = uint32(n), acquireLocalSample
		}
		members = append(members, m)
		totalPages += float64(m.pages)
	}
	if len(members) == 0 {
		analyzeInfo(ctx, verbose, "skipping analyze of \"%s\" inheritance tree --- this inheritance tree contains no analyzable child tables", schemaQualify(root.QualifiedName()))
		return nil, false, nil
	}

	target, rng := foreignSampleSettings(ctx, root)
	wanted := sampleRowsWanted(root, target)
	var rows []Row
	var totalRows float64
	for _, m := range members {
		if m.pages == 0 {
			continue
		}
		// Each member gives rows in proportion to its size.
		n := min(int(math.RoundToEven(float64(wanted)*float64(m.pages)/totalPages)), wanted-len(rows))
		if n <= 0 {
			continue
		}
		sample := newSampleReservoir(n, rng)
		memberRows, err := m.acquire(ctx, m.tbl, sample)
		if err != nil {
			return nil, false, err
		}
		analyzeInfo(ctx, verbose && m.tbl.ForeignServerName != "", "\"%s\": table contains %.0f rows, %d rows in sample", m.tbl.Name, memberRows, sample.Len())
		rows = append(rows, convertToParentRows(root, m.tbl, sample.rows)...)
		totalRows += memberRows
	}

	stats = &catalog.TableStats{}
	if root.Stats != nil {
		cp := *root.Stats
		stats = &cp
	}
	if root.PartitionMethod != "" {
		stats.RowCount, stats.Pages, stats.Analyzed = int64(totalRows), int(totalPages), true
	}
	if len(rows) > 0 {
		stats.InhColumns = computeSampleStats(root, rows, target, int64(totalRows), true, ctx)
	}
	return stats, len(rows) > 0, nil
}

// acquireLocalSample is acquire_sample_rows for a member of a tree.
func acquireLocalSample(ctx *Context, tbl *catalog.Table, sample *SampleReservoir) (float64, error) {
	_, rng := foreignSampleSettings(ctx, tbl)
	s, err := acquireSampleRows(ctx.Pool, ctx.TxnMgr, ctx.Catalog, tbl, sample.target, rng, ctx.MultiXact, ctx)
	if err != nil {
		return 0, err
	}
	sample.rows = s.rows
	return float64(s.totalRows), nil
}

// convertToParentRows is convert_tuples_by_name and execute_attr_map_tuple.
func convertToParentRows(parent, child *catalog.Table, rows []Row) []Row {
	if parent == child {
		return rows
	}
	from := make([]int, len(parent.Columns))
	same := len(parent.Columns) == len(child.Columns)
	for i, pc := range parent.Columns {
		from[i] = -1
		for j, cc := range child.Columns {
			if !pc.Dropped && !cc.Dropped && pc.Name == cc.Name {
				from[i] = j
			}
		}
		same = same && from[i] == i
	}
	if same {
		return rows
	}
	out := make([]Row, len(rows))
	for r, row := range rows {
		out[r] = make(Row, len(from))
		for i, j := range from {
			if j >= 0 {
				out[r][i] = row[j]
			}
		}
	}
	return out
}

// TableOwnerOID is relowner.
func TableOwnerOID(ctx *Context, tbl *catalog.Table) uint32 {
	return uint32(tableOwnerOID(ctx.Catalog, tbl))
}
