package vparquet5

import (
	"fmt"
	"maps"
	"math/rand"
	"regexp"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// arrayColumnPattern allows only the value columns of attributes, never keys or intrinsics.
var arrayColumnPattern = regexp.MustCompile(`^rs\.(Resource|ss\.Scope|ss\.Spans|ss\.Spans\.Events|ss\.Spans\.Links)\.(Attrs\.Value(Int|Double|Bool)?|DedicatedAttributes\.(String|Int)\d\d)$`)

func arrayFetchTestColumns() backend.DedicatedColumns {
	return backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: "rdtags", Type: backend.DedicatedColumnTypeString},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dtags", Type: backend.DedicatedColumnTypeString},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dints", Type: backend.DedicatedColumnTypeInt},
		{Scope: backend.DedicatedColumnScopeEvent, Name: "etags", Type: backend.DedicatedColumnTypeString},
	}
}

func TestAllArrayColumns(t *testing.T) {
	for path := range allArrayColumns {
		require.Regexp(t, arrayColumnPattern, path)
	}
	mapping := dedicatedColumnsToColumnMapping(arrayFetchTestColumns(), backend.DedicatedColumnScopeResource, backend.DedicatedColumnScopeSpan, backend.DedicatedColumnScopeEvent)
	for _, col := range mapping.items() {
		require.Contains(t, allArrayColumns, col.ColumnPath)
	}
	require.Contains(t, allArrayColumns, columnPathLinkAttrBool)
}

func TestHintedArrayColumns(t *testing.T) {
	attr := func(scope traceql.AttributeScope, name string) traceql.Attribute {
		return traceql.NewScopedAttribute(scope, false, name)
	}
	spanGeneric := []string{columnPathSpanAttrString, columnPathSpanAttrInt, columnPathSpanAttrDouble, columnPathSpanAttrBool}
	resourceGeneric := []string{columnPathResourceAttrString, columnPathResourceAttrInt, columnPathResourceAttrDouble, columnPathResourceAttrBool}
	eventGeneric := []string{columnPathEventAttrString, columnPathEventAttrInt, columnPathEventAttrDouble, columnPathEventAttrBool}

	tests := map[string]struct {
		conditions []traceql.Condition
		want       []string
	}{
		"no hint": {
			conditions: []traceql.Condition{{Attribute: attr(traceql.AttributeScopeSpan, "tags"), Op: traceql.OpEqual}},
		},
		"intrinsic": {
			conditions: []traceql.Condition{{Attribute: traceql.NewIntrinsic(traceql.IntrinsicName), Op: traceql.OpEqual, FetchAllElements: true}},
		},
		"generic span": {
			conditions: []traceql.Condition{{Attribute: attr(traceql.AttributeScopeSpan, "tags"), FetchAllElements: true}},
			want:       spanGeneric,
		},
		"dedicated span": {
			conditions: []traceql.Condition{{Attribute: attr(traceql.AttributeScopeSpan, "dtags"), FetchAllElements: true}},
			want:       append(slices.Clone(spanGeneric), "rs.ss.Spans.DedicatedAttributes.String01"),
		},
		"dedicated event": {
			conditions: []traceql.Condition{{Attribute: attr(traceql.AttributeScopeEvent, "etags"), FetchAllElements: true}},
			want:       append(slices.Clone(eventGeneric), "rs.ss.Spans.Events.DedicatedAttributes.String01"),
		},
		"unscoped": {
			conditions: []traceql.Condition{{Attribute: traceql.NewAttribute("rdtags"), FetchAllElements: true}},
			want:       slices.Concat(spanGeneric, resourceGeneric, []string{"rs.Resource.DedicatedAttributes.String01"}),
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := slices.Sorted(maps.Keys(hintedArrayColumns(tt.conditions, arrayFetchTestColumns())))
			want := slices.Sorted(slices.Values(tt.want))
			if len(want) == 0 {
				want = nil
			}
			require.Equal(t, want, got)
			for _, path := range got {
				require.Regexp(t, arrayColumnPattern, path)
			}
		})
	}
}

func TestMakeArrayIterFunc(t *testing.T) {
	var gotOpts int
	makeIter := func(_ string, _ parquetquery.Predicate, _ string, moreOpts ...parquetquery.SyncIteratorOpt) parquetquery.Iterator {
		gotOpts = len(moreOpts)
		return nil
	}
	wrapped := makeArrayIterFunc(makeIter, map[string]struct{}{columnPathSpanAttrString: {}})
	opts := make([]parquetquery.SyncIteratorOpt, 1, 2)

	wrapped(columnPathSpanAttrString, nil, "", opts...)
	require.Equal(t, 2, gotOpts, "array column gets the expansion option")
	require.Nil(t, opts[:2][1], "the caller's options are not changed")

	wrapped(columnPathSpanAttrKey, nil, "", opts...)
	require.Equal(t, 1, gotOpts, "other columns are unchanged")
}

