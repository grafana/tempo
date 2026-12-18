package registry

import (
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	promhistogram "github.com/prometheus/prometheus/model/histogram"
	"github.com/stretchr/testify/require"
)

// requireSameAsClientGolang compares a sparseHistogram to the client_golang
// histogram that was given the same observations.
func requireSameAsClientGolang(t *testing.T, o *sparseHistogramOpts, h *sparseHistogram, reference prometheus.Histogram) {
	t.Helper()

	m := &dto.Metric{}
	require.NoError(t, reference.Write(m))
	want := m.GetHistogram()

	require.Equal(t, want.GetSampleCount(), h.count, "count")
	if math.IsNaN(want.GetSampleSum()) {
		require.True(t, math.IsNaN(h.sum), "sum")
	} else {
		require.InDelta(t, want.GetSampleSum(), h.sum, math.Abs(want.GetSampleSum())*1e-9, "sum")
	}

	if o.classic {
		var cumulative uint64
		for i, bound := range o.upperBounds {
			cumulative += h.buckets[i]
			require.Equal(t, bound, want.Bucket[i].GetUpperBound(), "upper bound of bucket %d", i)
			require.Equal(t, want.Bucket[i].GetCumulativeCount(), cumulative, "bucket %d", i)
		}
	}

	if !o.sparse {
		return
	}
	got := h.native(o)
	require.Equal(t, want.GetSchema(), got.Schema, "schema")
	require.Equal(t, want.GetZeroThreshold(), got.ZeroThreshold, "zero threshold")
	require.Equal(t, want.GetZeroCount(), got.ZeroCount, "zero count")
	require.Equal(t, dtoSpans(want.PositiveSpan), got.PositiveSpans, "positive spans")
	require.Equal(t, want.PositiveDelta, got.PositiveBuckets, "positive buckets")
	require.Equal(t, dtoSpans(want.NegativeSpan), got.NegativeSpans, "negative spans")
	require.Equal(t, want.NegativeDelta, got.NegativeBuckets, "negative buckets")
	require.NoError(t, got.Validate())
}

func dtoSpans(spans []*dto.BucketSpan) []promhistogram.Span {
	if len(spans) == 0 {
		return nil
	}
	out := make([]promhistogram.Span, len(spans))
	for i, span := range spans {
		out[i] = promhistogram.Span{Offset: span.GetOffset(), Length: span.GetLength()}
	}
	return out
}

func TestSparseHistogram_matchesClientGolang(t *testing.T) {
	classicBuckets := []float64{0.002, 0.004, 0.008, 0.016, 0.032, 0.064, 0.128, 0.256, 0.512, 1.02, 2.05, 4.10}

	distributions := map[string]func(r *rand.Rand) float64{
		"latencies":    func(r *rand.Rand) float64 { return math.Exp(r.NormFloat64()*2 - 3) },
		"narrow":       func(r *rand.Rand) float64 { return 0.1 + r.Float64()*0.01 },
		"wide":         func(r *rand.Rand) float64 { return math.Exp(r.NormFloat64() * 20) },
		"with zeros":   func(r *rand.Rand) float64 { return float64(r.Intn(4)) * r.Float64() },
		"signed":       func(r *rand.Rand) float64 { return r.NormFloat64() * 100 },
		"powers of 2":  func(r *rand.Rand) float64 { return math.Ldexp(1, r.Intn(40)-20) },
		"bucket edges": func(r *rand.Rand) float64 { return classicBuckets[r.Intn(len(classicBuckets))] },
		"special": func(r *rand.Rand) float64 {
			return []float64{0, math.Inf(1), math.Inf(-1), math.NaN(), math.MaxFloat64, -math.MaxFloat64, math.SmallestNonzeroFloat64, 1e-40, 1, 0.5, r.Float64()}[r.Intn(11)]
		},
	}

	for name, next := range distributions {
		for _, classic := range []bool{false, true} {
			for _, bucketFactor := range []float64{0, 1.002, 1.1, 1.5, 2, 4, 100, 70000} {
				for _, maxBuckets := range []uint32{0, 5, 20, 100} {
					// Without native buckets there is nothing to compare unless
					// the classic buckets are kept.
					if bucketFactor <= 1 && (!classic || maxBuckets != 0) {
						continue
					}
					// An hour means the histogram is never reset here, only lowered in
					// resolution. Resets are covered by their own tests.
					for _, minReset := range []time.Duration{0, time.Hour} {
						if maxBuckets == 0 && minReset != 0 {
							continue
						}
						t.Run(fmt.Sprintf("%s/classic=%t/factor=%g/max=%d/reset=%s", name, classic, bucketFactor, maxBuckets, minReset), func(t *testing.T) {
							var buckets []float64
							if classic {
								buckets = classicBuckets
							}
							reference := prometheus.NewHistogram(prometheus.HistogramOpts{
								Name:                            "test",
								Buckets:                         buckets,
								NativeHistogramBucketFactor:     bucketFactor,
								NativeHistogramMaxBucketNumber:  maxBuckets,
								NativeHistogramMinResetDuration: minReset,
							})
							o := newSparseHistogramOpts(0, classic, buckets, bucketFactor, maxBuckets, minReset)
							h := newSparseHistogram(o, 1000)

							r := rand.New(rand.NewSource(1))
							for i := range 3000 {
								v := next(r)
								reference.Observe(v)
								h.observe(o, v, "", 1000+int64(i))

								// Collection must not change what comes after it.
								if i%500 == 0 {
									requireSameAsClientGolang(t, o, &h, reference)
								}
							}
							requireSameAsClientGolang(t, o, &h, reference)
						})
					}
				}
			}
		}
	}
}

