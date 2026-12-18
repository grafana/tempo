package vparquet5

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

func makeStructuralTestTraces(targetIndex int, targetSolutionID string) []*Trace {
	const total = 301
	traces := make([]*Trace, 0, total)
	for i := range total {
		id := test.ValidTraceID(nil)
		parentSpanID := []byte{byte(i >> 8), byte(i), 0, 0, 0, 0, 0, 1}
		childSpanID := []byte{byte(i >> 8), byte(i), 0, 0, 0, 0, 0, 2}

		resAttrs := []Attribute{
			attr("env", "prod"),
			attr("cluster", "us-east-1"),
		}
		if i == targetIndex {
			resAttrs = append(resAttrs, attr("k8s.pod.labels.com.fico.dmp_solutionId", targetSolutionID))
		}

		tr := &Trace{
			TraceID:           id,
			TraceIDText:       string(id),
			StartTimeUnixNano: 1000,
			DurationNano:      500,
			RootServiceName:   "gateway",
			RootSpanName:      "root",
			ResourceSpans: []ResourceSpans{
				{
					Resource: Resource{
						ServiceName: "gateway",
						Attrs:       resAttrs,
					},
					ScopeSpans: []ScopeSpans{
						{
							SpanCount: 2,
							Spans: []Span{
								{
									SpanID:            parentSpanID,
									Name:              "parent-op",
									StartTimeUnixNano: 1000,
									DurationNano:      500,
									NestedSetLeft:     1,
									NestedSetRight:    4,
									Attrs: []Attribute{
										attr("http.method", "GET"),
										attr("only.on.span", "yes"),
									},
								},
								{
									SpanID:            childSpanID,
									ParentSpanID:      parentSpanID,
									Name:              "child-op",
									StartTimeUnixNano: 1100,
									DurationNano:      200,
									NestedSetLeft:     2,
									NestedSetRight:    3,
									Attrs: []Attribute{
										attr("http.method", "GET"),
										attr("http.status_code", 500),
									},
								},
							},
						},
					},
				},
			},
		}
		traces = append(traces, tr)
	}
	return traces
}

func runTraceQLOnBlock(t *testing.T, b *backendBlock, query string, disablePruning bool) (int, uint64) {
	t.Helper()
	ctx := context.Background()

	_, _, eval, req, err := traceql.Compile(query)
	require.NoError(t, err)
	if disablePruning {
		for i := range req.Conditions {
			req.Conditions[i].Required = traceql.ConditionOptional
		}
	}
	req.SecondPass = func(ss *traceql.Spanset) ([]*traceql.Spanset, error) {
		if ss == nil || len(ss.Spans) == 0 {
			return nil, nil
		}
		return eval([]*traceql.Spanset{ss})
	}
	req.SecondPassConditions = traceql.SearchMetaConditionsWithout(req.Conditions)

	resp, err := b.Fetch(ctx, *req, common.DefaultSearchOptions())
	require.NoError(t, err)
	defer resp.Results.Close()

	matched := 0
	for {
		ss, err := resp.Results.Next(ctx)
		require.NoError(t, err)
		if ss == nil {
			break
		}
		matched++
	}
	return matched, resp.Stats().Bytes
}

