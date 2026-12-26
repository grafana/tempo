package cgtrace_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_trace "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/util"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

type bytesRangeReader []byte

func (b bytesRangeReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

type testTrace struct {
	id    common.ID
	trace *tempopb.Trace
}

func richAttrs(seed int) []*v1.KeyValue {
	return []*v1.KeyValue{
		{Key: "k_str", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "hello"}}},
		{Key: "k_int", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(seed * 10)}}},
		{Key: "k_dbl", Value: &v1.AnyValue{Value: &v1.AnyValue_DoubleValue{DoubleValue: float64(seed) + 0.25}}},
		{Key: "k_bool", Value: &v1.AnyValue{Value: &v1.AnyValue_BoolValue{BoolValue: seed%2 == 0}}},
		{Key: "k_str_arr", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
			{Value: &v1.AnyValue_StringValue{StringValue: "a"}},
			{Value: &v1.AnyValue_StringValue{StringValue: "b"}},
		}}}}},
		{Key: "k_int_arr", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
			{Value: &v1.AnyValue_IntValue{IntValue: 1}},
			{Value: &v1.AnyValue_IntValue{IntValue: 2}},
		}}}}},
		{Key: "k_dbl_arr", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
			{Value: &v1.AnyValue_DoubleValue{DoubleValue: 1.5}},
			{Value: &v1.AnyValue_DoubleValue{DoubleValue: 2.5}},
		}}}}},
		{Key: "k_bool_arr", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{Values: []*v1.AnyValue{
			{Value: &v1.AnyValue_BoolValue{BoolValue: true}},
			{Value: &v1.AnyValue_BoolValue{BoolValue: false}},
		}}}}},
		{Key: "k_empty_arr", Value: &v1.AnyValue{Value: &v1.AnyValue_ArrayValue{ArrayValue: &v1.ArrayValue{}}}},
		{Key: "k_kvlist", Value: &v1.AnyValue{Value: &v1.AnyValue_KvlistValue{KvlistValue: &v1.KeyValueList{Values: []*v1.KeyValue{
			{Key: "nested", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "val"}}},
		}}}}},
		{Key: "k_empty", Value: &v1.AnyValue{}},
	}
}

func makeTestTraces(count int) []testTrace {
	traces := make([]testTrace, count)
	for i := 0; i < count; i++ {
		id := make([]byte, 16)
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		trace := utest.MakeTrace(2, id)
		for _, resSpans := range trace.ResourceSpans {
			resSpans.Resource.Attributes = append(resSpans.Resource.Attributes, richAttrs(i)...)
			for _, scopeSpans := range resSpans.ScopeSpans {
				scopeSpans.Scope.Attributes = append(scopeSpans.Scope.Attributes,
					&v1.KeyValue{Key: "scope_flag", Value: &v1.AnyValue{Value: &v1.AnyValue_BoolValue{BoolValue: true}}},
				)
				for _, span := range scopeSpans.Spans {
					span.Attributes = append(span.Attributes, richAttrs(i)...)
					span.Events = append(span.Events, &v1_trace.Span_Event{
						TimeUnixNano: span.StartTimeUnixNano + 100,
						Name:         "retry",
						Attributes:   richAttrs(i),
					})
					span.Links = append(span.Links, &v1_trace.Span_Link{
						TraceId:    id,
						SpanId:     span.SpanId,
						TraceState: "state=1",
						Attributes: []*v1.KeyValue{
							{Key: "link_id", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(i)}}},
						},
					})
				}
			}
		}
		traces[i] = testTrace{id: id, trace: trace}
	}
	sort.Slice(traces, func(i, j int) bool {
		return bytes.Compare(util.PadTraceIDTo16Bytes(traces[i].id), util.PadTraceIDTo16Bytes(traces[j].id)) < 0
	})
	return traces
}