func TestSparseHistogram_defaultClassicBuckets(t *testing.T) {
	// Classic buckets without any configured, and without native buckets.
	reference := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "test"})
	o := newSparseHistogramOpts(0, true, nil, 0, 0, 0)
	require.Equal(t, prometheus.DefBuckets, o.upperBounds)

	h := newSparseHistogram(o, 0)
	for _, v := range []float64{0.001, 0.005, 0.3, 7, 11, 1000} {
		reference.Observe(v)
		h.observe(o, v, "", 0)
	}
	requireSameAsClientGolang(t, o, &h, reference)

	// With native buckets there are no classic buckets by default.
	o = newSparseHistogramOpts(0, true, nil, 1.1, 0, 0)
	require.Empty(t, o.upperBounds)

	// A configured +Inf bucket is implicit.
	o = newSparseHistogramOpts(0, true, []float64{1, 2, math.Inf(1)}, 0, 0, 0)
	require.Equal(t, []float64{1, 2}, o.upperBounds)
}

func TestSparseHistogram_matchesClientGolangWithResets(t *testing.T) {
	// client_golang reads the clock and resets from a timer. In a synctest bubble
	// both are fake, so the two histograms can be driven through the same times.
	for _, tc := range []struct {
		name     string
		minReset time.Duration
		maxPause time.Duration
	}{
		// Observations are far enough apart that going over the limit resets
		// right away.
		{name: "immediate", minReset: time.Second, maxPause: 5 * time.Second},
		// Going over the limit lowers the resolution and schedules a reset.
		{name: "scheduled", minReset: 10 * time.Minute, maxPause: 30 * time.Second},
		{name: "mixed", minReset: time.Minute, maxPause: 6 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reference := prometheus.NewHistogram(prometheus.HistogramOpts{
					Name:                            "test",
					Buckets:                         []float64{0.1, 1, 10},
					NativeHistogramBucketFactor:     1.1,
					NativeHistogramMaxBucketNumber:  10,
					NativeHistogramMinResetDuration: tc.minReset,
				})
				o := newSparseHistogramOpts(0, true, []float64{0.1, 1, 10}, 1.1, 10, tc.minReset)
				h := newSparseHistogram(o, time.Now().UnixMilli())

				r := rand.New(rand.NewSource(1))
				var resets, scheduled, lowered int
				for range 2000 {
					time.Sleep(time.Duration(r.Int63n(tc.maxPause.Milliseconds())) * time.Millisecond)
					// Let a reset timer that has fired finish.
					synctest.Wait()
					nowMs := time.Now().UnixMilli()

					// A collection applies a reset that is due.
					countBefore := h.count
					h.resetIfDue(o, nowMs)
					requireSameAsClientGolang(t, o, &h, reference)

					v := math.Exp(r.NormFloat64() * 2)
					reference.Observe(v)
					h.observe(o, v, "", nowMs)
					requireSameAsClientGolang(t, o, &h, reference)

					if h.count <= countBefore {
						resets++
					}
					if h.resetScheduled {
						scheduled++
					}
					if h.schema < o.schema {
						lowered++
					}
				}

				require.Greater(t, resets, 3)
				if tc.name != "immediate" {
					require.Greater(t, scheduled, 3)
					require.Greater(t, lowered, 3)
				}
			})
		})
	}
}

