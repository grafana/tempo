package storage

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	prometheus_common_config "github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/value"
	"github.com/prometheus/prometheus/prompb"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/storage/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/grafana/tempo/v3/modules/overrides/histograms"
)

// directTestServer is a remote write receiver that records every request and
// answers with a configurable status code.
type directTestServer struct {
	server *httptest.Server

	mtx      sync.Mutex
	status   int
	attempts int
	requests []directTestRequest
	// hold blocks requests until it is closed, if set.
	hold chan struct{}
}

type directTestRequest struct {
	tenant string
	header http.Header
	series []prompb.TimeSeries
}

func newDirectTestServer(t *testing.T) *directTestServer {
	s := &directTestServer{status: http.StatusOK}
	s.server = httptest.NewServer(s)
	t.Cleanup(s.server.Close)
	return s
}

func (s *directTestServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mtx.Lock()
	hold := s.hold
	s.mtx.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}

	s.mtx.Lock()
	defer s.mtx.Unlock()

	s.attempts++
	if s.status != http.StatusOK {
		http.Error(w, "refused", s.status)
		return
	}

	req, err := remote.DecodeWriteRequest(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.requests = append(s.requests, directTestRequest{
		tenant: r.Header.Get(user.OrgIDHeaderName),
		header: r.Header.Clone(),
		series: req.GetTimeseries(),
	})
}

func (s *directTestServer) setStatus(status int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.status = status
}

func (s *directTestServer) attemptCount() int {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.attempts
}

func (s *directTestServer) received() []directTestRequest {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return append([]directTestRequest(nil), s.requests...)
}

// receivedSeries returns all received series in the order the requests arrived.
func (s *directTestServer) receivedSeries() []prompb.TimeSeries {
	var series []prompb.TimeSeries
	for _, r := range s.received() {
		series = append(series, r.series...)
	}
	return series
}

func (s *directTestServer) remoteWriteConfig() config.RemoteWriteConfig {
	rwCfg := config.DefaultRemoteWriteConfig
	rwCfg.URL = &prometheus_common_config.URL{URL: urlMustParse(s.server.URL + "/receive")}
	return rwCfg
}

func newTestDirectStorage(t *testing.T, o Overrides, rwCfgs ...config.RemoteWriteConfig) *directStorage {
	return newTestDirectStorageWithConfig(t, o, func(*DirectConfig) {}, rwCfgs...)
}

func newTestDirectStorageWithConfig(t *testing.T, o Overrides, configure func(*DirectConfig), rwCfgs ...config.RemoteWriteConfig) *directStorage {
	var cfg Config
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Mode = ModeDirect
	// Kept short: tests that leave the endpoint down wait this long on cleanup.
	cfg.RemoteWriteFlushDeadline = 250 * time.Millisecond
	cfg.RemoteWrite = rwCfgs
	// Tests append with small fixed timestamps, which must not count as too old.
	cfg.Direct.MaxAge = 100 * 365 * 24 * time.Hour
	cfg.Direct.MinBackoff = 5 * time.Millisecond
	cfg.Direct.MaxBackoff = 20 * time.Millisecond
	configure(&cfg.Direct)
	require.NoError(t, cfg.Validate())

	s, err := New(&cfg, o, "test-tenant", prometheus.NewRegistry(), nil)
	require.NoError(t, err)

	ds, ok := s.(*directStorage)
	require.True(t, ok)
	t.Cleanup(func() { _ = ds.Close() })
	return ds
}

// requireMetric waits for a metric to reach the expected value. Metrics are updated
// by the sender after the server has answered, so they lag what the server saw.
func requireMetric(t *testing.T, expected float64, c prometheus.Collector) {
	t.Helper()
	require.Eventually(t, func() bool { return testutil.ToFloat64(c) == expected }, 5*time.Second, 5*time.Millisecond,
		"expected %v, got %v", expected, testutil.ToFloat64(c))
}

func metricLabels(name string, kv ...string) labels.Labels {
	return labels.FromStrings(append([]string{model.MetricNameLabel, name}, kv...)...)
}

func seriesName(ts prompb.TimeSeries) string {
	for _, l := range ts.Labels {
		if l.Name == model.MetricNameLabel {
			return l.Value
		}
	}
	return ""
}

func appendSample(t *testing.T, s Storage, name string, timeMs int64, v float64) {
	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels(name), timeMs, v)
	require.NoError(t, err)
	require.NoError(t, app.Commit())
}