func TestStructuralRowGroupPruning_AbsentAttributeShortCircuitsBlock(t *testing.T) {
	// Target attribute is not placed in any trace (targetIndex = -1).
	b := makeBackendBlockWithTracesWithDedicatedColumns(t, makeStructuralTestTraces(-1, ""), backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: "dedicated.solution", Type: backend.DedicatedColumnTypeString},
	})

	tests := []struct {
		name  string
		query string
	}{
		{
			name:  "absent generic resource attribute key on LHS of >>",
			query: `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" } >> { span.http.method = "GET" }`,
		},
		{
			name:  "present generic resource key with absent value on LHS of >>",
			query: `{ resource.env = "staging" } >> { span.http.method = "GET" }`,
		},
		{
			name:  "absent generic resource attribute on >> with empty RHS",
			query: `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" } >> {}`,
		},
		{
			name:  "absent dedicated resource attribute on LHS of >>",
			query: `{ resource.dedicated.solution = "1w3bc6rcn1m" } >> { span.http.method = "GET" }`,
		},
		{
			name:  "absent span attribute on RHS of >>",
			query: `{ resource.env = "prod" } >> { span.nonexistent = "abc" }`,
		},
		{
			name:  "absent unscoped attribute on LHS of >>",
			query: `{ .completely_missing = "1w3bc6rcn1m" } >> { span.http.method = "GET" }`,
		},
		{
			name:  "absent RHS on negated structural !>> still prunes",
			query: `{ resource.env = "prod" } !>> { span.nonexistent = "abc" }`,
		},
		{
			name:  "non-structural query with inner OR and absent required resource attr",
			query: `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" && (span.http.method = "GET" || span.http.status_code = 500) }`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPruned, bytesPruned := runTraceQLOnBlock(t, b, tc.query, false)
			gotUnpruned, bytesUnpruned := runTraceQLOnBlock(t, b, tc.query, true)

			require.Equal(t, 0, gotUnpruned)
			require.Equal(t, 0, gotPruned)
			require.Less(t, bytesPruned, bytesUnpruned,
				"expected pruned query to read fewer bytes than unpruned (%d vs %d)", bytesPruned, bytesUnpruned)
		})
	}
}

func TestStructuralRowGroupPruning_PartialMatchAndCorrectness(t *testing.T) {
	// Place the target attribute in exactly one trace (index 150, middle row group of 4).
	b := makeBackendBlockWithTracesWithDedicatedColumns(t, makeStructuralTestTraces(150, "1w3bc6rcn1m"), nil)

	t.Run("partial row-group pruning matches exact trace and reads fewer bytes", func(t *testing.T) {
		q := `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" } >> { span.http.status_code = 500 }`
		gotPruned, bytesPruned := runTraceQLOnBlock(t, b, q, false)
		gotUnpruned, bytesUnpruned := runTraceQLOnBlock(t, b, q, true)

		require.Equal(t, 1, gotUnpruned)
		require.Equal(t, 1, gotPruned)
		require.Less(t, bytesPruned, bytesUnpruned,
			"expected partial row-group pruning to read fewer bytes (%d vs %d)", bytesPruned, bytesUnpruned)
	})

	t.Run("unscoped attribute present only on span is not falsely pruned", func(t *testing.T) {
		q := `{ .only.on.span = "yes" } >> { span.http.status_code = 500 }`
		gotPruned, _ := runTraceQLOnBlock(t, b, q, false)
		gotUnpruned, _ := runTraceQLOnBlock(t, b, q, true)
		require.Equal(t, gotUnpruned, gotPruned)
		require.Equal(t, 301, gotPruned)
	})

	t.Run("negated structural !>> with absent LHS still matches all traces", func(t *testing.T) {
		q := `{ resource.missing_lhs = "x" } !>> { span.http.status_code = 500 }`
		gotPruned, _ := runTraceQLOnBlock(t, b, q, false)
		gotUnpruned, _ := runTraceQLOnBlock(t, b, q, true)
		require.Equal(t, gotUnpruned, gotPruned)
		require.Equal(t, 301, gotPruned)
	})

	t.Run("spanset union || with one absent side still matches all traces", func(t *testing.T) {
		q := `{ resource.missing_lhs = "x" } || { span.http.status_code = 500 }`
		gotPruned, _ := runTraceQLOnBlock(t, b, q, false)
		gotUnpruned, _ := runTraceQLOnBlock(t, b, q, true)
		require.Equal(t, gotUnpruned, gotPruned)
		require.Equal(t, 301, gotPruned)
	})

	t.Run("multi-condition allConditions=true with absent span attr returns empty", func(t *testing.T) {
		q := `{ resource.env = "prod" && span.nonexistent = "abc" }`
		got, _ := runTraceQLOnBlock(t, b, q, false)
		require.Equal(t, 0, got)
	})

	t.Run("conjunction with negated absent span attr does not prune row groups", func(t *testing.T) {
		_, _, _, req, err := traceql.Compile(`{ resource.env = "prod" && !(span.nonexistent = "abc") }`)
		require.NoError(t, err)
		require.False(t, req.AllSpanRequired())

		pf, _, err := b.openForSearch(context.Background(), common.DefaultSearchOptions())
		require.NoError(t, err)
		rgs := pf.RowGroups()
		kept := pruneRowGroups(pf, rgs, *req, b.meta.DedicatedColumns)
		require.Len(t, kept, len(rgs))
	})

	t.Run("structural query with equal and not-equal on same attribute still prunes before coalescing", func(t *testing.T) {
		q := `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" } >> { resource.k8s.pod.labels.com.fico.dmp_solutionId != "1w3bc6rcn1m" }`
		gotPruned, bytesPruned := runTraceQLOnBlock(t, b, q, false)
		gotUnpruned, bytesUnpruned := runTraceQLOnBlock(t, b, q, true)
		require.Equal(t, gotUnpruned, gotPruned)
		require.Less(t, bytesPruned, bytesUnpruned,
			"expected pruning to run before coalesceConditions collapses = and != into OpNone")
	})
}

