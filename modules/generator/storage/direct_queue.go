package storage

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	prometheus_config "github.com/prometheus/prometheus/config"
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
// succeed, they exceed the sample age limit, or the queue is stopped.
//
// While the endpoint is unavailable new collections keep queueing. The queue is
// bounded by maxPendingUnits: over that the oldest queued collections are dropped,
// keeping the newest data.
type directQueue struct {
	logger  *slog.Logger
	metrics *directMetrics
	cfg     prometheus_config.QueueConfig

	client atomic.Pointer[remote.WriteClient]

	mtx          sync.Mutex
	pending      []directCollection
	pendingUnits int
	closed       bool

	maxPendingUnits int

	// wake signals the sender that the queue changed.
	wake chan struct{}
	// ctx is cancelled to abandon in-flight sends and anything still queued.
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// now is guarded by mtx so tests can move the clock.
	now func() time.Time
}

func newDirectQueue(cfg prometheus_config.QueueConfig, client remote.WriteClient, metrics *directMetrics, logger *slog.Logger) *directQueue {
	ctx, cancel := context.WithCancel(context.Background())

	q := &directQueue{
		logger:  logger,
		metrics: metrics,
		cfg:     cfg,
		// Same bound as the Prometheus queue manager: capacity per shard times the
		// maximum number of shards.
		maxPendingUnits: max(cfg.Capacity*cfg.MaxShards, cfg.MaxSamplesPerSend),
		wake:            make(chan struct{}, 1),
		ctx:             ctx,
		cancel:          cancel,
		done:            make(chan struct{}),
		now:             time.Now,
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
	q.pendingUnits += counts.units()
	q.metrics.enqueued(counts)

	// Make room by dropping the oldest collections. The newest one is always kept.
	var dropped requestCounts
	for q.pendingUnits > q.maxPendingUnits && len(q.pending) > 1 {
		oldest := q.pending[0].counts()
		q.pending[0] = nil
		q.pending = q.pending[1:]
		q.pendingUnits -= oldest.units()
		dropped.add(oldest)
	}
	q.mtx.Unlock()

	if dropped.units() > 0 {
		q.metrics.droppedRequest(dropped, dropReasonQueueFull)
		q.logger.Warn("remote write queue is full, dropped the oldest collections",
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
			q.pendingUnits = 0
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
			q.pendingUnits -= c.counts().units()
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

// sendCollection sends all requests of a collection, at most max_shards at a time,
// and returns once each of them is sent or dropped.
func (q *directQueue) sendCollection(c directCollection) {
	sem := make(chan struct{}, max(1, min(len(c), q.cfg.MaxShards)))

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
	backoff := time.Duration(q.cfg.MinBackoff)
	ageLimit := time.Duration(q.cfg.SampleAgeLimit)

	for attempt := 0; ; attempt++ {
		if q.ctx.Err() != nil {
			q.metrics.droppedRequest(r.counts, dropReasonShutdown)
			return
		}

		// All samples of a collection share a timestamp, so the age limit is applied
		// to the request as a whole instead of filtering individual samples.
		if ageLimit > 0 && q.currentTime().Sub(time.UnixMilli(r.newestTimestampMs)) > ageLimit {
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

		backoff = min(backoff*2, time.Duration(q.cfg.MaxBackoff))
	}
}