func TestDirectStorage_sendsSamplesAndExemplars(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorage(t, &mockOverrides{headers: map[string]string{"x-custom": "value"}}, server.remoteWriteConfig())

	now := time.Now().UnixMilli()

	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels("counter"), now, 1)
	require.NoError(t, err)
	ref, err := app.Append(0, metricLabels("bucket", "le", "1"), now, 2)
	require.NoError(t, err)
	_, err = app.AppendExemplar(ref, metricLabels("bucket", "le", "1"), exemplar.Exemplar{
		Labels: labels.FromStrings("traceID", "123"),
		Value:  0.5,
		Ts:     now,
	})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.received()) == 1 }, 5*time.Second, 10*time.Millisecond)

	req := server.received()[0]
	assert.Equal(t, "test-tenant", req.tenant)
	assert.Equal(t, "value", req.header.Get("x-custom"))

	require.Len(t, req.series, 2)
	assert.Equal(t, "counter", seriesName(req.series[0]))
	assert.Equal(t, []prompb.Sample{{Timestamp: now, Value: 1}}, req.series[0].Samples)
	assert.Empty(t, req.series[0].Exemplars)

	// The exemplar is attached to the series it was appended for.
	assert.Equal(t, "bucket", seriesName(req.series[1]))
	assert.Equal(t, []prompb.Sample{{Timestamp: now, Value: 2}}, req.series[1].Samples)
	require.Len(t, req.series[1].Exemplars, 1)
	assert.Equal(t, 0.5, req.series[1].Exemplars[0].Value)
	assert.Equal(t, []prompb.Label{{Name: "traceID", Value: "123"}}, req.series[1].Exemplars[0].Labels)

	m := s.endpoints[0].metrics
	requireMetric(t, 2.0, m.sent[0])
	requireMetric(t, 1.0, m.sent[1])
	requireMetric(t, 0.0, m.pending[0])
	requireMetric(t, float64(now)/1000, m.highestSentTimestamp)
}

func TestDirectStorage_exemplarWithoutPrecedingAppend(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorage(t, &mockOverrides{}, server.remoteWriteConfig())

	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels("a"), 1000, 1)
	require.NoError(t, err)
	// Reference 0 does not belong to the previous append, so the exemplar is sent
	// as its own series.
	_, err = app.AppendExemplar(0, metricLabels("b"), exemplar.Exemplar{Value: 1, Ts: 1000})
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.receivedSeries()) == 2 }, 5*time.Second, 10*time.Millisecond)

	series := server.receivedSeries()
	assert.Empty(t, series[0].Exemplars)
	assert.Equal(t, "b", seriesName(series[1]))
	assert.Empty(t, series[1].Samples)
	assert.Len(t, series[1].Exemplars, 1)
}

func TestDirectStorage_splitsRequests(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorageWithConfig(t, &mockOverrides{}, func(cfg *DirectConfig) {
		cfg.MaxSamplesPerRequest = 2
	}, server.remoteWriteConfig())

	app := s.Appender(context.Background())
	for i := range 5 {
		l := metricLabels(fmt.Sprintf("metric_%d", i))
		ref, err := app.Append(0, l, 1000, float64(i))
		require.NoError(t, err)
		// The second series fills the first request. Its exemplar must still travel
		// with it instead of starting the next request.
		if i == 1 {
			_, err = app.AppendExemplar(ref, l, exemplar.Exemplar{Value: 1, Ts: 1000})
			require.NoError(t, err)
		}
	}
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.received()) == 3 }, 5*time.Second, 10*time.Millisecond)

	seen := map[string]int{}
	for _, req := range server.received() {
		assert.LessOrEqual(t, len(req.series), 2)
		for _, ts := range req.series {
			seen[seriesName(ts)]++
			if seriesName(ts) == "metric_1" {
				assert.Len(t, ts.Samples, 1)
				assert.Len(t, ts.Exemplars, 1)
			}
		}
	}
	assert.Len(t, seen, 5)
}

