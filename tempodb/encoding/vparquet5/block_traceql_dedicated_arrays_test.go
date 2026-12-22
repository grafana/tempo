package vparquet5

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// dedicatedArraysTestBlock builds a block with array and scalar values in dedicated columns of every scope:
//
//	resource s1, rdtags=[a,b]
//	  span A: dtags=[a,b,c] dints=[1,2,3] dblob=[x,y], events etags=[a,b] and etags=[c,d]
//	  span B: dtags=a dints=5 dblob=x
//	resource s2, rdtags=c
//	  span C: dtags=[b,c] dints=[7,8], event etags=[e]
//	  span D: no attributes
func dedicatedArraysTestBlock(t *testing.T) (*backendBlock, time.Time) {
	array := backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray}
	dc := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: "rdtags", Type: backend.DedicatedColumnTypeString, Options: array},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dtags", Type: backend.DedicatedColumnTypeString, Options: array},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dints", Type: backend.DedicatedColumnTypeInt, Options: array},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dblob", Type: backend.DedicatedColumnTypeString, Options: backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray, backend.DedicatedColumnOptionBlob}},
		{Scope: backend.DedicatedColumnScopeEvent, Name: "etags", Type: backend.DedicatedColumnTypeString, Options: array},
	}

	strs := func(key string, values ...string) *v1_common.KeyValue {
		if len(values) == 1 {
			return &v1_common.KeyValue{Key: key, Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: values[0]}}}
		}
		arr := &v1_common.ArrayValue{}
		for _, v := range values {
			arr.Values = append(arr.Values, &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: v}})
		}
		return &v1_common.KeyValue{Key: key, Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: arr}}}
	}
	ints := func(key string, values ...int64) *v1_common.KeyValue {
		if len(values) == 1 {
			return &v1_common.KeyValue{Key: key, Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: values[0]}}}
		}
		arr := &v1_common.ArrayValue{}
		for _, v := range values {
			arr.Values = append(arr.Values, &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: v}})
		}
		return &v1_common.KeyValue{Key: key, Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: arr}}}
	}

	start := time.Unix(1700000000, 0)
	span := func(id byte, name string, attrs ...*v1_common.KeyValue) *v1.Span {
		return &v1.Span{
			TraceId:           make([]byte, 16),
			SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, id},
			Name:              name,
			StartTimeUnixNano: uint64(start.UnixNano()),
			EndTimeUnixNano:   uint64(start.Add(time.Second).UnixNano()),
			Attributes:        attrs,
		}
	}
	event := func(attrs ...*v1_common.KeyValue) *v1.Span_Event {
		return &v1.Span_Event{Name: "ev", TimeUnixNano: uint64(start.UnixNano()), Attributes: attrs}
	}

	a := span(1, "A", strs("dtags", "a", "b", "c"), ints("dints", 1, 2, 3), strs("dblob", "x", "y"))
	a.Events = []*v1.Span_Event{event(strs("etags", "a", "b")), event(strs("etags", "c", "d"))}
	b := span(2, "B", strs("dtags", "a"), ints("dints", 5), strs("dblob", "x"))
	c := span(3, "C", strs("dtags", "b", "c"), ints("dints", 7, 8))
	c.Events = []*v1.Span_Event{event(strs("etags", "e"))}
	d := span(4, "D")

	id := test.ValidTraceID(nil)
	pb := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{
		{
			Resource:   &v1_resource.Resource{Attributes: []*v1_common.KeyValue{strs("service.name", "s1"), strs("rdtags", "a", "b")}},
			ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{a, b}}},
		},
		{
			Resource:   &v1_resource.Resource{Attributes: []*v1_common.KeyValue{strs("service.name", "s2"), strs("rdtags", "c")}},
			ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{c, d}}},
		},
	}}
	tr, _ := traceToParquet(&backend.BlockMeta{DedicatedColumns: dc}, id, pb, nil)
	return makeBackendBlockWithTracesWithDedicatedColumns(t, []*Trace{tr}, dc), start
}