func TestSparseHistogram_reset(t *testing.T) {
	const minReset = 10 * time.Minute
	minResetMs := minReset.Milliseconds()

	o := newSparseHistogramOpts(0, true, []float64{1, 100}, 2, 4, minReset)
	h := newSparseHistogram(o, 0)
	require.Equal(t, int32(0), h.schema)

	// Four buckets fit.
	for i, v := range []float64{1, 2, 4, 8} {
		h.observe(o, v, "", int64(i))
	}
	require.Len(t, h.positive, 4)
	require.Equal(t, int32(0), h.schema)
	require.False(t, h.resetScheduled)

	// The fifth bucket comes too soon after the creation for a reset, so the
	// resolution is halved and a reset is scheduled.
	h.observe(o, 16, "", 10)
	require.Equal(t, int32(-1), h.schema)
	require.Equal(t, sparseBuckets{{key: 0, count: 1}, {key: 1, count: 2}, {key: 2, count: 2}}, h.positive)
	require.True(t, h.resetScheduled)
	require.Equal(t, minResetMs, h.resetAtMs)
	require.Equal(t, uint64(5), h.count)
	require.Equal(t, []uint64{1, 4}, h.buckets)

	// Nothing is reset before its time.
	h.resetIfDue(o, minResetMs-1)
	require.Equal(t, uint64(5), h.count)

	// The scheduled reset restores the resolution and clears every count.
	h.resetIfDue(o, minResetMs+5)
	require.False(t, h.resetScheduled)
	require.Equal(t, minResetMs, h.lastResetMs)
	require.Equal(t, int32(0), h.schema)
	require.Zero(t, h.count)
	require.Zero(t, h.sum)
	require.Zero(t, h.zeroCount)
	require.Empty(t, h.positive)
	require.Equal(t, []uint64{0, 0}, h.buckets)
	require.NoError(t, h.native(o).Validate())

	// A scheduled reset also happens on the next observation.
	for i, v := range []float64{1, 2, 4, 8, 16} {
		h.observe(o, v, "", minResetMs+10+int64(i))
	}
	require.True(t, h.resetScheduled)
	require.Equal(t, 2*minResetMs, h.resetAtMs)
	h.observe(o, 3, "", 2*minResetMs)
	require.False(t, h.resetScheduled)
	require.Equal(t, uint64(1), h.count)
	require.Equal(t, 3.0, h.sum)

	// Long after the last reset the histogram is reset right away, and keeps the
	// observation that did not fit.
	for i, v := range []float64{1, 8, 16} {
		h.observe(o, v, "", 2*minResetMs+1+int64(i))
	}
	require.Len(t, h.positive, 4)
	h.observe(o, 1000, "trace", 4*minResetMs)
	require.False(t, h.resetScheduled)
	require.Equal(t, 4*minResetMs, h.lastResetMs)
	require.Equal(t, int32(0), h.schema)
	require.Equal(t, uint64(1), h.count)
	require.Equal(t, 1000.0, h.sum)
	require.Equal(t, sparseBuckets{{key: 10, count: 1}}, h.positive)
	require.Equal(t, []uint64{0, 0}, h.buckets)
	require.Equal(t, "trace", h.bucketExemplars[2].traceID)
}

func TestSparseHistogram_minResetDurationEdges(t *testing.T) {
	require.Equal(t, int64(0), newSparseHistogramOpts(0, false, nil, 2, 4, 0).minResetMs)
	require.Equal(t, int64(1), newSparseHistogramOpts(0, false, nil, 2, 4, time.Microsecond).minResetMs)
	require.Equal(t, int64(-1), newSparseHistogramOpts(0, false, nil, 2, 4, -time.Microsecond).minResetMs)
	require.Equal(t, int64(-60000), newSparseHistogramOpts(0, false, nil, 2, 4, -time.Minute).minResetMs)

	// A negative duration has always passed, as it has for client_golang: going
	// over the limit resets the histogram even without time passing.
	synctest.Test(t, func(t *testing.T) {
		reference := prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                            "test",
			NativeHistogramBucketFactor:     2,
			NativeHistogramMaxBucketNumber:  4,
			NativeHistogramMinResetDuration: -time.Minute,
		})
		o := newSparseHistogramOpts(0, false, nil, 2, 4, -time.Minute)
		h := newSparseHistogram(o, time.Now().UnixMilli())

		for i := range 40 {
			v := math.Ldexp(1, i%7)
			reference.Observe(v)
			h.observe(o, v, "", time.Now().UnixMilli())
			requireSameAsClientGolang(t, o, &h, reference)
			require.False(t, h.resetScheduled)
			require.Equal(t, o.schema, h.schema)
		}
		require.Less(t, h.count, uint64(5))
	})
}

