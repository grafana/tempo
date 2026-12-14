package vparquet5

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

type countingAttributeIndexReader struct {
	backend.Reader
	object      []byte
	parquetGets atomic.Int64
	parquetRead atomic.Int64
	indexGets   atomic.Int64
	indexRead   atomic.Int64
}

func (r *countingAttributeIndexReader) ReadRange(ctx context.Context, name string, blockID uuid.UUID, tenantID string, offset uint64, buffer []byte, cacheInfo *backend.CacheInfo) error {
	if name == AttributeIndexFileName {
		r.indexGets.Add(1)
		r.indexRead.Add(int64(len(buffer)))
		if offset > uint64(len(r.object)) || len(buffer) > len(r.object)-int(offset) {
			return io.ErrUnexpectedEOF
		}
		copy(buffer, r.object[offset:])
		return nil
	}
	r.parquetGets.Add(1)
	r.parquetRead.Add(int64(len(buffer)))
	return r.Reader.ReadRange(ctx, name, blockID, tenantID, offset, buffer, cacheInfo)
}

func (r *countingAttributeIndexReader) reset() {
	r.parquetGets.Store(0)
	r.parquetRead.Store(0)
	r.indexGets.Store(0)
	r.indexRead.Store(0)
}

func buildMultiRGTestBlock(tb testing.TB, traces []*Trace, tracesPerRG int, dcs backend.DedicatedColumns, buildOpts attributeIndexWriterOptions) (*backendBlock, *backendBlock, *countingAttributeIndexReader, common.SearchOptions, int) {
	tb.Helper()

	var parquetBuf bytes.Buffer
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: dcs})
	pw := parquet.NewGenericWriter[*Trace](&parquetBuf, schema, parquet.Compression(&parquet.Zstd))
	for idx, tr := range traces {
		_, err := pw.Write([]*Trace{tr})
		require.NoError(tb, err)
		if tracesPerRG > 0 && (idx+1)%tracesPerRG == 0 && idx+1 < len(traces) {
			require.NoError(tb, pw.Flush())
		}
	}
	require.NoError(tb, pw.Close())
	parquetBytes := parquetBuf.Bytes()

	pf, err := parquet.OpenFile(bytes.NewReader(parquetBytes), int64(len(parquetBytes)))
	require.NoError(tb, err)

	meta := backend.NewBlockMeta("single", uuid.New(), VersionString)
	meta.Size_ = uint64(len(parquetBytes))
	meta.DedicatedColumns = dcs

	var indexBuf bytes.Buffer
	_, err = BuildAttributeIndexWithOptions(pf, meta, &indexBuf, [32]byte{}, buildOpts)
	require.NoError(tb, err)

	baseReader := &bytesBackendReader{data: parquetBytes}
	parquetBlock := newBackendBlock(meta, &countingAttributeIndexReader{Reader: baseReader})

	counting := &countingAttributeIndexReader{Reader: baseReader, object: indexBuf.Bytes()}
	indexedBlock := newBackendBlock(meta, counting)

	opts := common.DefaultSearchOptions()
	opts.AttributeIndexSize = uint64(indexBuf.Len())
	return parquetBlock, indexedBlock, counting, opts, len(parquetBytes)
}

type bytesBackendReader struct {
	backend.Reader
	data []byte
}

func (r *bytesBackendReader) ReadRange(_ context.Context, _ string, _ uuid.UUID, _ string, offset uint64, buffer []byte, _ *backend.CacheInfo) error {
	if offset > uint64(len(r.data)) || len(buffer) > len(r.data)-int(offset) {
		return io.ErrUnexpectedEOF
	}
	copy(buffer, r.data[offset:])
	return nil
}

func makeTraceID(n int) []byte {
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], uint64(n+1))
	return id
}

func makeSpanID(traceIdx, spanIdx int) []byte {
	id := make([]byte, 8)
	binary.BigEndian.PutUint32(id[:4], uint32(traceIdx+1))
	binary.BigEndian.PutUint32(id[4:], uint32(spanIdx+1))
	return id
}

func parseTestFetchRequest(query string) traceql.FetchSpansRequest {
	return traceql.MustExtractFetchSpansRequestWithMetadata(query)
}

type normalizedSpan struct {
	spanID string
	attrs  []string
}

func collectFetchSpans(t *testing.T, b *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions, forceIndex bool) ([]normalizedSpan, uint64) {
	t.Helper()
	ctx := context.Background()
	if !forceIndex {
		resp, err := b.Fetch(ctx, req, opts)
		require.NoError(t, err)
		defer resp.Results.Close()

		var out []normalizedSpan
		for {
			ss, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if ss == nil {
				break
			}
			for _, s := range ss.Spans {
				out = append(out, normalizeTraceQLSpan(s, req.Conditions))
			}
		}
		sortNormalizedSpans(out)
		return out, resp.Stats().Bytes
	}

	// Forced index path directly invokes fetchWithPlanner with forceIndex=true.
	pf, rr, err := b.openForSearch(ctx, opts)
	require.NoError(t, err)
	before := b.attributeIndexBytesRead()
	planner, err := b.openAttributeIndexPlanner(ctx, pf, opts)
	require.NoError(t, err)
	require.NotNil(t, planner)
	planner.forceIndex = true

	reqCopy := req
	coalesceConditions(&reqCopy)
	iter, err := fetchWithPlanner(ctx, reqCopy, pf, rowGroupsFromFile(pf, opts), b.meta.DedicatedColumns, planner)
	require.NoError(t, err)
	defer iter.Close()

	var out []normalizedSpan
	for {
		ss, err := iter.Next(ctx)
		require.NoError(t, err)
		if ss == nil {
			break
		}
		for _, s := range ss.Spans {
			out = append(out, normalizeTraceQLSpan(s, req.Conditions))
		}
	}
	sortNormalizedSpans(out)
	return out, rr.BytesRead() + (b.attributeIndexBytesRead() - before)
}

func normalizeTraceQLSpan(s traceql.Span, conds []traceql.Condition) normalizedSpan {
	ns := normalizedSpan{
		spanID: fmt.Sprintf("%x", s.ID()),
	}
	s.AllAttributesFunc(func(a traceql.Attribute, v traceql.Static) {
		ns.attrs = append(ns.attrs, fmt.Sprintf("all:%s=%d:%s", a.String(), v.Type, v.EncodeToString(false)))
	})
	seen := make(map[string]struct{})
	for _, c := range conds {
		key := c.Attribute.String()
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		val, found := s.AttributeFor(c.Attribute)
		ns.attrs = append(ns.attrs, fmt.Sprintf("for:%s=%t:%d:%s", key, found, val.Type, val.EncodeToString(false)))
	}
	sort.Strings(ns.attrs)
	return ns
}

func collectFetchSpansOnly(t *testing.T, b *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions, forceIndex bool) ([]normalizedSpan, uint64) {
	t.Helper()
	ctx := context.Background()
	var (
		iter       traceql.SpanIterator
		totalBytes func() uint64
	)
	if !forceIndex {
		resp, err := b.FetchSpans(ctx, req, opts)
		require.NoError(t, err)
		iter = resp.Results
		totalBytes = func() uint64 { return resp.Stats().Bytes }
	} else {
		pf, rr, err := b.openForSearch(ctx, opts)
		require.NoError(t, err)
		before := b.attributeIndexBytesRead()
		planner, err := b.openAttributeIndexPlanner(ctx, pf, opts)
		require.NoError(t, err)
		require.NotNil(t, planner)
		planner.forceIndex = true
		rawIter, err := fetchSpansWithPlanner(ctx, req, pf, rowGroupsFromFile(pf, opts), b.meta.DedicatedColumns, planner)
		require.NoError(t, err)
		iter = rawIter
		totalBytes = func() uint64 { return rr.BytesRead() + (b.attributeIndexBytesRead() - before) }
	}
	defer iter.Close()

	var out []normalizedSpan
	for {
		sp, err := iter.Next(ctx)
		require.NoError(t, err)
		if sp == nil {
			break
		}
		out = append(out, normalizeTraceQLSpan(sp, req.Conditions))
	}
	sortNormalizedSpans(out)
	return out, totalBytes()
}

func sortNormalizedSpans(spans []normalizedSpan) {
	sort.Slice(spans, func(i, j int) bool {
		return spans[i].spanID < spans[j].spanID
	})
}

