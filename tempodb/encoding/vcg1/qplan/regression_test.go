package qplan

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_trace "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

type regBytesReader []byte

func (b regBytesReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

func buildRegressionRequest(t *testing.T, traces []*vparquet5.Trace) *cg.Request {
	t.Helper()
	var buf bytes.Buffer
	w, err := cgtrace.NewWriter(&buf, cgtrace.Options{})
	require.NoError(t, err)
	for _, tr := range traces {
		require.NoError(t, w.Add(tr))
	}
	res, err := w.Close()
	require.NoError(t, err)
	rd, err := cg.OpenKnown(regBytesReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	require.NoError(t, err)
	q, err := rd.NewRequest(context.Background())
	require.NoError(t, err)
	return q
}

func makeRegressionTrace(seed uint64, service string, startNanos, durNanos uint64, status v1_trace.Status_StatusCode) *vparquet5.Trace {
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], seed)
	tr := utest.MakeTrace(1, id)
	for _, rs := range tr.ResourceSpans {
		var attrs []*v1.KeyValue
		for _, kv := range rs.Resource.Attributes {
			if kv.Key != "service.name" {
				attrs = append(attrs, kv)
			}
		}
		if service != "" {
			attrs = append(attrs, &v1.KeyValue{
				Key:   "service.name",
				Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: service}},
			})
		}
		rs.Resource.Attributes = attrs
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				sp.StartTimeUnixNano = startNanos
				sp.EndTimeUnixNano = startNanos + durNanos
				sp.Status = &v1_trace.Status{Code: status}
			}
		}
	}
	row, _ := vparquet5.NewTraceConverter().Convert(id, tr, nil)
	return row
}

func TestUnscopedServiceNameNilChecksResourceColumn(t *testing.T) {
	t1 := makeRegressionTrace(1, "api", 1_700_000_000_000_000_000, uint64(10*time.Millisecond), v1_trace.Status_STATUS_CODE_OK)
	t2 := makeRegressionTrace(2, "", 1_700_000_000_000_000_000, uint64(10*time.Millisecond), v1_trace.Status_STATUS_CODE_OK)
	q := buildRegressionRequest(t, []*vparquet5.Trace{t1, t2})

	cond := traceql.Condition{
		Attribute: traceql.Attribute{Name: "service.name", Scope: traceql.AttributeScopeNone},
		Op:        traceql.OpEqual,
		Operands:  traceql.Operands{traceql.NewStaticNil()},
	}
	resp, err := Fetch(context.Background(), q, traceql.FetchSpansRequest{
		AllConditions: true,
		Conditions: []traceql.Condition{
			cond,
			{Attribute: traceql.Attribute{Intrinsic: traceql.IntrinsicTraceID}, Op: traceql.OpNone},
		},
	})
	require.NoError(t, err)
	defer resp.Results.Close()

	var matched int
	for {
		ss, err := resp.Results.Next(context.Background())
		require.NoError(t, err)
		if ss == nil {
			break
		}
		matched++
		// Must only match t2 (empty service.name), never t1 ("api").
		require.Equal(t, t2.TraceID, ss.TraceID)
	}
	require.Equal(t, 1, matched)
}

func TestSpanStartTimeWithPrecisionFiltersOnSpStart(t *testing.T) {
	base := uint64(1_700_000_000_000_000_000)
	t1 := makeRegressionTrace(1, "api", base, uint64(10*time.Millisecond), v1_trace.Status_STATUS_CODE_OK)
	t2 := makeRegressionTrace(2, "api", base+uint64(120*time.Second), uint64(10*time.Millisecond), v1_trace.Status_STATUS_CODE_OK)
	q := buildRegressionRequest(t, []*vparquet5.Trace{t1, t2})

	cond := traceql.Condition{
		Attribute: traceql.Attribute{Intrinsic: traceql.IntrinsicSpanStartTime},
		Op:        traceql.OpGreaterEqual,
		Operands:  traceql.Operands{traceql.NewStaticInt(int(base + uint64(60*time.Second)))},
		Precision: 60 * time.Second,
	}
	resp, err := FetchSpans(context.Background(), q, traceql.FetchSpansRequest{
		Conditions: []traceql.Condition{cond},
	})
	require.NoError(t, err)
	defer resp.Results.Close()

	var count int
	for {
		sp, err := resp.Results.Next(context.Background())
		require.NoError(t, err)
		if sp == nil {
			break
		}
		count++
	}
	wantSpans := 0
	for _, rs := range t2.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			wantSpans += len(ss.Spans)
		}
	}
	require.Equal(t, wantSpans, count)
}

func TestDeduplicateScansPreservesDistinctVTypes(t *testing.T) {
	plan := CombineNode{
		Op: OpOr,
		Kids: []LogicalNode{
			KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "code", VTypes: []uint8{cg.VTStr}},
			KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "code", VTypes: []uint8{cg.VTInt}},
		},
	}
	got := DeduplicateScans(plan)
	comb, ok := got.(CombineNode)
	require.True(t, ok)
	require.Len(t, comb.Kids, 2)
}

