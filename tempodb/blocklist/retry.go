package blocklist

import (
	"context"
	"errors"

	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/backoff"

	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	outcomeRecovered = "recovered"
	outcomeExhausted = "exhausted"

	operationReadIndex  = "read_index"
	operationWriteIndex = "write_index"
	operationReadMeta   = "read_meta"
)

// retryThrottled runs fn, and retries it with backoff while it fails with
// backend.ErrThrottled. Any other error is returned at once. When every attempt is
// throttled the last error is returned, still matching backend.ErrThrottled, so the
// caller can choose a throttle-specific response.
//
// If ThrottleAttemptTimeout is set each attempt gets its own deadline. An attempt that
// runs out of time while the caller's context is still live is treated as throttled,
// because that is how a read stuck in the storage client's own retry loop surfaces.
func (p *Poller) retryThrottled(ctx context.Context, operation string, fn func(context.Context) error) error {
	attempts := max(p.cfg.ThrottleMaxRetries, 0) + 1
	bo := backoff.New(ctx, backoff.Config{
		MinBackoff: p.cfg.ThrottleMinBackoff,
		MaxBackoff: p.cfg.ThrottleMaxBackoff,
	})

	var err error
	for attempt := 1; ; attempt++ {
		err = p.attempt(ctx, fn)
		if err == nil {
			if attempt > 1 {
				metricThrottleRetries.WithLabelValues(operation, outcomeRecovered).Inc()
			}
			return nil
		}

		if !p.retryable(ctx, err) {
			return err
		}

		if attempt >= attempts {
			if attempts > 1 {
				metricThrottleRetries.WithLabelValues(operation, outcomeExhausted).Inc()
			}
			return err
		}

		level.Warn(p.logger).Log("msg", "backend throttled, backing off", "operation", operation, "attempt", attempt, "err", err)

		bo.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (p *Poller) attempt(ctx context.Context, fn func(context.Context) error) error {
	if p.cfg.ThrottleAttemptTimeout <= 0 {
		return fn(ctx)
	}
	attemptCtx, cancel := context.WithTimeout(ctx, p.cfg.ThrottleAttemptTimeout)
	defer cancel()
	return fn(attemptCtx)
}

func (p *Poller) retryable(ctx context.Context, err error) bool {
	if errors.Is(err, backend.ErrThrottled) {
		return true
	}
	// the attempt, not the caller, ran out of time
	return p.cfg.ThrottleAttemptTimeout > 0 && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)
}
