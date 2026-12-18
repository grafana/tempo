package registry

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/exemplar"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/storage"
	"github.com/stretchr/testify/require"
)

func observeAt(h *nativeHistogram, lbls labels.Labels, value float64, traceID string, multiplier float64, timeMs int64) {
	h.ObserveBorrowedWithEncodedTraceID(&BorrowedLabels{Labels: lbls, Hash: lbls.Hash()}, value, traceID, multiplier, timeMs)
}

func traceIDsOf(exemplars []exemplarSample) []string {
	ids := make([]string, len(exemplars))
	for i, e := range exemplars {
		ids[i] = e.e.Labels.Get("trace_id")
	}
	return ids
}

func TestNativeHistogram_nativeExemplarsAreSentWithEveryCollection(t *testing.T) {
	overrides := &mockOverrides{nativeHistogramBucketFactor: 1.1}
	h := newNativeHistogram("latency", nil, noopLimiter, "trace_id", HistogramModeNative, nil, testTenant, overrides, 15*time.Minute)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})
	seriesLabels := labels.FromStrings("__name__", "latency", "service", "a")

	const start = int64(1_700_000_000_000)
	observeAt(h, lbls, 1.5, "trace-1", 1, start)
	observeAt(h, lbls, 0.5, "trace-2", 1, start+1)
	observeAt(h, lbls, 2.5, "", 1, start+2)

	for i, collectionMs := range []int64{start + 15_000, start + 30_000} {
		appender := &capturingAppender{}
		require.NoError(t, h.collectMetrics(appender, collectionMs))

		require.Empty(t, appender.samples)
		// The first collection is preceded by a zero histogram.
		require.Len(t, appender.histograms, 2-i)
		last := appender.histograms[len(appender.histograms)-1]
		require.Equal(t, seriesLabels, last.l)
		require.Equal(t, collectionMs, last.t)
		require.Equal(t, uint64(3), last.h.Count)

		// Ordered by value, stamped with the collection time.
		require.Equal(t, []string{"trace-2", "trace-1"}, traceIDsOf(appender.exemplars))
		for j, value := range []float64{0.5, 1.5} {
			require.Equal(t, seriesLabels, appender.exemplars[j].l)
			require.Equal(t, value, appender.exemplars[j].e.Value)
			require.Equal(t, collectionMs, appender.exemplars[j].e.Ts)
		}
	}
}

func TestNativeHistogram_bothModeExemplarsAreSentOnceOnClassicBuckets(t *testing.T) {
	overrides := &mockOverrides{nativeHistogramBucketFactor: 1.1}
	h := newNativeHistogram("latency", []float64{1, 2}, noopLimiter, "trace_id", HistogramModeBoth, nil, testTenant, overrides, 15*time.Minute)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})

	const start = int64(1_700_000_000_000)
	observeAt(h, lbls, 0.5, "trace-1", 1, start)
	observeAt(h, lbls, 0.7, "trace-2", 1, start+1)
	observeAt(h, lbls, 5, "trace-3", 1, start+2)

	appender := &capturingAppender{}
	require.NoError(t, h.collectMetrics(appender, start+15_000))

	// The last exemplar of each classic bucket, and none on the native series.
	require.Equal(t, []string{"trace-2", "trace-3"}, traceIDsOf(appender.exemplars))
	require.Equal(t, labels.FromStrings("__name__", "latency_bucket", "service", "a", "le", "1"), appender.exemplars[0].l)
	require.Equal(t, 0.7, appender.exemplars[0].e.Value)
	require.Equal(t, labels.FromStrings("__name__", "latency_bucket", "service", "a", "le", "+Inf"), appender.exemplars[1].l)
	require.Equal(t, 5.0, appender.exemplars[1].e.Value)

	// Classic series come first, each with a zero sample, then the native series.
	var names []string
	for _, s := range appender.samples {
		if s.t == start+15_000 {
			names = append(names, s.l.Get("__name__")+"{"+s.l.Get("le")+"}="+formatFloat(s.v))
		}
	}
	require.Equal(t, []string{"latency_sum{}=6.2", "latency_count{}=3", "latency_bucket{1}=2", "latency_bucket{2}=2", "latency_bucket{+Inf}=3"}, names)
	require.Len(t, appender.samples, 10)
	require.Len(t, appender.histograms, 2)
	require.Equal(t, uint64(3), appender.histograms[1].h.Count)
	require.NotEmpty(t, appender.histograms[1].h.PositiveSpans)
	require.Equal(t, int(h.activeSeriesPerHistogramSerie()), 5+1)

	// Sent exemplars are not sent again.
	appender = &capturingAppender{}
	require.NoError(t, h.collectMetrics(appender, start+30_000))
	require.Empty(t, appender.exemplars)
	require.Len(t, appender.samples, 5)
	require.Len(t, appender.histograms, 1)

	// A new exemplar for a bucket is sent with the next collection.
	observeAt(h, lbls, 1.5, "trace-4", 1, start+31_000)
	appender = &capturingAppender{}
	require.NoError(t, h.collectMetrics(appender, start+45_000))
	require.Equal(t, []string{"trace-4"}, traceIDsOf(appender.exemplars))
	require.Equal(t, "2", appender.exemplars[0].l.Get("le"))
}

