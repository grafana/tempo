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
