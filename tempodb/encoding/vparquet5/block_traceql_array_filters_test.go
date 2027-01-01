package vparquet5

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

func TestTraceQLArrayFilters(t *testing.T) {
	// Only the span at 100s has span.int-array = [111, 222, 333, 444].
	block := makeBackendBlockWithTraces(t, []*Trace{
		fullyPopulatedTestTrace(test.ValidTraceID(nil)),
	})
	searchOpts := common.DefaultSearchOptions()
	attr := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "int-array")

	makeFetcher := func(unfiltered, spanOnly bool) traceql.SpansetFetcher {
		prepare := func(req traceql.FetchSpansRequest) (traceql.FetchSpansRequest, error) {
			if !unfiltered {
				return req, nil
			}
			if req.SecondPass == nil {
				return req, fmt.Errorf("unfiltered fetch requires the TraceQL evaluation callback")
			}
			req.Conditions = slices.DeleteFunc(slices.Clone(req.Conditions), func(c traceql.Condition) bool {
				return c.Attribute == attr
			})
			req.Conditions = append(req.Conditions, traceql.Condition{
				Attribute: attr,
				Op:        traceql.OpNone,
			})
			return req, nil
		}

		return traceql.NewSpansetFetcherWrapperBoth(
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				if spanOnly {
					return traceql.FetchSpansResponse{}, fmt.Errorf("expected FetchSpans, got Fetch")
				}
				req, err := prepare(req)
				if err != nil {
					return traceql.FetchSpansResponse{}, err
				}
				return block.Fetch(ctx, req, searchOpts)
			},
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
				if !spanOnly {
					return traceql.FetchSpansOnlyResponse{}, fmt.Errorf("expected Fetch, got FetchSpans")
				}
				req, err := prepare(req)
				if err != nil {
					return traceql.FetchSpansOnlyResponse{}, err
				}
				return block.FetchSpans(ctx, req, searchOpts)
			},
		)
	}

	cases := []struct {
		name  string
		query string
		want  uint64
	}{
		{"neq_overlap", `{ span.int-array != 111 }`, 0},
		{"neq_disjoint", `{ span.int-array != 555 }`, 1},
		{"in_overlap", `{ span.int-array = 111 || span.int-array = 222 }`, 1},
		{"not_in_disjoint", `{ span.int-array != 555 && span.int-array != 666 }`, 1},
		{"not_in_overlap", `{ span.int-array != 111 && span.int-array != 555 }`, 0},
	}
	paths := []struct {
		name     string
		metrics  bool
		spanOnly bool
	}{
		{name: "search"},
		{name: "legacy_metrics", metrics: true},
		{name: "span_only_metrics", metrics: true, spanOnly: true},
	}

	for _, tc := range cases {
		for _, path := range paths {
			for _, rewrite := range []bool{false, true} {
				for _, unfiltered := range []bool{false, true} {
					name := fmt.Sprintf("%s/%s/or_to_in=%t/unfiltered=%t",
						tc.name, path.name, rewrite, unfiltered)
					t.Run(name, func(t *testing.T) {
						var opts []traceql.CompileOption
						if !rewrite {
							opts = append(opts, traceql.WithSkipOptimization(traceql.TransformationOrToIn))
						}
						fetcher := makeFetcher(unfiltered, path.spanOnly)
						engine := traceql.NewEngine()

						if !path.metrics {
							resp, err := engine.ExecuteSearch(t.Context(),
								&tempopb.SearchRequest{Query: tc.query}, fetcher, opts...)
							require.NoError(t, err)
							var matched uint64
							for _, tr := range resp.Traces {
								matched += uint64(tr.GetSpanSet().GetMatched())
							}
							require.Equal(t, tc.want, matched)
							return
						}

						req := &tempopb.QueryRangeRequest{
							Query: tc.query + " | count_over_time()",
							Start: uint64(90 * time.Second),
							End:   uint64(110 * time.Second),
							Step:  uint64(20 * time.Second),
						}
						opts = append(opts, traceql.WithSpanOnlyFetch(path.spanOnly))
						eval, err := engine.CompileMetricsQueryRange(req, opts...)
						require.NoError(t, err)
						require.NoError(t, eval.Do(t.Context(), fetcher, req.Start, req.End, 0))
						require.Equal(t, tc.want, eval.Metrics().SpansTotal)
					})
				}
			}
		}
	}
}