func buildEdgeCaseTraces(includeSpilledDedicated bool) ([]*Trace, backend.DedicatedColumns) {
	dcs := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeString, Name: "http.method"},
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeInt, Name: "http.status_code"},
		{Scope: backend.DedicatedColumnScopeResource, Type: backend.DedicatedColumnTypeString, Name: "deployment.environment.name"},
		{Scope: backend.DedicatedColumnScopeEvent, Type: backend.DedicatedColumnTypeString, Name: "exception.type"},
	}

	unsupported := `{"kvlistValue":{}}`
	traces := make([]*Trace, 0, 48)
	for ti := range 48 {
		envVal := "prod"
		if ti%3 == 1 {
			envVal = "staging"
		}
		var resDed DedicatedAttributes
		if ti%4 != 0 {
			resDed.String01 = []string{envVal}
		}
		resAttrs := []Attribute{
			{Key: "cluster", Value: []string{fmt.Sprintf("eu-%d", ti%4)}},
			{Key: "shadow.key", Value: []string{"from-resource"}},
			{Key: "res.only", ValueInt: []int64{int64(ti)}},
		}
		if includeSpilledDedicated && ti == 8 {
			// Spilled non-string value for resource dedicated column deployment.environment.name.
			resAttrs = append(resAttrs, Attribute{Key: "deployment.environment.name", ValueInt: []int64{42}})
		}

		spans := make([]Span, 0, 3)
		for si := range 3 {
			globalIdx := ti*3 + si
			var spanDed DedicatedAttributes
			if globalIdx%3 != 0 {
				methods := []string{"GET", "POST", "DELETE"}
				spanDed.String01 = []string{methods[globalIdx%len(methods)]}
			}
			if globalIdx%2 == 0 {
				codes := []int64{200, 201, 404, 500}
				spanDed.Int01 = []int64{codes[(globalIdx/2)%len(codes)]}
			}

			spanAttrs := []Attribute{
				// High-cardinality key to force non-dictionary (plain) encoding (>10% unique).
				{Key: "req.id", Value: []string{fmt.Sprintf("req-%04d", globalIdx)}},
			}
			// Span shadows resource on shadow.key for odd spans!
			if si == 1 {
				spanAttrs = append(spanAttrs, Attribute{Key: "shadow.key", Value: []string{"from-span"}})
			}
			// Selective key only on 1 in 6 spans, with mixed types + arrays + presence.
			switch globalIdx % 12 {
			case 0:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", Value: []string{"alpha"}})
			case 2:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", ValueInt: []int64{int64(globalIdx)}})
			case 4:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", ValueDouble: []float64{float64(globalIdx) + 0.5}})
			case 6:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", ValueBool: []bool{globalIdx%24 == 6}})
			case 8:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", IsArray: true, Value: []string{"arr-a", "arr-b"}})
			case 10:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", IsArray: true}) // empty array -> presence
			case 11:
				spanAttrs = append(spanAttrs, Attribute{Key: "mixed.key", ValueUnsupported: &unsupported})
			}
			// Rare key appearing only in RG 2 (traces 24..35) to verify dictionary pruning & SeekTo across RGs!
			if ti == 28 && si == 2 {
				spanAttrs = append(spanAttrs, Attribute{Key: "rare.key", Value: []string{"needle"}})
			} else if globalIdx%5 == 0 {
				spanAttrs = append(spanAttrs, Attribute{Key: "rare.key", Value: []string{"haystack"}})
			}
			// Spilled non-string value for dedicated span column http.method.
			if includeSpilledDedicated && (globalIdx == 3 || globalIdx == 39) {
				spanAttrs = append(spanAttrs, Attribute{Key: "http.method", ValueInt: []int64{999}})
			}

			var events []Event
			if si == 0 {
				evDed := DedicatedAttributes{}
				if ti%2 == 0 {
					evDed.String01 = []string{"TimeoutError"}
				}
				evAttrs := []Attribute{{Key: "ev.code", ValueInt: []int64{int64(ti % 5)}}}
				if includeSpilledDedicated && ti == 15 {
					evAttrs = append(evAttrs, Attribute{Key: "exception.type", ValueInt: []int64{77}})
				}
				events = append(events, Event{
					Name:                "log",
					TimeSinceStartNano:  uint64(1000 + globalIdx),
					Attrs:               evAttrs,
					DedicatedAttributes: evDed,
				})
			}
			var links []Link
			if si == 2 {
				links = append(links, Link{
					TraceID: makeTraceID(ti + 100),
					SpanID:  makeSpanID(ti+100, 0),
					Attrs:   []Attribute{{Key: "link.kind", Value: []string{"follows_from"}}},
				})
			}

			spans = append(spans, Span{
				SpanID:              makeSpanID(ti, si),
				Name:                fmt.Sprintf("op-%d", si),
				StartTimeUnixNano:   uint64(1_000_000 + globalIdx*1000),
				DurationNano:        uint64(500 + (globalIdx%7)*100),
				Attrs:               spanAttrs,
				DedicatedAttributes: spanDed,
				Events:              events,
				Links:               links,
			})
		}

		traces = append(traces, &Trace{
			TraceID:           makeTraceID(ti),
			StartTimeUnixNano: uint64(1_000_000 + ti*10000),
			EndTimeUnixNano:   uint64(1_010_000 + ti*10000),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName:         fmt.Sprintf("svc-%d", ti%3),
					Attrs:               resAttrs,
					DedicatedAttributes: resDed,
				},
				ScopeSpans: []ScopeSpans{{
					Scope: InstrumentationScope{
						Name:  "otel-lib",
						Attrs: []Attribute{{Key: "scope.ver", Value: []string{fmt.Sprintf("v%d", ti%2)}}},
					},
					Spans:     spans,
					SpanCount: int32(len(spans)),
				}},
			}},
		})
	}
	return traces, dcs
}

func TestAttributeIndexIteratorEquivalence(t *testing.T) {
	queries := []struct {
		name          string
		query         string
		allConditions bool
	}{
		// Unscoped queries (span + resource, LeftJoin, span-shadows-resource!)
		{"unscoped_shadow_resource_match", `{ .shadow.key = "from-resource" }`, false},
		{"unscoped_shadow_span_match", `{ .shadow.key = "from-span" }`, false},
		{"unscoped_shadow_not_equal", `{ .shadow.key != "from-span" }`, false},
		{"unscoped_select_shadow", `{} | select(.shadow.key)`, false},
		{"unscoped_rare_needle", `{ .rare.key = "needle" }`, false},
		{"unscoped_absent", `{ .does.not.exist = "nope" }`, false},
		{"unscoped_res_only", `{ .res.only > 30 }`, false},
		{"unscoped_mixed_string", `{ .mixed.key = "alpha" }`, false},
		{"unscoped_mixed_int", `{ .mixed.key = 26 }`, false},
		{"unscoped_mixed_float", `{ .mixed.key > 10.0 }`, false},
		{"unscoped_mixed_bool", `{ .mixed.key = true }`, false},
		{"unscoped_mixed_array_elem", `{ .mixed.key = "arr-b" }`, false},
		{"unscoped_mixed_exists", `{ .mixed.key != nil }`, false},
		{"unscoped_mixed_select", `{} | select(.mixed.key)`, false},
		{"unscoped_plain_high_card", `{ .req.id = "req-0077" }`, false},
		{"unscoped_multi_or", `{ .cluster = "eu-2" || .rare.key = "haystack" }`, false},

		// Scoped generic queries (JoinIterator + SeekTo across RGs!)
		{"scoped_span_rare_needle", `{ span.rare.key = "needle" }`, true},
		{"scoped_span_absent", `{ span.does.not.exist = "x" }`, true},
		{"scoped_span_plain_dict_off", `{ span.req.id = "req-0042" }`, true},
		{"scoped_span_seek_with_dedicated", `{ span.http.status_code = 500 && span.rare.key = "haystack" }`, true},
		{"scoped_resource_cluster", `{ resource.cluster = "eu-1" }`, true},
		{"scoped_instrumentation", `{ instrumentation.scope.ver = "v1" }`, true},
		{"scoped_event_generic", `{ event.ev.code = 3 }`, true},
		{"scoped_link_generic", `{ link.link.kind = "follows_from" }`, true},

		// #8109 Dedicated columns (= nil, != nil, select)
		{"ded_span_not_exists", `{ span.http.method = nil }`, true},
		{"ded_span_exists", `{ span.http.method != nil }`, true},
		{"ded_span_select", `{ span.http.status_code = 500 } | select(span.http.method)`, false},
		{"ded_res_not_exists", `{ resource.deployment.environment.name = nil }`, true},
		{"ded_res_exists", `{ resource.deployment.environment.name != nil }`, true},
		{"ded_res_select", `{} | select(resource.deployment.environment.name)`, false},
		{"ded_event_not_exists", `{ event.exception.type = nil }`, true},
		{"ded_event_exists", `{ event.exception.type != nil }`, true},
		{"ded_unscoped_not_exists", `{ .http.method = nil }`, false},
		{"ded_unscoped_exists", `{ .http.method != nil }`, false},
		{"ded_unscoped_select", `{} | select(.http.method)`, false},
	}

	for _, spilled := range []bool{false, true} {
		mode := "clean"
		if spilled {
			mode = "mixed_spilled"
		}
		for _, flushBudget := range []int{0, 64 << 20} {
			flushName := "rg_aligned"
			if flushBudget > 0 {
				flushName = "multi_rg_flush"
			}
			t.Run(mode+"/"+flushName, func(t *testing.T) {
				traces, dcs := buildEdgeCaseTraces(spilled)
				parquetBlock, indexedBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 12, dcs, attributeIndexWriterOptions{
					FlushBudgetBytes: flushBudget,
					IncludeIterators: true,
				})
				pqOpts := common.DefaultSearchOptions()

				for _, tc := range queries {
					t.Run(tc.name, func(t *testing.T) {
						req := parseTestFetchRequest(tc.query)
						req.AllConditions = tc.allConditions
						// Fetch equivalence: auto planner AND forced index!
						wantFetch, _ := collectFetchSpans(t, parquetBlock, req, pqOpts, false)
						if tc.name != "unscoped_absent" && tc.name != "scoped_span_absent" {
							require.NotEmpty(t, wantFetch, "expected non-empty matches for %s", tc.query)
						}
						gotAutoFetch, gotBytes := collectFetchSpans(t, indexedBlock, req, idxOpts, false)
						require.Equal(t, wantFetch, gotAutoFetch, "Fetch auto mismatch for %s", tc.query)
						require.Greater(t, gotBytes, uint64(0), "Fetch should report bytes for %s", tc.query)

						gotForcedFetch, _ := collectFetchSpans(t, indexedBlock, req, idxOpts, true)
						require.Equal(t, wantFetch, gotForcedFetch, "Fetch forced-index mismatch for %s", tc.query)

						// FetchSpans equivalence: auto planner AND forced index!
						wantSpans, _ := collectFetchSpansOnly(t, parquetBlock, req, pqOpts, false)
						gotAutoSpans, _ := collectFetchSpansOnly(t, indexedBlock, req, idxOpts, false)
						require.Equal(t, wantSpans, gotAutoSpans, "FetchSpans auto mismatch for %s", tc.query)

						gotForcedSpans, _ := collectFetchSpansOnly(t, indexedBlock, req, idxOpts, true)
						require.Equal(t, wantSpans, gotForcedSpans, "FetchSpans forced-index mismatch for %s", tc.query)
					})
				}

				// Verify #8109 clean vs mixed-type pruning telemetry!
				idxReader, err := indexedBlock.getAttributeIndex(context.Background(), idxOpts)
				require.NoError(t, err)
				if !spilled {
					require.Greater(t, idxReader.dedicatedPrunedClean.Load(), uint64(0), "clean block should prune #8109 dedicated checks")
				} else {
					require.Equal(t, uint64(0), idxReader.dedicatedPrunedClean.Load(), "spilled dedicated keys must NOT be pruned")
				}
				require.Greater(t, idxReader.iteratorsPrunedEmpty.Load(), uint64(0), "absent keys should be zero-read pruned")
				require.Greater(t, idxReader.runsDictPruned.Load(), uint64(0), "rare dictionary key should prune non-matching runs")
				require.Greater(t, idxReader.unscopedNarrowed.Load(), uint64(0), "single-scope unscoped queries should narrow via directory")
			})
		}
	}
}

