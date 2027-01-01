package qplan_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_trace "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	utest "github.com/grafana/tempo/v3/pkg/util/test"
	cg "github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgfile"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/cgtrace"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1/qplan"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

type bytesRangeReader []byte

func (b bytesRangeReader) ReadRange(_ context.Context, off int64, dst []byte) error {
	copy(dst, b[off:off+int64(len(dst))])
	return nil
}

type intEqPred int64

func (p intEqPred) String() string { return fmt.Sprintf("== %d", p) }
func (p intEqPred) MatchZone(z cg.Zone) bool {
	return z.Kind != cg.ZoneInt || (int64(p) >= z.Min && int64(p) <= z.Max)
}
func (p intEqPred) MatchInt(v int64) bool    { return v == int64(p) }
func (p intEqPred) MatchBytes([]byte) bool   { return false }
func (p intEqPred) MatchDouble(float64) bool { return false }
func (p intEqPred) MatchBool(bool) bool      { return false }

type strEqPred string

func (p strEqPred) String() string           { return fmt.Sprintf("== %q", string(p)) }
func (p strEqPred) MatchZone(cg.Zone) bool   { return true }
func (p strEqPred) MatchInt(int64) bool      { return false }
func (p strEqPred) MatchBytes(v []byte) bool { return string(v) == string(p) }
func (p strEqPred) MatchDouble(float64) bool { return false }
func (p strEqPred) MatchBool(bool) bool      { return false }

func TestLogicalOptimizerRules(t *testing.T) {
	// Nested AND + duplicate leaf + ScopeLift(event -> spans, KeyMajorFilter) + selectivity ordering.
	raw := qplan.CombineNode{
		Op: qplan.OpAnd,
		Kids: []qplan.LogicalNode{
			qplan.ScanAllNode{Table: cgtrace.TSpans},
			qplan.CombineNode{
				Op: qplan.OpAnd,
				Kids: []qplan.LogicalNode{
					qplan.ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpDuration, Pred: intEqPred(100)},
					qplan.ColumnFilterNode{Table: cgtrace.TSpans, Col: cgtrace.SpDuration, Pred: intEqPred(100)}, // duplicate
					qplan.ScopeLiftNode{
						FromTable: cgtrace.TEvents,
						ToTable:   cgtrace.TSpans,
						Child:     qplan.KeyMajorFilterNode{Table: cgtrace.TEvents, Key: "attempt", Pred: intEqPred(1)},
					},
				},
			},
		},
	}

	opt := qplan.Optimize(raw)
	got := qplan.Explain(opt)
	want := `Combine(AND)
  KeyMajorFilter(events.attempt, == 1, carry->spans)
  ColumnFilter(spans.duration, == 100)
  ScanAll(spans)`
	require.Equal(t, want, got)

	// Empty propagation through AND and ScopeLift.
	withEmpty := qplan.CombineNode{
		Op: qplan.OpAnd,
		Kids: []qplan.LogicalNode{
			qplan.ScanAllNode{Table: cgtrace.TSpans},
			qplan.ScopeLiftNode{FromTable: cgtrace.TEvents, ToTable: cgtrace.TSpans, Child: qplan.EmptyNode{}},
		},
	}
	require.Equal(t, "Empty", qplan.Explain(qplan.Optimize(withEmpty)))
}

