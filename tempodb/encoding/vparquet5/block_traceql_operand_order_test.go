package vparquet5

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// TestSearchOperandOrder checks that a comparison returns the same spans whichever side the
// attribute is on. The three spans sit below, at and above the boundary used in the queries.
func TestSearchOperandOrder(t *testing.T) {
	const low, mid, high = "lowspan1", "midspan1", "highspan"

	newSpan := func(id string, duration time.Duration, num int, str string) Span {
		return Span{
			SpanID:            []byte(id),
			StartTimeUnixNano: uint64(time.Second),
			DurationNano:      uint64(duration),
			Attrs:             []Attribute{attr("num", num), attr("str", str)},
		}
	}
	block := makeBackendBlockWithTraces(t, []*Trace{{
		TraceID: test.ValidTraceID(nil),
		ResourceSpans: []ResourceSpans{{
			ScopeSpans: []ScopeSpans{{
				SpanCount: 3,
				Spans: []Span{
					newSpan(low, 122, 4, "a"),
					newSpan(mid, 123, 5, "b"),
					newSpan(high, 124, 6, "c"),
				},
			}},
		}},
	}})

	opts := common.DefaultSearchOptions()
	fetcher := traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return block.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return block.FetchSpans(ctx, req, opts)
		},
	)

	for _, tc := range []struct {
		attrFirst, staticFirst string
		want                   []string
	}{
		{`{ duration > 123ns }`, `{ 123ns < duration }`, []string{high}},
		{`{ duration >= 123ns }`, `{ 123ns <= duration }`, []string{mid, high}},
		{`{ duration < 123ns }`, `{ 123ns > duration }`, []string{low}},
		{`{ duration <= 123ns }`, `{ 123ns >= duration }`, []string{low, mid}},
		{`{ span.num > 5 }`, `{ 5 < span.num }`, []string{high}},
		{`{ span.num <= 5 }`, `{ 5 >= span.num }`, []string{low, mid}},
		{`{ span.str >= "b" }`, `{ "b" <= span.str }`, []string{mid, high}},
		{`{ span.str < "b" }`, `{ "b" > span.str }`, []string{low}},
		{`{ !(duration > 123ns) }`, `{ !(123ns < duration) }`, []string{low, mid}},
		{`{ !(span.num > 5) }`, `{ !(5 < span.num) }`, []string{low, mid}},
		{`{ span.num > 4 && span.num < 6 }`, `{ 4 < span.num && 6 > span.num }`, []string{mid}},
		{`{ span.num < 5 || span.num > 5 }`, `{ 5 > span.num || 5 < span.num }`, []string{low, high}},
	} {
		want := make([]string, 0, len(tc.want))
		for _, id := range tc.want {
			want = append(want, util.SpanIDToHexString([]byte(id)))
		}

		for _, query := range []string{tc.attrFirst, tc.staticFirst} {
			t.Run(query, func(t *testing.T) {
				resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{Query: query, Limit: 10, SpansPerSpanSet: 10}, fetcher)
				require.NoError(t, err)

				var got []string
				for _, tr := range resp.Traces {
					for _, s := range tr.SpanSet.Spans {
						got = append(got, s.SpanID)
					}
				}
				require.ElementsMatch(t, want, got)
			})
		}
	}
}