func runFetchSpansOnBlock(t *testing.T, b *backendBlock, query string, disablePruning bool) (int, uint64) {
	t.Helper()
	ctx := context.Background()

	_, _, eval, req, err := traceql.Compile(query)
	require.NoError(t, err)
	if disablePruning {
		for i := range req.Conditions {
			req.Conditions[i].Required = traceql.ConditionOptional
		}
	}
	req.SecondPass = func(ss *traceql.Spanset) ([]*traceql.Spanset, error) {
		if ss == nil || len(ss.Spans) == 0 {
			return nil, nil
		}
		return eval([]*traceql.Spanset{ss})
	}

	resp, err := b.FetchSpans(ctx, *req, common.DefaultSearchOptions())
	require.NoError(t, err)
	defer resp.Results.Close()

	count := 0
	for {
		sp, err := resp.Results.Next(ctx)
		require.NoError(t, err)
		if sp == nil {
			break
		}
		count++
	}
	return count, resp.Stats().Bytes
}

func TestFetchSpansRowGroupPruning(t *testing.T) {
	b := makeBackendBlockWithTracesWithDedicatedColumns(t, makeStructuralTestTraces(150, "1w3bc6rcn1m"), nil)

	t.Run("absent required attribute short-circuits FetchSpans", func(t *testing.T) {
		q := `{ resource.missing = "x" && (span.http.method = "GET" || span.http.status_code = 500) }`
		gotPruned, bytesPruned := runFetchSpansOnBlock(t, b, q, false)
		gotUnpruned, bytesUnpruned := runFetchSpansOnBlock(t, b, q, true)

		require.Equal(t, 0, gotUnpruned)
		require.Equal(t, 0, gotPruned)
		require.Less(t, bytesPruned, bytesUnpruned,
			"expected pruned FetchSpans to read fewer bytes (%d vs %d)", bytesPruned, bytesUnpruned)
	})

	t.Run("partial row-group pruning on FetchSpans returns exact spans with fewer bytes", func(t *testing.T) {
		q := `{ resource.k8s.pod.labels.com.fico.dmp_solutionId = "1w3bc6rcn1m" && (span.http.method = "GET" || span.http.status_code = 500) }`
		gotPruned, bytesPruned := runFetchSpansOnBlock(t, b, q, false)
		gotUnpruned, bytesUnpruned := runFetchSpansOnBlock(t, b, q, true)

		require.Equal(t, 2, gotUnpruned)
		require.Equal(t, gotUnpruned, gotPruned)
		require.Less(t, bytesPruned, bytesUnpruned,
			"expected partial FetchSpans pruning to read fewer bytes (%d vs %d)", bytesPruned, bytesUnpruned)
	})

	t.Run("multi-condition allConditions=true with absent resource attr short-circuits FetchSpans", func(t *testing.T) {
		q := `{ resource.missing = "x" && span.http.method = "GET" }`
		gotPruned, bytesPruned := runFetchSpansOnBlock(t, b, q, false)
		gotUnpruned, bytesUnpruned := runFetchSpansOnBlock(t, b, q, true)

		require.Equal(t, 0, gotUnpruned)
		require.Equal(t, 0, gotPruned)
		require.Less(t, bytesPruned, bytesUnpruned,
			"expected pruned FetchSpans to read fewer bytes (%d vs %d)", bytesPruned, bytesUnpruned)
	})
}