func TestAttributeIndexTraceQLEndToEndEquivalence(t *testing.T) {
	queries := []string{
		`{ .shadow.key = "from-resource" }`,
		`{ .shadow.key = "from-span" }`,
		`{ .shadow.key != "from-span" }`,
		`{ .shadow.key = "from-resource" } | select(.shadow.key)`,
		`{ .rare.key = "needle" }`,
		`{ .does.not.exist = "nope" }`,
		`{ .res.only > 30 }`,
		`{ .cluster = "eu-2" && .rare.key = "haystack" }`,
		`{ .cluster = "eu-2" || .rare.key = "needle" }`,
		`{ .mixed.key = "alpha" }`,
		`{ .mixed.key = 26 }`,
		`{ .mixed.key > 10.0 }`,
		`{ .mixed.key = true }`,
		`{ .mixed.key = "arr-b" }`,
		`{ .mixed.key != nil }`,
		`{ .req.id = "req-0077" }`,
		`{ span.http.method = nil }`,
		`{ span.http.method != nil }`,
		`{ span.http.status_code = 500 } | select(span.http.method)`,
		`{ resource.deployment.environment.name = nil }`,
		`{ resource.deployment.environment.name != nil }`,
		`{ event.exception.type = nil }`,
		`{ event.exception.type != nil }`,
		`{ .http.method = nil }`,
		`{ .http.method != nil }`,
		`{ span.http.status_code = 500 } | select(.http.method)`,
	}

	normalizeResp := func(resp *tempopb.SearchResponse) []string {
		var out []string
		for _, tr := range resp.Traces {
			for _, ss := range tr.SpanSets {
				for _, sp := range ss.Spans {
					var attrs []string
					for _, kv := range sp.Attributes {
						attrs = append(attrs, kv.Key+"="+kv.Value.String())
					}
					sort.Strings(attrs)
					out = append(out, fmt.Sprintf("%s/%s:%v", tr.TraceID, sp.SpanID, attrs))
				}
			}
		}
		sort.Strings(out)
		return out
	}

	for _, spilled := range []bool{false, true} {
		mode := "clean"
		if spilled {
			mode = "mixed_spilled"
		}
		t.Run(mode, func(t *testing.T) {
			traces, dcs := buildEdgeCaseTraces(spilled)
			pqBlock, idxBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 12, dcs, attributeIndexWriterOptions{
				FlushBudgetBytes: 0,
				IncludeIterators: true,
			})
			pqOpts := common.DefaultSearchOptions()
			eng := traceql.NewEngine()
			ctx := context.Background()

			run := func(b *backendBlock, opts common.SearchOptions, q string) []string {
				f := traceql.NewSpansetFetcherWrapperBoth(
					func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
						return b.Fetch(ctx, req, opts)
					},
					func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
						return b.FetchSpans(ctx, req, opts)
					},
				)
				resp, err := eng.ExecuteSearch(ctx, &tempopb.SearchRequest{
					Query:           q,
					Limit:           1000,
					SpansPerSpanSet: 100,
				}, f)
				require.NoError(t, err, "query: %s", q)
				return normalizeResp(resp)
			}

			for _, q := range queries {
				t.Run(q, func(t *testing.T) {
					want := run(pqBlock, pqOpts, q)
					got := run(idxBlock, idxOpts, q)
					require.Equal(t, want, got, "TraceQL ExecuteSearch mismatch for %s", q)
				})
			}
		})
	}
}

func TestAttributeIndexCostBasedParquetFallback(t *testing.T) {
	// A single-key block with high-entropy int64 values has zero key-selectivity advantage
	// over Parquet: Parquet stores fixed 8-byte ValueInt + RLE Key, while the index stores
	// 9-10 byte zigzag varints + Owners + AttrIndex + Topology.
	// The cost-based planner must fall back to Parquet while producing identical results.
	traces := make([]*Trace, 200)
	var state uint64 = 0x9e3779b97f4a7c15
	nextRand := func() int64 {
		state ^= state << 13
		state ^= state >> 7
		state ^= state << 17
		return int64(state)
	}
	var targetVal int64
	for ti := range traces {
		spans := make([]Span, 10)
		for si := range spans {
			g := ti*10 + si
			val := nextRand()
			if g == 500 {
				targetVal = val
			}
			spans[si] = Span{
				SpanID:            makeSpanID(ti, si),
				Name:              "op",
				StartTimeUnixNano: uint64(1_000_000 + g*100),
				DurationNano:      500,
				Attrs:             []Attribute{{Key: "only.rand", ValueInt: []int64{val}}},
			}
		}
		traces[ti] = &Trace{
			TraceID:           makeTraceID(ti),
			StartTimeUnixNano: uint64(1_000_000 + ti*1000),
			EndTimeUnixNano:   uint64(1_010_000 + ti*1000),
			ResourceSpans: []ResourceSpans{{
				Resource:   Resource{ServiceName: "svc"},
				ScopeSpans: []ScopeSpans{{Spans: spans, SpanCount: int32(len(spans))}},
			}},
		}
	}

	pqBlock, idxBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 50, nil, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		IncludeIterators: true,
	})
	req := parseTestFetchRequest(fmt.Sprintf(`{ span.only.rand = %d }`, targetVal))
	want, _ := collectFetchSpans(t, pqBlock, req, common.DefaultSearchOptions(), false)
	got, _ := collectFetchSpans(t, idxBlock, req, idxOpts, false)
	require.Len(t, want, 1)
	require.Equal(t, want, got)

	idxReader, err := idxBlock.getAttributeIndex(context.Background(), idxOpts)
	require.NoError(t, err)
	pf, _, err := idxBlock.openForSearch(context.Background(), idxOpts)
	require.NoError(t, err)
	pqBytes := estimateParquetAttributeBytes(pf, commonSearchRowRange{firstRG: 0, endRG: uint32(len(pf.Metadata().RowGroups))},
		columnPathSpanAttrKey, []string{columnPathSpanAttrInt})
	var topoBytes, runBytes uint64
	for _, rgm := range idxReader.directory.RowGroupMetas {
		topoBytes += rgm.TopologyLength
	}
	for _, r := range idxReader.directory.Runs {
		runBytes += r.Length
	}
	t.Logf("single-key random int64: pqBytes=%d runBytes=%d topoBytes=%d chosen=%d fallback=%d pruned=%d",
		pqBytes, runBytes, topoBytes,
		idxReader.iteratorsChosen.Load(),
		idxReader.iteratorsFallbackParquet.Load(),
		idxReader.iteratorsPrunedEmpty.Load())
	require.Greater(t, idxReader.iteratorsFallbackParquet.Load(), uint64(0), "single-key high-entropy int64 block should trigger cost-based Parquet fallback")
}

