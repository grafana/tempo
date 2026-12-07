package blocklist

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

func throttleErr() error {
	return fmt.Errorf("%w: googleapi: got HTTP response code 429", backend.ErrThrottled)
}

func retryPoller(cfg PollerConfig) *Poller {
	return NewPoller(&cfg, &mockJobSharder{}, nil, nil, nil, log.NewNopLogger())
}

func retryCount(op, outcome string) float64 {
	return testutil.ToFloat64(metricThrottleRetries.WithLabelValues(op, outcome))
}

func TestRetryThrottled(t *testing.T) {
	fast := PollerConfig{
		ThrottleMaxAttempts: 4,
		ThrottleMinBackoff:  time.Millisecond,
		ThrottleMaxBackoff:  2 * time.Millisecond,
	}

	t.Run("success on first attempt is not a retry", func(t *testing.T) {
		recovered, exhausted := retryCount("t_ok", "recovered"), retryCount("t_ok", "exhausted")
		calls := 0
		err := retryPoller(fast).retryThrottled(context.Background(), "t_ok", func(context.Context) error {
			calls++
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 1, calls)
		assert.Equal(t, recovered, retryCount("t_ok", "recovered"))
		assert.Equal(t, exhausted, retryCount("t_ok", "exhausted"))
	})

	t.Run("throttled then recovers", func(t *testing.T) {
		before := retryCount("t_rec", "recovered")
		calls := 0
		err := retryPoller(fast).retryThrottled(context.Background(), "t_rec", func(context.Context) error {
			calls++
			if calls < 3 {
				return throttleErr()
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 3, calls)
		assert.Equal(t, before+1, retryCount("t_rec", "recovered"))
	})

	t.Run("always throttled gives up after the attempt cap", func(t *testing.T) {
		before := retryCount("t_exh", "exhausted")
		calls := 0
		err := retryPoller(fast).retryThrottled(context.Background(), "t_exh", func(context.Context) error {
			calls++
			return throttleErr()
		})
		require.Error(t, err)
		assert.ErrorIs(t, err, backend.ErrThrottled, "the caller must still be able to tell it was a throttle")
		assert.Equal(t, 4, calls)
		assert.Equal(t, before+1, retryCount("t_exh", "exhausted"))
	})

	t.Run("other errors are not retried", func(t *testing.T) {
		boom := errors.New("boom")
		calls := 0
		err := retryPoller(fast).retryThrottled(context.Background(), "t_other", func(context.Context) error {
			calls++
			return boom
		})
		assert.Equal(t, boom, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("not found is not retried", func(t *testing.T) {
		calls := 0
		err := retryPoller(fast).retryThrottled(context.Background(), "t_nf", func(context.Context) error {
			calls++
			return backend.ErrDoesNotExist
		})
		assert.ErrorIs(t, err, backend.ErrDoesNotExist)
		assert.Equal(t, 1, calls)
	})

	t.Run("retries disabled by default", func(t *testing.T) {
		calls := 0
		err := retryPoller(PollerConfig{}).retryThrottled(context.Background(), "t_off", func(context.Context) error {
			calls++
			return throttleErr()
		})
		assert.ErrorIs(t, err, backend.ErrThrottled)
		assert.Equal(t, 1, calls)
	})

	t.Run("cancellation during backoff returns promptly", func(t *testing.T) {
		slow := PollerConfig{ThrottleMaxAttempts: 10, ThrottleMinBackoff: time.Minute, ThrottleMaxBackoff: time.Minute}
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		start := time.Now()
		err := retryPoller(slow).retryThrottled(ctx, "t_cancel", func(context.Context) error {
			calls++
			cancel() // cancelled while the poller is about to back off
			return throttleErr()
		})
		require.Error(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, 1, calls)
	})

	t.Run("an attempt that outlives its deadline is retried", func(t *testing.T) {
		cfg := fast
		cfg.ThrottleAttemptTimeout = 20 * time.Millisecond
		calls := 0
		err := retryPoller(cfg).retryThrottled(context.Background(), "t_to", func(ctx context.Context) error {
			calls++
			if calls < 3 {
				<-ctx.Done() // a read stuck in the client's own throttle retries
				return ctx.Err()
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 3, calls)
	})

	t.Run("the caller's own deadline is not retried", func(t *testing.T) {
		cfg := fast
		cfg.ThrottleAttemptTimeout = time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		calls := 0
		err := retryPoller(cfg).retryThrottled(ctx, "t_parent", func(ctx context.Context) error {
			calls++
			<-ctx.Done()
			return ctx.Err()
		})
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, calls)
	})
}