func makeMultiRGPruneBlock(t *testing.T) *backendBlock {
	t.Helper()
	dc := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: "ded.res", Type: backend.DedicatedColumnTypeString},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "ded.span", Type: backend.DedicatedColumnTypeInt},
	}

	// makeBackendBlockWithTracesWithDedicatedColumns flushes at i%100 == 0,
	// giving 4 row groups: RG 0 (i=0), RG 1 (i=1..100), RG 2 (i=101..200), RG 3 (i=201..300).
	const total = 301
	traces := make([]*Trace, 0, total)
	for i := range total {
		id := test.ValidTraceID(nil)
		tr := &Trace{
			TraceID:           id,
			TraceIDText:       string(id),
			StartTimeUnixNano: 1000,
			DurationNano:      500,
			RootServiceName:   "base-svc",
			RootSpanName:      "base-root",
			ResourceSpans: []ResourceSpans{
				{
					Resource: Resource{
						ServiceName: "base-svc",
						Attrs:       []Attribute{attr("env", "prod")},
					},
					ScopeSpans: []ScopeSpans{
						{
							Scope: InstrumentationScope{
								Name: "base-scope",
							},
							SpanCount: 1,
							Spans: []Span{
								{
									SpanID:            []byte{byte(i >> 8), byte(i), 0, 0, 0, 0, 0, 1},
									Name:              "base-span",
									StartTimeUnixNano: 1000,
									DurationNano:      500,
									NestedSetLeft:     1,
									NestedSetRight:    2,
									Attrs:             []Attribute{attr("http.method", "GET")},
								},
							},
						},
					},
				},
			},
		}

		rs := &tr.ResourceSpans[0]
		ss := &rs.ScopeSpans[0]
		sp := &ss.Spans[0]

		switch i {
		case 1: // RG 1
			tr.RootServiceName = "svc-rg1"
			tr.RootSpanName = "root-rg1"
			rs.Resource.ServiceName = "svc-rg1"
			rs.Resource.DedicatedAttributes.String01 = []string{"ded-res-rg1"}
			rs.Resource.Attrs = append(rs.Resource.Attrs,
				attr("shared.rg12", "v12"),
				attr("unscoped.attr", "hit"),
			)
			sp.Name = "span-rg1"
			sp.DedicatedAttributes.Int01 = []int64{42}
			sp.Events = []Event{{
				Name:  "evt-rg1",
				Attrs: []Attribute{attr("evt.key", "evt-val")},
			}}
		case 101: // RG 2
			rs.Resource.Attrs = append(rs.Resource.Attrs,
				attr("shared.rg12", "v12"),
				attr("only.rg2", "val-rg2"),
			)
			sp.Attrs = append(sp.Attrs,
				attr("span.str", "s-rg2"),
				attr("span.int", 777),
				attr("span.flt", 3.14),
				attr("span.bool", true),
				attr("unscoped.attr", "hit"),
				attr("rhs.rg23", "r23"),
			)
			sp.Links = []Link{{
				Attrs: []Attribute{attr("lnk.key", "lnk-val")},
			}}
		case 201: // RG 3
			// Dedicated resource attr stored in generic attrs with a different (int) type.
			rs.Resource.Attrs = append(rs.Resource.Attrs, attr("ded.res", 999))
			ss.Scope.Name = "scope-rg3"
			ss.Scope.Attrs = []Attribute{attr("inst.key", "inst-val")}
			sp.Attrs = append(sp.Attrs, attr("rhs.rg23", "r23"))
		}

		traces = append(traces, tr)
	}
	return makeBackendBlockWithTracesWithDedicatedColumns(t, traces, dc)
}

