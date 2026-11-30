package vparquet5

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
)

// buildMetricsTraces spreads realistic traces across a 30-minute window with
// properly populated StartTimeRounded* columns so TraceQL Metrics time-window
// pushdown, step bucketing, and SpanStartTime drivers behave identically to production.
func buildMetricsTraces(numTraces, spansPerTrace int, spilledDedicated bool) ([]*Trace, backend.DedicatedColumns, time.Time, time.Time) {
	traces, dcs := buildRealisticBenchTraces(numTraces, spansPerTrace, spilledDedicated)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	totalSpans := numTraces * spansPerTrace
	spanStep := (30 * time.Minute) / time.Duration(max(totalSpans, 1))
	if spanStep == 0 {
		spanStep = time.Millisecond
	}

	var maxEnd uint64
	for ti, tr := range traces {
		var trStart, trEnd uint64
		for rsi := range tr.ResourceSpans {
			for ssi := range tr.ResourceSpans[rsi].ScopeSpans {
				spans := tr.ResourceSpans[rsi].ScopeSpans[ssi].Spans
				for si := range spans {
					g := ti*spansPerTrace + si
					st := uint64(base.Add(time.Duration(g) * spanStep).UnixNano())
					en := st + spans[si].DurationNano
					spans[si].StartTimeUnixNano = st
					spans[si].StartTimeRounded15 = uint32(intervalMapper15Seconds.Interval(st))
					spans[si].StartTimeRounded60 = uint32(intervalMapper60Seconds.Interval(st))
					spans[si].StartTimeRounded300 = uint32(intervalMapper300Seconds.Interval(st))
					spans[si].StartTimeRounded3600 = uint32(intervalMapper3600Seconds.Interval(st))
					if trStart == 0 || st < trStart {
						trStart = st
					}
					if en > trEnd {
						trEnd = en
					}
				}
			}
		}
		tr.StartTimeUnixNano = trStart
		tr.EndTimeUnixNano = trEnd
		if trEnd > maxEnd {
			maxEnd = trEnd
		}
	}
	return traces, dcs, base, time.Unix(0, int64(maxEnd)).UTC()
}

func requireFloatSliceEqual(t testing.TB, want, got []float64, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, len(want), len(got), msgAndArgs...)
	for i := range want {
		if math.IsNaN(want[i]) && math.IsNaN(got[i]) {
			continue
		}
		require.Equal(t, want[i], got[i], msgAndArgs...)
	}
}

func newBlockFetcher(b *backendBlock, opts common.SearchOptions) traceql.SpansetFetcher {
	return traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return b.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return b.FetchSpans(ctx, req, opts)
		},
	)
}

