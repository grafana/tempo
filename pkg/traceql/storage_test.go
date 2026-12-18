package traceql

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSpansetClone(t *testing.T) {
	ss := []*Spanset{
		{
			Spans: []Span{
				&mockSpan{
					id:                 []byte{0x01},
					startTimeUnixNanos: 3,
					durationNanos:      2,
				},
			},
			Scalar:             NewStaticFloat(3.2),
			TraceID:            []byte{0x02},
			RootSpanName:       "a",
			RootServiceName:    "b",
			StartTimeUnixNanos: 1,
			DurationNanos:      5,
			Attributes:         []*SpansetAttribute{{Name: "foo", Val: NewStaticString("bar")}},
		},
		{
			Spans: []Span{
				&mockSpan{
					id:                 []byte{0x01},
					startTimeUnixNanos: 3,
					durationNanos:      2,
				},
			},
			Scalar:             NewStaticFloat(3.2),
			TraceID:            []byte{0x02},
			RootSpanName:       "a",
			RootServiceName:    "b",
			StartTimeUnixNanos: 1,
			DurationNanos:      5,
		},
	}

	for _, s := range ss {
		require.True(t, reflect.DeepEqual(s, s.clone()))
	}
}

func TestMetaConditionsWithout(t *testing.T) {
	tcs := []struct {
		query  string
		expect []Condition
	}{
		{
			// No meta fields present in query, all are selected.
			query:  "{ status=error}",
			expect: SearchMetaConditions(),
		},
		{
			// Service name, span name are able to be reused
			query: "{ rootServiceName = `foo` && rootName = `bar`}",
			expect: []Condition{
				{Attribute: NewIntrinsic(IntrinsicTraceDuration), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicDuration), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicServiceStats), Op: OpNone},
			},
		},
		{
			// rootServiceName and rootName are ConditionSpanRequired and duration has OpNone, so all three are reused
			query: "{ rootServiceName = `foo` && rootName = `bar`} | avg(duration) > 1s",
			expect: []Condition{
				{Attribute: NewIntrinsic(IntrinsicTraceDuration), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicServiceStats), Op: OpNone},
			},
		},
		{
			// rootServiceName is ConditionSpanRequired (reused), while rootName is inside || (ConditionOptional, not reused)
			query: "{ rootServiceName = `foo` && (rootName = `bar` || status = error) }",
			expect: []Condition{
				{Attribute: NewIntrinsic(IntrinsicTraceRootSpan), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceDuration), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicTraceStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanID), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicSpanStartTime), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicDuration), Op: OpNone},
				{Attribute: NewIntrinsic(IntrinsicServiceStats), Op: OpNone},
			},
		},
		{
			// None are reused because both values are filtered and ConditionOptional
			query:  "{ rootServiceName = `foo` || rootName = `bar`}",
			expect: SearchMetaConditions(),
		},
	}

	for _, tc := range tcs {
		req, err := ExtractFetchSpansRequest(tc.query)
		require.NoError(t, err)
		require.Equal(t, tc.expect, SearchMetaConditionsWithout(req.Conditions))
	}
}

func TestFetchSpansRequest_AllSpanRequired(t *testing.T) {
	tests := []struct {
		name string
		req  FetchSpansRequest
		want bool
	}{
		{
			name: "empty request",
			req:  FetchSpansRequest{},
			want: false,
		},
		{
			name: "all span required",
			req: FetchSpansRequest{
				Conditions: []Condition{
					newSpanReqCondition(NewAttribute("a"), OpEqual, NewStaticString("1")),
					newSpanReqCondition(NewAttribute("b"), OpEqual, NewStaticString("2")),
				},
			},
			want: true,
		},
		{
			name: "all span required plus callback condition",
			req: FetchSpansRequest{
				Conditions: []Condition{
					newSpanReqCondition(NewAttribute("a"), OpEqual, NewStaticString("1")),
					{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone, CallBack: func() bool { return true }},
				},
			},
			want: true,
		},
		{
			name: "only callback condition",
			req: FetchSpansRequest{
				Conditions: []Condition{
					{Attribute: NewIntrinsic(IntrinsicTraceID), Op: OpNone, CallBack: func() bool { return true }},
				},
			},
			want: false,
		},
		{
			name: "mixed span required and optional",
			req: FetchSpansRequest{
				Conditions: []Condition{
					newSpanReqCondition(NewAttribute("a"), OpEqual, NewStaticString("1")),
					newCondition(NewAttribute("b"), OpEqual, NewStaticString("2")),
				},
			},
			want: false,
		},
		{
			name: "trace required only",
			req: FetchSpansRequest{
				Conditions: []Condition{
					newTraceReqCondition(NewAttribute("a"), OpEqual, NewStaticString("1")),
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.req.AllSpanRequired())
		})
	}
}
