package blocklist

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

func throttlePollerConfig() *PollerConfig {
	return &PollerConfig{
		PollConcurrency:       testPollConcurrency,
		TenantPollConcurrency: testTenantPollConcurrency,
		TenantIndexBuilders:   testBuilders,
		ThrottleMaxAttempts:   4,
		ThrottleMinBackoff:    time.Millisecond,
		ThrottleMaxBackoff:    2 * time.Millisecond,
	}
}

// A reader that is throttled on the index read must retry, not give up on the index
// (which, with the polling fallback, would turn one failed request into a full poll).
func TestPollerRetriesThrottledIndexRead(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}

	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)
	mr := r.(*backend.MockReader)
	calls := 0
	mr.TenantIndexFn = func(context.Context, string) (*backend.TenantIndex, error) {
		calls++
		if calls < 3 {
			return nil, throttleErr()
		}
		return &backend.TenantIndex{CreatedAt: time.Now(), Meta: metas}, nil
	}

	cfg := throttlePollerConfig()
	cfg.PollFallback = false // a failure here would be an error, not a full poll
	poller := NewPoller(cfg, &mockJobSharder{owns: false}, r, &backend.MockCompactor{}, &backend.MockWriter{}, log.NewNopLogger())

	got, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Len(t, got["test"], 1)
	assert.Equal(t, 3, calls)
	assert.Empty(t, mr.BlockMetaCalls["test"], "no block was polled individually")
}

// The builder must retry a throttled index write instead of dropping the index.
func TestPollerRetriesThrottledIndexWrite(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)

	calls := 0
	w := &backend.MockWriter{
		WriteTenantIndexFn: func(context.Context, string) error {
			calls++
			if calls < 2 {
				return throttleErr()
			}
			return nil
		},
	}

	poller := NewPoller(throttlePollerConfig(), &mockJobSharder{owns: true}, r, &backend.MockCompactor{}, w, log.NewNopLogger())

	_, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Equal(t, 2, calls)
	assert.Len(t, w.IndexMeta["test"], 1, "the index was written after the retry")
}

// A throttled per-block meta read must retry rather than fail the whole tenant.
func TestPollerRetriesThrottledMetaRead(t *testing.T) {
	metas := []*backend.BlockMeta{
		{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
		{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000002")},
	}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)
	mr := r.(*backend.MockReader)

	inner := mr.BlockMetaFn
	var mtx sync.Mutex
	seen := map[uuid.UUID]int{}
	mr.BlockMetaFn = func(ctx context.Context, id uuid.UUID, tenant string) (*backend.BlockMeta, error) {
		mtx.Lock()
		seen[id]++
		first := seen[id] == 1
		mtx.Unlock()
		if first {
			return nil, throttleErr()
		}
		return inner(ctx, id, tenant)
	}

	poller := NewPoller(throttlePollerConfig(), &mockJobSharder{owns: true}, r, &backend.MockCompactor{}, &backend.MockWriter{}, log.NewNopLogger())

	got, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Len(t, got["test"], 2)
}

func alwaysThrottledIndex(calls *int) func(context.Context, string) (*backend.TenantIndex, error) {
	return func(context.Context, string) (*backend.TenantIndex, error) {
		*calls++
		return nil, throttleErr()
	}
}

// A pod that already holds a blocklist for the tenant must not fall back to a
// full poll while the index read stays throttled; a pod with none must.
func TestPollerThrottledIndexReadFallbackGating(t *testing.T) {
	metas := []*backend.BlockMeta{
		{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")},
		{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000002")},
	}

	for _, tc := range []struct {
		name          string
		warm          bool
		expectedPolls int
		expectedLen   int
	}{
		// warm pod knows one of the two blocks; skipping the fallback keeps exactly that
		{name: "warm keeps blocklist, no fallback", warm: true, expectedPolls: 0, expectedLen: 1},
		{name: "cold still falls back", warm: false, expectedPolls: 2, expectedLen: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)
			mr := r.(*backend.MockReader)
			calls := 0
			mr.TenantIndexFn = alwaysThrottledIndex(&calls)

			cfg := throttlePollerConfig()
			cfg.PollFallback = true
			poller := NewPoller(cfg, &mockJobSharder{owns: false}, r, &backend.MockCompactor{}, &backend.MockWriter{}, log.NewNopLogger())

			previous := PerTenant{}
			if tc.warm {
				previous = PerTenant{"test": metas[:1]}
			}
			got, _, _, err := poller.Do(context.Background(), newBlocklist(previous, PerTenantCompacted{}))
			require.NoError(t, err)
			assert.Len(t, got["test"], tc.expectedLen)
			assert.Len(t, mr.BlockMetaCalls["test"], tc.expectedPolls)
		})
	}
}

// A non-throttle index read failure keeps today's fallback even on a warm pod.
func TestPollerNonThrottleIndexErrorStillFallsBack(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)
	mr := r.(*backend.MockReader)
	mr.TenantIndexFn = func(context.Context, string) (*backend.TenantIndex, error) {
		return nil, backend.ErrDoesNotExist
	}

	cfg := throttlePollerConfig()
	cfg.PollFallback = true
	poller := NewPoller(cfg, &mockJobSharder{owns: false}, r, &backend.MockCompactor{}, &backend.MockWriter{}, log.NewNopLogger())

	_, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{"test": metas}, PerTenantCompacted{}))
	require.NoError(t, err)
	// warm: previous has the block, so the fallback ran (listing) but fetched nothing new
	assert.Empty(t, mr.BlockMetaCalls["test"])
}

