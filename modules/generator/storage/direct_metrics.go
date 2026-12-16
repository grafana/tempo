package storage

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	dropReasonQueueFull = "queue_full"
	dropReasonTooOld    = "too_old"
	dropReasonShutdown  = "shutdown"
)

// requestCounts is the amount of data held by one or more remote write requests.
type requestCounts struct {
	samples    int
	exemplars  int
	histograms int
}

func (c *requestCounts) add(o requestCounts) {
	c.samples += o.samples
	c.exemplars += o.exemplars
	c.histograms += o.histograms
}

// units is the size used for batching and for bounding the queue.
func (c requestCounts) units() int {
	return c.samples + c.exemplars + c.histograms
}

// dataKinds are the kinds of data tracked separately, in the order used by the
// arrays in directMetrics.
var dataKinds = [3]string{"samples", "exemplars", "histograms"}

func (c requestCounts) byKind() [3]int {
	return [3]int{c.samples, c.exemplars, c.histograms}
}

// directMetrics mirrors the prometheus_remote_storage_* metrics exposed by the
// Prometheus queue manager, so dashboards and alerts work in both storage modes.
type directMetrics struct {
	sent    [3]prometheus.Counter
	failed  [3]prometheus.Counter
	retried [3]prometheus.Counter
	dropped [3]*prometheus.CounterVec
	pending [3]prometheus.Gauge

	sentBytes            prometheus.Counter
	sentBatchDuration    prometheus.Histogram
	highestSentTimestamp prometheus.Gauge

	reg        prometheus.Registerer
	collectors []prometheus.Collector
}

func newDirectMetrics(reg prometheus.Registerer, remoteName, endpoint string) (*directMetrics, error) {
	const (
		namespace = "prometheus"
		subsystem = "remote_storage"
	)
	constLabels := prometheus.Labels{"remote_name": remoteName, "url": endpoint}

	m := &directMetrics{reg: reg}

	for i, kind := range dataKinds {
		m.sent[i] = prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
			Name: kind + "_total",
			Help: "Total number of " + kind + " sent to remote storage.",
		})
		m.failed[i] = prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
			Name: kind + "_failed_total",
			Help: "Total number of " + kind + " which failed on send to remote storage, non-recoverable errors.",
		})
		m.retried[i] = prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
			Name: kind + "_retried_total",
			Help: "Total number of " + kind + " which failed on send to remote storage but were retried because the send error was recoverable.",
		})
		m.dropped[i] = prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
			Name: kind + "_dropped_total",
			Help: "Total number of " + kind + " which were dropped before being sent to remote storage.",
		}, []string{"reason"})
		m.pending[i] = prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
			Name: kind + "_pending",
			Help: "The number of " + kind + " pending to be sent to remote storage.",
		})
		m.collectors = append(m.collectors, m.sent[i], m.failed[i], m.retried[i], m.dropped[i], m.pending[i])
	}

	m.sentBytes = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
		Name: "bytes_total",
		Help: "The total number of bytes of data sent by the queue after compression.",
	})
	m.sentBatchDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
		Name:    "sent_batch_duration_seconds",
		Help:    "Duration of send calls to the remote storage.",
		Buckets: append(prometheus.DefBuckets, 25, 60, 120, 300),
	})
	m.highestSentTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Subsystem: subsystem, ConstLabels: constLabels,
		Name: "queue_highest_sent_timestamp_seconds",
		Help: "Timestamp from a remote write request of the highest timestamp successfully sent by this queue, in seconds since epoch.",
	})
	m.collectors = append(m.collectors, m.sentBytes, m.sentBatchDuration, m.highestSentTimestamp)

	for i, c := range m.collectors {
		if err := reg.Register(c); err != nil {
			for _, registered := range m.collectors[:i] {
				reg.Unregister(registered)
			}
			return nil, err
		}
	}

	return m, nil
}

func (m *directMetrics) unregister() error {
	var errs []error
	for _, c := range m.collectors {
		if !m.reg.Unregister(c) {
			errs = append(errs, errors.New("failed to unregister remote write metric"))
		}
	}
	return errors.Join(errs...)
}

func (m *directMetrics) enqueued(c requestCounts) {
	for i, n := range c.byKind() {
		m.pending[i].Add(float64(n))
	}
}

func (m *directMetrics) sentRequest(c requestCounts, bytes int) {
	for i, n := range c.byKind() {
		m.sent[i].Add(float64(n))
		m.pending[i].Sub(float64(n))
	}
	m.sentBytes.Add(float64(bytes))
}

func (m *directMetrics) failedRequest(c requestCounts) {
	for i, n := range c.byKind() {
		m.failed[i].Add(float64(n))
		m.pending[i].Sub(float64(n))
	}
}

func (m *directMetrics) retriedRequest(c requestCounts) {
	for i, n := range c.byKind() {
		m.retried[i].Add(float64(n))
	}
}

func (m *directMetrics) droppedRequest(c requestCounts, reason string) {
	for i, n := range c.byKind() {
		m.dropped[i].WithLabelValues(reason).Add(float64(n))
		m.pending[i].Sub(float64(n))
	}
}
