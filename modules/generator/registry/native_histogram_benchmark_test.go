package registry

import (
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"testing"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

// BenchmarkNativeHistogram measures what a registry full of span metrics latency
// series costs: the heap they hold, and the time and allocations of a collection.
// The collection writes to an appender that discards everything, so the cost of
// storing the samples is not part of it.
func BenchmarkNativeHistogram(b *testing.B) {
	const (
		series       = 20000
		observations = 20
	)

	lbls := make([]labels.Labels, series)
	for i := range lbls {
		lbls[i] = labels.FromStrings(
			"service", fmt.Sprintf("service-%d", i%100),
			"span_name", fmt.Sprintf("GET /api/v1/resource/%d", i),
			"span_kind", "SPAN_KIND_SERVER",
			"status_code", "STATUS_CODE_UNSET",
		)
	}
	r := rand.New(rand.NewSource(1))
	values := make([]float64, observations)
	for i := range values {
		values[i] = math.Exp(r.NormFloat64() - 2)
	}

	overrides := &mockOverrides{
		nativeHistogramBucketFactor:     1.1,
		nativeHistogramMaxBucketNumber:  100,
		nativeHistogramMinResetDuration: 15 * time.Minute,
	}
	buckets := []float64{0.002, 0.004, 0.008, 0.016, 0.032, 0.064, 0.128, 0.256, 0.512, 1.02, 2.05, 4.10}

	for _, mode := range []struct {
		name string
		mode HistogramMode
	}{
		{"native", HistogramModeNative},
		{"both", HistogramModeBoth},
	} {
		fill := func() *nativeHistogram {
			h := newNativeHistogram("traces_spanmetrics_latency", buckets, noopLimiter, "trace_id", mode.mode, nil, testTenant, overrides, 15*time.Minute)
			for _, l := range lbls {
				for _, v := range values {
					h.ObserveWithExemplar(l, v, "0123456789abcdef0123456789abcdef", 1)
				}
			}
			return h
		}

		// The time includes two garbage collections per iteration, to measure the
		// heap that the series hold once they are filled.
		b.Run(mode.name+"/fill", func(b *testing.B) {
			var before, after runtime.MemStats

			b.ReportAllocs()
			for b.Loop() {
				runtime.GC()
				runtime.ReadMemStats(&before)
				h := fill()
				runtime.GC()
				runtime.ReadMemStats(&after)
				runtime.KeepAlive(h)
			}
			b.ReportMetric((float64(after.HeapAlloc)-float64(before.HeapAlloc))/series, "heap-bytes/series")
		})

		b.Run(mode.name+"/collect", func(b *testing.B) {
			h := fill()
			appender := &noopAppender{}
			timeMs := time.Now().UnixMilli()

			b.ReportAllocs()
			for b.Loop() {
				timeMs += 15000
				require.NoError(b, h.collectMetrics(appender, timeMs))
			}
		})
	}
}
