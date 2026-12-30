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

func gatingTime(day, hour int) time.Time { return time.Date(2026, 1, day, hour, 0, 0, 0, time.UTC) }

// gatingWindow covers Jan 10-20, so blocks on Jan 2 are out of it and blocks on Jan 15 are in it.
func gatingWindow() tempodb.RedactionWindow {
	return tempodb.RedactionWindow{StartNano: gatingTime(10, 0).UnixNano(), EndNano: gatingTime(20, 0).UnixNano()}
}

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
		outRanges = append(outRanges, [2]time.Time{gatingTime(2, 1), gatingTime(2, 1).Add(time.Duration(i) * time.Minute)})
		inRanges = append(inRanges, [2]time.Time{gatingTime(15, 1), gatingTime(15, 1).Add(time.Duration(i) * time.Minute)})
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
	f.addBatch(t, gatingWindow(), tempopb.RedactionMode_REDACTION_MODE_APPLY)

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
	f.addBatch(t, gatingWindow(), tempopb.RedactionMode_REDACTION_MODE_DRY_RUN)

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
	f.addBatch(t, gatingWindow(), tempopb.RedactionMode_REDACTION_MODE_APPLY)

	_, blocklistLen := f.p.newBlockSelector(gatingTenant)
	require.Equal(t, len(f.out), blocklistLen, "a block whose range cannot be judged must be treated as in-window")
}

// End to end through the provider loop: with a windowed batch active, jobs are still emitted, and none
// compacts an in-window block.
func TestCompactionProvider_LoopEmitsNoJobTouchingWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	f := newGatingFixture(ctx, t, nil)
	f.addBatch(t, gatingWindow(), tempopb.RedactionMode_REDACTION_MODE_APPLY)

	// The provider keeps running after it has emitted everything, so read until it goes quiet.
	var jobs []*work.Job
	jobCh := f.p.Start(ctx)
	wait := 5 * time.Second // the first job needs a poll notification
read:
	for {
		select {
		case job, ok := <-jobCh:
			if !ok {
				break read
			}
			jobs = append(jobs, job)
			require.NoError(t, f.w.AddJob(job))
			wait = 500 * time.Millisecond
		case <-time.After(wait):
			break read
		}
	}

	require.NotEmpty(t, jobs, "out-of-window blocks must still be compacted during the batch")
	for _, job := range jobs {
		for _, id := range job.GetCompactionInput() {
			_, isIn := f.in[id]
			require.False(t, isIn, "job %s compacts in-window block %s", job.ID, id)
		}
	}
}