func buildTestBlock(t *testing.T, count int) ([]byte, []testTrace, []*vparquet5.Trace) {
	t.Helper()
	traces := makeTestTraces(count)
	converter := vparquet5.NewTraceConverter()
	rows := make([]*vparquet5.Trace, len(traces))

	var buf bytes.Buffer
	writer, err := cgtrace.NewWriter(&buf, cgtrace.Options{
		PageBytes:     8 << 10,
		AttrPageBytes: 16 << 10,
		ChunkBytes:    64 << 10,
	})
	require.NoError(t, err)
	for i, item := range traces {
		row, _ := converter.Convert(item.id, item.trace, nil)
		rows[i] = row
		require.NoError(t, writer.Add(row))
	}
	require.Greater(t, writer.BufferedBytes(), 0)
	result, err := writer.Close()
	require.NoError(t, err)
	require.Equal(t, uint32(count), result.Traces)
	require.Equal(t, uint64(buf.Len()), result.Size)
	return buf.Bytes(), traces, rows
}

func TestWriterAndFindTraceByID(t *testing.T) {
	raw, traces, _ := buildTestBlock(t, 60)
	ctx := context.Background()

	reader, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	defer reader.Close()

	for i := 0; i < len(traces); i += 5 {
		wantID := util.PadTraceIDTo16Bytes(traces[i].id)
		gotTrace, stats, err := cgtrace.FindTraceByID(ctx, reader, wantID)
		require.NoError(t, err)
		require.NotNil(t, gotTrace, "trace %d not found", i)
		require.Greater(t, stats.Requests, int64(0))

		wantSpans, gotSpans := 0, 0
		for _, resSpans := range traces[i].trace.ResourceSpans {
			for _, scopeSpans := range resSpans.ScopeSpans {
				wantSpans += len(scopeSpans.Spans)
			}
		}
		for _, resSpans := range gotTrace.ResourceSpans {
			for _, scopeSpans := range resSpans.ScopeSpans {
				gotSpans += len(scopeSpans.Spans)
				for _, span := range scopeSpans.Spans {
					require.Equal(t, wantID, span.TraceId)
					require.NotEmpty(t, span.Events)
					require.NotEmpty(t, span.Links)
					attrMap := map[string]*v1.AnyValue{}
					for _, kv := range span.Attributes {
						attrMap[kv.Key] = kv.Value
					}
					require.Equal(t, "hello", attrMap["k_str"].GetStringValue())
					require.Equal(t, int64(i*10), attrMap["k_int"].GetIntValue())
					require.InDelta(t, float64(i)+0.25, attrMap["k_dbl"].GetDoubleValue(), 1e-9)
					require.Equal(t, i%2 == 0, attrMap["k_bool"].GetBoolValue())
					require.Len(t, attrMap["k_str_arr"].GetArrayValue().GetValues(), 2)
					require.Len(t, attrMap["k_int_arr"].GetArrayValue().GetValues(), 2)
					require.Len(t, attrMap["k_dbl_arr"].GetArrayValue().GetValues(), 2)
					require.Len(t, attrMap["k_bool_arr"].GetArrayValue().GetValues(), 2)
					require.Empty(t, attrMap["k_empty_arr"].GetArrayValue().GetValues())
				}
			}
		}
		require.Equal(t, wantSpans, gotSpans)
	}

	missing, _, err := cgtrace.FindTraceByID(ctx, reader, make([]byte, 16))
	require.NoError(t, err)
	require.Nil(t, missing)
}

func TestTraceIteratorRoundTrip(t *testing.T) {
	raw, _, rows := buildTestBlock(t, 60)
	ctx := context.Background()

	reader, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	defer reader.Close()

	request, err := reader.NewRequest(ctx)
	require.NoError(t, err)

	iter := cgtrace.NewTraceIterator(reader, request.F)
	defer iter.Close()

	for i, want := range rows {
		id, err := iter.Peek(ctx)
		require.NoError(t, err)
		require.Equal(t, want.TraceID, id)

		if i%11 == 0 {
			require.NoError(t, iter.Skip(ctx))
			continue
		}
		got, err := iter.Next(ctx)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, want.TraceID, got.TraceID)
		require.Equal(t, want.RootServiceName, got.RootServiceName)
		require.Equal(t, want.RootSpanName, got.RootSpanName)
		require.Equal(t, len(want.ResourceSpans), len(got.ResourceSpans))
		require.Equal(t, len(want.ServiceStats), len(got.ServiceStats))
		require.NotEmpty(t, got.ResourceSpans[0].ScopeSpans[0].Spans[0].Events)
		require.NotEmpty(t, got.ResourceSpans[0].ScopeSpans[0].Spans[0].Links)
	}

	require.Greater(t, iter.Stats().Requests, int64(0))
	endID, err := iter.Peek(ctx)
	require.NoError(t, err)
	require.Nil(t, endID)
	endTrace, err := iter.Next(ctx)
	require.NoError(t, err)
	require.Nil(t, endTrace)
}

