package frontend

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/gogo/protobuf/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
)

func spanID(b byte) []byte { return []byte{0, 0, 0, 0, 0, 0, 0, b} }

// testSpan is a span in a response. The parent is 0 for a root span.
type testSpan struct {
	id, parent byte
	start      time.Time
}

func testTrace(spans ...testSpan) *tempopb.Trace {
	out := make([]*v1.Span, 0, len(spans))
	for _, sp := range spans {
		s := &v1.Span{SpanId: spanID(sp.id), StartTimeUnixNano: uint64(sp.start.UnixNano())}
		if sp.parent != 0 {
			s.ParentSpanId = spanID(sp.parent)
		}
		out = append(out, s)
	}
	return &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{ScopeSpans: []*v1.ScopeSpans{{Spans: out}}}}}
}

func idOf(b byte) [8]byte { return [8]byte(spanID(b)) }

func traceByIDResponseBody(t *testing.T, resp *tempopb.TraceByIDResponse) []byte {
	t.Helper()
	b, err := proto.Marshal(resp)
	require.NoError(t, err)
	return b
}

func TestScanTraceByIDResponse(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	metrics := &tempopb.TraceByIDMetrics{InspectedBytes: 1234}

	oddIDs := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{
		{SpanId: []byte{1, 2, 3}, ParentSpanId: []byte{1}, StartTimeUnixNano: 50},
		{SpanId: spanID(7), ParentSpanId: make([]byte, 8), StartTimeUnixNano: 60}, // zero parent is no parent
		{StartTimeUnixNano: 70},
	}}}}}}

	multi := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{
		{ScopeSpans: []*v1.ScopeSpans{
			{Spans: []*v1.Span{{SpanId: spanID(1), StartTimeUnixNano: 300}, {SpanId: spanID(2), ParentSpanId: spanID(1), StartTimeUnixNano: 200}}},
			{Spans: []*v1.Span{{SpanId: spanID(3), ParentSpanId: spanID(1), StartTimeUnixNano: 400}}},
		}},
		{ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{{SpanId: spanID(4), ParentSpanId: spanID(9), StartTimeUnixNano: 100}}}}},
	}}

	tcs := []struct {
		name string
		body []byte
		want traceScan
	}{
		{name: "empty body", body: nil, want: traceScan{ok: true}},
		{name: "v2 miss, only metrics", body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Metrics: metrics}), want: traceScan{ok: true}},
		{name: "empty trace", body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{}, Metrics: metrics}), want: traceScan{ok: true}},
		{
			name: "partial status and message without trace",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Status: tempopb.PartialStatus_PARTIAL, Message: "too large", Metrics: metrics}),
			want: traceScan{ok: true, partial: true},
		},
		{
			name: "trace without spans",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{}}}}),
			want: traceScan{ok: true, found: true},
		},
		{
			name: "spans of many resources and scopes",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: multi, Metrics: metrics}),
			want: traceScan{
				ok: true, found: true, spanCount: 4, minStart: 100,
				spanIDs:   [][8]byte{idOf(1), idOf(2), idOf(3), idOf(4)},
				parentIDs: [][8]byte{idOf(1), idOf(1), idOf(9)},
			},
		},
		{
			name: "partial trace",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: multi, Status: tempopb.PartialStatus_PARTIAL}),
			want: traceScan{
				ok: true, found: true, partial: true, spanCount: 4, minStart: 100,
				spanIDs:   [][8]byte{idOf(1), idOf(2), idOf(3), idOf(4)},
				parentIDs: [][8]byte{idOf(1), idOf(1), idOf(9)},
			},
		},
		{
			name: "ids of the wrong length and zero parents are ignored",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: oddIDs}),
			want: traceScan{ok: true, found: true, spanCount: 3, minStart: 50, spanIDs: [][8]byte{idOf(7)}},
		},
		{
			name: "span without start time starts in 1970",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{
				{SpanId: spanID(1), StartTimeUnixNano: uint64(start.UnixNano())},
				{SpanId: spanID(2)},
			}}}}}}}),
			want: traceScan{ok: true, found: true, spanCount: 2, minStart: 0, spanIDs: [][8]byte{idOf(1), idOf(2)}},
		},
		{
			name: "start time beyond int64",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{
				{SpanId: spanID(1), StartTimeUnixNano: math.MaxUint64},
			}}}}}}}),
			want: traceScan{ok: true, found: true, spanCount: 1, minStart: math.MaxUint64, spanIDs: [][8]byte{idOf(1)}},
		},
		{name: "not protobuf", body: []byte(`{"trace":{}}`), want: traceScan{found: true}},
		{name: "unknown wire type", body: []byte{0x0e}, want: traceScan{found: true}},
		{name: "field number 0", body: []byte{0x00, 0x00}, want: traceScan{found: true}},
		{name: "unterminated group", body: []byte{0x0b}, want: traceScan{found: true}},
		{
			name: "group in an unknown field is skipped",
			body: append([]byte{0x7b, 0x08, 0x01, 0x7c}, traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Status: tempopb.PartialStatus_PARTIAL})...),
			want: traceScan{ok: true, partial: true},
		},
		{
			name: "truncated",
			body: traceByIDResponseBody(t, &tempopb.TraceByIDResponse{Trace: multi})[:20],
			want: traceScan{found: true},
		},
		{
			name: "wrong wire type of the trace",
			body: []byte{0x08, 0x01},
			want: traceScan{found: true},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			got := scanTraceByIDResponse(tc.body)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestScanTraceByIDResponseWrongWireTypes(t *testing.T) {
	for name, span := range map[string][]byte{
		"span id as varint":    {0x10, 0x01},
		"parent id as varint":  {0x20, 0x01},
		"start time as varint": {0x38, 0x01},
	} {
		t.Run(name, func(t *testing.T) {
			b := wrapField(1, wrapField(1, wrapField(2, wrapField(2, span))))
			got := scanTraceByIDResponse(b)
			require.False(t, got.ok)
			require.True(t, got.found)
		})
	}
}

func wrapField(num protowire.Number, b []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), b)
}