func TestAttributeIndexIteratorShardedRowGroups(t *testing.T) {
	traces, dcs := buildEdgeCaseTraces(true)
	parquetBlock, indexedBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 12, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		IncludeIterators: true,
	})

	shards := []struct {
		start int
		total int
	}{
		{0, 1},
		{1, 2},
		{2, 1},
		{3, 1},
	}
	queries := []string{
		`{ .shadow.key = "from-resource" }`,
		`{ span.rare.key = "needle" }`,
		`{ span.http.method = nil }`,
		`{ span.mixed.key != nil }`,
	}

	for _, sh := range shards {
		pqOpts := common.DefaultSearchOptions()
		pqOpts.StartPage = sh.start
		pqOpts.TotalPages = sh.total
		shardedIdxOpts := idxOpts
		shardedIdxOpts.StartPage = sh.start
		shardedIdxOpts.TotalPages = sh.total

		for _, q := range queries {
			req := parseTestFetchRequest(q)
			req.AllConditions = false
			want, _ := collectFetchSpans(t, parquetBlock, req, pqOpts, false)
			got, _ := collectFetchSpans(t, indexedBlock, req, shardedIdxOpts, true)
			require.Equal(t, want, got, "sharded Fetch mismatch shard=%+v query=%s", sh, q)

			wantSpans, _ := collectFetchSpansOnly(t, parquetBlock, req, pqOpts, false)
			gotSpans, _ := collectFetchSpansOnly(t, indexedBlock, req, shardedIdxOpts, true)
			require.Equal(t, wantSpans, gotSpans, "sharded FetchSpans mismatch shard=%+v query=%s", sh, q)
		}
	}
}

func TestAttributeIndexAutocompleteEquivalence(t *testing.T) {
	for _, spilled := range []bool{false, true} {
		name := "clean"
		if spilled {
			name = "mixed_spilled"
		}
		t.Run(name, func(t *testing.T) {
			traces, dcs := buildEdgeCaseTraces(spilled)
			parquetBlock, indexedBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 12, dcs, attributeIndexWriterOptions{
				FlushBudgetBytes: 0,
				IncludeIterators: true,
			})
			pqOpts := common.DefaultSearchOptions()
			ctx := context.Background()

			valCases := []struct {
				tag   string
				query string
			}{
				{"span.mixed.key", `{ span.http.status_code = 500 }`},
				{"span.rare.key", `{ span.http.method = "GET" }`},
				{"span.http.method", `{ span.mixed.key = "alpha" }`},
				{"span.http.method", `{ span.http.status_code = 200 }`},
				{"resource.cluster", `{ span.rare.key = "needle" }`},
				{"span.mixed.key", `{ span.does.not.exist = "nope" }`},
				{"span.http.method", `{ span.http.method != nil }`},
				{"resource.deployment.environment.name", `{ span.http.status_code = 500 }`},
			}

			for _, tc := range valCases {
				t.Run("values/"+tc.tag+"/"+tc.query, func(t *testing.T) {
					tag := traceql.MustParseIdentifier(tc.tag)
					conds := parseTestFetchRequest(tc.query).Conditions
					conds = append(conds, traceql.Condition{Attribute: tag, Op: traceql.OpNone})
					req := traceql.FetchTagValuesRequest{
						TagName:         tag,
						ConditionGroups: [][]traceql.Condition{conds},
					}

					collect := func(b *backendBlock, opts common.SearchOptions) []string {
						var vals []string
						err := b.FetchTagValues(ctx, req, func(v traceql.Static) bool {
							vals = append(vals, fmt.Sprintf("%d:%s", v.Type, v.EncodeToString(false)))
							return false
						}, func(uint64) {}, opts)
						require.NoError(t, err)
						sort.Strings(vals)
						return slices.Compact(vals)
					}

					require.Equal(t, collect(parquetBlock, pqOpts), collect(indexedBlock, idxOpts))
				})
			}

			nameCases := []struct {
				scope traceql.AttributeScope
				query string
			}{
				{traceql.AttributeScopeSpan, `{ span.rare.key = "needle" }`},
				{traceql.AttributeScopeResource, `{ span.http.method != nil }`},
				{traceql.AttributeScopeSpan, `{ span.http.method = nil }`},
			}
			for _, tc := range nameCases {
				t.Run("names/"+tc.scope.String()+"/"+tc.query, func(t *testing.T) {
					req := traceql.FetchTagsRequest{
						Scope:           tc.scope,
						ConditionGroups: [][]traceql.Condition{parseTestFetchRequest(tc.query).Conditions},
					}
					collect := func(b *backendBlock, opts common.SearchOptions) []string {
						var names []string
						err := b.FetchTagNames(ctx, req, func(n string, s traceql.AttributeScope) bool {
							names = append(names, s.String()+"."+n)
							return false
						}, func(uint64) {}, opts)
						require.NoError(t, err)
						sort.Strings(names)
						return slices.Compact(names)
					}
					require.Equal(t, collect(parquetBlock, pqOpts), collect(indexedBlock, idxOpts))
				})
			}
		})
	}
}

func TestAttributeIndexV1FallbackGraceful(t *testing.T) {
	// A v1 metadata-only attribute.index (IncludeIterators: false) must still work cleanly on
	// Fetch, FetchSpans, FetchTagValues, and FetchTagNames by falling back to Parquet.
	traces, dcs := buildEdgeCaseTraces(false)
	parquetBlock, indexedBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 12, dcs, attributeIndexWriterOptions{
		IncludeIterators: false,
	})
	req := parseTestFetchRequest(`{ .rare.key = "needle" }`)
	want, _ := collectFetchSpans(t, parquetBlock, req, common.DefaultSearchOptions(), false)
	got, _ := collectFetchSpans(t, indexedBlock, req, idxOpts, false)
	require.Equal(t, want, got)
}

// buildRealisticBenchTraces creates a 100k-span multi-RG dataset with realistic attribute distributions:
// - Dedicated columns: http.method (80% populated), http.status_code (80%), deployment.environment.name (100% resource)
// - Dense generic span attribute: tenant.tier (100% of spans; 99.8% "standard", 0.2% "vip-rare")
// - Selective generic span attribute: error.code (2% of spans; 5% of those are "E_TIMEOUT" = 0.1% overall)
// - Resource generic attributes: cluster (100%), team (100%), region (100%)
// - Additional realistic generic span attrs (~8 per span) so generic Parquet columns are realistic in size.
func buildRealisticBenchTraces(numTraces, spansPerTrace int, spilledDedicated bool) ([]*Trace, backend.DedicatedColumns) {
	dcs := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeString, Name: "http.method"},
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeInt, Name: "http.status_code"},
		{Scope: backend.DedicatedColumnScopeResource, Type: backend.DedicatedColumnTypeString, Name: "deployment.environment.name"},
	}
	services := []string{"frontend", "checkout", "payments", "inventory", "shipping", "auth", "search", "catalog"}
	clusters := []string{"prod-us-east-1", "prod-us-west-2", "prod-eu-west-1", "prod-ap-south-1"}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	codes := []int64{200, 200, 200, 200, 200, 201, 400, 404, 500}
	errCodes := []string{"E_CONN", "E_RATE", "E_AUTH", "E_PARSE", "E_BUSY", "E_RETRY", "E_QUOTA", "E_EOF", "E_BAD", "E_LOCK",
		"E_MEM", "E_NET", "E_TLS", "E_DNS", "E_PERM", "E_VAL", "E_STATE", "E_DEP", "E_CFG", "E_TIMEOUT"}
	routes := []string{"/api/v1/items", "/api/v1/cart", "/api/v1/checkout", "/api/v1/orders", "/api/v1/users", "/healthz"}

	traces := make([]*Trace, numTraces)
	for ti := range numTraces {
		resAttrs := []Attribute{
			{Key: "cluster", Value: []string{clusters[ti%len(clusters)]}},
			{Key: "k8s.namespace.name", Value: []string{fmt.Sprintf("ns-%d", ti%10)}},
			{Key: "service.version", Value: []string{fmt.Sprintf("1.%d.0", ti%20)}},
			{Key: "host.arch", Value: []string{"amd64"}},
		}
		spans := make([]Span, spansPerTrace)
		for si := range spansPerTrace {
			g := ti*spansPerTrace + si
			var ded DedicatedAttributes
			if g%5 != 0 {
				ded.String01 = []string{methods[g%len(methods)]}
				ded.Int01 = []int64{codes[g%len(codes)]}
			}

			tier := "standard"
			if g%500 == 17 {
				tier = "vip-rare"
			} else if g == 62500 {
				tier = "single-rg-needle"
			}
			attrs := make([]Attribute, 0, 13)
			attrs = append(attrs,
				Attribute{Key: "tenant.tier", Value: []string{tier}},
				Attribute{Key: "http.route", Value: []string{routes[g%len(routes)]}},
				Attribute{Key: "net.peer.port", ValueInt: []int64{int64(8000 + g%50)}},
				Attribute{Key: "db.system", Value: []string{"postgresql"}},
				Attribute{Key: "rpc.system", Value: []string{"grpc"}},
				Attribute{Key: "messaging.system", Value: []string{"kafka"}},
				Attribute{Key: "feature.flag.a", ValueBool: []bool{g%3 == 0}},
				Attribute{Key: "retry.count", ValueInt: []int64{int64(g % 4)}},
				Attribute{Key: "payload.bytes", ValueInt: []int64{int64(256 + (g%100)*64)}},
				Attribute{Key: "component", Value: []string{fmt.Sprintf("comp-%d", g%16)}},
			)
			if g%10 == 0 {
				// High-cardinality key (10k unique values across 100k spans -> exceeds 10% dict threshold -> plain-encoded).
				attrs = append(attrs, Attribute{Key: "req.id", Value: []string{fmt.Sprintf("req-%06d", g)}})
			}
			if g%50 == 0 {
				attrs = append(attrs, Attribute{Key: "error.code", Value: []string{errCodes[(g/50)%len(errCodes)]}})
			}
			if spilledDedicated && g%20000 == 5 {
				attrs = append(attrs, Attribute{Key: "http.method", ValueInt: []int64{999}})
			}

			spans[si] = Span{
				SpanID:              makeSpanID(ti, si),
				Name:                routes[g%len(routes)],
				StartTimeUnixNano:   uint64(1_700_000_000_000_000_000 + g*1000),
				DurationNano:        uint64(100_000 + (g%50)*10_000),
				Attrs:               attrs,
				DedicatedAttributes: ded,
			}
		}

		traces[ti] = &Trace{
			TraceID:           makeTraceID(ti),
			StartTimeUnixNano: uint64(1_700_000_000_000_000_000 + ti*10000),
			EndTimeUnixNano:   uint64(1_700_000_000_000_010_000 + ti*10000),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName:         services[ti%len(services)],
					Attrs:               resAttrs,
					DedicatedAttributes: DedicatedAttributes{String01: []string{"production"}},
				},
				ScopeSpans: []ScopeSpans{{
					Scope:     InstrumentationScope{Name: "otel-go"},
					Spans:     spans,
					SpanCount: int32(len(spans)),
				}},
			}},
		}
	}
	return traces, dcs
}