func TestDirectStorage_retriesRecoverableErrors(t *testing.T) {
	server := newDirectTestServer(t)
	server.setStatus(http.StatusServiceUnavailable)
	s := newTestDirectStorage(t, &mockOverrides{}, server.remoteWriteConfig())

	// Collections committed while the endpoint is down are kept and sent in order
	// once it recovers.
	appendSample(t, s, "first", 1000, 1)
	appendSample(t, s, "second", 2000, 2)

	require.Eventually(t, func() bool { return server.attemptCount() >= 3 }, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, server.received())

	m := s.endpoints[0].metrics
	assert.Greater(t, testutil.ToFloat64(m.retried[0]), 0.0)
	requireMetric(t, 2.0, m.pending[0])

	server.setStatus(http.StatusOK)

	require.Eventually(t, func() bool { return len(server.receivedSeries()) == 2 }, 5*time.Second, 10*time.Millisecond)

	series := server.receivedSeries()
	assert.Equal(t, "first", seriesName(series[0]))
	assert.Equal(t, "second", seriesName(series[1]))
	requireMetric(t, 0.0, m.pending[0])
	requireMetric(t, 0.0, m.failed[0])
}

func TestDirectStorage_dropsNonRecoverableErrors(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		retryOn429    bool
		expectRetries bool
	}{
		{name: "bad request", status: http.StatusBadRequest},
		{name: "rate limited", status: http.StatusTooManyRequests},
		{name: "rate limited with retry_on_rate_limit", status: http.StatusTooManyRequests, retryOn429: true, expectRetries: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newDirectTestServer(t)
			server.setStatus(tt.status)
			s := newTestDirectStorageWithConfig(t, &mockOverrides{}, func(cfg *DirectConfig) {
				cfg.RetryOnRateLimit = tt.retryOn429
			}, server.remoteWriteConfig())
			m := s.endpoints[0].metrics

			appendSample(t, s, "first", 1000, 1)

			if tt.expectRetries {
				require.Eventually(t, func() bool { return server.attemptCount() >= 3 }, 5*time.Second, 5*time.Millisecond)
				requireMetric(t, 0.0, m.failed[0])
				return
			}

			require.Eventually(t, func() bool { return testutil.ToFloat64(m.failed[0]) == 1 }, 5*time.Second, 5*time.Millisecond)
			assert.Equal(t, 1, server.attemptCount())
			requireMetric(t, 0.0, m.pending[0])

			// The failed request does not block later collections.
			server.setStatus(http.StatusOK)
			appendSample(t, s, "second", 2000, 2)

			require.Eventually(t, func() bool { return len(server.receivedSeries()) == 1 }, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, "second", seriesName(server.receivedSeries()[0]))
		})
	}
}

func TestDirectStorage_dropsQueuedCollectionsOlderThanMaxAge(t *testing.T) {
	server := newDirectTestServer(t)
	server.setStatus(http.StatusServiceUnavailable)
	s := newTestDirectStorageWithConfig(t, &mockOverrides{}, func(cfg *DirectConfig) {
		cfg.MaxAge = time.Minute
	}, server.remoteWriteConfig())
	m := s.endpoints[0].metrics

	now := time.Now()

	// The first collection is taken off the queue and retried.
	appendSample(t, s, "in_flight", now.UnixMilli(), 1)
	require.Eventually(t, func() bool { return server.attemptCount() >= 1 }, 5*time.Second, 5*time.Millisecond)

	// Not too old yet, so it waits behind the collection that is being retried.
	appendSample(t, s, "queued_old", now.Add(-50*time.Second).UnixMilli(), 1)
	requireMetric(t, 2.0, m.pending[0])

	q := s.endpoints[0].queue
	q.mtx.Lock()
	q.now = func() time.Time { return now.Add(20 * time.Second) }
	q.mtx.Unlock()

	// The next collection finds that the queued one aged out and drops it. The
	// queue holds no more than max_age worth of collections.
	appendSample(t, s, "queued_new", now.Add(20*time.Second).UnixMilli(), 1)
	requireMetric(t, 1.0, m.dropped[0].WithLabelValues(dropReasonTooOld))
	requireMetric(t, 2.0, m.pending[0])

	server.setStatus(http.StatusOK)
	require.Eventually(t, func() bool { return len(server.receivedSeries()) == 2 }, 5*time.Second, 10*time.Millisecond)

	var names []string
	for _, ts := range server.receivedSeries() {
		names = append(names, seriesName(ts))
	}
	assert.Equal(t, []string{"in_flight", "queued_new"}, names)
}