// TestFetchDedicatedArrays checks that Fetch and FetchSpans turn the elements of a dedicated column into one
// array per list, both when an iterator returns a whole list at once (OpNone) and one element at a time.
func TestFetchDedicatedArrays(t *testing.T) {
	block, _ := dedicatedArraysTestBlock(t)
	all := map[string]string{
		"A": "event.etags=[a, b] event.etags=[c, d] resource.rdtags=[a, b] span.dblob=[x, y] span.dints=[1, 2, 3] span.dtags=[a, b, c]",
		"B": "resource.rdtags=[a, b] span.dblob=x span.dints=5 span.dtags=a",
		"C": "event.etags=e resource.rdtags=c span.dints=[7, 8] span.dtags=[b, c]",
		"D": "resource.rdtags=c",
	}

	attr := func(scope traceql.AttributeScope, name string) traceql.Attribute {
		return traceql.NewScopedAttribute(scope, false, name)
	}
	cond := func(scope traceql.AttributeScope, name string, op traceql.Operator, operand traceql.Static) traceql.Condition {
		return traceql.Condition{Attribute: attr(scope, name), Op: op, Operands: traceql.Operands{operand}}
	}
	// The predicates drop elements, also the first one of a list, so the elements of two events must
	// not become one array.
	selective := []traceql.Condition{
		cond(traceql.AttributeScopeResource, "rdtags", traceql.OpEqual, traceql.NewStaticString("b")),
		cond(traceql.AttributeScopeSpan, "dtags", traceql.OpEqual, traceql.NewStaticString("a")),
		cond(traceql.AttributeScopeSpan, "dtags", traceql.OpEqual, traceql.NewStaticString("c")),
		cond(traceql.AttributeScopeSpan, "dints", traceql.OpNotEqual, traceql.NewStaticInt(2)),
		cond(traceql.AttributeScopeEvent, "etags", traceql.OpEqual, traceql.NewStaticString("b")),
		cond(traceql.AttributeScopeEvent, "etags", traceql.OpEqual, traceql.NewStaticString("d")),
	}
	tests := map[string]struct {
		conditions []traceql.Condition
		arrayFetch bool
		want       map[string]string
	}{
		"unfiltered": {
			conditions: []traceql.Condition{
				{Attribute: attr(traceql.AttributeScopeResource, "rdtags")},
				{Attribute: attr(traceql.AttributeScopeSpan, "dtags")},
				{Attribute: attr(traceql.AttributeScopeSpan, "dints")},
				{Attribute: attr(traceql.AttributeScopeSpan, "dblob")},
				{Attribute: attr(traceql.AttributeScopeEvent, "etags")},
			},
			want: all,
		},
		"filtered": {
			conditions: []traceql.Condition{
				cond(traceql.AttributeScopeResource, "rdtags", traceql.OpNotEqual, traceql.NewStaticString("z")),
				cond(traceql.AttributeScopeSpan, "dtags", traceql.OpNotEqual, traceql.NewStaticString("z")),
				cond(traceql.AttributeScopeSpan, "dints", traceql.OpGreater, traceql.NewStaticInt(0)),
				cond(traceql.AttributeScopeSpan, "dblob", traceql.OpNotEqual, traceql.NewStaticString("z")),
				cond(traceql.AttributeScopeEvent, "etags", traceql.OpNotEqual, traceql.NewStaticString("z")),
			},
			want: all,
		},
		"selective": {
			conditions: selective,
			want: map[string]string{
				"A": "event.etags=b event.etags=d resource.rdtags=b span.dints=[1, 3] span.dtags=[a, c]",
				"B": "resource.rdtags=b span.dints=5 span.dtags=a",
				"C": "span.dints=[7, 8] span.dtags=c",
				"D": "",
			},
		},
		// With array fetch and the hint, a list with a matching element is returned whole.
		"selective/array_fetch": {
			conditions: selective,
			arrayFetch: true,
			want: map[string]string{
				"A": "event.etags=[a, b] event.etags=[c, d] resource.rdtags=[a, b] span.dints=[1, 2, 3] span.dtags=[a, b, c]",
				"B": "resource.rdtags=[a, b] span.dints=5 span.dtags=a",
				"C": "span.dints=[7, 8] span.dtags=[b, c]",
				"D": "",
			},
		},
	}

	for name, tt := range tests {
		conds := slices.Concat(tt.conditions, []traceql.Condition{{Attribute: traceql.NewIntrinsic(traceql.IntrinsicName)}})
		for i := range conds {
			conds[i].FetchAllElements = tt.arrayFetch && conds[i].Attribute.Intrinsic == traceql.IntrinsicNone
		}
		req := traceql.FetchSpansRequest{Conditions: conds, ArrayFetch: tt.arrayFetch}

		t.Run("Fetch/"+name, func(t *testing.T) {
			resp, err := block.Fetch(t.Context(), req, common.DefaultSearchOptions())
			require.NoError(t, err)
			defer resp.Results.Close()

			got := map[string]string{}
			for {
				ss, err := resp.Results.Next(t.Context())
				require.NoError(t, err)
				if ss == nil {
					break
				}
				for _, s := range ss.Spans {
					n, desc := describeDedicatedAttrs(s.(*span))
					got[n] = desc
				}
			}
			require.Equal(t, tt.want, got)
		})

		t.Run("FetchSpans/"+name, func(t *testing.T) {
			resp, err := block.FetchSpans(t.Context(), req, common.DefaultSearchOptions())
			require.NoError(t, err)
			defer resp.Results.Close()

			got := map[string]string{}
			for {
				s, err := resp.Results.Next(t.Context())
				require.NoError(t, err)
				if s == nil {
					break
				}
				n, desc := describeDedicatedAttrs(s.(*span))
				got[n] = desc
			}
			require.Equal(t, tt.want, got)
		})
	}
}