func BenchmarkAttributeIndexUnknown2(b *testing.B) {
	// 100,000 spans (10,000 traces x 10 spans) across 4 row groups (~25k spans/RG).
	traces, dcs := buildRealisticBenchTraces(10_000, 10, false)
	pqBlock, idxBlock, counting, idxOpts, pqSize := buildMultiRGTestBlock(b, traces, 2500, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0, // RG-aligned per Unknown #1 finding
		IncludeIterators: true,
	})
	pqCounting := pqBlock.r.(*countingAttributeIndexReader)
	pqOpts := common.DefaultSearchOptions()
	ctx := context.Background()

	// Also build a mixed-type spilled dedicated block for #8109 regression check.
	spilledTraces, _ := buildRealisticBenchTraces(10_000, 10, true)
	pqSpilled, idxSpilled, countingSpilled, idxSpilledOpts, _ := buildMultiRGTestBlock(b, spilledTraces, 2500, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		IncludeIterators: true,
	})
	pqSpilledCounting := pqSpilled.r.(*countingAttributeIndexReader)

	b.Logf("Dataset: 100k spans (4 RGs) | Parquet=%d KB | AttributeIndex=%d KB (%.1f%%)",
		pqSize/1024, idxOpts.AttributeIndexSize/1024, float64(idxOpts.AttributeIndexSize)*100/float64(pqSize))

	// Warm header/metadata open once for index reader cache (just like Parquet's openForSearch).
	_, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(b, err)
	_, err = idxSpilled.getAttributeIndex(ctx, idxSpilledOpts)
	require.NoError(b, err)

	reportIO := func(b *testing.B, c *countingAttributeIndexReader, n int) {
		b.ReportMetric(float64(c.parquetRead.Load()+c.indexRead.Load())/float64(n), "io-B/op")
		b.ReportMetric(float64(c.parquetGets.Load()+c.indexGets.Load())/float64(n), "gets/op")
		b.ReportMetric(float64(c.indexRead.Load())/float64(n), "idx-B/op")
	}

	// 1. Metadata queries
	b.Run("1_Metadata/SearchTags/Parquet", func(b *testing.B) {
		pqCounting.reset()
		b.ResetTimer()
		for range b.N {
			err := pqBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(string, traceql.AttributeScope) {}, func(uint64) {}, pqOpts)
			if err != nil {
				b.Fatal(err)
			}
		}
		reportIO(b, pqCounting, b.N)
	})
	b.Run("1_Metadata/SearchTags/Index", func(b *testing.B) {
		counting.reset()
		b.ResetTimer()
		for range b.N {
			err := idxBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(string, traceql.AttributeScope) {}, func(uint64) {}, idxOpts)
			if err != nil {
				b.Fatal(err)
			}
		}
		reportIO(b, counting, b.N)
	})
	b.Run("1_Metadata/SearchTagValues_error.code/Parquet", func(b *testing.B) {
		tag := traceql.MustParseIdentifier("span.error.code")
		pqCounting.reset()
		b.ResetTimer()
		for range b.N {
			err := pqBlock.SearchTagValuesV2(ctx, tag, func(traceql.Static) bool { return false }, func(uint64) {}, pqOpts)
			if err != nil {
				b.Fatal(err)
			}
		}
		reportIO(b, pqCounting, b.N)
	})
	b.Run("1_Metadata/SearchTagValues_error.code/Index", func(b *testing.B) {
		tag := traceql.MustParseIdentifier("span.error.code")
		counting.reset()
		b.ResetTimer()
		for range b.N {
			err := idxBlock.SearchTagValuesV2(ctx, tag, func(traceql.Static) bool { return false }, func(uint64) {}, idxOpts)
			if err != nil {
				b.Fatal(err)
			}
		}
		reportIO(b, counting, b.N)
	})

	// 2. Filtered Autocomplete
	autoCases := []struct {
		name  string
		tag   string
		query string
	}{
		{"FilteredValues_selective_filter", "span.http.route", `{ span.error.code = "E_TIMEOUT" }`},
		{"FilteredValues_dense_rare_filter", "span.http.route", `{ span.tenant.tier = "vip-rare" }`},
		{"FilteredValues_absent_filter", "span.http.route", `{ span.does.not.exist = "x" }`},
		{"FilteredValues_ded_exists_clean", "span.http.method", `{ span.http.status_code = 500 }`},
	}
	for _, ac := range autoCases {
		tag := traceql.MustParseIdentifier(ac.tag)
		conds := parseTestFetchRequest(ac.query).Conditions
		conds = append(conds, traceql.Condition{Attribute: tag, Op: traceql.OpNone})
		req := traceql.FetchTagValuesRequest{TagName: tag, ConditionGroups: [][]traceql.Condition{conds}}

		b.Run("2_Autocomplete/"+ac.name+"/Parquet", func(b *testing.B) {
			pqCounting.reset()
			b.ResetTimer()
			for range b.N {
				if err := pqBlock.FetchTagValues(ctx, req, func(traceql.Static) bool { return false }, func(uint64) {}, pqOpts); err != nil {
					b.Fatal(err)
				}
			}
			reportIO(b, pqCounting, b.N)
		})
		b.Run("2_Autocomplete/"+ac.name+"/Index", func(b *testing.B) {
			counting.reset()
			b.ResetTimer()
			for range b.N {
				if err := idxBlock.FetchTagValues(ctx, req, func(traceql.Static) bool { return false }, func(uint64) {}, idxOpts); err != nil {
					b.Fatal(err)
				}
			}
			reportIO(b, counting, b.N)
		})
	}

	// 3. Unscoped & Scoped Generic Attributes (Fetch & FetchSpans)
	// Note: AllConditions uses realistic ExtractFetchSpansRequest defaults (true for ANDed filters,
	// false when OpNone select is appended).
	fetchCases := []struct {
		name          string
		query         string
		selectAttrs   []string
		allConditions bool
		spilled       bool
	}{
		{"3_Unscoped/dense_0match_dict_prune", `{ .tenant.tier = "does-not-exist-val" }`, nil, true, false},
		{"3_Unscoped/dense_single_rg_needle", `{ .tenant.tier = "single-rg-needle" }`, nil, true, false},
		{"3_Unscoped/dense_rare_vip", `{ .tenant.tier = "vip-rare" }`, nil, true, false},
		{"3_Unscoped/dense_common_standard", `{ .tenant.tier = "standard" }`, nil, true, false},
		{"3_Unscoped/selective_error_code", `{ .error.code = "E_TIMEOUT" }`, nil, true, false},
		{"3_Unscoped/high_card_plain_req_id", `{ .req.id = "req-050000" }`, nil, true, false},
		{"3_Unscoped/absent_key", `{ .does.not.exist = "x" }`, nil, true, false},
		{"3_Unscoped/select_selective", `{ span.http.status_code = 500 }`, []string{".error.code"}, false, false},
		{"3_Scoped/span_dense_0match", `{ span.tenant.tier = "does-not-exist-val" }`, nil, true, false},
		{"3_Scoped/span_dense_single_rg", `{ span.tenant.tier = "single-rg-needle" }`, nil, true, false},
		{"3_Scoped/span_selective", `{ span.error.code = "E_TIMEOUT" }`, nil, true, false},
		{"3_Scoped/span_dense_rare", `{ span.tenant.tier = "vip-rare" }`, nil, true, false},
		{"3_Scoped/span_high_card_plain", `{ span.req.id = "req-050000" }`, nil, true, false},
		{"3_Scoped/span_absent", `{ span.does.not.exist = "x" }`, nil, true, false},
		{"4_8109_Clean/ded_not_exists", `{ span.http.method = nil }`, nil, true, false},
		{"4_8109_Clean/ded_exists", `{ span.http.method != nil }`, nil, true, false},
		{"4_8109_Clean/ded_select", `{ span.http.status_code = 500 }`, []string{"span.http.method"}, false, false},
		{"4_8109_Clean/unscoped_ded_exists", `{ .http.method != nil }`, nil, true, false},
		{"4_8109_Spilled/ded_not_exists", `{ span.http.method = nil }`, nil, true, true},
		{"4_8109_Spilled/ded_exists", `{ span.http.method != nil }`, nil, true, true},
		{"4_8109_Spilled/ded_select", `{ span.http.status_code = 500 }`, []string{"span.http.method"}, false, true},
	}

	runFetch := func(b *testing.B, blk *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions) int {
		resp, err := blk.Fetch(ctx, req, opts)
		if err != nil {
			b.Fatal(err)
		}
		defer resp.Results.Close()
		count := 0
		for {
			ss, err := resp.Results.Next(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if ss == nil {
				break
			}
			count += len(ss.Spans)
		}
		return count
	}

	runFetchSpans := func(b *testing.B, blk *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions) int {
		resp, err := blk.FetchSpans(ctx, req, opts)
		if err != nil {
			b.Fatal(err)
		}
		defer resp.Results.Close()
		count := 0
		for {
			sp, err := resp.Results.Next(ctx)
			if err != nil {
				b.Fatal(err)
			}
			if sp == nil {
				break
			}
			count++
		}
		return count
	}

	for _, fc := range fetchCases {
		req := parseTestFetchRequest(fc.query)
		for _, sel := range fc.selectAttrs {
			req.Conditions = append(req.Conditions, traceql.Condition{
				Attribute: traceql.MustParseIdentifier(sel),
				Op:        traceql.OpNone,
			})
		}
		req.AllConditions = fc.allConditions

		pBlk, iBlk := pqBlock, idxBlock
		pCnt, iCnt := pqCounting, counting
		iOpts := idxOpts
		if fc.spilled {
			pBlk, iBlk = pqSpilled, idxSpilled
			pCnt, iCnt = pqSpilledCounting, countingSpilled
			iOpts = idxSpilledOpts
		}

		// Quick sanity check that counts match + capture single-run planner telemetry.
		idxReader, err := iBlk.getAttributeIndex(ctx, iOpts)
		require.NoError(b, err)
		c0, e0, f0, d0, dp0, un0 := idxReader.iteratorsChosen.Load(), idxReader.iteratorsPrunedEmpty.Load(), idxReader.iteratorsFallbackParquet.Load(), idxReader.dedicatedPrunedClean.Load(), idxReader.runsDictPruned.Load(), idxReader.unscopedNarrowed.Load()
		wantN := runFetch(b, pBlk, req, pqOpts)
		gotN := runFetch(b, iBlk, req, iOpts)
		narrowed := idxReader.unscopedNarrowed.Load() - un0
		if narrowed > 0 {
			// Directory scope narrowing keeps allConditions=true instead of Parquet's
			// mingled=true fallback, so Fetch skips non-matching spans up front.
			require.LessOrEqual(b, gotN, wantN, "Fetch narrowed span count exceeded Parquet on %s", fc.name)
		} else {
			require.Equal(b, wantN, gotN, "Fetch span count mismatch on %s", fc.name)
		}
		b.Logf("Case %-38s | pqSpans=%6d idxSpans=%6d | planner: chosen=%d empty=%d fallback=%d cleanDed=%d dictPruned=%d narrowed=%d",
			fc.name, wantN, gotN,
			idxReader.iteratorsChosen.Load()-c0,
			idxReader.iteratorsPrunedEmpty.Load()-e0,
			idxReader.iteratorsFallbackParquet.Load()-f0,
			idxReader.dedicatedPrunedClean.Load()-d0,
			idxReader.runsDictPruned.Load()-dp0,
			narrowed,
		)

		b.Run(fc.name+"/Fetch/Parquet", func(b *testing.B) {
			pCnt.reset()
			b.ResetTimer()
			for range b.N {
				runFetch(b, pBlk, req, pqOpts)
			}
			reportIO(b, pCnt, b.N)
		})
		b.Run(fc.name+"/Fetch/Index", func(b *testing.B) {
			iCnt.reset()
			b.ResetTimer()
			for range b.N {
				runFetch(b, iBlk, req, iOpts)
			}
			reportIO(b, iCnt, b.N)
		})
		b.Run(fc.name+"/FetchSpans/Parquet", func(b *testing.B) {
			pCnt.reset()
			b.ResetTimer()
			for range b.N {
				runFetchSpans(b, pBlk, req, pqOpts)
			}
			reportIO(b, pCnt, b.N)
		})
		b.Run(fc.name+"/FetchSpans/Index", func(b *testing.B) {
			iCnt.reset()
			b.ResetTimer()
			for range b.N {
				runFetchSpans(b, iBlk, req, iOpts)
			}
			reportIO(b, iCnt, b.N)
		})
	}
}