func TestQueryHelpersAndWriterErrors(t *testing.T) {
	raw, _, _ := buildTestBlock(t, 60)
	ctx := context.Background()

	reader, err := cg.Open(ctx, bytesRangeReader(raw), int64(len(raw)))
	require.NoError(t, err)
	defer reader.Close()

	request, err := reader.NewRequest(ctx)
	require.NoError(t, err)

	// LoadSemiZones, EntryRange, ElemRange (including empty/out-of-range hulls).
	semiZones, err := cgtrace.LoadSemiZones(request.F)
	require.NoError(t, err)
	entryLo, entryHi, _ := semiZones.EntryRange(cgtrace.LSpan, 0, 5)
	require.Less(t, entryLo, entryHi)
	elemLo, elemHi, _ := semiZones.ElemRange(cgtrace.LSpan, entryLo, entryHi)
	require.Less(t, elemLo, elemHi)
	emptyLo, emptyHi, _ := semiZones.EntryRange(cgtrace.LSpan, 5, 5)
	require.Equal(t, emptyLo, emptyHi)
	pastLo, pastHi, _ := semiZones.EntryRange(cgtrace.LSpan, 999999, 1000000)
	require.Equal(t, pastLo, pastHi)

	// SortedBounds on row-major AtRow and ElAttrRow (including empty / out-of-range).
	bounds, err := cgtrace.SortedBounds(ctx, request, cgtrace.AttrsTable(cgtrace.LSpan), cg.AtRow, cg.Interval{Lo: 2, Hi: 10})
	require.NoError(t, err)
	require.Less(t, bounds.Lo, bounds.Hi)
	emptyBounds, err := cgtrace.SortedBounds(ctx, request, cgtrace.AttrsTable(cgtrace.LSpan), cg.AtRow, cg.Interval{Lo: 5, Hi: 5})
	require.NoError(t, err)
	require.Equal(t, emptyBounds.Lo, emptyBounds.Hi)

	// TableName valid and out-of-range.
	require.Equal(t, "traces", cgtrace.TableName(cgtrace.TTraces))
	require.Equal(t, "", cgtrace.TableName(999))

	// Writer errors: out-of-order trace IDs and double-Close / post-Close Add.
	traces := makeTestTraces(2)
	conv := vparquet5.NewTraceConverter()
	r0, _ := conv.Convert(traces[0].id, traces[0].trace, nil)
	r1, _ := conv.Convert(traces[1].id, traces[1].trace, nil)
	var buf bytes.Buffer
	w, err := cgtrace.NewWriter(&buf, cgtrace.Options{})
	require.NoError(t, err)
	require.NoError(t, w.Add(r1))
	require.Error(t, w.Add(r0)) // out of order
	_, err = w.Close()
	require.NoError(t, err)
	_, err = w.Close()
	require.Error(t, err)
	require.Error(t, w.Add(r1))
}

type memBackendReader struct {
	backend.Reader
	data []byte
}

func (m memBackendReader) ReadRange(_ context.Context, _ string, _ uuid.UUID, _ string, off uint64, dst []byte, _ *backend.CacheInfo) error {
	copy(dst, m.data[off:off+uint64(len(dst))])
	return nil
}

func TestBackendRangeReader(t *testing.T) {
	br := cgtrace.BackendRangeReader{
		R:       memBackendReader{data: []byte("hello world")},
		Name:    cgtrace.ObjectName,
		BlockID: uuid.New(),
	}
	dst := make([]byte, 5)
	require.NoError(t, br.ReadRange(context.Background(), 6, dst))
	require.Equal(t, "world", string(dst))
}