func TestMergeAdjacentProjectsPreservesDistinctOutTags(t *testing.T) {
	inner := ProjectNode{
		Table: cgtrace.TSpans,
		Items: []ProjectItem{{Kind: SourceColumn, Table: cgtrace.TSpans, Col: cgtrace.SpName, OutTag: "a"}},
		Child: ScanAllNode{Table: cgtrace.TSpans},
	}
	outer := ProjectNode{
		Table: cgtrace.TSpans,
		Items: []ProjectItem{{Kind: SourceColumn, Table: cgtrace.TSpans, Col: cgtrace.SpName, OutTag: "b"}},
		Child: inner,
	}
	got := MergeAdjacentProjects(outer).(ProjectNode)
	require.Len(t, got.Items, 2)
}

func TestFetchTagValuesSingleConditionAndMetricsCallbackOnce(t *testing.T) {
	base := uint64(1_700_000_000_000_000_000)
	t1 := makeRegressionTrace(1, "api", base, uint64(5*time.Millisecond), v1_trace.Status_STATUS_CODE_OK)
	t2 := makeRegressionTrace(2, "db", base, uint64(500*time.Millisecond), v1_trace.Status_STATUS_CODE_ERROR)
	q := buildRegressionRequest(t, []*vparquet5.Trace{t1, t2})

	// Single real filter condition must NOT be bypassed to unfiltered.
	var vals []string
	var metricCalls int
	err := FetchTagValues(context.Background(), q, traceql.FetchTagValuesRequest{
		TagName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
		ConditionGroups: [][]traceql.Condition{{
			{
				Attribute: traceql.Attribute{Intrinsic: traceql.IntrinsicDuration},
				Op:        traceql.OpGreater,
				Operands:  traceql.Operands{traceql.NewStaticDuration(100 * time.Millisecond)},
			},
		}},
	}, func(v traceql.Static) bool {
		vals = append(vals, v.EncodeToString(false))
		return false
	}, func(uint64) {
		metricCalls++
	})
	require.NoError(t, err)
	require.Equal(t, 1, metricCalls)
	require.NotEmpty(t, vals)
	for _, v := range vals {
		require.Equal(t, "db", v)
	}

	// Unfiltered fallback (only OpNone condition) must invoke metricsCallback exactly once.
	metricCalls = 0
	err = FetchTagValues(context.Background(), q, traceql.FetchTagValuesRequest{
		TagName: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
		ConditionGroups: [][]traceql.Condition{{
			{
				Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
				Op:        traceql.OpNone,
			},
		}},
	}, func(traceql.Static) bool { return false }, func(uint64) { metricCalls++ })
	require.NoError(t, err)
	require.Equal(t, 1, metricCalls)

	// Same for FetchTagNames unfiltered fallback.
	metricCalls = 0
	err = FetchTagNames(context.Background(), q, traceql.FetchTagsRequest{
		Scope: traceql.AttributeScopeResource,
		ConditionGroups: [][]traceql.Condition{{
			{
				Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
				Op:        traceql.OpNone,
			},
		}},
	}, func(string, traceql.AttributeScope) bool { return false }, func(uint64) { metricCalls++ })
	require.NoError(t, err)
	require.Equal(t, 1, metricCalls)
}

func TestPutSpansetDoesNotClearSharedServiceStats(t *testing.T) {
	shared := map[string]traceql.ServiceStats{
		"api": {SpanCount: 3, ErrorCount: 1},
	}
	ss := getSpanset()
	ss.ServiceStats = shared
	putSpanset(ss)

	require.Len(t, shared, 1)
	require.Equal(t, uint32(3), shared["api"].SpanCount)
}

func TestPruneByZoneMapsPrunesAllNullOnExists(t *testing.T) {
	// SpParentSpanID is null for connected spans; a page with all nulls should be pruned for EXISTS (Pred == nil).
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], 1)
	tr := utest.MakeTrace(1, id)
	for _, rs := range tr.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				sp.ParentSpanId = nil
			}
		}
	}
	row, _ := vparquet5.NewTraceConverter().Convert(id, tr, nil)
	q := buildRegressionRequest(t, []*vparquet5.Trace{row})

	col, err := q.Column(cgtrace.TSpans, cgtrace.SpParentSpanID)
	require.NoError(t, err)
	require.True(t, col.AllNull(0), "expected root spans to have all-null SpParentSpanID")

	scan := PhysicalColumnScan{
		Table:    cgtrace.TSpans,
		Col:      cgtrace.SpParentSpanID,
		Pages:    []int{0},
		Interval: cg.Interval{Lo: 0, Hi: q.Rows(cgtrace.TSpans)},
		Pred:     nil, // EXISTS
	}
	pruned, err := PruneByZoneMaps(scan, q)
	require.NoError(t, err)
	_, isEmpty := pruned.(PhysicalEmpty)
	require.True(t, isEmpty)
}
