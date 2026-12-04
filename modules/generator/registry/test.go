package registry

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
)

// newTestLabelLimiter returns a PerLabelLimiter with limiting disabled (maxCardinality=0).
func newTestLabelLimiter() *PerLabelLimiter {
	return NewPerLabelLimiter("test", func(string) uint64 { return 0 }, 0)
}

// TestRegistry is a simple implementation of Registry intended for tests. Like
// the real registry, it is safe for concurrent use.
type TestRegistry struct {
	mtx sync.Mutex
	// "metric{labels}" -> value
	metrics map[string]float64

	// Lazily built passthrough sanitizer and per-label limiter shared by every
	// builder from NewLabelBuilder. Both are disabled, so sharing is safe;
	// building them per call would start tickers and allocate a drain tree per
	// builder, drowning benchmarks that push spans through this registry.
	sanitizer       Sanitizer
	perLabelLimiter LabelLimiter
}

var _ Registry = (*TestRegistry)(nil)

func NewTestRegistry() *TestRegistry {
	return &TestRegistry{
		metrics: map[string]float64{},
	}
}

func (t *TestRegistry) NewCounter(name string) Counter {
	return &testCounter{
		n:        name,
		registry: t,
	}
}

func (t *TestRegistry) NewGauge(name string) Gauge {
	return &testGauge{
		n:        name,
		registry: t,
	}
}

func (t *TestRegistry) NewLabelBuilder() LabelBuilder {
	t.mtx.Lock()
	if t.sanitizer == nil {
		t.sanitizer = NewDrainSanitizer("test", func(string) string { return SpanNameSanitizationDisabled }, 0)
		t.perLabelLimiter = newTestLabelLimiter()
	}
	sanitizer, perLabelLimiter := t.sanitizer, t.perLabelLimiter
	t.mtx.Unlock()
	return NewLabelBuilder(0, 0, sanitizer, perLabelLimiter)
}

func (t *TestRegistry) NewInfoMetricLabelBuilder() LabelBuilder {
	return NewLabelBuilder(0, 0, noopSanitizer{}, noopLabelLimiter{})
}

func (t *TestRegistry) NewHistogram(name string, buckets []float64, histogramOverrides HistogramMode) Histogram {
	return &testHistogram{
		nameSum:            name + "_sum",
		nameCount:          name + "_count",
		nameBucket:         name + "_bucket",
		buckets:            buckets,
		registry:           t,
		histogramOverrides: histogramOverrides,
	}
}

func (t *TestRegistry) addToMetric(name string, lbls labels.Labels, value float64) {
	if t == nil || t.metrics == nil {
		return
	}
	t.mtx.Lock()
	defer t.mtx.Unlock()
	t.metrics[name+lbls.String()] += value
}

func (t *TestRegistry) setMetric(name string, lbls labels.Labels, value float64) {
	if t == nil || t.metrics == nil {
		return
	}
	t.mtx.Lock()
	defer t.mtx.Unlock()
	t.metrics[name+lbls.String()] = value
}

// Query returns the value of the given metric. Note this is a rather naive query engine, it's only
// possible to query metrics by using the exact same labels as they were stored with.
func (t *TestRegistry) Query(name string, lbls labels.Labels) float64 {
	// The prometheus data model does not distinguish between empty labels and
	// missing labels, so here we ignore empty labels in the query.
	t.mtx.Lock()
	defer t.mtx.Unlock()
	return t.metrics[name+lbls.WithoutEmpty().String()]
}

func (t *TestRegistry) String() string {
	t.mtx.Lock()
	defer t.mtx.Unlock()

	var metrics []string
	for metric, value := range t.metrics {
		metrics = append(metrics, fmt.Sprintf("%s %g", metric, value))
	}
	sort.Strings(metrics)

	return strings.Join(metrics, "\n")
}

type testCounter struct {
	n        string
	registry *TestRegistry
}

var _ Counter = (*testCounter)(nil)

func (t *testCounter) Inc(lbls labels.Labels, value float64) {
	if value < 0 {
		panic("counter can only increase")
	}

	t.registry.addToMetric(t.n, lbls, value)
}

func (t *testCounter) IncBorrowed(lbls *BorrowedLabels, value float64, _ int64) {
	t.Inc(lbls.Labels, value)
}

