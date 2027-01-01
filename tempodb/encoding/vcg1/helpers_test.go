package vcg1_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sort"

	"github.com/gogo/protobuf/proto"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_trace "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/util"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

type testTrace struct {
	ID    []byte
	Trace *tempopb.Trace
}

type testTraceIter struct {
	traces []testTrace
	index  int
}

func (iter *testTraceIter) Next(context.Context) (common.ID, *tempopb.Trace, error) {
	if iter.index >= len(iter.traces) {
		return nil, nil, nil
	}
	item := iter.traces[iter.index]
	iter.index++
	return item.ID, item.Trace, nil
}

func (iter *testTraceIter) Close() {}

// makeTestTraces generates n deterministic sorted traces using Tempo's pkg/util/test.MakeTrace,
// enriched with resource, scope, span, event, and link attributes for parity testing.
func makeTestTraces(count int, seed int64) []testTrace {
	traces := make([]testTrace, count)
	for i := 0; i < count; i++ {
		id := make([]byte, 16)
		binary.BigEndian.PutUint64(id[:8], uint64(seed+1))
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		tr := utest.MakeTrace(1, id)
		for _, rs := range tr.ResourceSpans {
			rs.Resource.Attributes = append(rs.Resource.Attributes,
				&v1.KeyValue{Key: "cluster", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: fmt.Sprintf("cluster-%d", i%3)}}},
				&v1.KeyValue{Key: "process.pid", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(1000 + i%10)}}},
			)
			for _, ss := range rs.ScopeSpans {
				if ss.Scope != nil {
					ss.Scope.Attributes = append(ss.Scope.Attributes,
						&v1.KeyValue{Key: "scope.env", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: fmt.Sprintf("senv-%d", i%2)}}},
					)
				}
				for _, sp := range ss.Spans {
					sp.Attributes = append(sp.Attributes,
						&v1.KeyValue{Key: "http.route", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: fmt.Sprintf("/v1/item/%d", i%5)}}},
						&v1.KeyValue{Key: "http.method", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "GET"}}},
						&v1.KeyValue{Key: "blockSize", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(i % 7)}}},
						&v1.KeyValue{Key: "sampled", Value: &v1.AnyValue{Value: &v1.AnyValue_BoolValue{BoolValue: i%2 == 0}}},
						&v1.KeyValue{Key: "ratio", Value: &v1.AnyValue{Value: &v1.AnyValue_DoubleValue{DoubleValue: float64(i%5) + 0.5}}},
					)
					sp.Events = append(sp.Events, &v1_trace.Span_Event{
						TimeUnixNano: sp.StartTimeUnixNano + 10,
						Name:         "retry",
						Attributes: []*v1.KeyValue{
							{Key: "exception.type", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: fmt.Sprintf("err-%d", i%3)}}},
						},
					})
					sp.Links = append(sp.Links, &v1_trace.Span_Link{
						TraceId: id,
						SpanId:  sp.SpanId,
						Attributes: []*v1.KeyValue{
							{Key: "link.ref", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "follows"}}},
						},
					})
				}
			}
		}
		traces[i] = testTrace{ID: util.PadTraceIDTo16Bytes(id), Trace: tr}
	}
	sort.Slice(traces, func(i, j int) bool { return bytes.Compare(traces[i].ID, traces[j].ID) < 0 })
	return traces
}

// canonicalTrace marshals tr after sorting every attribute list so vCG1 and vParquet5 traces
// can be compared byte-for-byte regardless of attribute ordering.
func canonicalTrace(tr *tempopb.Trace) []byte {
	if tr == nil {
		return nil
	}
	cloned := proto.Clone(tr).(*tempopb.Trace)
	sortAttrs := func(attrs []*v1.KeyValue) {
		sort.SliceStable(attrs, func(i, j int) bool {
			if attrs[i].Key != attrs[j].Key {
				return attrs[i].Key < attrs[j].Key
			}
			return attrs[i].Value.String() < attrs[j].Value.String()
		})
	}
	for _, rs := range cloned.ResourceSpans {
		if rs.Resource != nil {
			sortAttrs(rs.Resource.Attributes)
		}
		for _, ss := range rs.ScopeSpans {
			if ss.Scope != nil {
				sortAttrs(ss.Scope.Attributes)
			}
			for _, sp := range ss.Spans {
				sortAttrs(sp.Attributes)
				for _, ev := range sp.Events {
					sortAttrs(ev.Attributes)
				}
				for _, ln := range sp.Links {
					sortAttrs(ln.Attributes)
				}
			}
		}
	}
	raw, err := cloned.Marshal()
	if err != nil {
		panic(err)
	}
	return raw
}