func TestSparseHistogram_resolutionLimit(t *testing.T) {
	// Without resets the resolution keeps dropping, down to the lowest one.
	o := newSparseHistogramOpts(0, false, nil, 2, 1, 0)
	h := newSparseHistogram(o, 0)
	for i := range 2000 {
		h.observe(o, math.Ldexp(1, i%600-300), "", int64(i))
	}
	require.Equal(t, int32(sparseSchemaMin), h.schema)
	require.False(t, h.resetScheduled)
	require.Equal(t, uint64(2000), h.count)
	require.NoError(t, h.native(o).Validate())
}

func TestSparseHistogram_exemplarsMatchClientGolang(t *testing.T) {
	// client_golang orders exemplars by the time it reads from the clock, which is
	// fake in a synctest bubble.
	synctest.Test(t, func(t *testing.T) {
		reference := prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:                        "test",
			NativeHistogramBucketFactor: 1.1,
		})
		o := newSparseHistogramOpts(0, false, nil, 1.1, 0, 0)
		require.Equal(t, 10, o.maxExemplars)
		h := newSparseHistogram(o, time.Now().UnixMilli())

		r := rand.New(rand.NewSource(1))
		for i := range 2000 {
			// Mostly close together, with the odd pause that lets exemplars expire.
			pause := time.Duration(1+r.Intn(1000)) * time.Millisecond
			if r.Intn(100) == 0 {
				pause = time.Duration(1+r.Intn(10)) * time.Minute
			}
			time.Sleep(pause)

			v := math.Exp(r.NormFloat64() * 2)
			traceID := fmt.Sprintf("trace-%d", i)
			reference.(prometheus.ExemplarObserver).ObserveWithExemplar(v, prometheus.Labels{"trace_id": traceID})
			h.observe(o, v, traceID, time.Now().UnixMilli())

			m := &dto.Metric{}
			require.NoError(t, reference.Write(m))
			want := m.GetHistogram().GetExemplars()

			require.Len(t, h.exemplars, len(want), "after %d observations", i+1)
			for j, ex := range want {
				require.Equal(t, ex.GetLabel()[0].GetValue(), h.exemplars[j].traceID, "exemplar %d after %d observations", j, i+1)
				require.Equal(t, ex.GetValue(), h.exemplars[j].value)
			}
		}
		require.Len(t, h.exemplars, 10)
	})
}

func TestSparseHistogram_exemplars(t *testing.T) {
	t.Run("native only", func(t *testing.T) {
		o := newSparseHistogramOpts(0, false, nil, 1.1, 0, 0)
		h := newSparseHistogram(o, 0)

		h.observe(o, 1, "", 0)
		require.Empty(t, h.exemplars)

		for i := range 10 {
			h.observe(o, float64(10-i), fmt.Sprintf("t%d", i), int64(i))
		}
		require.Len(t, h.exemplars, 10)
		require.Nil(t, h.bucketExemplars)
		for i := 1; i < len(h.exemplars); i++ {
			require.Less(t, h.exemplars[i-1].value, h.exemplars[i].value, "ordered by value")
		}

		// An expired exemplar is the first to go.
		h.observe(o, 1000, "late", 3+sparseExemplarTTL.Milliseconds())
		require.Len(t, h.exemplars, 10)
		require.Equal(t, sparseExemplar{traceID: "late", value: 1000, timeMs: 3 + sparseExemplarTTL.Milliseconds()}, h.exemplars[9])
		for _, ex := range h.exemplars {
			require.NotEqual(t, "t0", ex.traceID, "the oldest exemplar was replaced")
		}

		// NaN is not part of the native histogram, so it gets no exemplar.
		before := append([]sparseExemplar(nil), h.exemplars...)
		h.observe(o, math.NaN(), "nan", 20)
		require.Equal(t, before, h.exemplars)
	})

	t.Run("classic buckets", func(t *testing.T) {
		for _, bucketFactor := range []float64{0, 1.1} {
			o := newSparseHistogramOpts(0, true, []float64{1, 2}, bucketFactor, 0, 0)
			h := newSparseHistogram(o, 0)
			require.Nil(t, h.bucketExemplars)

			h.observe(o, 0.5, "a", 1)
			h.observe(o, 0.7, "b", 2)
			h.observe(o, 1.5, "", 3)
			h.observe(o, 5, "c", 4)

			require.Equal(t, []sparseExemplar{
				{traceID: "b", value: 0.7, timeMs: 2},
				{},
				{traceID: "c", value: 5, timeMs: 4},
			}, h.bucketExemplars)
			require.Empty(t, h.exemplars, "exemplars are only kept on the classic buckets")
		}
	})
}