func TestPhysicalBindAndExecute(t *testing.T) {
	// Build a real CG tracing block with 20 traces.
	type item struct {
		id    []byte
		trace *vparquet5.Trace
	}
	conv := vparquet5.NewTraceConverter()
	items := make([]item, 20)
	for i := 0; i < 20; i++ {
		id := make([]byte, 16)
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		tr := utest.MakeTrace(1, id)
		for _, rs := range tr.ResourceSpans {
			rs.Resource.Attributes = append(rs.Resource.Attributes, &v1.KeyValue{
				Key:   "env",
				Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: fmt.Sprintf("env-%d", i%3)}},
			})
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					sp.Attributes = append(sp.Attributes, &v1.KeyValue{
						Key:   "code",
						Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(200 + i)}},
					})
					sp.Events = append(sp.Events, &v1_trace.Span_Event{
						TimeUnixNano: sp.StartTimeUnixNano + 10,
						Name:         "retry",
						Attributes: []*v1.KeyValue{
							{Key: "attempt", Value: &v1.AnyValue{Value: &v1.AnyValue_IntValue{IntValue: int64(i % 2)}}},
						},
					})
				}
			}
		}
		row, _ := conv.Convert(id, tr, nil)
		items[i] = item{id: util.PadTraceIDTo16Bytes(id), trace: row}
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].id, items[j].id) < 0 })

	var buf bytes.Buffer
	w, err := cgtrace.NewWriter(&buf, cgtrace.Options{PageBytes: 4 << 10})
	require.NoError(t, err)
	for _, it := range items {
		require.NoError(t, w.Add(it.trace))
	}
	res, err := w.Close()
	require.NoError(t, err)

	ctx := context.Background()
	rd, err := cg.OpenKnown(bytesRangeReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	require.NoError(t, err)
	defer rd.Close()
	req, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	var all [7]cg.Interval
	for tbl := 0; tbl < 7; tbl++ {
		all[tbl] = cg.Interval{Lo: 0, Hi: req.Rows(tbl)}
	}

	// 1. Missing key -> PhysicalEmpty with 0 data waves.
	missingPlan := qplan.Optimize(qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "nonexistent", Pred: intEqPred(1)})
	physMissing, err := qplan.Bind(missingPlan, req, all)
	require.NoError(t, err)
	_, isEmpty := physMissing.(qplan.PhysicalEmpty)
	require.True(t, isEmpty)
	rows, err := qplan.Execute(ctx, req, physMissing)
	require.NoError(t, err)
	require.Empty(t, rows)

	// 2. Zone-pruned key-major int run (code == 999999 outside 200..219) -> PhysicalEmpty.
	prunedPlan := qplan.Optimize(qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "code", Pred: intEqPred(999999)})
	physPruned, err := qplan.Bind(prunedPlan, req, all)
	require.NoError(t, err)
	_, isEmpty = physPruned.(qplan.PhysicalEmpty)
	require.True(t, isEmpty)

	// 3. Combined AND: resource.env == "env-0" (via carry shortcut) AND span.code == 203 AND event.attempt == 1 (via carry shortcut).
	// Notice trace i=3 has i%3==0 ("env-0"), code==203, i%2==1 (attempt==1).
	combo := qplan.Optimize(qplan.CombineNode{
		Op: qplan.OpAnd,
		Kids: []qplan.LogicalNode{
			qplan.ScopeLiftNode{
				FromTable: cgtrace.TResources,
				ToTable:   cgtrace.TSpans,
				Child:     qplan.KeyMajorFilterNode{Table: cgtrace.TResources, Key: "env", Pred: strEqPred("env-0")},
			},
			qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "code", Pred: intEqPred(203)},
			qplan.ScopeLiftNode{
				FromTable: cgtrace.TEvents,
				ToTable:   cgtrace.TSpans,
				Child:     qplan.KeyMajorFilterNode{Table: cgtrace.TEvents, Key: "attempt", Pred: intEqPred(1)},
			},
		},
	})
	physCombo, err := qplan.Bind(combo, req, all)
	require.NoError(t, err)
	wavesBefore := req.Stats().Waves
	matchedSpans, err := qplan.Execute(ctx, req, physCombo)
	require.NoError(t, err)
	require.NotEmpty(t, matchedSpans)
	// Executed in 1 single coalesced wave across resource, span, and event key-major runs!
	require.Equal(t, wavesBefore+1, req.Stats().Waves)

	// 4. Unified Pass 1 (Filter) + Pass 2 (Project) -> columnar Batch via ExecuteBatch:
	//    filter by span.code == 205 (Wave 1), project spans.name + spans.start ONLY for matches (Wave 2),
	//    returning a dense columnar *qplan.Batch decoupled from traceql.Span.
	req2, err := rd.NewRequest(ctx)
	require.NoError(t, err)
	projPlan := qplan.Optimize(qplan.ProjectNode{
		Items: []qplan.ProjectItem{
			{Kind: qplan.SourceColumn, Table: cgtrace.TSpans, Col: cgtrace.SpName, OutTag: "name"},
			{Kind: qplan.SourceColumn, Table: cgtrace.TSpans, Col: cgtrace.SpStart, OutTag: "start"},
		},
		Child: qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "code", Pred: intEqPred(205)},
	})
	physProj, err := qplan.Bind(projPlan, req2, all)
	require.NoError(t, err)
	wavesBefore2 := req2.Stats().Waves
	batch, err := qplan.ExecuteBatch(ctx, req2, physProj)
	require.NoError(t, err)
	require.Greater(t, batch.Len(), 0)
	// Exactly 2 waves: Wave 1 (filter key-major run) + Wave 2 (project spans.name + spans.start).
	require.Equal(t, wavesBefore2+2, req2.Stats().Waves)
	nameVec := batch.FindCol("name").Vec
	startVec := batch.FindCol("start").Vec
	require.NotNil(t, nameVec)
	require.NotNil(t, startVec)
	for i := 0; i < batch.Len(); i++ {
		require.True(t, nameVec.Valid[i])
		require.NotEmpty(t, nameVec.Bytes[i])
		require.True(t, startVec.Valid[i])
		require.Greater(t, startVec.Ints[i], int64(0))
	}
}