// A throttled tenant is not retried immediately by TolerateConsecutiveErrors.
func TestPollerThrottledTenantNoImmediateSecondAttempt(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)

	cfg := throttlePollerConfig()
	cfg.TolerateConsecutiveErrors = 3
	cfg.TolerateTenantFailures = 5
	cfg.ThrottleMaxAttempts = 1

	calls := 0
	w := &backend.MockWriter{WriteTenantIndexFn: func(context.Context, string) error {
		calls++
		return throttleErr()
	}}
	poller := NewPoller(cfg, &mockJobSharder{owns: true}, r, &backend.MockCompactor{}, w, log.NewNopLogger())

	_, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "no immediate second attempt on a throttled tenant")
}

// A failed index write is a tenant failure, so the previous blocklist is kept
// and the cycle does not report success for that tenant.
func TestPollerIndexWriteFailureIsReturned(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)

	cfg := throttlePollerConfig()
	cfg.TolerateConsecutiveErrors = 0
	cfg.TolerateTenantFailures = 5
	w := &backend.MockWriter{WriteTenantIndexFn: func(context.Context, string) error { return assert.AnError }}
	poller := NewPoller(cfg, &mockJobSharder{owns: true}, r, &backend.MockCompactor{}, w, log.NewNopLogger())

	prev := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-0000000000aa")}}
	got, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{"test": prev}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Equal(t, prev, got["test"], "tenant keeps its previous blocklist when the index write fails")
}

// A fallback after a successful-but-stale index read must not read the index again for the seed.
func TestPollerSeedReusesAlreadyReadIndex(t *testing.T) {
	metas := []*backend.BlockMeta{{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}}
	r := newMockReader(PerTenant{"test": metas}, PerTenantCompacted{}, false)
	mr := r.(*backend.MockReader)
	calls := 0
	mr.TenantIndexFn = func(context.Context, string) (*backend.TenantIndex, error) {
		calls++
		return &backend.TenantIndex{CreatedAt: time.Now().Add(-time.Hour), Meta: metas}, nil
	}

	cfg := throttlePollerConfig()
	cfg.PollFallback = true
	cfg.StaleTenantIndex = time.Minute
	poller := NewPoller(cfg, &mockJobSharder{owns: false}, r, &backend.MockCompactor{}, &backend.MockWriter{}, log.NewNopLogger())

	_, _, _, err := poller.Do(context.Background(), newBlocklist(PerTenant{}, PerTenantCompacted{}))
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "stale index is reused as the seed, not read again")
	assert.Empty(t, mr.BlockMetaCalls["test"], "seeded, so the known block is not refetched")
}