// TestSearchDedicatedArrays checks search results on dedicated arrays. A condition with a predicate fetches only
// the matching elements, so a span without select() returns part of the array; select() reads the whole array.
func TestSearchDedicatedArrays(t *testing.T) {
	block, _ := dedicatedArraysTestBlock(t)
	fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
		return block.Fetch(ctx, req, common.DefaultSearchOptions())
	})

	for _, tc := range []struct {
		query, want string
	}{
		{`{ span.dtags = "b" } | select(span.dtags)`, "A{dtags=[a, b, c]} C{dtags=[b, c]}"},
		{`{ span.dtags = "a" && span.dtags = "c" }`, "A{dtags=[a, c]}"},
		{`{ span.dtags = "a" || span.dtags = "z" } | select(span.dtags)`, "A{dtags=[a, b, c]} B{dtags=a}"},
		{`{ span.dtags =~ "c" } | select(span.dtags)`, "A{dtags=[a, b, c]} C{dtags=[b, c]}"},
		{`{ span.dints > 4 } | select(span.dints)`, "B{dints=5} C{dints=[7, 8]}"},
		{`{ span.dints = 1 && span.dints = 3 }`, "A{dints=[1, 3]}"},
		{`{ span.dints + 1 = 6 }`, "B{dints=5}"},
		{`{ span.dblob = "y" } | select(span.dblob)`, "A{dblob=[x, y]}"},
		{`{ resource.rdtags = "b" } | select(resource.rdtags)`, "A{rdtags=[a, b]} B{rdtags=[a, b]}"},
		{`{ resource.rdtags = "a" && resource.rdtags = "b" }`, "A{rdtags=[a, b]} B{rdtags=[a, b]}"},
		{`{ event.etags = "a" && event.etags = "b" }`, "A{etags=[a, b]}"},
		{`{ event.etags = "d" }`, "A{etags=d}"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{Query: tc.query, SpansPerSpanSet: 10}, fetcher)
			require.NoError(t, err)

			var spans []string
			for _, tr := range resp.Traces {
				for _, ss := range tr.SpanSets {
					for _, sp := range ss.Spans {
						var attrs []string
						for _, kv := range sp.Attributes {
							attrs = append(attrs, kv.Key+"="+anyValueString(kv.Value))
						}
						slices.Sort(attrs)
						spans = append(spans, dedicatedArraysSpanNames[sp.SpanID]+"{"+strings.Join(attrs, " ")+"}")
					}
				}
			}
			slices.Sort(spans)
			require.Equal(t, tc.want, strings.Join(spans, " "))
		})
	}
}