func TestDirectStorage_maxAge(t *testing.T) {
	server := newDirectTestServer(t)
	server.setStatus(http.StatusServiceUnavailable)
	s := newTestDirectStorageWithConfig(t, &mockOverrides{}, func(cfg *DirectConfig) {
		cfg.MaxAge = time.Minute
	}, server.remoteWriteConfig())
	m := s.endpoints[0].metrics

	now := time.Now()

	// Too old when it is queued, never sent.
	appendSample(t, s, "old", now.Add(-2*time.Minute).UnixMilli(), 1)
	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.dropped[0].WithLabelValues(dropReasonTooOld)) == 1
	}, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, 0, server.attemptCount())

	// Fresh data is retried while the endpoint is down, and given up on once it
	// ages out so that it stops holding up newer collections.
	appendSample(t, s, "aging", now.UnixMilli(), 1)
	require.Eventually(t, func() bool { return server.attemptCount() >= 2 }, 5*time.Second, 5*time.Millisecond)

	q := s.endpoints[0].queue
	q.mtx.Lock()
	q.now = func() time.Time { return now.Add(2 * time.Minute) }
	q.mtx.Unlock()

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(m.dropped[0].WithLabelValues(dropReasonTooOld)) == 2
	}, 5*time.Second, 5*time.Millisecond)
	requireMetric(t, 0.0, m.pending[0])
	assert.Empty(t, server.received())
}

func TestDirectStorage_writeRelabelConfigs(t *testing.T) {
	server := newDirectTestServer(t)
	rwCfg := server.remoteWriteConfig()
	require.NoError(t, yaml.Unmarshal([]byte(`
- source_labels: [__name__]
  regex: dropped_.*
  action: drop
- regex: internal
  action: labeldrop
`), &rwCfg.WriteRelabelConfigs))
	s := newTestDirectStorage(t, &mockOverrides{}, rwCfg)

	app := s.Appender(context.Background())
	ref, err := app.Append(0, metricLabels("dropped_metric"), 1000, 1)
	require.NoError(t, err)
	// Exemplars of a dropped series are dropped with it.
	_, err = app.AppendExemplar(ref, metricLabels("dropped_metric"), exemplar.Exemplar{Value: 1, Ts: 1000})
	require.NoError(t, err)
	_, err = app.Append(0, metricLabels("kept_metric", "internal", "x", "service", "foo"), 1000, 2)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.received()) == 1 }, 5*time.Second, 10*time.Millisecond)

	series := server.receivedSeries()
	require.Len(t, series, 1)
	assert.Equal(t, []prompb.Label{
		{Name: model.MetricNameLabel, Value: "kept_metric"},
		{Name: "service", Value: "foo"},
	}, series[0].Labels)
}

func TestDirectStorage_nativeHistograms(t *testing.T) {
	h := &histogram.Histogram{
		Schema:          0,
		Count:           3,
		Sum:             4.5,
		ZeroThreshold:   0.001,
		PositiveSpans:   []histogram.Span{{Offset: 0, Length: 1}},
		PositiveBuckets: []int64{3},
	}

	tests := []struct {
		name     string
		method   histograms.HistogramMethod
		expected int
	}{
		{name: "classic only", method: histograms.HistogramMethodClassic, expected: 0},
		{name: "native", method: histograms.HistogramMethodNative, expected: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newDirectTestServer(t)
			s := newTestDirectStorage(t, &mockOverrides{nativeHistograms: tt.method}, server.remoteWriteConfig())

			app := s.Appender(context.Background())
			ref, err := app.AppendHistogram(0, metricLabels("native"), 1000, h, nil)
			require.NoError(t, err)
			_, err = app.AppendExemplar(ref, metricLabels("native"), exemplar.Exemplar{Value: 1, Ts: 1000})
			require.NoError(t, err)
			_, err = app.Append(0, metricLabels("float"), 1000, 1)
			require.NoError(t, err)
			require.NoError(t, app.Commit())

			require.Eventually(t, func() bool { return len(server.received()) == 1 }, 5*time.Second, 10*time.Millisecond)

			series := server.receivedSeries()
			require.Len(t, series, tt.expected+1)
			assert.Equal(t, "float", seriesName(series[len(series)-1]))

			if tt.expected == 1 {
				require.Len(t, series[0].Histograms, 1)
				assert.Equal(t, 4.5, series[0].Histograms[0].Sum)
				assert.Equal(t, int64(1000), series[0].Histograms[0].Timestamp)
				assert.Len(t, series[0].Exemplars, 1)
			}
		})
	}
}

func TestDirectStorage_multipleEndpoints(t *testing.T) {
	healthy := newDirectTestServer(t)
	down := newDirectTestServer(t)
	down.setStatus(http.StatusServiceUnavailable)
	s := newTestDirectStorage(t, &mockOverrides{}, healthy.remoteWriteConfig(), down.remoteWriteConfig())

	appendSample(t, s, "metric", 1000, 1)

	// An unavailable endpoint does not hold up the others.
	require.Eventually(t, func() bool { return len(healthy.receivedSeries()) == 1 }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return down.attemptCount() >= 2 }, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, down.received())
}