// TestEndToEndSelectQuery verifies the exact 4-step pipeline:
//  1. Build plan tree
//  2. Optimize based on rules
//  3. Execute -> columnar *qplan.Batch
//  4. Serialize to expected output structure
//
// for `{ resource.service.name = "a" && span.x = "b" } | select(span.name, resource.service.env)`.
func TestEndToEndSelectQuery(t *testing.T) {
	conv := vparquet5.NewTraceConverter()
	type item struct {
		id    []byte
		trace *vparquet5.Trace
	}
	items := make([]item, 10)
	for i := 0; i < 10; i++ {
		id := make([]byte, 16)
		binary.BigEndian.PutUint64(id[8:], uint64(i+1))
		tr := utest.MakeTrace(1, id)
		svc := "other"
		if i%2 == 0 {
			svc = "a"
		}
		env := fmt.Sprintf("prod-%d", i)
		for _, rs := range tr.ResourceSpans {
			// Override service.name and add resource.service.env.
			var kept []*v1.KeyValue
			for _, kv := range rs.Resource.Attributes {
				if kv.Key != "service.name" {
					kept = append(kept, kv)
				}
			}
			kept = append(kept,
				&v1.KeyValue{Key: "service.name", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: svc}}},
				&v1.KeyValue{Key: "service.env", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: env}}},
			)
			rs.Resource.Attributes = kept
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					xVal := "no"
					if i == 4 {
						xVal = "b"
					}
					sp.Attributes = append(sp.Attributes, &v1.KeyValue{
						Key:   "x",
						Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: xVal}},
					})
				}
			}
		}
		row, _ := conv.Convert(id, tr, nil)
		items[i] = item{id: util.PadTraceIDTo16Bytes(id), trace: row}
	}
	sort.Slice(items, func(i, j int) bool { return bytes.Compare(items[i].id, items[j].id) < 0 })

	var buf bytes.Buffer
	w, err := cgtrace.NewWriter(&buf, cgtrace.Options{PageBytes: 4 << 10})
	require.NoError(t, err)
	for _, it := range items {
		require.NoError(t, w.Add(it.trace))
	}
	res, err := w.Close()
	require.NoError(t, err)

	ctx := context.Background()
	rd, err := cg.OpenKnown(bytesRangeReader(buf.Bytes()), int64(res.Size), res.FooterLen)
	require.NoError(t, err)
	defer rd.Close()
	req, err := rd.NewRequest(ctx)
	require.NoError(t, err)

	// Step 1 + 2: Build logical plan tree & optimize based on rules.
	traceQLRequest := traceql.FetchSpansRequest{
		AllConditions: true,
		Conditions: []traceql.Condition{
			{
				Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
				Op:        traceql.OpEqual,
				Operands:  []traceql.Static{traceql.NewStaticString("a")},
			},
			{
				Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "x"),
				Op:        traceql.OpEqual,
				Operands:  []traceql.Static{traceql.NewStaticString("b")},
			},
		},
		SecondPassConditions: []traceql.Condition{
			{Attribute: traceql.NewIntrinsic(traceql.IntrinsicName), Op: traceql.OpNone},
			{Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.env"), Op: traceql.OpNone},
		},
	}
	logical := qplan.BuildLogicalPlan(traceQLRequest)
	require.Equal(t, "Project(resources.service_name, spans.x, spans.name, resources.service.env)\n  Combine(AND)\n    KeyMajorFilter(spans.x, = [`b`])\n    ScopeLift(resources -> spans)\n      ColumnFilter(resources.service_name, = [`a`])", qplan.Explain(logical))

	// Step 3: Bind to request & execute -> columnar *qplan.Batch.
	var all [7]cg.Interval
	for tbl := 0; tbl < 7; tbl++ {
		all[tbl] = cg.Interval{Lo: 0, Hi: req.Rows(tbl)}
	}
	phys, err := qplan.Bind(logical, req, all)
	require.NoError(t, err)
	require.Equal(t, "PhysicalProject([resources.service_name, spans.x(1 runs), spans.name, resources.service.env(1 runs)])\n  PhysicalFetch(cols=[resources.service_name(1p), resources.first_span(1p)], keyMajorRuns=[spans.x(1r)])\n    PhysicalCombine(AND, algorithm=MergeIntersect)\n      PhysicalKeyMajorScan(spans.x, runs=1, algorithm=KeyMajorScan, = [`b`])\n      PhysicalScopeLift(resources -> spans, algorithm=OffsetLiftJoin, offsets=[resources.first_span])\n        PhysicalColumnScan(resources.service_name, pages=1, = [`a`])", qplan.ExplainPhysical(phys))
	batch, err := qplan.ExecuteBatch(ctx, req, phys)
	require.NoError(t, err)
	require.Greater(t, batch.Len(), 0)

	// Step 4: Serialize columnar Batch to expected caller output structure via Batch.Columns.
	type projectedSpan struct {
		name string
		env  string
	}
	nameVec := batch.Columns[2].Vec
	envEntries := batch.Columns[3].Attrs
	envByRow := make(map[int]string, len(envEntries))
	for _, e := range envEntries {
		envByRow[e.RowIdx] = string(e.Bytes)
	}
	out := make([]projectedSpan, batch.Len())
	for i := 0; i < batch.Len(); i++ {
		out[i] = projectedSpan{
			name: string(nameVec.Bytes[i]),
			env:  envByRow[i],
		}
	}
	for _, sp := range out {
		require.NotEmpty(t, sp.name)
		require.Equal(t, "prod-4", sp.env)
	}

	// Verify ExecuteWindowed produces the exact same rows across bounded windows with eviction.
	reqW, err := rd.NewRequest(ctx)
	require.NoError(t, err)
	var windowedRows []uint32
	err = qplan.ExecuteWindowed(ctx, reqW, logical, func(b *qplan.Batch) (bool, error) {
		windowedRows = append(windowedRows, b.Rows...)
		return false, nil
	})
	require.NoError(t, err)
	require.Equal(t, batch.Rows, windowedRows)

	// Verify RewriteNotExists + PruneMissingKeys: NOT EXISTS on an absent key simplifies to
	// PhysicalScanAll with 0 data I/O!
	absentNotExists := qplan.Optimize(qplan.KeyMajorFilterNode{
		Table:     cgtrace.TSpans,
		Key:       "never-present",
		NotExists: true,
	})
	physAbsent, err := qplan.Bind(absentNotExists, req, all)
	require.NoError(t, err)
	_, isScanAll := physAbsent.(qplan.PhysicalScanAll)
	require.True(t, isScanAll, "got: %s", qplan.ExplainPhysical(physAbsent))

	// Verify NOT EXISTS on a present key executes MergeDiff cleanly.
	presentNotExists := qplan.Optimize(qplan.KeyMajorFilterNode{
		Table:     cgtrace.TSpans,
		Key:       "x",
		NotExists: true,
	})
	physPresentNE, err := qplan.Bind(presentNotExists, req, all)
	require.NoError(t, err)
	neRows, err := qplan.Execute(ctx, req, physPresentNE)
	require.NoError(t, err)
	require.Empty(t, neRows, "all spans have span.x set")

	// Verify upward ScopeLift (spans -> resources) finds the single matching resource for span.x == "b".
	upLift := qplan.Optimize(qplan.ScopeLiftNode{
		FromTable: cgtrace.TSpans,
		ToTable:   cgtrace.TResources,
		Child:     qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "x", Pred: strEqPred("b")},
	})
	physUp, err := qplan.Bind(upLift, req, all)
	require.NoError(t, err)
	resRows, err := qplan.Execute(ctx, req, physUp)
	require.NoError(t, err)
	require.Len(t, resRows, 1)

	// Verify ancestor column projection (traces.root_service + resources.service_name) +
	// ancestor trace row + row-major attrs all flow through uniform Batch.Columns!
	reqRich, err := rd.NewRequest(ctx)
	require.NoError(t, err)
	richPlan := qplan.Optimize(qplan.ProjectNode{
		Table: cgtrace.TSpans,
		Items: []qplan.ProjectItem{
			{Kind: qplan.SourceAncestorRow, Table: cgtrace.TTraces, OutTag: "traceRow"},
			{Kind: qplan.SourceColumn, Table: cgtrace.TSpans, Col: cgtrace.SpName, OutTag: "spanName"},
			{Kind: qplan.SourceColumn, Table: cgtrace.TResources, Col: cgtrace.ResServiceName, OutTag: "svcName"},
			{Kind: qplan.SourceColumn, Table: cgtrace.TTraces, Col: cgtrace.TrRootService, OutTag: "rootSvc"},
			{Kind: qplan.SourceRowMajor, Table: cgtrace.TResources, OutTag: "resAttrs"},
			{Kind: qplan.SourceRowMajor, Table: cgtrace.TSpans, OutTag: "spanAttrs"},
		},
		Child: qplan.KeyMajorFilterNode{Table: cgtrace.TSpans, Key: "x", Pred: strEqPred("b")},
	})
	physRich, err := qplan.Bind(richPlan, reqRich, all)
	require.NoError(t, err)
	richBatch, err := qplan.ExecuteBatch(ctx, reqRich, physRich)
	require.NoError(t, err)
	require.Greater(t, richBatch.Len(), 0)
	require.Len(t, richBatch.FindCol("traceRow").Vec.Ints, richBatch.Len())
	svcVec := richBatch.FindCol("svcName").Vec
	require.NotNil(t, svcVec)
	for i := 0; i < richBatch.Len(); i++ {
		require.Equal(t, "a", string(svcVec.Bytes[i]))
	}
	require.NotEmpty(t, richBatch.FindCol("resAttrs").Attrs)
	require.NotEmpty(t, richBatch.FindCol("spanAttrs").Attrs)
}
