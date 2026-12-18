package storage

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/prometheus/storage/remote"
)

// directRequest is one encoded remote write request.
type directRequest struct {
	// body is the snappy compressed prompb.WriteRequest.
	body   []byte
	counts requestCounts
	// newestTimestampMs is the highest timestamp of any sample in the request.
	newestTimestampMs int64
}

// directCollection is everything committed by a single appender, split into
// requests. The requests of a collection do not share series, so they can be sent
// concurrently.
type directCollection []*directRequest

// newestTimestampMs is the highest timestamp of any sample in the collection.
func (c directCollection) newestTimestampMs() int64 {
	var newest int64
	for _, r := range c {
		newest = max(newest, r.newestTimestampMs)
	}
	return newest
}

func (c directCollection) counts() requestCounts {
	var total requestCounts
	for _, r := range c {
		total.add(r.counts)
	}
	return total
}

// directQueue buffers collections in memory for a single remote write endpoint and
// sends them in the order they were committed.
//
// Collections are sent one at a time: the next collection only starts once every
// request of the previous one has been sent or dropped, so a series is never sent
// out of order. Requests that fail with a recoverable error are retried until they
// succeed, they are older than max_age, or the queue is stopped.
//
// While the endpoint is unavailable new collections keep queueing. The queue is
// bounded by max_age alone: a queued collection that is older than that is dropped
// when the next collection arrives, or when the sender gets to it, so the queue
// holds about max_age worth of collections. How much memory that is depends on the
// size of the tenant's collections and on its collection interval.
type directQueue struct {
	logger  *slog.Logger
	metrics *directMetrics
	cfg     DirectConfig

	client atomic.Pointer[remote.WriteClient]

	mtx     sync.Mutex
	pending []directCollection
	closed  bool

	// wake signals the sender that the queue changed.
	wake chan struct{}
	// ctx is cancelled to abandon in-flight sends and anything still queued.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// now is guarded by mtx so tests can move the clock.
	now func() time.Time
}

func newDirectQueue(cfg DirectConfig, client remote.WriteClient, metrics *directMetrics, logger *slog.Logger) *directQueue {
	ctx, cancel := context.WithCancel(context.Background())

	q := &directQueue{
		logger:  logger,
		metrics: metrics,
		cfg:     cfg,
		wake:    make(chan struct{}, 1),
		ctx:     ctx,
		cancel:  cancel,
		done:    make(chan struct{}),
		now:     time.Now,
	}
	q.setClient(client)

	go q.run()

	return q
}

func (q *directQueue) setClient(c remote.WriteClient) {
	q.client.Store(&c)
}

// enqueue adds a collection to the queue. It never blocks. It returns false if the
// queue is stopped, in which case the collection is discarded.
func (q *directQueue) enqueue(c directCollection) bool {
	if len(c) == 0 {
		return true
	}
	counts := c.counts()

	q.mtx.Lock()
	if q.closed {
		q.mtx.Unlock()
		return false
	}

	q.pending = append(q.pending, c)
	q.metrics.enqueued(counts)

	// Drop the queued collections that aged out while waiting for their turn. This
	// is what bounds the queue while the endpoint is slow or unavailable.
	var dropped requestCounts
	oldestMs := q.now().Add(-q.cfg.MaxAge).UnixMilli()
	for len(q.pending) > 0 && q.pending[0].newestTimestampMs() < oldestMs {
		dropped.add(q.pending[0].counts())
		q.pending[0] = nil
		q.pending = q.pending[1:]
	}
	q.mtx.Unlock()

	if dropped.units() > 0 {
		q.metrics.droppedRequest(dropped, dropReasonTooOld)
		q.logger.Warn("dropped queued collections that are older than max_age",
			"samples", dropped.samples, "exemplars", dropped.exemplars, "histograms", dropped.histograms)
	}

	q.signal()
	return true
}