func TestAttributeIndexDictRGBitsetsShardedTagValues(t *testing.T) {
	ctx := context.Background()
	dcs := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Type: backend.DedicatedColumnTypeString, Name: "env"},
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeString, Name: "subject"},
	}

	// Build 4 row groups (2 traces per RG) with RG-distinct values for both dedicated and generic attrs.
	traces := make([]*Trace, 8)
	for i := range traces {
		rg := i / 2
		traces[i] = &Trace{
			TraceID: makeTraceID(i),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName:         fmt.Sprintf("svc-%d", rg),
					DedicatedAttributes: DedicatedAttributes{String01: []string{fmt.Sprintf("env-rg-%d", rg)}},
					Attrs: []Attribute{
						{Key: "cluster", Value: []string{fmt.Sprintf("cluster-rg-%d", rg)}},
					},
				},
				ScopeSpans: []ScopeSpans{{
					Spans: []Span{{
						SpanID:              makeSpanID(i, 0),
						Name:                "op",
						DedicatedAttributes: DedicatedAttributes{String01: []string{fmt.Sprintf("subj-rg-%d", rg)}},
						Attrs: []Attribute{
							{Key: "region", Value: []string{fmt.Sprintf("region-rg-%d", rg)}},
						},
					}},
				}},
			}},
		}
	}

	pqBlock, idxBlock, counting, idxOpts, _ := buildMultiRGTestBlock(t, traces, 2, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes:        64 * 1024 * 1024,
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})

	reader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)
	require.True(t, reader.hasDictRGBitsets())

	// Dedicated dictionary runs should be dictionary-only (no values/owners sections).
	var dedicatedRuns int
	for _, run := range reader.directory.Runs {
		if run.Column && run.Dictionary {
			dedicatedRuns++
			require.Zero(t, run.ValuesLength, "dedicated run %q should omit valuesData", run.key)
			require.Zero(t, run.OwnersLength, "dedicated run %q should omit owners", run.key)
		}
	}
	require.Positive(t, dedicatedRuns)

	collectValues := func(blk *backendBlock, tag traceql.Attribute, opts common.SearchOptions) []string {
		seen := make(map[string]struct{})
		err := blk.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
			seen[v.EncodeToString(false)] = struct{}{}
			return false
		}, func(uint64) {}, opts)
		require.NoError(t, err)
		vals := make([]string, 0, len(seen))
		for v := range seen {
			vals = append(vals, v)
		}
		slices.Sort(vals)
		return vals
	}

	for _, id := range []string{"resource.env", "resource.cluster", "span.subject", "span.region"} {
		tag := traceql.MustParseIdentifier(id)
		for rg := range 4 {
			t.Run(fmt.Sprintf("%s/rg-%d", id, rg), func(t *testing.T) {
				pqOpts := common.DefaultSearchOptions()
				pqOpts.StartPage, pqOpts.TotalPages = rg, 1
				sIdxOpts := idxOpts
				sIdxOpts.StartPage, sIdxOpts.TotalPages = rg, 1

				counting.reset()
				want := collectValues(pqBlock, tag, pqOpts)
				got := collectValues(idxBlock, tag, sIdxOpts)
				require.Equal(t, want, got)
				require.Len(t, got, 1)
				require.Zero(t, counting.parquetGets.Load(), "sharded tagvalues should not fall back to Parquet")
				require.Equal(t, int64(1), counting.indexGets.Load(), "sharded tagvalues should read dictionary in a single range read")
			})
		}
	}
}

