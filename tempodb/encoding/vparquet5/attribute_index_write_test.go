package vparquet5

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

func TestAttributeIndexAddRawMatchesAddTrace(t *testing.T) {
	for _, spilled := range []bool{false, true} {
		mode := "clean"
		if spilled {
			mode = "spilled"
		}
		t.Run(mode, func(t *testing.T) {
			traces, dcs := buildEdgeCaseTraces(spilled)
			schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: dcs})
			meta := backend.NewBlockMeta("tenant-raw", uuid.New(), VersionString)
			meta.DedicatedColumns = dcs
			meta.TotalObjects = int64(len(traces))

			opts := attributeIndexWriterOptions{
				FlushBudgetBytes: 0,
				IncludeIterators: true,
			}

			var traceBuf, rawBuf bytes.Buffer
			wTrace, err := newAttributeIndexWriter(meta, schema, &traceBuf, opts)
			require.NoError(t, err)
			wRaw, err := newAttributeIndexWriter(meta, schema, &rawBuf, opts)
			require.NoError(t, err)

			const tracesPerRG = 15
			var rowBuf parquet.Row
			for i, tr := range traces {
				require.NoError(t, wTrace.AddTrace(tr))
				rowBuf = schema.Deconstruct(rowBuf[:0], tr)
				require.NoError(t, wRaw.AddRaw(rowBuf))
				if (i+1)%tracesPerRG == 0 {
					require.NoError(t, wTrace.EndRowGroup())
					require.NoError(t, wRaw.EndRowGroup())
				}
			}

			var footerHash [32]byte
			stTrace, err := wTrace.Complete(123456, 4096, footerHash)
			require.NoError(t, err)
			stRaw, err := wRaw.Complete(123456, 4096, footerHash)
			require.NoError(t, err)

			require.Equal(t, stTrace, stRaw, "build stats mismatch between AddTrace and AddRaw")
			require.Equal(t, traceBuf.Bytes(), rawBuf.Bytes(), "attribute.index bytes must be bit-for-bit identical between AddTrace and AddRaw")
		})
	}
}

func TestAttributeIndexMidRGFlushEquivalence(t *testing.T) {
	traces, dcs, blockStart, blockEnd := buildMetricsTraces(200, 10, true)
	pqBlock, idxBlock, _, idxOpts, _ := buildMultiRGTestBlock(t, traces, 50, dcs, attributeIndexWriterOptions{
		FlushBudgetBytes: 0,
		MaxBufferedBytes: 4096, // force many mid-RG flushes inside every RG!
		IncludeIterators: true,
	})

	ctx := context.Background()
	idxReader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)
	// 4 RGs with 4 KiB mid-RG cap must produce significantly more flushes than 4*5 = 20.
	require.Greater(t, len(idxReader.directory.Flushes), 25, "expected mid-RG flushes to trigger")
	t.Logf("Mid-RG flush count=%d across %d RGs (runs=%d)", len(idxReader.directory.Flushes), idxReader.directory.RowGroups, len(idxReader.directory.Runs))

	// 1. Metadata equivalence (SearchTags & SearchTagValues)
	pqTags := map[string]struct{}{}
	idxTags := map[string]struct{}{}
	require.NoError(t, pqBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		pqTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, common.DefaultSearchOptions()))
	require.NoError(t, idxBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		idxTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, idxOpts))
	require.Equal(t, pqTags, idxTags)

	// 2. Fetch & FetchSpans equivalence
	queries := []string{
		`{ span.tenant.tier = "vip-rare" }`,
		`{ .tenant.tier = "standard" }`,
		`{ .error.code = "E_TIMEOUT" }`,
		`{ span.req.id = "req-000500" }`,
		`{ span.http.method != nil }`,
		`{ span.http.method = nil }`,
		`{ span.http.status_code = 500 }`,
	}
	for _, q := range queries {
		req := parseTestFetchRequest(q)
		wantF, _ := collectFetchSpans(t, pqBlock, req, common.DefaultSearchOptions(), false)
		gotF, _ := collectFetchSpans(t, idxBlock, req, idxOpts, true)
		require.Equal(t, wantF, gotF, "mid-RG Fetch mismatch for %s", q)

		wantS, _ := collectFetchSpansOnly(t, pqBlock, req, common.DefaultSearchOptions(), false)
		gotS, _ := collectFetchSpansOnly(t, idxBlock, req, idxOpts, true)
		require.Equal(t, wantS, gotS, "mid-RG FetchSpans mismatch for %s", q)
	}

	// 3. TraceQL Metrics equivalence with mid-RG flushes
	pqFetcher := newBlockFetcher(pqBlock, common.DefaultSearchOptions())
	idxFetcher := newBlockFetcher(idxBlock, idxOpts)
	eng := traceql.NewEngine()
	for _, mq := range []string{
		`{} | rate() by (span.tenant.tier)`,
		`{ span.http.status_code = 500 } | rate() by (span.error.code)`,
		`{ span.http.method != nil } | rate() by (span.http.status_code)`,
	} {
		req := &tempopb.QueryRangeRequest{
			Query:     mq,
			Step:      uint64(time.Minute),
			Start:     uint64(blockStart.UnixNano()),
			End:       uint64(blockEnd.Add(time.Minute).UnixNano()),
			MaxSeries: 1000,
		}
		run := func(f traceql.SpansetFetcher) traceql.SeriesSet {
			eval, err := eng.CompileMetricsQueryRange(req, traceql.WithSpanOnlyFetch(true))
			require.NoError(t, err)
			require.NoError(t, eval.Do(ctx, f, uint64(blockStart.UnixNano()), uint64(blockEnd.UnixNano()), int(req.MaxSeries)))
			return eval.Results()
		}
		want := run(pqFetcher)
		got := run(idxFetcher)
		require.Equal(t, len(want), len(got), "mid-RG metrics series mismatch for %s", mq)
		for k, s := range want {
			requireFloatSliceEqual(t, s.Values, got[k].Values, "mid-RG metrics values mismatch for %s", mq)
		}
	}
}