func TestPickSparseSchema(t *testing.T) {
	for factor, schema := range map[float64]int32{
		1.0001:  8,
		1.002:   8,
		1.006:   7,
		1.1:     3,
		1.2:     2,
		1.5:     1,
		2:       0,
		3:       0,
		4:       -1,
		16:      -2,
		65536:   -4,
		1 << 20: -4,
	} {
		require.Equal(t, schema, pickSparseSchema(factor), "factor %g", factor)
	}
}

func TestSparseBuckets(t *testing.T) {
	var b sparseBuckets
	require.True(t, b.add(5, 1))
	require.True(t, b.add(-3, 2))
	require.False(t, b.add(5, 3))
	require.True(t, b.add(9, 1))
	require.True(t, b.add(6, 1))
	require.Equal(t, sparseBuckets{{-3, 2}, {5, 4}, {6, 1}, {9, 1}}, b)

	spans, deltas := b.spans()
	require.Equal(t, []promhistogram.Span{{Offset: -3, Length: 1}, {Offset: 7, Length: 5}}, spans)
	require.Equal(t, []int64{2, 2, -3, -1, 0, 1}, deltas)

	b.halve()
	require.Equal(t, sparseBuckets{{-1, 2}, {3, 5}, {5, 1}}, b)

	spans, deltas = sparseBuckets(nil).spans()
	require.Nil(t, spans)
	require.Nil(t, deltas)
}

// BenchmarkSparseHistogram_memory reports the heap held per series after a
// handful of observations with exemplars, next to a client_golang histogram.
func BenchmarkSparseHistogram_memory(b *testing.B) {
	const (
		series       = 20000
		observations = 20
	)
	values := make([]float64, observations)
	r := rand.New(rand.NewSource(1))
	for i := range values {
		values[i] = math.Exp(r.NormFloat64() - 2)
	}
	traceID := "0123456789abcdef0123456789abcdef"

	heapPerSeries := func(build func() any) float64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		held := build()
		runtime.GC()
		runtime.ReadMemStats(&after)
		runtime.KeepAlive(held)
		return (float64(after.HeapAlloc) - float64(before.HeapAlloc)) / series
	}

	b.Run("sparseHistogram", func(b *testing.B) {
		o := newSparseHistogramOpts(0, false, nil, 1.1, 100, 15*time.Minute)
		var bytes float64
		for b.Loop() {
			bytes = heapPerSeries(func() any {
				all := make([]*sparseHistogram, series)
				for i := range all {
					h := newSparseHistogram(o, 0)
					for j, v := range values {
						h.observe(o, v, traceID, int64(j))
					}
					all[i] = &h
				}
				return all
			})
		}
		b.ReportMetric(bytes, "heap-bytes/series")
	})

	b.Run("client_golang", func(b *testing.B) {
		var bytes float64
		for b.Loop() {
			bytes = heapPerSeries(func() any {
				all := make([]prometheus.Histogram, series)
				for i := range all {
					h := prometheus.NewHistogram(prometheus.HistogramOpts{
						Name:                            "test",
						NativeHistogramBucketFactor:     1.1,
						NativeHistogramMaxBucketNumber:  100,
						NativeHistogramMinResetDuration: 15 * time.Minute,
					})
					for _, v := range values {
						h.(prometheus.ExemplarObserver).ObserveWithExemplar(v, prometheus.Labels{"trace_id": traceID})
					}
					all[i] = h
				}
				return all
			})
		}
		b.ReportMetric(bytes, "heap-bytes/series")
	})
}