func TestAttributeIndexSkipHighCardinalityRunsFallback(t *testing.T) {
	ctx := context.Background()
	dcs := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeString, Name: "ded_unique"},
	}

	// 80 traces across 4 row groups: unique_id & ded_unique have 80/80 distinct values (>=95%, >=64),
	// low_card has only 3 distinct values.
	traces := make([]*Trace, 80)
	for i := range traces {
		traces[i] = &Trace{
			TraceID: makeTraceID(i),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{ServiceName: "svc"},
				ScopeSpans: []ScopeSpans{{
					Spans: []Span{{
						SpanID:              makeSpanID(i, 0),
						Name:                "op",
						DedicatedAttributes: DedicatedAttributes{String01: []string{fmt.Sprintf("duid-%03d", i)}},
						Attrs: []Attribute{
							{Key: "unique_id", Value: []string{fmt.Sprintf("uid-%03d", i)}},
							{Key: "low_card", Value: []string{fmt.Sprintf("v-%d", i%3)}},
						},
					}},
				}},
			}},
		}
	}

	pqBlock, idxBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 20, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes:        64 * 1024 * 1024,
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})

	reader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)

	skippedKeys := make(map[string]bool)
	for _, run := range reader.directory.Runs {
		if run.Skipped {
			skippedKeys[run.key] = true
			require.Zero(t, run.Length)
		}
	}
	require.True(t, skippedKeys["unique_id"], "generic high-cardinality run should be skipped")
	require.True(t, skippedKeys["ded_unique"], "dedicated high-cardinality run should be skipped")
	require.False(t, skippedKeys["low_card"], "low-cardinality run should not be skipped")

	// SearchTagValuesV2 must fall back cleanly to Parquet for skipped runs (both full and sharded).
	for _, id := range []string{"span.unique_id", "span.ded_unique", "span.low_card"} {
		tag := traceql.MustParseIdentifier(id)
		collect := func(blk *backendBlock, opts common.SearchOptions) []string {
			seen := make(map[string]struct{})
			require.NoError(t, blk.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
				seen[v.EncodeToString(false)] = struct{}{}
				return false
			}, func(uint64) {}, opts))
			out := make([]string, 0, len(seen))
			for v := range seen {
				out = append(out, v)
			}
			slices.Sort(out)
			return out
		}
		require.Equal(t, collect(pqBlock, common.DefaultSearchOptions()), collect(idxBlock, idxOpts), "full %s", id)

		pqShard := common.DefaultSearchOptions()
		pqShard.StartPage, pqShard.TotalPages = 1, 1
		idxShard := idxOpts
		idxShard.StartPage, idxShard.TotalPages = 1, 1
		require.Equal(t, collect(pqBlock, pqShard), collect(idxBlock, idxShard), "sharded %s", id)
	}

	// TraceQL Fetch on skipped generic run must fall back to Parquet and return exact matches.
	countFetchSpans := func(blk *backendBlock, query string, opts common.SearchOptions) int {
		req := parseTestFetchRequest(query)
		resp, err := blk.FetchSpans(ctx, req, opts)
		require.NoError(t, err)
		defer resp.Results.Close()
		n := 0
		for {
			sp, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if sp == nil {
				return n
			}
			n++
		}
	}

	fbBefore := reader.iteratorsFallbackParquet.Load()
	wantUnique := countFetchSpans(pqBlock, `{ span.unique_id = "uid-042" }`, common.DefaultSearchOptions())
	gotUnique := countFetchSpans(idxBlock, `{ span.unique_id = "uid-042" }`, idxOpts)
	require.Equal(t, 1, wantUnique)
	require.Equal(t, wantUnique, gotUnique)
	require.Greater(t, reader.iteratorsFallbackParquet.Load(), fbBefore, "skipped generic run must fall back to Parquet")

	wantLow := countFetchSpans(pqBlock, `{ span.low_card = "v-1" }`, common.DefaultSearchOptions())
	gotLow := countFetchSpans(idxBlock, `{ span.low_card = "v-1" }`, idxOpts)
	require.Equal(t, wantLow, gotLow)
}

func TestAttributeIndexCostModelPrecheckDenseRun(t *testing.T) {
	ctx := context.Background()
	// Create a block where topology is much larger than resource.attrs (many spans with varied event/link counts)
	// while resource.env="prod" is the ONLY generic resource attribute on every trace.
	// That guarantees totalRunBytes + topoBytes >= parquetBytes while dictOnlyBytes < parquetBytes.
	traces := make([]*Trace, 20)
	for i := range traces {
		spans := make([]Span, 400)
		for j := range spans {
			spans[j] = Span{
				SpanID: makeSpanID(i, j),
				Name:   "op",
			}
			// Pseudo-random event/link counts defeat Snappy repetition so topology > resource.attrs Parquet size.
			h := (i*131 + j*37 + (j * j)) % 7
			if h == 0 {
				spans[j].Events = []Event{{Name: "e1"}}
			} else if h == 1 {
				spans[j].Events = []Event{{Name: "e1"}, {Name: "e2"}, {Name: "e3"}}
			}
			if (i*17+j*29)%5 == 0 {
				spans[j].Links = []Link{{TraceID: makeTraceID(0), SpanID: makeSpanID(0, 0)}}
			}
		}
		traces[i] = &Trace{
			TraceID: makeTraceID(i),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName: "svc",
					Attrs: []Attribute{
						{Key: "env", Value: []string{"prod"}},
					},
				},
				ScopeSpans: []ScopeSpans{{Spans: spans}},
			}},
		}
	}

	pqBlock, idxBlock, counting, idxOpts, _ := buildMultiRGTestBlock(t, traces, 5, backend.DedicatedColumns{}, attributeIndexWriterOptions{
		FlushBudgetBytes:        64 * 1024 * 1024,
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})

	reader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)

	// Confirm test setup satisfies the cost-model pre-check precondition: totalRun + topo >= parquetBytes > dictOnly.
	pf, _, err := idxBlock.openForSearch(ctx, common.DefaultSearchOptions())
	require.NoError(t, err)
	parquetBytes := estimateParquetAttributeBytes(pf, commonSearchRowRange{firstRG: 0, endRG: uint32(len(pf.RowGroups()))}, FieldResourceAttrKey, []string{FieldResourceAttrVal})
	var topoBytes uint64
	for _, rg := range reader.directory.RowGroupMetas {
		topoBytes += rg.TopologyLength
	}
	require.GreaterOrEqual(t, topoBytes, parquetBytes, "test setup requires topoBytes >= parquetBytes")

	countFetchSpans := func(blk *backendBlock, query string, opts common.SearchOptions) int {
		req := parseTestFetchRequest(query)
		req.AllConditions = true
		resp, err := blk.FetchSpans(ctx, req, opts)
		require.NoError(t, err)
		defer resp.Results.Close()
		n := 0
		for {
			sp, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if sp == nil {
				return n
			}
			n++
		}
	}

	// Non-matching value: dictionary pre-check prunes to empty without scanning Parquet or topology!
	counting.reset()
	emptyBefore := reader.iteratorsPrunedEmpty.Load()
	gotAbsent := countFetchSpans(idxBlock, `{ resource.env = "staging" }`, idxOpts)
	require.Zero(t, gotAbsent)
	require.Greater(t, reader.iteratorsPrunedEmpty.Load(), emptyBefore, "absent dict value should prune to empty iterator")

	// Matching dense value: must return exact match and fall back to Parquet when surviving body+topo >= parquetBytes.
	fbBefore := reader.iteratorsFallbackParquet.Load()
	wantPresent := countFetchSpans(pqBlock, `{ resource.env = "prod" }`, common.DefaultSearchOptions())
	gotPresent := countFetchSpans(idxBlock, `{ resource.env = "prod" }`, idxOpts)
	require.Equal(t, 20, wantPresent)
	require.Equal(t, wantPresent, gotPresent)
	require.Greater(t, reader.iteratorsFallbackParquet.Load(), fbBefore, "dense matching run with surviving cost >= parquetBytes should fall back to Parquet")
}