func survivingRowGroupIndices(t *testing.T, b *backendBlock, query string) []int {
	t.Helper()
	_, _, _, req, err := traceql.Compile(query)
	require.NoError(t, err)

	pf, _, err := b.openForSearch(context.Background(), common.DefaultSearchOptions())
	require.NoError(t, err)

	all := pf.RowGroups()
	kept := pruneRowGroups(pf, all, *req, b.meta.DedicatedColumns)

	idxByRG := make(map[any]int, len(all))
	for i, rg := range all {
		idxByRG[rg] = i
	}
	out := make([]int, 0, len(kept))
	for _, rg := range kept {
		out = append(out, idxByRG[rg])
	}
	return out
}

func TestPruneRowGroups_ExactSurvivingRowGroups(t *testing.T) {
	b := makeMultiRGPruneBlock(t)

	tests := []struct {
		name string
		q    string
		want []int
	}{
		// Generic resource attributes
		{"generic resource absent key", `{ resource.missing = "x" } >> {}`, []int{}},
		{"generic resource present key absent value", `{ resource.env = "staging" } >> {}`, []int{}},
		{"generic resource present in RG 2 only", `{ resource.only.rg2 = "val-rg2" } >> {}`, []int{2}},
		{"generic resource OpExists in RG 2 only", `{ resource.only.rg2 != nil } >> {}`, []int{2}},

		// Well-known column
		{"well-known service.name absent", `{ resource.service.name = "absent-svc" } >> {}`, []int{}},
		{"well-known service.name in RG 1 only", `{ resource.service.name = "svc-rg1" } >> {}`, []int{1}},

		// Dedicated columns (string & int, OpExists, and mismatched-type fallback)
		{"dedicated resource string absent", `{ resource.ded.res = "absent" } >> {}`, []int{}},
		{"dedicated resource string in RG 1", `{ resource.ded.res = "ded-res-rg1" } >> {}`, []int{1}},
		{"dedicated resource OpExists matches dedicated RG 1 and generic-fallback RG 3", `{ resource.ded.res != nil } >> {}`, []int{1, 3}},
		{"dedicated resource mismatched int type falls back to generic RG 3", `{ resource.ded.res = 999 } >> {}`, []int{3}},
		{"dedicated span int absent", `{} >> { span.ded.span = 999 }`, []int{}},
		{"dedicated span int in RG 1", `{} >> { span.ded.span = 42 }`, []int{1}},

		// Generic span attributes across value types (including cross-type int/float comparisons)
		{"generic span string in RG 2", `{} >> { span.span.str = "s-rg2" }`, []int{2}},
		{"generic span int in RG 2", `{} >> { span.span.int = 777 }`, []int{2}},
		{"generic span float literal matching stored int in RG 2", `{} >> { span.span.int = 777.0 }`, []int{2}},
		{"dedicated span float literal matching stored int in RG 1", `{} >> { span.ded.span = 42.0 }`, []int{1}},
		{"generic span int literal matching stored float in RG 2", `{} >> { span.span.flt >= 3 }`, []int{2}},
		{"generic span float in RG 2", `{} >> { span.span.flt = 3.14 }`, []int{2}},
		{"generic span absent numeric float", `{} >> { span.span.int = 888.0 }`, []int{}},
		{"generic span bool in RG 2", `{} >> { span.span.bool = true }`, []int{2}},
		{"generic span absent", `{} >> { span.span.str = "nope" }`, []int{}},

		// Event, link, and instrumentation attributes
		{"event attr in RG 1", `{} >> { event.evt.key = "evt-val" }`, []int{1}},
		{"event attr absent", `{} >> { event.evt.key = "nope" }`, []int{}},
		{"link attr in RG 2", `{} >> { link.lnk.key = "lnk-val" }`, []int{2}},
		{"link attr absent", `{} >> { link.lnk.key = "nope" }`, []int{}},
		{"instrumentation attr in RG 3", `{} >> { instrumentation.inst.key = "inst-val" }`, []int{3}},
		{"instrumentation attr absent", `{} >> { instrumentation.inst.key = "nope" }`, []int{}},

		// Intrinsics
		{"intrinsic name in RG 1", `{ name = "span-rg1" } >> {}`, []int{1}},
		{"intrinsic name absent", `{ name = "no-such-span" } >> {}`, []int{}},
		{"intrinsic rootServiceName in RG 1", `{ rootServiceName = "svc-rg1" } >> {}`, []int{1}},
		{"intrinsic rootName in RG 1", `{ rootName = "root-rg1" } >> {}`, []int{1}},
		{"intrinsic event.name in RG 1", `{} >> { event:name = "evt-rg1" }`, []int{1}},
		{"intrinsic instrumentation.name in RG 3", `{} >> { instrumentation:name = "scope-rg3" }`, []int{3}},

		// Unscoped (.attr) checks all attribute scopes (resource, span, event, link, instrumentation)
		{"unscoped absent from all scopes", `{ .no_such_attr = "x" } >> {}`, []int{}},
		{"unscoped present on resource (RG 1) and span (RG 2)", `{ .unscoped.attr = "hit" } >> {}`, []int{1, 2}},
		{"unscoped present only on event (RG 1)", `{ event.evt.key = "evt-val" && .evt.key = "evt-val" }`, []int{1}},

		// Structural intersections, disjoint sides, negation, union
		{"structural >> intersects LHS [1,2] and RHS [2,3] to [2]", `{ resource.shared.rg12 = "v12" } >> { span.rhs.rg23 = "r23" }`, []int{2}},
		{"structural >> disjoint LHS [1] and RHS [2] prunes all", `{ resource.service.name = "svc-rg1" } >> { span.span.str = "s-rg2" }`, []int{}},
		{"negated !>> ignores absent LHS and keeps RHS [2]", `{ resource.missing = "x" } !>> { span.span.str = "s-rg2" }`, []int{2}},
		{"union || keeps all row groups even with one absent side", `{ resource.missing = "x" } || { span.span.str = "s-rg2" }`, []int{0, 1, 2, 3}},
		{"conjunction with unary NOT only prunes on positive term", `{ resource.only.rg2 = "val-rg2" && !(span.missing = "x") }`, []int{2}},
		{"structural = and != on same attribute prunes using positive side", `{ resource.only.rg2 = "val-rg2" } >> { resource.only.rg2 != "val-rg2" }`, []int{2}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := survivingRowGroupIndices(t, b, tc.q)
			require.Equal(t, tc.want, got)
		})
	}

	t.Run("cross-type float literal with != nil end-to-end returns matching int trace", func(t *testing.T) {
		got, _ := runTraceQLOnBlock(t, b, `{ span.span.int = 777.0 && span.span.int != nil }`, false)
		require.Equal(t, 1, got)
	})

	t.Run("lazy dict pruning respects canceled ctx", func(t *testing.T) {
		_, _, _, req, err := traceql.Compile(`{ resource.env = "prod" } >> { span.http.method = "GET" }`)
		require.NoError(t, err)

		resp, err := b.Fetch(context.Background(), *req, common.DefaultSearchOptions())
		require.NoError(t, err)
		defer resp.Results.Close()

		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = resp.Results.Next(canceled)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("lazy dict pruning does not read later row groups when stopping early", func(t *testing.T) {
		_, _, _, req, err := traceql.Compile(`{ resource.env = "prod" } >> { span.http.method = "GET" }`)
		require.NoError(t, err)

		// Stop after reading just the first spanset (in RG 0).
		respEarly, err := b.Fetch(context.Background(), *req, common.DefaultSearchOptions())
		require.NoError(t, err)
		ss, err := respEarly.Results.Next(context.Background())
		require.NoError(t, err)
		require.NotNil(t, ss)
		respEarly.Results.Close()
		earlyBytes := respEarly.Stats().Bytes

		// Drain all 4 row groups.
		_, fullBytes := runTraceQLOnBlock(t, b, `{ resource.env = "prod" } >> { span.http.method = "GET" }`, false)
		require.Less(t, earlyBytes, fullBytes)
	})
}