func TestAttributeIndexTraceQLMetricsEquivalence(t *testing.T) {
	queries := []string{
		// Unfiltered by() — dense, sparse, resource, dedicated (#8109), multi-key, absent
		`{} | rate() by (span.tenant.tier)`,
		`{} | rate() by (.tenant.tier)`,
		`{} | rate() by (span.error.code)`,
		`{} | rate() by (.error.code)`,
		`{} | rate() by (resource.cluster)`,
		`{} | rate() by (span.http.method)`,
		`{} | rate() by (.http.method)`,
		`{} | rate() by (span.http.route, span.tenant.tier)`,
		`{} | rate() by (span.does.not.exist)`,
		// Filtered rate() / count_over_time()
		`{ span.http.status_code = 500 } | rate() by (span.error.code)`,
		`{ span.http.status_code = 500 } | rate() by (span.tenant.tier)`,
		`{ span.tenant.tier = "vip-rare" } | rate() by (span.http.route)`,
		`{ .error.code = "E_TIMEOUT" } | rate() by (resource.cluster)`,
		`{ .tenant.tier = "does-not-exist" } | rate() by (span.http.route)`,
		`{ .tenant.tier = "standard" } | count_over_time() by (span.http.method)`,
		`{ span.http.method != nil } | rate() by (span.http.status_code)`,
		`{ span.http.method = nil } | rate()`,
		// Histogram, quantile, aggregate over generic attribute
		`{ span.tenant.tier = "vip-rare" } | histogram_over_time(duration) by (span.http.route)`,
		`{} | quantile_over_time(duration, .5, .99) by (span.tenant.tier)`,
		`{ span.http.status_code = 500 } | avg_over_time(span.payload.bytes) by (span.http.method)`,
		`{ span.http.status_code = 500 } | sum_over_time(span.payload.bytes) by (.tenant.tier)`,
		// Structural metrics (forces Fetch rather than FetchSpans)
		`{ span.http.status_code = 500 } >> { span.http.method != nil } | count_over_time() by (span.http.method)`,
	}

	for _, spilled := range []bool{false, true} {
		mode := "clean"
		if spilled {
			mode = "spilled"
		}
		t.Run(mode, func(t *testing.T) {
			traces, dcs, blockStart, blockEnd := buildMetricsTraces(400, 10, spilled)
			pqBlock, idxBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 100, dcs, attributeIndexWriterOptions{
				FlushBudgetBytes: 0,
				IncludeIterators: true,
			})
			pqFetcher := newBlockFetcher(pqBlock, common.DefaultSearchOptions())
			idxFetcher := newBlockFetcher(idxBlock, idxOpts)

			windows := []struct {
				name       string
				start, end time.Time
			}{
				{"whole_block", blockStart, blockEnd.Add(time.Minute)},
				{"aligned_10m", blockStart.Add(10 * time.Minute), blockStart.Add(20 * time.Minute)},
				{"unaligned_10m", blockStart.Add(7*time.Minute + 13*time.Second), blockStart.Add(17*time.Minute + 29*time.Second)},
			}

			runMetrics := func(t *testing.T, fetcher traceql.SpansetFetcher, query string, st, end time.Time, spanOnly bool) traceql.SeriesSet {
				t.Helper()
				req := &tempopb.QueryRangeRequest{
					Query:     query,
					Step:      uint64(time.Minute),
					Start:     uint64(st.UnixNano()),
					End:       uint64(end.UnixNano()),
					MaxSeries: 1000,
				}
				eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, traceql.WithTimeOverlapCutoff(0.2), traceql.WithSpanOnlyFetch(spanOnly))
				require.NoError(t, err)
				require.NoError(t, eval.Do(context.Background(), fetcher, uint64(blockStart.UnixNano()), uint64(blockEnd.UnixNano()), int(req.MaxSeries)))
				return eval.Results()
			}

			for _, w := range windows {
				for _, spanOnly := range []bool{true, false} {
					fetchMode := "Fetch"
					if spanOnly {
						fetchMode = "FetchSpans"
					}
					for _, q := range queries {
						t.Run(w.name+"/"+fetchMode+"/"+q, func(t *testing.T) {
							want := runMetrics(t, pqFetcher, q, w.start, w.end, spanOnly)
							got := runMetrics(t, idxFetcher, q, w.start, w.end, spanOnly)
							require.Equal(t, len(want), len(got), "series count mismatch for %s", q)
							for k, s := range want {
								gs, ok := got[k]
								require.True(t, ok, "missing series %q for %s", k, q)
								requireFloatSliceEqual(t, s.Values, gs.Values, "series %q values mismatch for %s", k, q)
							}
						})
					}
				}
			}
		})
	}
}