func TestNativeHistogram_configuredInfBucketIsSentOnce(t *testing.T) {
	h := newNativeHistogram("latency", []float64{1, math.Inf(1)}, noopLimiter, "trace_id", HistogramModeBoth, nil, testTenant, &mockOverrides{nativeHistogramBucketFactor: 1.1}, 15*time.Minute)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})

	const start = int64(1_700_000_000_000)
	observeAt(h, lbls, 0.5, "", 1, start)
	observeAt(h, lbls, 3, "", 1, start+1)

	appender := &capturingAppender{}
	require.NoError(t, h.collectMetrics(appender, start+15_000))
	require.NoError(t, h.collectMetrics(appender, start+30_000))

	var les []string
	for _, s := range appender.samples {
		if s.t == start+30_000 && s.l.Get("__name__") == "latency_bucket" {
			les = append(les, s.l.Get("le")+"="+formatFloat(s.v))
		}
	}
	require.Equal(t, []string{"1=1", "+Inf=2"}, les)
	// sum, count, two buckets and the native histogram.
	require.Equal(t, uint32(5), h.activeSeriesPerHistogramSerie())

	// The same series are marked stale, the native one with a stale sample too.
	appender = &capturingAppender{}
	require.NoError(t, h.removeStaleSeries(appender, start+60_000, start+50_000))
	require.Len(t, appender.samples, 5)
	require.Empty(t, appender.histograms)
}

func TestNativeHistogram_scheduledResetAtCollection(t *testing.T) {
	const minReset = 10 * time.Minute
	overrides := &mockOverrides{
		nativeHistogramBucketFactor:     2,
		nativeHistogramMaxBucketNumber:  4,
		nativeHistogramMinResetDuration: minReset,
	}
	h := newNativeHistogram("latency", []float64{1, 100}, noopLimiter, "trace_id", HistogramModeBoth, nil, testTenant, overrides, time.Hour)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})

	const start = int64(1_700_000_000_000)
	// A fifth bucket is one too many, and it is too early for a reset: the
	// resolution is halved until a reset is allowed.
	for i, v := range []float64{1, 2, 4, 8, 16} {
		observeAt(h, lbls, v, "", 1, start+int64(i))
	}

	collect := func(timeMs int64) (count float64, native *histogramSample) {
		appender := &capturingAppender{}
		require.NoError(t, h.collectMetrics(appender, timeMs))
		for _, s := range appender.samples {
			if s.t == timeMs && s.l.Get("__name__") == "latency_count" {
				count = s.v
			}
		}
		return count, &appender.histograms[len(appender.histograms)-1]
	}

	count, native := collect(start + minReset.Milliseconds() - 1)
	require.Equal(t, 5.0, count)
	require.Equal(t, int32(-1), native.h.Schema)
	require.Equal(t, uint64(5), native.h.Count)

	// The reset is due. Nothing has been observed since, so it has to happen as
	// part of the collection.
	count, native = collect(start + minReset.Milliseconds())
	require.Equal(t, 0.0, count)
	require.Equal(t, int32(0), native.h.Schema)
	require.Equal(t, uint64(0), native.h.Count)
	require.Empty(t, native.h.PositiveSpans)
	require.NoError(t, native.h.Validate())
}