func TestScanTraceByIDResponseLastFieldWins(t *testing.T) {
	// two start times and two ids in one span. The last of each field counts, like for Unmarshal.
	span := []byte{}
	span = append(span, wrapField(2, spanID(1))...)
	span = append(span, wrapField(2, spanID(2))...)
	span = protowire.AppendFixed64(protowire.AppendTag(span, spanStartTimeField, protowire.Fixed64Type), 5)
	span = protowire.AppendFixed64(protowire.AppendTag(span, spanStartTimeField, protowire.Fixed64Type), 9)
	b := wrapField(1, wrapField(1, wrapField(2, wrapField(2, span))))

	got := scanTraceByIDResponse(b)
	require.True(t, got.ok)
	require.Equal(t, [][8]byte{idOf(2)}, got.spanIDs)
	require.Equal(t, uint64(9), got.minStart)

	var resp tempopb.TraceByIDResponse
	require.NoError(t, resp.Unmarshal(b))
	sp := resp.Trace.ResourceSpans[0].ScopeSpans[0].Spans[0]
	require.Equal(t, spanID(2), sp.SpanId)
	require.Equal(t, uint64(9), sp.StartTimeUnixNano)
}

// FuzzScanTraceByIDResponse checks that the scanner agrees with Unmarshal.
func FuzzScanTraceByIDResponse(f *testing.F) {
	for _, resp := range []*tempopb.TraceByIDResponse{
		{},
		{Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 3}},
		{Trace: testTrace(testSpan{id: 1, start: time.Unix(1_700_000_000, 0)}, testSpan{id: 2, parent: 1, start: time.Unix(1_700_000_001, 0)})},
		{Trace: testTrace(testSpan{id: 1}), Status: tempopb.PartialStatus_PARTIAL, Message: "m"},
	} {
		b, err := proto.Marshal(resp)
		require.NoError(f, err)
		f.Add(b)
	}
	f.Add([]byte{0x0b})
	f.Add([]byte{0x7b, 0x08, 0x01, 0x7c})
	f.Add([]byte(`{"trace":{}}`))

	f.Fuzz(func(t *testing.T, b []byte) {
		got := scanTraceByIDResponse(b) // must not panic

		var resp tempopb.TraceByIDResponse
		if err := resp.Unmarshal(b); err != nil {
			// whatever can't be unmarshalled is not part of the comparison, but a response that can't
			// be read must never be reported as a miss
			if !got.ok {
				require.True(t, got.found)
			}
			return
		}

		if !got.ok {
			return
		}

		var (
			wantSpans  int
			wantIDs    [][8]byte
			wantParent [][8]byte
			wantMin    uint64
		)
		for _, rs := range resp.GetTrace().GetResourceSpans() {
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					if wantSpans == 0 || sp.StartTimeUnixNano < wantMin {
						wantMin = sp.StartTimeUnixNano
					}
					wantSpans++
					if len(sp.SpanId) == 8 {
						wantIDs = append(wantIDs, [8]byte(sp.SpanId))
					}
					if len(sp.ParentSpanId) == 8 && [8]byte(sp.ParentSpanId) != ([8]byte{}) {
						wantParent = append(wantParent, [8]byte(sp.ParentSpanId))
					}
				}
			}
		}

		// a trace with data that Unmarshal drops is reported as found, which is safe
		if len(resp.GetTrace().GetResourceSpans()) > 0 {
			require.True(t, got.found)
		}
		require.Equal(t, resp.Status == tempopb.PartialStatus_PARTIAL, got.partial)
		require.Equal(t, wantSpans, got.spanCount)
		require.Equal(t, wantIDs, got.spanIDs)
		require.Equal(t, wantParent, got.parentIDs)
		if wantSpans > 0 {
			require.Equal(t, wantMin, got.minStart)
		}
	})
}

func BenchmarkScanTraceByIDResponse(b *testing.B) {
	for _, n := range []int{10, 10_000, 500_000} {
		spans := make([]*v1.Span, 0, n)
		for i := range n {
			var id, parent [8]byte
			copy(id[:], fmt.Sprintf("%08d", i))
			copy(parent[:], fmt.Sprintf("%08d", i/2))
			spans = append(spans, &v1.Span{
				SpanId: id[:], ParentSpanId: parent[:], Name: "operation", StartTimeUnixNano: uint64(1_700_000_000_000_000_000 + i),
				Attributes: nil,
			})
		}
		body, err := proto.Marshal(&tempopb.TraceByIDResponse{Trace: &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{ScopeSpans: []*v1.ScopeSpans{{Spans: spans}}}}}})
		require.NoError(b, err)

		b.Run(fmt.Sprintf("scan spans=%d", n), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				scanTraceByIDResponse(body)
			}
		})
		b.Run(fmt.Sprintf("unmarshal spans=%d", n), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				var resp tempopb.TraceByIDResponse
				if err := resp.Unmarshal(body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
