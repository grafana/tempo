package vparquet4

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
)

func TestBackendBlockSearchFetchMetaData(t *testing.T) {
	wantTr := fullyPopulatedTestTraceWithOption(nil, true)
	b := makeBackendBlockWithTraces(t, []*Trace{wantTr})
	ctx := context.Background()

	// Helper functions to make requests

	makeSpansets := func(sets ...*traceql.Spanset) []*traceql.Spanset {
		return sets
	}

	makeSpanset := func(traceID []byte, rootSpanName, rootServiceName string, startTimeUnixNano, durationNanos uint64, spans ...traceql.Span) *traceql.Spanset {
		return &traceql.Spanset{
			TraceID:            traceID,
			RootSpanName:       rootSpanName,
			RootServiceName:    rootServiceName,
			StartTimeUnixNanos: startTimeUnixNano,
			DurationNanos:      durationNanos,
			ServiceStats: map[string]traceql.ServiceStats{
				"myservice": {
					SpanCount:  1,
					ErrorCount: 0,
				},
				"service2": {
					SpanCount:  1,
					ErrorCount: 0,
				},
			},
			Spans: spans,
		}
	}

	testCases := []struct {
		name            string
		req             traceql.FetchSpansRequest
		expectedResults []*traceql.Spanset
	}{
		{
			"Empty request returns 1 spanset with all spans",
			makeReq(),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Span attributes lookup",
			// Only matches 1 condition. Returns span but only attributes that matched
			makeReq(
				parse(t, `{span.foo = "bar"}`), // matches resource but not span
				parse(t, `{span.bar = 123}`),   // matches
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "foo"), s: traceql.NewStaticNil(), mismatch: true},
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "bar"), s: traceql.NewStaticInt(123)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Resource attributes lookup",
			makeReq(
				parse(t, `{resource.foo = "abc"}`), // matches resource but not span
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						resourceAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "foo"), s: traceql.NewStaticString("abc")},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Multiple attributes, only 1 matches and is returned",
			makeReq(
				parse(t, `{.foo = "xyz"}`),                   // doesn't match anything
				parse(t, `{.`+LabelHTTPStatusCode+` = 500}`), // matches span
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "foo"), s: traceql.NewStaticNil(), mismatch: true},
							{a: newSpanAttr(LabelHTTPStatusCode), s: traceql.NewStaticInt(500)}, // This is the only attribute that matched anything
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						resourceAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "foo"), s: traceql.NewStaticNil(), mismatch: true},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Project attributes of all types",
			makeReq(
				parse(t, `{.foo }`),                    // String
				parse(t, `{.`+LabelHTTPStatusCode+`}`), // Int
				parse(t, `{.float }`),                  // Float
				parse(t, `{.bool }`),                   // bool
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "foo"), s: traceql.NewStaticString("def")},
							{a: newSpanAttr("float"), s: traceql.NewStaticFloat(456.78)},
							{a: newSpanAttr("bool"), s: traceql.NewStaticBool(false)},
							{a: newSpanAttr(LabelHTTPStatusCode), s: traceql.NewStaticInt(500)}, // This is the only attribute that matched anything
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						resourceAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "foo"), s: traceql.NewStaticString("abc")},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "foo"), s: traceql.NewStaticString("ghi")},
							{a: newSpanAttr("float"), s: traceql.NewStaticFloat(456.789)},
							{a: newSpanAttr("bool"), s: traceql.NewStaticBool(true)},
							{a: newSpanAttr(LabelHTTPStatusCode), s: traceql.NewStaticInt(501)}, // This is the only attribute that matched anything
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						resourceAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "foo"), s: traceql.NewStaticString("abc2")},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Doesn't match anything",
			makeReq(parse(t, `{.xyz = "xyz"}`)),
			nil,
		},
		{
			"Intrinsics. 2nd span only",
			makeReq(
				parse(t, `{ name = "world" }`),
				parse(t, `{ status = unset }`),
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicName), s: traceql.NewStaticString("world")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic duration with no filtering",
			makeReq(traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicDuration)}),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							// duration exists twice on the span attrs b/c it's requested twice. once in the normal fetch conditions and once in the second
							// pass conditions. the actual engine code removes meta conditions based on the actual conditions so this won't normally happen
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							// duration exists twice on the span attrs b/c it's requested twice. once in the normal fetch conditions and once in the second
							// pass conditions. the actual engine code removes meta conditions based on the actual conditions so this won't normally happen
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic span id with no filtering",
			makeReq(traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicSpanID)}),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic span id for first span only",
			makeReq(parse(t, `{ span:id = "`+util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID)+`" }`)),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic span parent id for first span only",
			makeReq(parse(t, `{ span:parentID = "`+util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].ParentSpanID)+`" }`)),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicParentID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].ParentSpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic trace id with no filtering",
			makeReq(traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicTraceID)}),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic trace id for this trace",
			makeReq(parse(t, `{ trace:id = "`+util.TraceIDToHexString(wantTr.TraceID)+`" }`)),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
					&span{
						id:                 wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(200 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
					},
				),
			),
		},
		{
			"Intrinsic event name lookup",
			makeReq(
				parse(t, `{event:name = "e1"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						eventAttrs: []attrVal{
							{a: traceql.IntrinsicEventNameAttribute, s: traceql.NewStaticString("e1")},
							{a: traceql.IntrinsicEventNameAttribute, s: traceql.NewStaticString("e1")}, // two events with the same name in the same span
						},
					},
				),
			),
		},
		{
			"Intrinsic event time since start lookup",
			makeReq(
				parse(t, `{event:timeSinceStart > 2ms}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						eventAttrs: []attrVal{
							{a: traceql.IntrinsicEventTimeSinceStartAttribute, s: traceql.NewStaticDuration(3 * time.Millisecond)},
							{a: traceql.IntrinsicEventTimeSinceStartAttribute, s: traceql.NewStaticDuration(3 * time.Millisecond)}, // two events with same time since start in the same span
						},
					},
				),
			),
		},
		{
			"Event attribute lookup",
			makeReq(
				parse(t, `{event.message =~ "excepti.*"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						eventAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeEvent, false, "message"), s: traceql.NewStaticString("exception")},
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeEvent, false, "message"), s: traceql.NewStaticString("exception")}, // two events with the same message attr in the same span
						},
					},
				),
			),
		},
		{
			"Intrinsic link trace ID lookup",
			makeReq(
				parse(t, `{link:traceID = "1234567890abcdef1234567890abcdef"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						linkAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicLinkTraceID), s: traceql.NewStaticString("1234567890abcdef1234567890abcdef")},
						},
					},
				),
			),
		},
		{
			"Intrinsic link span ID lookup",
			makeReq(
				parse(t, `{link:spanID = "1234567890abcdef"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						linkAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicLinkSpanID), s: traceql.NewStaticString("1234567890abcdef")},
						},
					},
				),
			),
		},
		{
			"Link attribute lookup",
			makeReq(
				parse(t, `{link.opentracing.ref_type =~ "child.*"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						linkAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeLink, false, "opentracing.ref_type"), s: traceql.NewStaticString("child-of")},
						},
					},
				),
			),
		},
		{
			"Intrinsic instrumentation name lookup",
			makeReq(
				parse(t, `{instrumentation:name = "scope-1"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						instrumentationAttrs: []attrVal{
							{a: traceql.IntrinsicInstrumentationNameAttribute, s: traceql.NewStaticString("scope-1")},
						},
					},
				),
			),
		},
		{
			"Intrinsic instrumentation version lookup",
			makeReq(
				parse(t, `{instrumentation:version = "version-1"}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						instrumentationAttrs: []attrVal{
							{a: traceql.IntrinsicInstrumentationVersionAttribute, s: traceql.NewStaticString("version-1")},
						},
					},
				),
			),
		},
		{
			"Instrumentation attribute lookup",
			makeReq(
				parse(t, `{instrumentation.scope-attr-int = 101}`), //
			),
			makeSpansets(
				makeSpanset(
					wantTr.TraceID,
					wantTr.RootSpanName,
					wantTr.RootServiceName,
					wantTr.StartTimeUnixNano,
					wantTr.DurationNano,
					&span{
						id:                 wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID,
						startTimeUnixNanos: wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].StartTimeUnixNano,
						durationNanos:      wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].DurationNano,
						spanAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicDuration), s: traceql.NewStaticDuration(100 * time.Second)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicSpanID), s: traceql.NewStaticString(util.SpanIDToHexString(wantTr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID))},
						},
						traceAttrs: []attrVal{
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootService), s: traceql.NewStaticString("RootService")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan), s: traceql.NewStaticString("RootSpan")},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), s: traceql.NewStaticDuration(100 * time.Millisecond)},
							{a: traceql.NewIntrinsic(traceql.IntrinsicTraceID), s: traceql.NewStaticString(util.TraceIDToHexString(wantTr.TraceID))},
						},
						instrumentationAttrs: []attrVal{
							{a: traceql.NewScopedAttribute(traceql.AttributeScopeInstrumentation, false, "scope-attr-int"), s: traceql.NewStaticInt(101)},
						},
					},
				),
			),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:", req)

			// Turn iterator into slice
			var ss []*traceql.Spanset
			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err)
				if spanSet == nil {
					break
				}
				ss = append(ss, spanSet)
			}

			// Clean up span internal details for consistent comparison.
			// (1) Wipe out internal fields like rownum.
			// (2) Wipe out empty leftover buffers from pooling.
			for _, s := range ss {
				for _, sp := range s.Spans {
					spn := sp.(*span)
					spn.cbSpanset = nil
					spn.cbSpansetFinal = false
					spn.rowNum = parquetquery.RowNumber{}

					if len(spn.traceAttrs) == 0 {
						spn.traceAttrs = nil
					}
					if len(spn.resourceAttrs) == 0 {
						spn.resourceAttrs = nil
					}
					if len(spn.spanAttrs) == 0 {
						spn.spanAttrs = nil
					}
					if len(spn.linkAttrs) == 0 {
						spn.linkAttrs = nil
					}
					if len(spn.eventAttrs) == 0 {
						spn.eventAttrs = nil
					}
					if len(spn.instrumentationAttrs) == 0 {
						spn.instrumentationAttrs = nil
					}

					// sort actual attrs to get consistent comparisons
					sortSpanAttrs(spn)
				}
				s.ReleaseFn = nil
			}

			// sort expected attrs to get consistent comparisons
			for _, s := range tc.expectedResults {
				for _, sp := range s.Spans {
					sortSpanAttrs(sp.(*span))
				}
			}

			require.Equal(t, tc.expectedResults, ss, "search request:", req)
		})
	}
}

func sortSpanAttrs(s *span) {
	// create sort func
	sortFn := func(a, b attrVal) bool {
		return a.a.String() < b.a.String()
	}
	// sort
	sort.Slice(s.spanAttrs, func(i, j int) bool {
		return sortFn(s.spanAttrs[i], s.spanAttrs[j])
	})
	sort.Slice(s.resourceAttrs, func(i, j int) bool {
		return sortFn(s.resourceAttrs[i], s.resourceAttrs[j])
	})
	sort.Slice(s.traceAttrs, func(i, j int) bool {
		return sortFn(s.traceAttrs[i], s.traceAttrs[j])
	})
}