func (q *directQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// stop refuses new collections and waits up to flushDeadline for the queue to
// drain. Whatever is left after the deadline is abandoned.
func (q *directQueue) stop(flushDeadline time.Duration) {
	q.mtx.Lock()
	q.closed = true
	q.mtx.Unlock()
	q.signal()

	timer := time.NewTimer(flushDeadline)
	defer timer.Stop()

	select {
	case <-q.done:
	case <-timer.C:
		q.logger.Warn("remote write flush deadline exceeded, abandoning unsent data")
	}

	q.cancel()
	<-q.done
}

func (q *directQueue) run() {
	defer close(q.done)

	for {
		c, ok := q.dequeue()
		if !ok {
			return
		}
		q.sendCollection(c)
	}
}

// dequeue blocks until a collection is available. It returns false once the queue
// is stopped and drained, or abandoned.
func (q *directQueue) dequeue() (directCollection, bool) {
	for {
		q.mtx.Lock()
		if q.ctx.Err() != nil {
			var abandoned requestCounts
			for _, c := range q.pending {
				abandoned.add(c.counts())
			}
			q.pending = nil
			q.mtx.Unlock()

			if abandoned.units() > 0 {
				q.metrics.droppedRequest(abandoned, dropReasonShutdown)
			}
			return nil, false
		}
		if len(q.pending) > 0 {
			c := q.pending[0]
			q.pending[0] = nil
			q.pending = q.pending[1:]
			q.mtx.Unlock()
			return c, true
		}
		closed := q.closed
		q.mtx.Unlock()

		if closed {
			return nil, false
		}

		select {
		case <-q.wake:
		case <-q.ctx.Done():
		}
	}
}

// sendCollection sends all requests of a collection, at most
// max_concurrent_requests at a time, and returns once each of them is sent or
// dropped.
func (q *directQueue) sendCollection(c directCollection) {
	sem := make(chan struct{}, max(1, min(len(c), q.cfg.MaxConcurrentRequests)))

	var wg sync.WaitGroup
	for _, r := range c {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() {
				<-sem
				wg.Done()
			}()
			q.send(r)
		}()
	}
	wg.Wait()
}

func (q *directQueue) currentTime() time.Time {
	q.mtx.Lock()
	defer q.mtx.Unlock()
	return q.now()
}

// send sends a single request, retrying recoverable errors with backoff.
func (q *directQueue) send(r *directRequest) {
	backoff := q.cfg.MinBackoff

	for attempt := 0; ; attempt++ {
		if q.ctx.Err() != nil {
			q.metrics.droppedRequest(r.counts, dropReasonShutdown)
			return
		}

		// All samples of a collection share a timestamp, so max_age is applied to the
		// request as a whole instead of filtering individual samples.
		if q.currentTime().Sub(time.UnixMilli(r.newestTimestampMs)) > q.cfg.MaxAge {
			q.metrics.droppedRequest(r.counts, dropReasonTooOld)
			return
		}

		client := *q.client.Load()

		start := time.Now()
		_, err := client.Store(q.ctx, r.body, attempt)
		q.metrics.sentBatchDuration.Observe(time.Since(start).Seconds())

		if err == nil {
			q.metrics.sentRequest(r.counts, len(r.body))
			q.metrics.highestSentTimestamp.Set(float64(r.newestTimestampMs) / 1000)
			return
		}

		var recoverable remote.RecoverableError
		if !errors.As(err, &recoverable) {
			q.metrics.failedRequest(r.counts)
			q.logger.Error("non-recoverable error while sending remote write request, dropping it",
				"samples", r.counts.samples, "exemplars", r.counts.exemplars, "histograms", r.counts.histograms, "err", err)
			return
		}

		q.metrics.retriedRequest(r.counts)
		q.logger.Warn("failed to send remote write request, retrying", "attempt", attempt, "backoff", backoff, "err", err)

		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-q.ctx.Done():
			timer.Stop()
		}

		backoff = min(backoff*2, q.cfg.MaxBackoff)
	}
}
