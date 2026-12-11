package blockbuilder

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/stretchr/testify/require"
)

var errThrottledForTest = fmt.Errorf("%w: %w", backend.ErrThrottled, errors.New("googleapi: Error 429"))

// failingWriter fails WriteBlock with err for the first failures calls, then delegates to next
// when set, or succeeds.
type failingWriter struct {
	tempodb.Writer
	next     tempodb.Writer
	err      error
	failures int
	calls    int
}

func (f *failingWriter) WriteBlock(ctx context.Context, blk tempodb.WriteableBlock) error {
	f.calls++
	if f.calls <= f.failures {
		return f.err
	}
	if f.next != nil {
		return f.next.WriteBlock(ctx, blk)
	}
	return nil
}

type stubBlock struct{ tempodb.WriteableBlock }

func (stubBlock) BlockMeta() *backend.BlockMeta { return &backend.BlockMeta{} }

func newUploadTestStore(maxRetries int) *tenantStore {
	return &tenantStore{
		tenantID: "test-tenant",
		logger:   log.NewNopLogger(),
		uploadBackoff: backoff.Config{
			MinBackoff: time.Millisecond,
			MaxBackoff: 5 * time.Millisecond,
			MaxRetries: maxRetries,
		},
	}
}

func TestWriteBlockRetriesThrottledUploads(t *testing.T) {
	s := newUploadTestStore(5)
	w := &failingWriter{err: errThrottledForTest, failures: 2}

	require.NoError(t, s.writeBlock(t.Context(), w, stubBlock{}))
	require.Equal(t, 3, w.calls)
}

func TestWriteBlockDoesNotRetryOtherErrors(t *testing.T) {
	s := newUploadTestStore(5)
	permanent := errors.New("googleapi: Error 403: forbidden")
	w := &failingWriter{err: permanent, failures: 10}

	err := s.writeBlock(t.Context(), w, stubBlock{})
	require.ErrorIs(t, err, permanent)
	require.Equal(t, 1, w.calls)
}

func TestWriteBlockGivesUpWhenStillThrottled(t *testing.T) {
	s := newUploadTestStore(4)
	w := &failingWriter{err: errThrottledForTest, failures: 100}

	err := s.writeBlock(t.Context(), w, stubBlock{})
	require.ErrorIs(t, err, backend.ErrThrottled)
	require.ErrorContains(t, err, "still throttled after 4 attempts")
	require.Equal(t, 4, w.calls)
}

func TestWriteBlockStopsWhenContextCancelled(t *testing.T) {
	s := newUploadTestStore(100)
	s.uploadBackoff.MinBackoff = time.Minute
	s.uploadBackoff.MaxBackoff = time.Minute

	ctx, cancel := context.WithCancel(t.Context())
	w := &failingWriter{err: errThrottledForTest, failures: 100}
	time.AfterFunc(20*time.Millisecond, cancel)

	start := time.Now()
	err := s.writeBlock(ctx, w, stubBlock{})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, backend.ErrThrottled)
	require.Less(t, time.Since(start), 10*time.Second, "must not sleep out the backoff after cancellation")
}

// A throttled upload is retried from the block already built in the WAL, and the block
// ends up in the backend exactly once.
func TestTenantStoreFlushRetriesThrottledUpload(t *testing.T) {
	var (
		ctx       = t.Context()
		startTime = time.Now().Add(-time.Hour)
		store     = newStoreWithLogger(ctx, t, log.NewNopLogger())
	)

	ts, err := getTenantStore(t, startTime, 5*time.Minute, 5*time.Minute)
	require.NoError(t, err)
	ts.uploadBackoff = backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, MaxRetries: 5}

	req := test.MakePushBytesRequest(t, 3, nil, uint64(startTime.UnixNano()), uint64(startTime.Add(time.Minute).UnixNano()))
	for j := range req.Traces {
		require.NoError(t, ts.AppendTrace(req.Ids[j], req.Traces[j].Slice, startTime))
	}

	w := &failingWriter{Writer: store, next: store, err: errThrottledForTest, failures: 2}
	require.NoError(t, ts.Flush(ctx, store, w, store))
	require.Equal(t, 3, w.calls)

	require.NoError(t, ts.AllowCompaction(ctx, store))
	store.PollNow(ctx)
	require.Len(t, store.BlockMetas(ts.tenantID), 1)
}

func TestWaitAfterCycle(t *testing.T) {
	newFailures := func() *backoff.Backoff { return backoff.New(t.Context(), failedCycleBackoff) }

	t.Run("success keeps the requested wait and resets the backoff", func(t *testing.T) {
		failures := newFailures()
		waitAfterCycle(0, errors.New("boom"), failures)
		require.Equal(t, 1, failures.NumRetries())

		require.Equal(t, 90*time.Second, waitAfterCycle(90*time.Second, nil, failures))
		require.Equal(t, 0, failures.NumRetries())
	})

	t.Run("a failed cycle never restarts immediately", func(t *testing.T) {
		failures := newFailures()
		for range 10 {
			got := waitAfterCycle(0, errors.New("boom"), failures)
			require.GreaterOrEqual(t, got, failedCycleBackoff.MinBackoff)
			require.LessOrEqual(t, got, failedCycleBackoff.MaxBackoff)
		}
	})

	t.Run("keeps a longer requested wait", func(t *testing.T) {
		failures := newFailures()
		require.Equal(t, 5*time.Minute, waitAfterCycle(5*time.Minute, errors.New("boom"), failures))
	})
}