func TestDirectStorage_rollbackDiscardsData(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorage(t, &mockOverrides{}, server.remoteWriteConfig())

	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels("rolled_back"), 1000, 1)
	require.NoError(t, err)
	require.NoError(t, app.Rollback())
	require.NoError(t, app.Commit())

	appendSample(t, s, "committed", 2000, 1)

	require.Eventually(t, func() bool { return len(server.receivedSeries()) == 1 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, "committed", seriesName(server.receivedSeries()[0]))
}

func TestDirectStorage_closeFlushesQueue(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorage(t, &mockOverrides{}, server.remoteWriteConfig())
	s.cfg.RemoteWriteFlushDeadline = 10 * time.Second

	hold := make(chan struct{})
	server.mtx.Lock()
	server.hold = hold
	server.mtx.Unlock()

	appendSample(t, s, "first", 1000, 1)
	appendSample(t, s, "second", 2000, 1)

	go func() {
		time.Sleep(50 * time.Millisecond)
		close(hold)
	}()

	require.NoError(t, s.Close())
	assert.Len(t, server.receivedSeries(), 2)

	// Commits after close are refused.
	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels("late"), 3000, 1)
	require.NoError(t, err)
	assert.ErrorIs(t, app.Commit(), errDirectStorageClosed)

	// Closing twice is fine.
	assert.NoError(t, s.Close())
}

func TestDirectStorage_closeAbandonsAfterFlushDeadline(t *testing.T) {
	server := newDirectTestServer(t)
	server.setStatus(http.StatusServiceUnavailable)
	s := newTestDirectStorage(t, &mockOverrides{}, server.remoteWriteConfig())
	s.cfg.RemoteWriteFlushDeadline = 50 * time.Millisecond
	m := s.endpoints[0].metrics

	appendSample(t, s, "first", 1000, 1)
	appendSample(t, s, "second", 2000, 1)

	start := time.Now()
	require.NoError(t, s.Close())
	assert.Less(t, time.Since(start), 3*time.Second)

	requireMetric(t, 2.0, m.dropped[0].WithLabelValues(dropReasonShutdown))
	requireMetric(t, 0.0, m.pending[0])
}

func TestDirectStorage_updatesHeadersFromOverrides(t *testing.T) {
	server := newDirectTestServer(t)
	o := &mockOverrides{headers: map[string]string{"x-custom": "before"}}
	s := newTestDirectStorage(t, o, server.remoteWriteConfig())

	appendSample(t, s, "first", 1000, 1)
	require.Eventually(t, func() bool { return len(server.received()) == 1 }, 5*time.Second, 10*time.Millisecond)

	o.headers = map[string]string{"x-custom": "after"}
	o.nativeHistograms = histograms.HistogramMethodNative
	s.updateFromOverrides()
	assert.True(t, s.sendNativeHistograms.Load())

	appendSample(t, s, "second", 2000, 1)
	require.Eventually(t, func() bool { return len(server.received()) == 2 }, 5*time.Second, 10*time.Millisecond)

	requests := server.received()
	assert.Equal(t, "before", requests[0].header.Get("x-custom"))
	assert.Equal(t, "after", requests[1].header.Get("x-custom"))
}

func TestDirectStorage_metricsRegistration(t *testing.T) {
	server := newDirectTestServer(t)

	var cfg Config
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Mode = ModeDirect
	cfg.RemoteWrite = []config.RemoteWriteConfig{server.remoteWriteConfig()}

	reg := prometheus.NewRegistry()

	// A tenant's storage can be recreated on the same registry after it is closed.
	for range 2 {
		s, err := New(&cfg, &mockOverrides{}, "test-tenant", reg, nil)
		require.NoError(t, err)

		count, err := testutil.GatherAndCount(reg, "prometheus_remote_storage_samples_total")
		require.NoError(t, err)
		assert.Equal(t, 1, count)

		require.NoError(t, s.Close())
	}

	count, err := testutil.GatherAndCount(reg)
	require.NoError(t, err)
	assert.Equal(t, 0, count)
}

