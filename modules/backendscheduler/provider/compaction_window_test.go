package provider

import (
	"context"
	"flag"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/backendscheduler/work"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding"
)

// writeTenantBlocksWithRanges writes block metas with explicit data ranges. The shared writeTenantBlocks
// writes metas with no times, which are indeterminate and therefore always count as in-window.
func writeTenantBlocksWithRanges(ctx context.Context, t *testing.T, w backend.Writer, tenant string, ranges [][2]time.Time) []backend.UUID {
	t.Helper()
	var ids []backend.UUID
	for _, r := range ranges {
		meta := &backend.BlockMeta{
			BlockID:   backend.NewUUID(),
			TenantID:  tenant,
			Version:   encoding.DefaultEncoding().Version(),
			StartTime: r[0],
			EndTime:   r[1],
		}
		ids = append(ids, meta.BlockID)
		require.NoError(t, w.WriteBlockMeta(ctx, meta))
	}
	return ids
}

const gatingTenant = "gating-tenant"

var (
	day = func(d int, h int) time.Time { return time.Date(2026, 1, d, h, 0, 0, 0, time.UTC) }
	// gatingWindow covers Jan 10-20, so blocks on Jan 2 are out of it and blocks on Jan 15 are in it.
	gatingWindow = tempodb.RedactionWindow{StartNano: day(10, 0).UnixNano(), EndNano: day(20, 0).UnixNano()}
)

type gatingFixture struct {
	p       *CompactionProvider
	w       *work.Work
	out, in map[string]struct{}
}

// newGatingFixture builds a provider over a tenant with four blocks outside gatingWindow and four inside,
// each group sharing an hour so the selector can compact them. extra blocks (e.g. with no times) can be
// written by the caller before polling via the extra func.
func newGatingFixture(ctx context.Context, t *testing.T, extra func(backend.Writer)) *gatingFixture {
	t.Helper()
	cfg := CompactionConfig{}
	cfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	cfg.MaxJobsPerTenant = 1000
	cfg.MeasureInterval = 100 * time.Millisecond
	cfg.MinCycleInterval = 100 * time.Millisecond

	store, _, ww := newStore(ctx, t, t.TempDir())
	t.Cleanup(store.Shutdown)

	bw := backend.NewWriter(ww)
	var outRanges, inRanges [][2]time.Time
	for i := range 4 {
		outRanges = append(outRanges, [2]time.Time{day(2, 1), day(2, 1).Add(time.Duration(i) * time.Minute)})
		inRanges = append(inRanges, [2]time.Time{day(15, 1), day(15, 1).Add(time.Duration(i) * time.Minute)})
	}
	f := &gatingFixture{out: map[string]struct{}{}, in: map[string]struct{}{}}
	for _, id := range writeTenantBlocksWithRanges(ctx, t, bw, gatingTenant, outRanges) {
		f.out[id.String()] = struct{}{}
	}
	for _, id := range writeTenantBlocksWithRanges(ctx, t, bw, gatingTenant, inRanges) {
		f.in[id.String()] = struct{}{}
	}
	if extra != nil {
		extra(bw)
	}
	store.PollNow(ctx)

	limits, err := overrides.NewOverrides(overrides.Config{Defaults: overrides.Overrides{}}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	f.w = work.New(work.Config{}).(*work.Work)
	f.p = NewCompactionProvider(cfg, test.NewTestingLogger(t), store, limits, f.w)
	return f
}

func (f *gatingFixture) addBatch(t *testing.T, window tempodb.RedactionWindow, mode tempopb.RedactionMode) {
	t.Helper()
	require.NoError(t, f.w.AddBatch(&tempopb.RedactionBatch{
		BatchId:           "batch-1",
		TenantId:          gatingTenant,
		Mode:              mode,
		StartTimeUnixNano: window.StartNano,
		EndTimeUnixNano:   window.EndNano,
	}))
}

// drain returns every block the selector offers for compaction.
func drain(sel interface {
	BlocksToCompact() ([]*backend.BlockMeta, string)
},
) []*backend.BlockMeta {
	var all []*backend.BlockMeta
	for {
		metas, _ := sel.BlocksToCompact()
		if len(metas) == 0 {
			return all
		}
		all = append(all, metas...)
	}
}

func TestCompactionProvider_WindowBatchExcludesInWindowBlocks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_APPLY)

	sel, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, len(f.out), blocklistLen, "only out-of-window blocks are candidates")

	offered := drain(sel)
	require.NotEmpty(t, offered, "out-of-window blocks must still be compactable")
	for _, m := range offered {
		_, isOut := f.out[m.BlockID.String()]
		require.True(t, isOut, "offered block %s is not an out-of-window block", m.BlockID)
	}
}

func TestCompactionProvider_UnwindowedBatchStillBlocksTenant(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, tempodb.RedactionWindow{}, tempopb.RedactionMode_REDACTION_MODE_APPLY)

	_, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, 0, blocklistLen)
}