// TestMetricsDedicatedArrays checks by() on dedicated arrays through FetchSpans and through Fetch.
func TestMetricsDedicatedArrays(t *testing.T) {
	block, start := dedicatedArraysTestBlock(t)
	opts := common.DefaultSearchOptions()
	fetcher := traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return block.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return block.FetchSpans(ctx, req, opts)
		},
	)
	st := uint64(start.Add(-time.Minute).UnixNano())
	end := uint64(start.Add(time.Minute).UnixNano())

	for _, tc := range []struct {
		query string
		want  map[string]float64
	}{
		{`{ } | count_over_time() by (span.dtags)`, map[string]float64{"{\"span.dtags\"=\"[`a`, `b`, `c`]\"}": 1, `{"span.dtags"="a"}`: 1, "{\"span.dtags\"=\"[`b`, `c`]\"}": 1, `{"span.dtags"="<nil>"}`: 1}},
		{`{ span.dtags != nil } | count_over_time() by (span.dtags)`, map[string]float64{"{\"span.dtags\"=\"[`a`, `b`, `c`]\"}": 1, `{"span.dtags"="a"}`: 1, "{\"span.dtags\"=\"[`b`, `c`]\"}": 1}},
		{`{ } | count_over_time() by (resource.rdtags)`, map[string]float64{"{\"resource.rdtags\"=\"[`a`, `b`]\"}": 2, `{"resource.rdtags"="c"}`: 2}},
		{`{ } | count_over_time() by (span.dints)`, map[string]float64{`{"span.dints"="[1, 2, 3]"}`: 1, `{"span.dints"="int(5)"}`: 1, `{"span.dints"="[7, 8]"}`: 1, `{"span.dints"="<nil>"}`: 1}},
		// Numeric aggregates skip arrays.
		{`{ } | sum_over_time(span.dints)`, map[string]float64{`{__name__="sum_over_time"}`: 5}},
		// No event has both values.
		{`{ event.etags = "b" && event.etags = "d" } | count_over_time()`, map[string]float64{`{__name__="count_over_time"}`: 0}},
		{`{ event.etags =~ "b|d" } | count_over_time() by (event.etags)`, map[string]float64{`{"event.etags"="b"}`: 1}},
	} {
		for _, spanOnly := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/spanonly_fetch=%t", tc.query, spanOnly), func(t *testing.T) {
				req := &tempopb.QueryRangeRequest{Query: tc.query, Step: uint64(2 * time.Minute), Start: st, End: end, MaxSeries: 100}
				eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, traceql.WithSpanOnlyFetch(spanOnly))
				require.NoError(t, err)
				require.NoError(t, eval.Do(t.Context(), fetcher, st, end, int(req.MaxSeries)))

				got := map[string]float64{}
				for _, s := range eval.Results() {
					var total float64
					for _, v := range s.Values {
						total += v
					}
					got[s.Labels.String()] = total
				}
				require.Equal(t, tc.want, got)
			})
		}
	}
}

// dedicatedArraysSpanNames maps the span IDs of dedicatedArraysTestBlock to the span names.
var dedicatedArraysSpanNames = map[string]string{
	util.SpanIDToHexString([]byte{0, 0, 0, 0, 0, 0, 0, 1}): "A",
	util.SpanIDToHexString([]byte{0, 0, 0, 0, 0, 0, 0, 2}): "B",
	util.SpanIDToHexString([]byte{0, 0, 0, 0, 0, 0, 0, 3}): "C",
	util.SpanIDToHexString([]byte{0, 0, 0, 0, 0, 0, 0, 4}): "D",
}

// anyValueString formats a string or int value, or an array of them, from a search response.
func anyValueString(v *v1_common.AnyValue) string {
	if arr := v.GetArrayValue(); arr != nil {
		elems := make([]string, 0, len(arr.Values))
		for _, e := range arr.Values {
			elems = append(elems, anyValueString(e))
		}
		return "[" + strings.Join(elems, ", ") + "]"
	}
	return traceql.StaticFromAnyValue(v).EncodeToString(false)
}

// describeDedicatedAttrs returns the name of sp and its attributes from dedicated columns, sorted.
func describeDedicatedAttrs(sp *span) (string, string) {
	var name string
	var attrs []string
	add := func(list []attrVal) {
		for _, a := range list {
			if a.a == traceql.NewIntrinsic(traceql.IntrinsicName) {
				name = a.s.EncodeToString(false)
				continue
			}
			if a.s.Type == traceql.TypeNil || a.a.Name == "service.name" {
				continue
			}
			attrs = append(attrs, a.a.String()+"="+strings.ReplaceAll(a.s.EncodeToString(false), "`", ""))
		}
	}
	add(sp.resourceAttrs)
	add(sp.spanAttrs)
	add(sp.eventAttrs)
	slices.Sort(attrs)
	return name, strings.Join(attrs, " ")
}