func TestAttributeIndexTopologyScopeDecodeAndQueryCache(t *testing.T) {
	ctx := context.Background()
	traces := []*Trace{{
		TraceID: makeTraceID(0),
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{ServiceName: "svc"},
			ScopeSpans: []ScopeSpans{{
				Spans: []Span{{
					SpanID: makeSpanID(0, 0),
					Name:   "op",
					Events: []Event{{Name: "ev", Attrs: []Attribute{{Key: "ek", Value: []string{"ev1"}}}}},
					Links:  []Link{{TraceID: makeTraceID(1), SpanID: makeSpanID(1, 0), Attrs: []Attribute{{Key: "lk", Value: []string{"lv1"}}}}},
				}},
			}},
		}},
	}}

	_, idxBlock, counting, idxOpts, _ := buildMultiRGTestBlock(t, traces, 1, backend.DedicatedColumns{}, attributeIndexWriterOptions{
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})
	reader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)

	// Scope-aware decoding: span scope omits event/link arrays; event scope decodes events only; link scope decodes all.
	cache := newAttributeIndexTopologyCache()
	counting.reset()

	spanTopo, err := cache.load(ctx, reader, 0, attributeIndexScopeSpan)
	require.NoError(t, err)
	require.NotEmpty(t, spanTopo.traceFirstResource)
	require.NotEmpty(t, spanTopo.scopeFirstSpan)
	require.Nil(t, spanTopo.spanFirstEvent, "span-scoped decode should omit spanFirstEvent")
	require.Nil(t, spanTopo.spanFirstLink, "span-scoped decode should omit spanFirstLink")
	require.Equal(t, int64(1), counting.indexGets.Load())

	// Same-or-lower scope reuses query cache with zero additional I/O.
	resTopo, err := cache.load(ctx, reader, 0, attributeIndexScopeResource)
	require.NoError(t, err)
	require.Same(t, spanTopo, resTopo)
	require.Equal(t, int64(1), counting.indexGets.Load())

	// Higher scope upgrades the query cache entry using cached compressed topology (zero extra backend I/O).
	evTopo, err := cache.load(ctx, reader, 0, attributeIndexScopeEvent)
	require.NoError(t, err)
	require.NotEmpty(t, evTopo.spanFirstEvent)
	require.Nil(t, evTopo.spanFirstLink, "event-scoped decode should omit spanFirstLink")
	require.Equal(t, int64(1), counting.indexGets.Load())

	linkTopo, err := cache.load(ctx, reader, 0, attributeIndexScopeLink)
	require.NoError(t, err)
	require.NotEmpty(t, linkTopo.spanFirstEvent)
	require.NotEmpty(t, linkTopo.spanFirstLink)
	require.Equal(t, int64(1), counting.indexGets.Load())

	// A separate query reuses the reader's compressed topology cache with zero backend I/O
	// while decoding into its own query-scoped instance (no decoded slice retention on reader).
	cache2 := newAttributeIndexTopologyCache()
	spanTopo2, err := cache2.load(ctx, reader, 0, attributeIndexScopeSpan)
	require.NoError(t, err)
	require.NotSame(t, spanTopo, spanTopo2)
	require.Nil(t, spanTopo2.spanFirstEvent)
	require.Equal(t, int64(1), counting.indexGets.Load())
}

func TestRequestMayUseAttributeIndex(t *testing.T) {
	tests := []struct {
		name  string
		query string
		extra []traceql.Condition
		want  bool
	}{
		{name: "empty query", query: `{}`, want: false},
		{name: "intrinsic status", query: `{ status = error }`, want: false},
		{name: "intrinsic duration and name", query: `{ duration > 10ms && name = "GET" }`, want: false},
		{name: "resource service.name filter", query: `{ resource.service.name = "api" }`, want: false},
		{
			name:  "rate by resource.service.name",
			query: `{}`,
			extra: []traceql.Condition{{Attribute: traceql.MustParseIdentifier("resource.service.name"), Op: traceql.OpNone}},
			want:  false,
		},
		{name: "unscoped service.name", query: `{ .service.name = "api" }`, want: true},
		{name: "span attribute", query: `{ span.http.method = "GET" }`, want: true},
		{name: "resource attribute", query: `{ resource.env = "prod" }`, want: true},
		{
			name:  "second pass attribute",
			query: `{ status = error }`,
			extra: []traceql.Condition{{Attribute: traceql.MustParseIdentifier("span.foo"), Op: traceql.OpNone}},
			want:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := parseTestFetchRequest(tt.query)
			if tt.name == "second pass attribute" {
				req.SecondPassConditions = append(req.SecondPassConditions, tt.extra...)
			} else {
				req.Conditions = append(req.Conditions, tt.extra...)
			}
			require.Equal(t, tt.want, requestMayUseAttributeIndex(req))
		})
	}

	// Verify Fetch and FetchSpans perform zero reads on attribute.index for pure-intrinsic queries.
	ctx := context.Background()
	traces := []*Trace{{
		TraceID: makeTraceID(0),
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{ServiceName: "api"},
			ScopeSpans: []ScopeSpans{{
				Spans: []Span{{
					SpanID:     makeSpanID(0, 0),
					Name:       "GET",
					StatusCode: 2,
				}},
			}},
		}},
	}}
	_, idxBlock, counting, idxOpts, _ := buildMultiRGTestBlock(t, traces, 1, backend.DedicatedColumns{}, attributeIndexWriterOptions{
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})
	counting.reset()

	for _, q := range []string{`{}`, `{ status = error }`, `{ resource.service.name = "api" }`} {
		req := parseTestFetchRequest(q)
		resp, err := idxBlock.FetchSpans(ctx, req, idxOpts)
		require.NoError(t, err)
		for {
			sp, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if sp == nil {
				break
			}
		}
		resp.Results.Close()

		fResp, err := idxBlock.Fetch(ctx, req, idxOpts)
		require.NoError(t, err)
		for {
			tr, err := fResp.Results.Next(ctx)
			require.NoError(t, err)
			if tr == nil {
				break
			}
		}
		fResp.Results.Close()
	}
	require.Zero(t, counting.indexGets.Load(), "pure-intrinsic queries must never open or read attribute.index")
}

func TestAttributeIndexCustomFileName(t *testing.T) {
	ctx := context.Background()
	traces := []*Trace{{
		TraceID: makeTraceID(0),
		ResourceSpans: []ResourceSpans{{
			Resource: Resource{ServiceName: "api"},
			ScopeSpans: []ScopeSpans{{
				Spans: []Span{{
					SpanID: makeSpanID(0, 0),
					Name:   "op",
					Attrs:  []Attribute{{Key: "custom_key", Value: []string{"custom_val"}}},
				}},
			}},
		}},
	}}

	var parquetBuf bytes.Buffer
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{})
	pw := parquet.NewGenericWriter[*Trace](&parquetBuf, schema, parquet.Compression(&parquet.Zstd))
	_, err := pw.Write(traces)
	require.NoError(t, err)
	require.NoError(t, pw.Close())
	parquetBytes := parquetBuf.Bytes()

	pf, err := parquet.OpenFile(bytes.NewReader(parquetBytes), int64(len(parquetBytes)))
	require.NoError(t, err)

	meta := backend.NewBlockMeta("single", uuid.New(), VersionString)
	meta.Size_ = uint64(len(parquetBytes))

	var indexBuf bytes.Buffer
	_, err = BuildAttributeIndex(pf, meta, &indexBuf, AttributeIndexBuildOptions{
		IncludeIterators:        true,
		IncludeDictRGBitsets:    true,
		SkipHighCardinalityRuns: true,
	})
	require.NoError(t, err)

	const customName = "attribute.owner-major-v2.index"
	var customReads atomic.Int64
	reader := &customNameReader{
		Reader:     &bytesBackendReader{data: parquetBytes},
		customName: customName,
		object:     indexBuf.Bytes(),
		reads:      &customReads,
	}
	blk := newBackendBlock(meta, reader)

	opts := common.DefaultSearchOptions()
	opts.AttributeIndexSize = uint64(indexBuf.Len())
	opts.AttributeIndexFile = customName

	var got []string
	err = blk.SearchTagValuesV2(ctx, traceql.MustParseIdentifier("span.custom_key"), func(v traceql.Static) bool {
		got = append(got, v.EncodeToString(false))
		return false
	}, func(uint64) {}, opts)
	require.NoError(t, err)
	require.Equal(t, []string{"custom_val"}, got)
	require.Positive(t, customReads.Load(), "should read from custom attribute index filename")
}

type customNameReader struct {
	backend.Reader
	customName string
	object     []byte
	reads      *atomic.Int64
}

func (r *customNameReader) ReadRange(ctx context.Context, name string, blockID uuid.UUID, tenantID string, offset uint64, buffer []byte, cacheInfo *backend.CacheInfo) error {
	if name == r.customName {
		r.reads.Add(1)
		if offset > uint64(len(r.object)) || len(buffer) > len(r.object)-int(offset) {
			return io.ErrUnexpectedEOF
		}
		copy(buffer, r.object[offset:])
		return nil
	}
	return r.Reader.ReadRange(ctx, name, blockID, tenantID, offset, buffer, cacheInfo)
}