func TestAttributeIndexStreamingBlockAndCompactionE2E(t *testing.T) {
	dir := t.TempDir()
	rawR, rawW, _, err := local.New(&local.Config{Path: dir})
	require.NoError(t, err)
	r := backend.NewReader(rawR)
	w := backend.NewWriter(rawW)
	ctx := context.Background()

	traces, dcs, blockStart, blockEnd := buildMetricsTraces(200, 10, true)
	cfg := &common.BlockConfig{
		BloomFP:                        0.01,
		BloomShardSizeBytes:            100 * 1024,
		RowGroupSizeBytes:              200_000, // force multiple row groups per block
		DedicatedColumns:               dcs,
		AttributeIndexEnabled:          true,
		AttributeIndexMaxBufferedBytes: 64 * 1024, // exercise mid-RG flushes inside streamingBlock too
	}

	// Build 4 input blocks via streamingBlock (simulating 4 ingester flushes with overlapping traces).
	var inputs []*backend.BlockMeta
	const numInputs = 4
	chunkSize := len(traces) / numInputs
	for bi := range numInputs {
		start := bi * chunkSize
		end := start + chunkSize
		if bi == numInputs-1 {
			end = len(traces)
		}
		// Include 5 overlapping traces from previous block to exercise combiner/dedup in Compactor.Compact!
		sliceStart := start
		if bi > 0 {
			sliceStart = max(0, start-5)
		}
		blockTraces := traces[sliceStart:end]
		meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-e2e", blockTraces, blockStart, blockEnd, false)
		inputs = append(inputs, meta)

		// Verify inline attribute.index was written to local backend for each flushed block.
		aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
		st, statErr := os.Stat(aiPath)
		require.NoError(t, statErr, "expected attribute.index on disk for input block %d", bi)
		require.Greater(t, st.Size(), int64(attributeIndexHeaderSize+attributeIndexTrailerSize))
	}

	// Compact all 4 blocks into 1 output block via real Compactor.Compact (AddRaw path!).
	compactor := NewCompactor(common.CompactionOptions{
		BlockConfig:       *cfg,
		OutputBlocks:      1,
		MaxBytesPerTrace:  50_000_000,
		ObjectsCombined:   func(_, _ int) {},
		ObjectsWritten:    func(_, _ int) {},
		BytesWritten:      func(_, _ int) {},
		TraceWritten:      func(_, _ int) {},
		SpansDiscarded:    func(_, _, _ string, _ int) {},
		DisconnectedTrace: func() {},
		RootlessTrace:     func() {},
		DedupedSpans:      func(_, _ int) {},
	})
	compacted, err := compactor.Compact(ctx, log.NewNopLogger(), r, w, inputs)
	require.NoError(t, err)
	require.Len(t, compacted, 1)

	outMeta := compacted[0]
	aiPath := filepath.Join(dir, outMeta.TenantID, uuid.UUID(outMeta.BlockID).String(), AttributeIndexFileName)
	st, err := os.Stat(aiPath)
	require.NoError(t, err, "expected inline attribute.index on compacted block")
	aiSize := uint64(st.Size())
	t.Logf("Compacted block: data.parquet=%d B, attribute.index=%d B (%.1f%%), objects=%d",
		outMeta.Size_, aiSize, float64(aiSize)*100/float64(outMeta.Size_), outMeta.TotalObjects)

	// Open the compacted block with Parquet-only vs inline attribute.index and verify 100% query equivalence!
	pqBlock := newBackendBlock(outMeta, r)
	idxBlock := newBackendBlock(outMeta, r)
	pqOpts := common.DefaultSearchOptions()
	idxOpts := common.DefaultSearchOptions()
	idxOpts.AttributeIndexSize = aiSize

	// Validate inspection succeeds on the compacted inline index.
	insp, err := InspectAttributeIndex(ctx, r, outMeta, aiSize)
	require.NoError(t, err)
	require.Greater(t, insp.Entries, uint64(0))

	// Search + FetchSpans + Metrics equivalence on compacted block!
	eng := traceql.NewEngine()
	for _, q := range []string{
		`{ span.tenant.tier = "vip-rare" }`,
		`{ .error.code = "E_TIMEOUT" }`,
		`{ span.http.method != nil }`,
		`{ span.http.method = nil }`,
		`{ span.http.status_code = 500 } | select(.error.code, span.http.method)`,
	} {
		wantResp, err := eng.ExecuteSearch(ctx, &tempopb.SearchRequest{Query: q, Limit: 500, SpansPerSpanSet: 50}, newBlockFetcher(pqBlock, pqOpts))
		require.NoError(t, err)
		gotResp, err := eng.ExecuteSearch(ctx, &tempopb.SearchRequest{Query: q, Limit: 500, SpansPerSpanSet: 50}, newBlockFetcher(idxBlock, idxOpts))
		require.NoError(t, err)
		require.Equal(t, len(wantResp.Traces), len(gotResp.Traces), "compacted ExecuteSearch trace count mismatch for %s", q)
	}

	for _, mq := range []string{
		`{} | rate() by (span.tenant.tier)`,
		`{ span.http.status_code = 500 } | rate() by (span.error.code)`,
		`{} | rate() by (span.http.method)`,
	} {
		req := &tempopb.QueryRangeRequest{
			Query:     mq,
			Step:      uint64(time.Minute),
			Start:     uint64(blockStart.UnixNano()),
			End:       uint64(blockEnd.Add(time.Minute).UnixNano()),
			MaxSeries: 1000,
		}
		runM := func(f traceql.SpansetFetcher) traceql.SeriesSet {
			eval, err := eng.CompileMetricsQueryRange(req, traceql.WithSpanOnlyFetch(true))
			require.NoError(t, err)
			require.NoError(t, eval.Do(ctx, f, uint64(blockStart.UnixNano()), uint64(blockEnd.UnixNano()), int(req.MaxSeries)))
			return eval.Results()
		}
		want := runM(newBlockFetcher(pqBlock, pqOpts))
		got := runM(newBlockFetcher(idxBlock, idxOpts))
		require.Equal(t, len(want), len(got), "compacted metrics series mismatch for %s", mq)
		for k, s := range want {
			requireFloatSliceEqual(t, s.Values, got[k].Values, "compacted metrics values mismatch for %s", mq)
		}
	}
}