// BenchmarkAppender compares the cost of appending and committing a collection in
// both storage modes. This is the time the registry spends holding its locks.
func BenchmarkAppender(b *testing.B) {
	const series = 10_000

	lbls := make([]labels.Labels, series)
	for i := range lbls {
		lbls[i] = metricLabels("traces_spanmetrics_calls_total",
			"service", fmt.Sprintf("service-%d", i%100),
			"span_name", fmt.Sprintf("HTTP GET /api/v1/resource/%d", i),
			"span_kind", "SPAN_KIND_SERVER",
			"status_code", "STATUS_CODE_UNSET",
			"__metrics_gen_instance", "metrics-generator-0",
		)
	}

	// Accept and discard everything.
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()

	rwCfg := config.DefaultRemoteWriteConfig
	rwCfg.URL = &prometheus_common_config.URL{URL: urlMustParse(server.URL)}

	for _, mode := range []string{ModeWAL, ModeDirect} {
		b.Run(mode, func(b *testing.B) {
			var cfg Config
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.Mode = mode
			cfg.Path = b.TempDir()
			cfg.RemoteWrite = []config.RemoteWriteConfig{rwCfg}
			require.NoError(b, cfg.Validate())

			s, err := New(&cfg, &mockOverrides{}, "test-tenant", prometheus.NewRegistry(), nil)
			require.NoError(b, err)
			defer s.Close()

			// Recent, so that direct mode does not drop the data as too old.
			startMs := time.Now().UnixMilli()

			b.ReportAllocs()
			b.ResetTimer()
			for i := range b.N {
				app := s.Appender(context.Background())
				// Timestamps have to increase, the WAL rejects anything else.
				timeMs := startMs + int64(i)*1000
				for _, l := range lbls {
					if _, err := app.Append(0, l, timeMs, float64(i)); err != nil {
						b.Fatal(err)
					}
				}
				if err := app.Commit(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*series), "ns/sample")
		})
	}
}

// A new series is started with a zero sample followed by its value. Requests of a
// collection are sent concurrently, so both samples have to stay in one request to
// arrive in order.
func TestDirectStorage_keepsSamplesOfSeriesTogether(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorageWithConfig(t, &mockOverrides{}, func(cfg *DirectConfig) {
		cfg.MaxSamplesPerRequest = 1
	}, server.remoteWriteConfig())

	app := s.Appender(context.Background())
	for _, name := range []string{"a", "b"} {
		ref1, err := app.Append(0, metricLabels(name), 1000, 0)
		require.NoError(t, err)
		ref2, err := app.Append(0, metricLabels(name), 2000, 5)
		require.NoError(t, err)
		assert.Equal(t, ref1, ref2)
	}
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.received()) == 2 }, 5*time.Second, 10*time.Millisecond)

	for _, req := range server.received() {
		require.Len(t, req.series, 1)
		assert.Equal(t, []prompb.Sample{{Timestamp: 1000, Value: 0}, {Timestamp: 2000, Value: 5}}, req.series[0].Samples)
	}
}

// When a series comes back after being removed as stale, the registry relies on the
// storage rejecting its initial zero sample if that is older than the marker.
func TestDirectStorage_rejectsSamplesBehindStaleMarker(t *testing.T) {
	server := newDirectTestServer(t)
	s := newTestDirectStorage(t, &mockOverrides{nativeHistograms: histograms.HistogramMethodNative}, server.remoteWriteConfig())

	now := time.Now().UnixMilli()
	staleNaN := math.Float64frombits(value.StaleNaN)

	app := s.Appender(context.Background())
	_, err := app.Append(0, metricLabels("stale"), now, staleNaN)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	app = s.Appender(context.Background())
	_, err = app.Append(0, metricLabels("stale"), now-1000, 0)
	require.ErrorIs(t, err, storage.ErrOutOfOrderSample)
	_, err = app.AppendHistogram(0, metricLabels("stale"), now-1000, &histogram.Histogram{}, nil)
	require.ErrorIs(t, err, storage.ErrOutOfOrderSample)

	// Other series and newer samples are not affected.
	_, err = app.Append(0, metricLabels("other"), now-1000, 0)
	require.NoError(t, err)
	_, err = app.Append(0, metricLabels("stale"), now+1000, 1)
	require.NoError(t, err)
	require.NoError(t, app.Commit())

	require.Eventually(t, func() bool { return len(server.receivedSeries()) == 3 }, 5*time.Second, 10*time.Millisecond)

	// Markers are forgotten once nothing can land behind them anymore.
	s.pruneStaleMarkers(time.Now().Add(2 * staleMarkerRetention))
	assert.False(t, s.isBehindStaleMarker(metricLabels("stale"), now-1000))
}