// makeBackendBlockWithArrays returns a block in which half of the spans have a generic and a dedicated
// string array. Each array has between minLen and maxLen elements out of card distinct values.
func makeBackendBlockWithArrays(t testing.TB, ntraces, minLen, maxLen, card int) *backendBlock {
	dc := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dtags", Type: backend.DedicatedColumnTypeString},
	}
	rnd := rand.New(rand.NewSource(1))
	tags := func() *v1_common.AnyValue {
		values := make([]*v1_common.AnyValue, minLen+rnd.Intn(maxLen-minLen+1))
		for i := range values {
			values[i] = &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: fmt.Sprintf("t-%d", rnd.Intn(card))}}
		}
		return &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: &v1_common.ArrayValue{Values: values}}}
	}

	traces := make([]*Trace, 0, ntraces)
	for range ntraces {
		id := test.ValidTraceID(nil)
		spans := make([]*v1.Span, 0, 10)
		for j := range 10 {
			attrs := []*v1_common.KeyValue{
				{Key: "scalar", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: fmt.Sprintf("t-%d", rnd.Intn(10))}}},
			}
			// half of the spans have arrays
			if rnd.Intn(2) == 0 {
				attrs = append(attrs, &v1_common.KeyValue{Key: "tags", Value: tags()}, &v1_common.KeyValue{Key: "dtags", Value: tags()})
			}
			spanID := make([]byte, 8)
			rnd.Read(spanID)
			spans = append(spans, &v1.Span{
				TraceId:           id,
				SpanId:            spanID,
				Name:              fmt.Sprintf("op-%d", j%4),
				StartTimeUnixNano: uint64(1000 + j),
				EndTimeUnixNano:   uint64(2000 + j),
				Attributes:        attrs,
			})
		}
		tr := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{
			Resource:   &v1_resource.Resource{Attributes: []*v1_common.KeyValue{{Key: "service.name", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "svc"}}}}},
			ScopeSpans: []*v1.ScopeSpans{{Spans: spans}},
		}}}
		pt, _ := traceToParquet(&backend.BlockMeta{DedicatedColumns: dc}, id, tr, nil)
		traces = append(traces, pt)
	}
	return makeBackendBlockWithTracesWithDedicatedColumns(t, traces, dc)
}

// BenchmarkBackendBlockTraceQLArrayFetch measures fetching whole arrays in short and long arrays. Fetch
// runs search queries. FetchSpans runs metrics queries, whose conditions get the FetchAllElements hint
// from the engine, for example for by() and negated operators.
func BenchmarkBackendBlockTraceQLArrayFetch(b *testing.B) {
	blocks := []struct {
		name                          string
		ntraces, minLen, maxLen, card int
	}{
		{"short", 2000, 1, 5, 10},
		{"long", 500, 50, 500, 100},
	}
	searchQueries := []struct{ name, query string }{
		{"scalar", `{ span.scalar = "t-1" }`},
		{"generic", `{ span.tags = "t-1" }`},
		{"generic negated", `{ span.tags != "t-1" }`},
		{"dedicated", `{ span.dtags = "t-1" }`},
		{"dedicated negated", `{ span.dtags != "t-1" }`},
	}
	metricsQueries := []struct{ name, query string }{
		{"scalar", `{ span.scalar = "t-1" } | count_over_time() by (span.scalar)`},
		{"generic", `{ span.tags = "t-1" } | rate()`},
		{"generic by", `{ span.tags = "t-1" } | count_over_time() by (span.tags)`},
		{"generic negated", `{ span.tags != "t-1" } | rate()`},
		{"dedicated", `{ span.dtags = "t-1" } | rate()`},
		{"dedicated by", `{ span.dtags = "t-1" } | count_over_time() by (span.dtags)`},
	}

	opts := common.DefaultSearchOptions()
	for _, bl := range blocks {
		block := makeBackendBlockWithArrays(b, bl.ntraces, bl.minLen, bl.maxLen, bl.card)
		for _, arrayFetch := range []bool{false, true} {
			for _, q := range searchQueries {
				b.Run(fmt.Sprintf("Fetch/%s/%s/array_fetch=%t", bl.name, q.name, arrayFetch), func(b *testing.B) {
					b.ReportAllocs()
					var bytesRead uint64
					for b.Loop() {
						req := traceql.MustExtractFetchSpansRequestWithMetadata(q.query)
						req.ArrayFetch = arrayFetch
						resp, err := block.Fetch(b.Context(), req, opts)
						require.NoError(b, err)
						for {
							ss, err := resp.Results.Next(b.Context())
							require.NoError(b, err)
							if ss == nil {
								break
							}
						}
						bytesRead += resp.Stats().Bytes
					}
					b.ReportMetric(float64(bytesRead)/float64(b.N)/1000.0/1000.0, "MB_io/op")
				})
			}

			for _, q := range metricsQueries {
				b.Run(fmt.Sprintf("FetchSpans/%s/%s/array_fetch=%t", bl.name, q.name, arrayFetch), func(b *testing.B) {
					b.ReportAllocs()
					var bytesRead uint64
					for b.Loop() {
						req, err := traceql.ExtractFetchSpansRequest(q.query)
						require.NoError(b, err)
						req.ArrayFetch = arrayFetch
						req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
						resp, err := block.FetchSpans(b.Context(), req, opts)
						require.NoError(b, err)
						for {
							s, err := resp.Results.Next(b.Context())
							require.NoError(b, err)
							if s == nil {
								break
							}
						}
						resp.Results.Close()
						bytesRead += resp.Stats().Bytes
					}
					b.ReportMetric(float64(bytesRead)/float64(b.N)/1000.0/1000.0, "MB_io/op")
				})
			}
		}
	}
}