func (t *testCounter) name() string {
	return t.n
}

func (t *testCounter) collectMetrics(_ storage.Appender, _ int64) error {
	return nil
}

func (t *testCounter) removeStaleSeries(storage.Appender, int64, int64) error {
	panic("implement me")
}

func (t *testCounter) countActiveSeries() int {
	return 0
}

// countSeriesDemand is a stub to satisfy optional estimator usage in registry.
// Test registry does not track estimates, so return 0.
func (t *testCounter) countSeriesDemand() int { return 0 }

type testGauge struct {
	n        string
	registry *TestRegistry
}

var _ Gauge = (*testGauge)(nil)

func (t *testGauge) Inc(lbls labels.Labels, value float64) {
	if value < 0 {
		panic("counter can only increase")
	}

	t.registry.addToMetric(t.n, lbls, value)
}

func (t *testGauge) Set(lbls labels.Labels, value float64) {
	t.registry.setMetric(t.n, lbls, value)
}

func (t *testGauge) SetBorrowed(lbls *BorrowedLabels, value float64, _ int64) {
	t.Set(lbls.Labels, value)
}

func (t *testGauge) SetForTargetInfo(lbls labels.Labels, value float64) {
	t.Set(lbls, value)
}

func (t *testGauge) SetForTargetInfoBorrowed(lbls *BorrowedLabels, value float64, _ int64) {
	t.SetForTargetInfo(lbls.Labels, value)
}

func (t *testGauge) name() string {
	return t.n
}

func (t *testGauge) collectMetrics(_ storage.Appender, _ int64) error {
	return nil
}

func (t *testGauge) removeStaleSeries(storage.Appender, int64, int64) error {
	panic("implement me")
}

func (t *testGauge) countActiveSeries() int {
	return 0
}

// countSeriesDemand is a stub to satisfy optional estimator usage in registry.
// Test registry does not track estimates, so return 0.
func (t *testGauge) countSeriesDemand() int { return 0 }

type testHistogram struct {
	nameSum            string
	nameCount          string
	nameBucket         string
	buckets            []float64
	registry           *TestRegistry
	histogramOverrides HistogramMode
}

var (
	_ Histogram = (*testHistogram)(nil)
	_ metric    = (*testHistogram)(nil)
)

func (t *testHistogram) ObserveWithExemplar(lbls labels.Labels, value float64, _ string, multiplier float64) {
	t.registry.addToMetric(t.nameCount, lbls, 1*multiplier)
	t.registry.addToMetric(t.nameSum, lbls, value*multiplier)

	for _, bucket := range t.buckets {
		if value <= bucket {
			t.registry.addToMetric(t.nameBucket, withLe(lbls, bucket), 1*multiplier)
		}
	}
	t.registry.addToMetric(t.nameBucket, withLe(lbls, math.Inf(1)), 1*multiplier)
}

func (t *testHistogram) ObserveBorrowed(lbls *BorrowedLabels, value float64, _ []byte, multiplier float64, _ int64) {
	// testHistogram discards the trace ID (ObserveWithExemplar ignores it), so
	// skip hex-encoding it — that allocation only inflated benchmark allocs.
	t.ObserveWithExemplar(lbls.Labels, value, "", multiplier)
}

func (t *testHistogram) ObserveBorrowedWithEncodedTraceID(lbls *BorrowedLabels, value float64, _ string, multiplier float64, _ int64) {
	t.ObserveWithExemplar(lbls.Labels, value, "", multiplier)
}

func (t *testHistogram) name() string {
	panic("implement me")
}

func withLe(lbls labels.Labels, le float64) labels.Labels {
	lb := labels.NewBuilder(lbls)
	lb.Set(labels.BucketLabel, formatFloat(le))
	return lb.Labels()
}

func (t *testHistogram) collectMetrics(_ storage.Appender, _ int64) error {
	panic("implement me")
}

func (t *testHistogram) removeStaleSeries(storage.Appender, int64, int64) error {
	panic("implement me")
}

func (t *testHistogram) countActiveSeries() int {
	return 0
}

// countSeriesDemand is a stub to satisfy optional estimator usage in registry.
// Test registry does not track estimates, so return 0.
func (t *testHistogram) countSeriesDemand() int { return 0 }