func BenchmarkAttributeIndexMetrics(b *testing.B) {
	// 100,000 spans (10,000 traces x 10 spans) across 4 RGs over a 30-minute window.
	traces, dcs, blockStart, blockEnd := buildMetricsTraces(10_000, 10, false)
	pqBlock, idxBlock, counting, idxOpts, pqSize := buildMultiRGTestBlock(b, traces, 2500, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		IncludeIterators: true,
	})
	pqCounting := pqBlock.r.(*countingAttributeIndexReader)
	pqOpts := common.DefaultSearchOptions()

	spilledTraces, _, spStart, spEnd := buildMetricsTraces(10_000, 10, true)
	pqSpilled, idxSpilled, countingSpilled, idxSpilledOpts, _ := buildMultiRGTestBlock(b, spilledTraces, 2500, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		IncludeIterators: true,
	})
	pqSpilledCounting := pqSpilled.r.(*countingAttributeIndexReader)

	ctx := context.Background()
	_, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(b, err)
	_, err = idxSpilled.getAttributeIndex(ctx, idxSpilledOpts)
	require.NoError(b, err)

	b.Logf("Metrics Dataset: 100k spans (4 RGs, 30m) | Parquet=%d KB | AttributeIndex=%d KB (%.1f%%)",
		pqSize/1024, idxOpts.AttributeIndexSize/1024, float64(idxOpts.AttributeIndexSize)*100/float64(pqSize))

	reportIO := func(b *testing.B, c *countingAttributeIndexReader, n int) {
		b.ReportMetric(float64(c.parquetRead.Load()+c.indexRead.Load())/float64(n), "io-B/op")
		b.ReportMetric(float64(c.indexRead.Load())/float64(n), "idx-B/op")
		b.ReportMetric(float64(c.parquetGets.Load()+c.indexGets.Load())/float64(n), "gets/op")
	}

	type metricsCase struct {
		name      string
		query     string
		partial   bool // 10-minute middle window instead of full 30m
		spilled   bool
		spanOnly  bool
		withHints bool
	}
	cases := []metricsCase{
		// Unfiltered by() — regression stress tests!
		{"1_ByDense/rate_by_span_tenant_tier", `{} | rate() by (span.tenant.tier)`, false, false, true, false},
		{"1_ByDense/rate_by_unscoped_tenant_tier", `{} | rate() by (.tenant.tier)`, false, false, true, false},
		{"1_ByDense/rate_by_two_dense_keys", `{} | rate() by (span.http.route, span.tenant.tier)`, false, false, true, false},
		{"1_ByDense/quantile_by_span_tenant_tier", `{} | quantile_over_time(duration, .5, .99) by (span.tenant.tier)`, false, false, true, false},
		{"1_ByDense/rate_by_resource_cluster", `{} | rate() by (resource.cluster)`, false, false, true, false},
		{"1_ByDense/rate_by_span_tenant_tier_10m_win", `{} | rate() by (span.tenant.tier)`, true, false, true, false},
		{"1_ByDense/rate_by_span_tenant_tier_sample10pct", `{} | rate() by (span.tenant.tier) with(sample=0.1)`, false, false, true, true},
		// Sparse & absent by()
		{"2_BySparse/rate_by_span_error_code", `{} | rate() by (span.error.code)`, false, false, true, false},
		{"2_BySparse/rate_by_unscoped_error_code", `{} | rate() by (.error.code)`, false, false, true, false},
		{"2_BySparse/rate_by_absent_key", `{} | rate() by (span.does.not.exist)`, false, false, true, false},
		// Filtered metrics
		{"3_Filtered/status500_rate_by_error_code", `{ span.http.status_code = 500 } | rate() by (span.error.code)`, false, false, true, false},
		{"3_Filtered/status500_rate_by_tenant_tier", `{ span.http.status_code = 500 } | rate() by (span.tenant.tier)`, false, false, true, false},
		{"3_Filtered/vip_rare_rate_by_http_route", `{ span.tenant.tier = "vip-rare" } | rate() by (span.http.route)`, false, false, true, false},
		{"3_Filtered/unscoped_err_rate_by_cluster", `{ .error.code = "E_TIMEOUT" } | rate() by (resource.cluster)`, false, false, true, false},
		{"3_Filtered/dense_0match_dict_prune", `{ .tenant.tier = "does-not-exist" } | rate() by (span.http.route)`, false, false, true, false},
		{"3_Filtered/dense_common_count_by_method", `{ .tenant.tier = "standard" } | count_over_time() by (span.http.method)`, false, false, true, false},
		{"3_Filtered/vip_rare_histogram_by_route", `{ span.tenant.tier = "vip-rare" } | histogram_over_time(duration) by (span.http.route)`, false, false, true, false},
		{"3_Filtered/status500_avg_payload_by_method", `{ span.http.status_code = 500 } | avg_over_time(span.payload.bytes) by (span.http.method)`, false, false, true, false},
		// #8109 Dedicated columns in metrics (clean & spilled)
		{"4_8109_Clean/rate_by_span_http_method", `{} | rate() by (span.http.method)`, false, false, true, false},
		{"4_8109_Clean/rate_by_unscoped_http_method", `{} | rate() by (.http.method)`, false, false, true, false},
		{"4_8109_Clean/ded_not_exists_rate", `{ span.http.method = nil } | rate()`, false, false, true, false},
		{"4_8109_Clean/ded_exists_rate_by_status", `{ span.http.method != nil } | rate() by (span.http.status_code)`, false, false, true, false},
		{"4_8109_Spilled/rate_by_span_http_method", `{} | rate() by (span.http.method)`, false, true, true, false},
		{"4_8109_Spilled/ded_exists_rate_by_status", `{ span.http.method != nil } | rate() by (span.http.status_code)`, false, true, true, false},
	}

	eng := traceql.NewEngine()
	for _, mc := range cases {
		pBlk, iBlk := pqBlock, idxBlock
		pCnt, iCnt := pqCounting, counting
		iOpts := idxOpts
		bStart, bEnd := blockStart, blockEnd
		if mc.spilled {
			pBlk, iBlk = pqSpilled, idxSpilled
			pCnt, iCnt = pqSpilledCounting, countingSpilled
			iOpts = idxSpilledOpts
			bStart, bEnd = spStart, spEnd
		}
		qStart, qEnd := bStart, bEnd.Add(time.Minute)
		if mc.partial {
			qStart = bStart.Add(10 * time.Minute)
			qEnd = bStart.Add(20 * time.Minute)
		}
		req := &tempopb.QueryRangeRequest{
			Query:     mc.query,
			Step:      uint64(time.Minute),
			Start:     uint64(qStart.UnixNano()),
			End:       uint64(qEnd.UnixNano()),
			MaxSeries: 1000,
		}
		compileOpts := []traceql.CompileOption{
			traceql.WithTimeOverlapCutoff(0.2),
			traceql.WithSpanOnlyFetch(mc.spanOnly),
		}
		if mc.withHints {
			compileOpts = append(compileOpts, traceql.WithUnsafeHints(true))
		}
		pqFetcher := newBlockFetcher(pBlk, pqOpts)
		idxFetcher := newBlockFetcher(iBlk, iOpts)

		runOnce := func(f traceql.SpansetFetcher) traceql.SeriesSet {
			eval, err := eng.CompileMetricsQueryRange(req, compileOpts...)
			if err != nil {
				b.Fatal(err)
			}
			if err := eval.Do(ctx, f, uint64(bStart.UnixNano()), uint64(bEnd.UnixNano()), int(req.MaxSeries)); err != nil {
				b.Fatal(err)
			}
			return eval.Results()
		}

		// Verify equivalence (skip exact value equality on random probabilistic sampling) + log planner stats.
		idxReader, err := iBlk.getAttributeIndex(ctx, iOpts)
		require.NoError(b, err)
		c0, e0, f0, d0, dp0, un0 := idxReader.iteratorsChosen.Load(), idxReader.iteratorsPrunedEmpty.Load(), idxReader.iteratorsFallbackParquet.Load(), idxReader.dedicatedPrunedClean.Load(), idxReader.runsDictPruned.Load(), idxReader.unscopedNarrowed.Load()
		want := runOnce(pqFetcher)
		got := runOnce(idxFetcher)
		if !mc.withHints {
			require.Equal(b, len(want), len(got), "series count mismatch for %s", mc.name)
			for k, s := range want {
				requireFloatSliceEqual(b, s.Values, got[k].Values, "series %q mismatch for %s", k, mc.name)
			}
		}
		b.Logf("Case %-44s | series=%3d | planner: chosen=%d empty=%d fallback=%d cleanDed=%d dictPruned=%d narrowed=%d",
			mc.name, len(got),
			idxReader.iteratorsChosen.Load()-c0,
			idxReader.iteratorsPrunedEmpty.Load()-e0,
			idxReader.iteratorsFallbackParquet.Load()-f0,
			idxReader.dedicatedPrunedClean.Load()-d0,
			idxReader.runsDictPruned.Load()-dp0,
			idxReader.unscopedNarrowed.Load()-un0,
		)

		b.Run(mc.name+"/Parquet", func(b *testing.B) {
			pCnt.reset()
			b.ResetTimer()
			for range b.N {
				runOnce(pqFetcher)
			}
			reportIO(b, pCnt, b.N)
		})
		b.Run(mc.name+"/Index", func(b *testing.B) {
			iCnt.reset()
			b.ResetTimer()
			for range b.N {
				runOnce(idxFetcher)
			}
			reportIO(b, iCnt, b.N)
		})
	}
}