func TestNativeHistogram_overridesChangeRecreatesSeries(t *testing.T) {
	for name, change := range map[string]func(o *mockOverrides){
		"bucket factor":      func(o *mockOverrides) { o.nativeHistogramBucketFactor = 2 },
		"max bucket number":  func(o *mockOverrides) { o.nativeHistogramMaxBucketNumber = 50 },
		"min reset duration": func(o *mockOverrides) { o.nativeHistogramMinResetDuration = time.Hour },
	} {
		t.Run(name, func(t *testing.T) {
			overrides := &mockOverrides{
				nativeHistogramBucketFactor:     1.1,
				nativeHistogramMaxBucketNumber:  100,
				nativeHistogramMinResetDuration: 15 * time.Minute,
			}
			h := newNativeHistogram("latency", nil, noopLimiter, "trace_id", HistogramModeNative, nil, testTenant, overrides, 15*time.Minute)
			lbls := buildTestLabels([]string{"service"}, []string{"a"})
			hash := lbls.Hash()

			const start = int64(1_700_000_000_000)
			observeAt(h, lbls, 1, "", 1, start)
			observeAt(h, lbls, 2, "", 1, start+1)
			before := h.series[hash]
			require.Equal(t, int32(3), before.hist.schema)

			// Unchanged overrides keep the series and its options.
			require.NoError(t, h.removeStaleSeries(&capturingAppender{}, start+10, start-1))
			require.Same(t, before, h.series[hash])

			change(overrides)
			require.NoError(t, h.removeStaleSeries(&capturingAppender{}, start+20, start-1))
			require.Empty(t, h.series)

			// The next observation starts over with the new options.
			observeAt(h, lbls, 4, "", 1, start+30)
			after := h.series[hash]
			require.NotSame(t, before.opts, after.opts)
			require.Equal(t, uint64(1), after.hist.count)
			wantHash, bucketFactor, maxBuckets, minReset := h.hashOverrides()
			require.Equal(t, wantHash, after.opts.hash)
			require.Equal(t, pickSparseSchema(bucketFactor), after.opts.schema)
			require.Equal(t, after.opts.schema, after.hist.schema)
			require.Equal(t, maxBuckets, after.opts.maxBuckets)
			require.Equal(t, minReset.Milliseconds(), after.opts.minResetMs)

			// Series created under the same overrides share their options.
			other := buildTestLabels([]string{"service"}, []string{"b"})
			observeAt(h, other, 4, "", 1, start+31)
			require.Same(t, after.opts, h.series[other.Hash()].opts)
		})
	}
}

func TestNativeHistogram_multiplier(t *testing.T) {
	h := newNativeHistogram("latency", nil, noopLimiter, "trace_id", HistogramModeNative, nil, testTenant, &mockOverrides{nativeHistogramBucketFactor: 1.1}, 15*time.Minute)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})

	const start = int64(1_700_000_000_000)
	observeAt(h, lbls, 2, "trace-1", 3, start)
	// A fractional multiplier is rounded up.
	observeAt(h, lbls, 4, "", 1.5, start+1)

	appender := &capturingAppender{}
	require.NoError(t, h.collectMetrics(appender, start+15_000))
	native := appender.histograms[1].h
	require.Equal(t, uint64(5), native.Count)
	require.Equal(t, 14.0, native.Sum)
	// Every repetition keeps its exemplar.
	require.Equal(t, []string{"trace-1", "trace-1", "trace-1"}, traceIDsOf(appender.exemplars))
}

// failingExemplarAppender fails to append exemplars while failures is positive.
type failingExemplarAppender struct {
	capturingAppender
	failures int
}

func (a *failingExemplarAppender) AppendExemplar(ref storage.SeriesRef, l labels.Labels, e exemplar.Exemplar) (storage.SeriesRef, error) {
	if a.failures > 0 {
		a.failures--
		return 0, errors.New("append failed")
	}
	return a.capturingAppender.AppendExemplar(ref, l, e)
}

func TestNativeHistogram_classicExemplarIsKeptWhenItsAppendFails(t *testing.T) {
	h := newNativeHistogram("latency", []float64{1, 2}, noopLimiter, "trace_id", HistogramModeBoth, nil, testTenant, &mockOverrides{nativeHistogramBucketFactor: 1.1}, 15*time.Minute)
	lbls := buildTestLabels([]string{"service"}, []string{"a"})

	const start = int64(1_700_000_000_000)
	observeAt(h, lbls, 0.5, "trace-1", 1, start)

	appender := &failingExemplarAppender{failures: 1}
	require.Error(t, h.collectMetrics(appender, start+15_000))
	require.Empty(t, appender.exemplars)

	// The failed collection is not committed, so the exemplar is sent with the next one.
	appender = &failingExemplarAppender{}
	require.NoError(t, h.collectMetrics(appender, start+30_000))
	require.Equal(t, []string{"trace-1"}, traceIDsOf(appender.exemplars))

	appender = &failingExemplarAppender{}
	require.NoError(t, h.collectMetrics(appender, start+45_000))
	require.Empty(t, appender.exemplars)
}