func TestCompactionProvider_DryRunBatchDoesNotGate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_DRY_RUN)

	_, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, len(f.out)+len(f.in), blocklistLen)
}

func TestCompactionProvider_IndeterminateBlockIsExcluded(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, func(w backend.Writer) {
		// No recorded times: what a block completed from a replayed WAL carries.
		writeTenantBlocks(ctx, t, w, gatingTenant, 1)
	})
	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_APPLY)

	_, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, len(f.out), blocklistLen, "a block whose range cannot be judged must be treated as in-window")
}

func TestJobTouchesWindow(t *testing.T) {
	blk := func(start, end time.Time) *backend.BlockMeta {
		return &backend.BlockMeta{BlockID: backend.NewUUID(), StartTime: start, EndTime: end}
	}
	outA, outB := blk(day(2, 1), day(2, 2)), blk(day(3, 1), day(3, 2))
	in := blk(day(15, 1), day(15, 2))
	// Ends 0.5s before the window opens: inside the one-second padding, so still in scope.
	edge := blk(day(9, 0), day(10, 0).Add(-500*time.Millisecond))

	metas := map[string]*backend.BlockMeta{}
	for _, m := range []*backend.BlockMeta{outA, outB, in, edge} {
		metas[m.BlockID.String()] = m
	}
	job := func(ms ...*backend.BlockMeta) *work.Job {
		var ids []string
		for _, m := range ms {
			ids = append(ids, m.BlockID.String())
		}
		return &work.Job{ID: "j", Type: tempopb.JobType_JOB_TYPE_COMPACTION, JobDetail: tempopb.JobDetail{Tenant: gatingTenant, Compaction: &tempopb.CompactionDetail{Input: ids}}}
	}

	require.False(t, jobTouchesWindow(job(outA, outB), metas, gatingWindow), "all inputs out of window")
	require.True(t, jobTouchesWindow(job(outA, in), metas, gatingWindow), "one in-window input")
	require.True(t, jobTouchesWindow(job(outA, edge), metas, gatingWindow), "input within the padding of the window start")
	require.True(t, jobTouchesWindow(job(outA, blk(day(2, 1), day(2, 2))), metas, gatingWindow), "input absent from the snapshot fails closed")
}

func TestCompactionProvider_GatedByRedaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)

	f.p.curMetas = map[string]*backend.BlockMeta{}
	for _, m := range f.p.store.BlockMetas(gatingTenant) {
		f.p.curMetas[m.BlockID.String()] = m
	}
	jobOver := func(ids map[string]struct{}) *work.Job {
		var in []string
		for id := range ids {
			in = append(in, id)
		}
		return &work.Job{ID: "j", Type: tempopb.JobType_JOB_TYPE_COMPACTION, JobDetail: tempopb.JobDetail{Tenant: gatingTenant, Compaction: &tempopb.CompactionDetail{Input: in}}}
	}

	require.False(t, f.p.gatedByRedaction(gatingTenant, jobOver(f.in)), "no batch gates nothing")

	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_APPLY)
	require.True(t, f.p.gatedByRedaction(gatingTenant, jobOver(f.in)), "in-window job is gated")
	require.False(t, f.p.gatedByRedaction(gatingTenant, jobOver(f.out)), "out-of-window job is free")

	f.w.RemoveBatch(gatingTenant)
	f.addBatch(t, tempodb.RedactionWindow{}, tempopb.RedactionMode_REDACTION_MODE_APPLY)
	require.True(t, f.p.gatedByRedaction(gatingTenant, jobOver(f.out)), "unwindowed batch gates every job")
}

// A batch in quiescence (jobs done, batch not yet removed) still gates in-window blocks.
func TestCompactionProvider_WindowedBatchGatesDuringQuiescence(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_APPLY)
	f.w.SetBatchQuiesceUntil(gatingTenant, time.Now().Add(time.Hour).UnixNano())

	sel, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, len(f.out), blocklistLen)
	for _, m := range drain(sel) {
		_, isOut := f.out[m.BlockID.String()]
		require.True(t, isOut, "in-window block %s offered during quiescence", m.BlockID)
	}
}

// End to end through the provider loop: with a windowed batch active, jobs are still emitted, and none
// touches the window.
func TestCompactionProvider_LoopEmitsNoJobTouchingWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, gatingWindow, tempopb.RedactionMode_REDACTION_MODE_APPLY)

	var jobs []*work.Job
	for job := range f.p.Start(ctx) {
		jobs = append(jobs, job)
		require.NoError(t, f.w.AddJob(job))
	}

	require.NotEmpty(t, jobs, "out-of-window blocks must still be compacted during the batch")
	for _, job := range jobs {
		for _, id := range job.GetCompactionInput() {
			_, isIn := f.in[id]
			require.False(t, isIn, "job %s compacts in-window block %s", job.ID, id)
		}
	}
}