func TestAttributeIndexFailOpenGuardrails(t *testing.T) {
	ctx := context.Background()

	t.Run("cardinality_bomb_max_unique_keys", func(t *testing.T) {
		dir := t.TempDir()
		rawR, rawW, _, err := local.New(&local.Config{Path: dir})
		require.NoError(t, err)
		r := backend.NewReader(rawR)
		w := backend.NewWriter(rawW)

		// Construct traces with 2,000 unique span attribute keys (exceeding MaxUniqueKeys=256).
		traces := make([]*Trace, 100)
		for ti := range traces {
			spans := make([]Span, 4)
			for si := range spans {
				g := ti*4 + si
				attrs := make([]Attribute, 5)
				for ai := range attrs {
					attrs[ai] = Attribute{
						Key:   fmt.Sprintf("bomb.key.%05d", g*5+ai),
						Value: []string{"v"},
					}
				}
				spans[si] = Span{
					SpanID:            makeSpanID(ti, si),
					Name:              "op",
					StartTimeUnixNano: uint64(1_000_000 + g*100),
					DurationNano:      500,
					Attrs:             attrs,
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

		cfg := &common.BlockConfig{
			BloomFP:                     0.01,
			BloomShardSizeBytes:         100 * 1024,
			RowGroupSizeBytes:           100_000,
			AttributeIndexEnabled:       true,
			AttributeIndexMaxUniqueKeys: 256,
		}
		meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-bomb", traces, time.Now(), time.Now(), false)
		aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
		_, statErr := os.Stat(aiPath)
		require.True(t, os.IsNotExist(statErr), "partial attribute.index must be removed on fail-open abort")

		// Parquet block itself must be completely intact and queryable.
		blk := newBackendBlock(meta, r)
		got, _ := collectFetchSpans(t, blk, parseTestFetchRequest(`{ span.bomb.key.00010 = "v" }`), common.DefaultSearchOptions(), false)
		require.Len(t, got, 1)
	})

	t.Run("max_index_bytes_abort_and_cleanup", func(t *testing.T) {
		dir := t.TempDir()
		rawR, rawW, _, err := local.New(&local.Config{Path: dir})
		require.NoError(t, err)
		r := backend.NewReader(rawR)
		w := backend.NewWriter(rawW)

		traces, dcs, bStart, bEnd := buildMetricsTraces(100, 10, false)
		cfg := &common.BlockConfig{
			BloomFP:                0.01,
			BloomShardSizeBytes:    100 * 1024,
			RowGroupSizeBytes:      50_000, // force multiple RG flushes so append starts before aborting
			DedicatedColumns:       dcs,
			AttributeIndexEnabled:  true,
			AttributeIndexMaxBytes: 1024, // tiny cap forces abort after first flush!
		}
		meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-cap", traces, bStart, bEnd, false)
		aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
		_, statErr := os.Stat(aiPath)
		require.True(t, os.IsNotExist(statErr), "partial attribute.index must be deleted when MaxIndexBytes aborts after append")

		blk := newBackendBlock(meta, r)
		got, _ := collectFetchSpans(t, blk, parseTestFetchRequest(`{ span.tenant.tier = "vip-rare" }`), common.DefaultSearchOptions(), false)
		require.NotEmpty(t, got)
	})
}

func createLocalBlockFromTracesWithStats(
	tb testing.TB,
	ctx context.Context,
	cfg *common.BlockConfig,
	r backend.Reader,
	w backend.Writer,
	tenantID string,
	traces []*Trace,
	startTime, endTime time.Time,
	useRaw bool,
) (*backend.BlockMeta, int, int) {
	tb.Helper()
	meta := backend.NewBlockMeta(tenantID, uuid.New(), VersionString)
	meta.StartTime = startTime
	meta.EndTime = endTime
	meta.DedicatedColumns = cfg.DedicatedColumns
	meta.TotalObjects = int64(len(traces))

	sb, newMeta := newStreamingBlock(ctx, cfg, meta, r, w, tempo_io.NewBufferedWriter)
	var schema *parquet.Schema
	var rowBuf parquet.Row
	if useRaw {
		schema, _, _ = SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: cfg.DedicatedColumns})
	}
	for _, tr := range traces {
		if sb.EstimatedBufferedBytes() > 0 && sb.EstimatedBufferedBytes() > cfg.RowGroupSizeBytes {
			_, err := sb.Flush()
			require.NoError(tb, err)
		}
		if useRaw {
			rowBuf = schema.Deconstruct(rowBuf[:0], tr)
			require.NoError(tb, sb.AddRaw(tr.TraceID, rowBuf, 0, 0))
		} else {
			require.NoError(tb, sb.Add(tr, 0, 0))
		}
		if sb.EstimatedBufferedBytes() > cfg.RowGroupSizeBytes || sb.RowGroupFull() {
			_, err := sb.Flush()
			require.NoError(tb, err)
		}
	}
	_, err := sb.Complete()
	require.NoError(tb, err)
	return newMeta, sb.attrIndexPeakBufBytes, sb.attrIndexMidRGFlushes
}

func createLocalBlockFromTraces(
	tb testing.TB,
	ctx context.Context,
	cfg *common.BlockConfig,
	r backend.Reader,
	w backend.Writer,
	tenantID string,
	traces []*Trace,
	startTime, endTime time.Time,
	useRaw bool,
) *backend.BlockMeta {
	meta, _, _ := createLocalBlockFromTracesWithStats(tb, ctx, cfg, r, w, tenantID, traces, startTime, endTime, useRaw)
	return meta
}

func BenchmarkAttributeIndexWritePath(b *testing.B) {
	ctx := context.Background()
	l := log.NewNopLogger()

	// 1. Ingester Flush (streamingBlock.Add): 100k spans (10k traces x 10 spans, 4 RGs)
	traces, dcs, bStart, bEnd := buildMetricsTraces(10_000, 10, false)
	for _, withIndex := range []bool{false, true} {
		label := "ParquetOnly"
		if withIndex {
			label = "ParquetPlusIndex"
		}
		b.Run("1_Flush_100kSpans/"+label, func(b *testing.B) {
			dir := b.TempDir()
			rawR, rawW, _, err := local.New(&local.Config{Path: dir})
			require.NoError(b, err)
			r := backend.NewReader(rawR)
			w := backend.NewWriter(rawW)
			cfg := &common.BlockConfig{
				BloomFP:               0.01,
				BloomShardSizeBytes:   100 * 1024,
				RowGroupSizeBytes:     2_500_000, // ~4 RGs for 100k spans
				DedicatedColumns:      dcs,
				AttributeIndexEnabled: withIndex,
			}

			var lastMeta *backend.BlockMeta
			var peakBuf, midFlushes int
			b.ResetTimer()
			for range b.N {
				lastMeta, peakBuf, midFlushes = createLocalBlockFromTracesWithStats(b, ctx, cfg, r, w, "tenant-bench", traces, bStart, bEnd, false)
			}
			b.StopTimer()
			if withIndex && lastMeta != nil {
				st, err := os.Stat(filepath.Join(dir, lastMeta.TenantID, uuid.UUID(lastMeta.BlockID).String(), AttributeIndexFileName))
				require.NoError(b, err)
				b.ReportMetric(float64(st.Size()), "idx-B")
				b.ReportMetric(float64(st.Size())*100/float64(lastMeta.Size_), "idx-%")
				b.ReportMetric(float64(peakBuf), "peakBuf-B")
				b.ReportMetric(float64(midFlushes), "midFlushes")
			}
			b.ReportMetric(float64(lastMeta.Size_), "pq-B")
			b.ReportMetric(float64(100_000)/b.Elapsed().Seconds()*float64(b.N), "spans/s")
		})
	}

	// 2. Compaction (Compactor.Compact via AddRaw): 4 input blocks -> 1 compacted block (100k spans)
	{
		setupDir := b.TempDir()
		rawR, rawW, _, err := local.New(&local.Config{Path: setupDir})
		require.NoError(b, err)
		r := backend.NewReader(rawR)
		w := backend.NewWriter(rawW)
		baseCfg := &common.BlockConfig{
			BloomFP:             0.01,
			BloomShardSizeBytes: 100 * 1024,
			RowGroupSizeBytes:   2_500_000,
			DedicatedColumns:    dcs,
		}
		var inputs []*backend.BlockMeta
		for bi := range 4 {
			inputs = append(inputs, createLocalBlockFromTraces(b, ctx, baseCfg, r, w, "tenant-compact", traces[bi*2500:(bi+1)*2500], bStart, bEnd, false))
		}

		variants := []struct {
			name        string
			enabled     bool
			maxBuffered int
		}{
			{"ParquetOnly", false, 0},
			{"ParquetPlusIndex_Default32MiB", true, 32 * 1024 * 1024},
			{"ParquetPlusIndex_Tight2MiB", true, 2 * 1024 * 1024},
		}
		for _, v := range variants {
			b.Run("2_Compact_4to1_100kSpans/"+v.name, func(b *testing.B) {
				cfg := *baseCfg
				cfg.AttributeIndexEnabled = v.enabled
				cfg.AttributeIndexMaxBufferedBytes = v.maxBuffered
				c := NewCompactor(common.CompactionOptions{
					BlockConfig:       cfg,
					OutputBlocks:      1,
					MaxBytesPerTrace:  50_000_000,
					ObjectsCombined:   func(_, _ int) {},
					ObjectsWritten:    func(_, _ int) {},
					BytesWritten:      func(_, _ int) {},
					TraceWritten:      func(_, _ int) {},
					SpansDiscarded:    func(_, _, _ string, _ int) {},
					DisconnectedTrace: func() {},
					RootlessTrace:     func() {},
					DedupedSpans:      func(_, _ int) {},
				})
				var out []*backend.BlockMeta
				b.ResetTimer()
				for range b.N {
					out, err = c.Compact(ctx, l, r, w, inputs)
					require.NoError(b, err)
				}
				b.StopTimer()
				if v.enabled && len(out) > 0 {
					st, err := os.Stat(filepath.Join(setupDir, out[0].TenantID, uuid.UUID(out[0].BlockID).String(), AttributeIndexFileName))
					require.NoError(b, err)
					b.ReportMetric(float64(st.Size()), "idx-B")
					b.ReportMetric(float64(st.Size())*100/float64(out[0].Size_), "idx-%")
				}
				b.ReportMetric(float64(out[0].Size_), "pq-B")
				b.ReportMetric(float64(100_000)/b.Elapsed().Seconds()*float64(b.N), "spans/s")
			})
		}
	}

	// 3. Adversarial High-Cardinality Plain Workload: 100k spans, 100% unique req.id + trace.tag on every span!
	{
		hcTraces := make([]*Trace, 10_000)
		for ti := range hcTraces {
			spans := make([]Span, 10)
			for si := range spans {
				g := ti*10 + si
				spans[si] = Span{
					SpanID:            makeSpanID(ti, si),
					Name:              "op",
					StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(g*1000),
					DurationNano:      500_000,
					Attrs: []Attribute{
						{Key: "req.uuid", Value: []string{fmt.Sprintf("req-%08d-%08x", g, g*2654435761)}},
						{Key: "session.tok", Value: []string{fmt.Sprintf("tok-%08d-%08x", g, g*2246822519)}},
						{Key: "tenant.tier", Value: []string{"standard"}},
					},
				}
			}
			hcTraces[ti] = &Trace{
				TraceID:           makeTraceID(ti),
				StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(ti*10000),
				EndTimeUnixNano:   uint64(bStart.UnixNano()) + uint64(ti*10000+500000),
				ResourceSpans: []ResourceSpans{{
					Resource:   Resource{ServiceName: "hc-svc"},
					ScopeSpans: []ScopeSpans{{Spans: spans, SpanCount: int32(len(spans))}},
				}},
			}
		}

		for _, v := range []struct {
			name        string
			enabled     bool
			maxBuffered int
		}{
			{"ParquetOnly", false, 0},
			{"ParquetPlusIndex_Default32MiB", true, 32 * 1024 * 1024},
			{"ParquetPlusIndex_Tight2MiB", true, 2 * 1024 * 1024},
		} {
			b.Run("3_HighCardPlain_100kSpans/"+v.name, func(b *testing.B) {
				dir := b.TempDir()
				rawR, rawW, _, err := local.New(&local.Config{Path: dir})
				require.NoError(b, err)
				r := backend.NewReader(rawR)
				w := backend.NewWriter(rawW)
				cfg := &common.BlockConfig{
					BloomFP:                        0.01,
					BloomShardSizeBytes:            100 * 1024,
					RowGroupSizeBytes:              4_000_000,
					AttributeIndexEnabled:          v.enabled,
					AttributeIndexMaxBufferedBytes: v.maxBuffered,
				}
				var lastMeta *backend.BlockMeta
				var peakBuf, midFlushes int
				b.ResetTimer()
				for range b.N {
					lastMeta, peakBuf, midFlushes = createLocalBlockFromTracesWithStats(b, ctx, cfg, r, w, "tenant-hc", hcTraces, bStart, bEnd, false)
				}
				b.StopTimer()
				if v.enabled {
					st, err := os.Stat(filepath.Join(dir, lastMeta.TenantID, uuid.UUID(lastMeta.BlockID).String(), AttributeIndexFileName))
					require.NoError(b, err)
					b.ReportMetric(float64(st.Size()), "idx-B")
					b.ReportMetric(float64(st.Size())*100/float64(lastMeta.Size_), "idx-%")
					b.ReportMetric(float64(peakBuf), "peakBuf-B")
					b.ReportMetric(float64(midFlushes), "midFlushes")
				}
				b.ReportMetric(float64(lastMeta.Size_), "pq-B")
			})
		}
	}

	// 4. Adversarial Key Cardinality Bomb (fail-open): 10k spans with 20k unique keys, MaxUniqueKeys=4096
	{
		bombTraces := make([]*Trace, 1_000)
		for ti := range bombTraces {
			spans := make([]Span, 10)
			for si := range spans {
				g := ti*10 + si
				spans[si] = Span{
					SpanID:            makeSpanID(ti, si),
					Name:              "op",
					StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(g*1000),
					DurationNano:      500_000,
					Attrs: []Attribute{
						{Key: fmt.Sprintf("dyn.k.%06d", g*2), Value: []string{"1"}},
						{Key: fmt.Sprintf("dyn.k.%06d", g*2+1), Value: []string{"2"}},
					},
				}
			}
			bombTraces[ti] = &Trace{
				TraceID:           makeTraceID(ti),
				StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(ti*10000),
				EndTimeUnixNano:   uint64(bStart.UnixNano()) + uint64(ti*10000+500000),
				ResourceSpans: []ResourceSpans{{
					Resource:   Resource{ServiceName: "bomb-svc"},
					ScopeSpans: []ScopeSpans{{Spans: spans, SpanCount: int32(len(spans))}},
				}},
			}
		}

		for _, withIndex := range []bool{false, true} {
			label := "ParquetOnly"
			if withIndex {
				label = "ParquetPlusIndex_FailOpen4096"
			}
			b.Run("4_KeyBomb_20kKeys/"+label, func(b *testing.B) {
				dir := b.TempDir()
				rawR, rawW, _, err := local.New(&local.Config{Path: dir})
				require.NoError(b, err)
				r := backend.NewReader(rawR)
				w := backend.NewWriter(rawW)
				cfg := &common.BlockConfig{
					BloomFP:                     0.01,
					BloomShardSizeBytes:         100 * 1024,
					RowGroupSizeBytes:           2_500_000,
					AttributeIndexEnabled:       withIndex,
					AttributeIndexMaxUniqueKeys: 4096,
				}
				b.ResetTimer()
				for range b.N {
					_ = createLocalBlockFromTraces(b, ctx, cfg, r, w, "tenant-bomb", bombTraces, bStart, bEnd, false)
				}
			})
		}
	}
}
