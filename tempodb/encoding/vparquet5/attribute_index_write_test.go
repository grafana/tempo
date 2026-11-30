package vparquet5

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

func makeWriteTestTraceID(idx int) []byte {
	id := make([]byte, 16)
	binary.BigEndian.PutUint64(id[8:], uint64(idx+1))
	id[0] = 0xaa
	return id
}

func makeWriteTestSpanID(traceIdx, spanIdx int) []byte {
	id := make([]byte, 8)
	binary.BigEndian.PutUint32(id[0:4], uint32(traceIdx+1))
	binary.BigEndian.PutUint32(id[4:8], uint32(spanIdx+1))
	return id
}

func buildWritePathTestTraces(numTraces, spansPerTrace int, spillDedicated bool) ([]*Trace, backend.DedicatedColumns, time.Time, time.Time) {
	dcs := backend.DedicatedColumns{
		{Name: "cluster", Type: backend.DedicatedColumnTypeString, Scope: backend.DedicatedColumnScopeResource},
		{Name: "env", Type: backend.DedicatedColumnTypeString, Scope: backend.DedicatedColumnScopeResource},
		{Name: "http.method", Type: backend.DedicatedColumnTypeString, Scope: backend.DedicatedColumnScopeSpan},
		{Name: "http.status_code", Type: backend.DedicatedColumnTypeInt, Scope: backend.DedicatedColumnScopeSpan},
	}

	services := []string{"frontend", "api-gateway", "checkout", "payments", "inventory"}
	clusters := []string{"prod-us-east", "prod-eu-west", "staging-us"}
	envs := []string{"prod", "staging"}
	methods := []string{"GET", "POST", "PUT", "DELETE"}
	statuses := []int64{200, 200, 200, 201, 404, 500}
	tiers := []string{"standard", "standard", "standard", "pro", "vip-rare"}
	errCodes := []string{"E_TIMEOUT", "E_CONN", "E_AUTH"}

	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	end := start.Add(5 * time.Minute)
	traces := make([]*Trace, numTraces)

	unsup := "unsupported-blob"
	for ti := range numTraces {
		tStart := start.Add(time.Duration(ti) * 100 * time.Millisecond)
		spans := make([]Span, spansPerTrace)
		for si := range spansPerTrace {
			g := ti*spansPerTrace + si
			sStart := tStart.Add(time.Duration(si) * 5 * time.Millisecond)
			status := statuses[g%len(statuses)]
			attrs := []Attribute{
				{Key: "tenant.tier", Value: []string{tiers[g%len(tiers)]}},
				{Key: "retry.count", ValueInt: []int64{int64(g % 4)}},
				{Key: "latency.ratio", ValueDouble: []float64{float64(g%10) / 10.0}},
				{Key: "cache.hit", ValueBool: []bool{g%3 == 0}},
				{Key: "tags.multi", Value: []string{"alpha", tiers[g%len(tiers)]}},
				{Key: "raw.blob", ValueUnsupported: &unsup},
			}
			if status >= 500 {
				attrs = append(attrs, Attribute{Key: "error.code", Value: []string{errCodes[g%len(errCodes)]}})
			}
			var ded DedicatedAttributes
			if g%5 != 0 {
				ded.String01 = []string{methods[g%len(methods)]}
			}
			ded.Int01 = []int64{status}
			if spillDedicated && g%7 == 0 {
				attrs = append(attrs, Attribute{Key: "http.method", Value: []string{"PATCH"}})
			}

			var events []Event
			if si%3 == 0 {
				events = []Event{{
					TimeSinceStartNano: 1000,
					Name:               "evt",
					Attrs:              []Attribute{{Key: "event.kind", Value: []string{"log"}}},
				}}
			}
			var links []Link
			if si%4 == 0 {
				links = []Link{{
					TraceID: makeWriteTestTraceID(ti),
					SpanID:  makeWriteTestSpanID(ti, 0),
					Attrs:   []Attribute{{Key: "link.reason", Value: []string{"async"}}},
				}}
			}

			spans[si] = Span{
				SpanID:              makeWriteTestSpanID(ti, si),
				Name:                fmt.Sprintf("op-%d", si%3),
				StartTimeUnixNano:   uint64(sStart.UnixNano()),
				DurationNano:        uint64(1_000_000 + (g%10)*100_000),
				Attrs:               attrs,
				DedicatedAttributes: ded,
				Events:              events,
				Links:               links,
			}
		}

		resAttrs := []Attribute{{Key: "host.arch", Value: []string{"amd64"}}}
		if spillDedicated && ti%9 == 0 {
			resAttrs = append(resAttrs, Attribute{Key: "cluster", Value: []string{"spilled-cluster"}})
		}
		traces[ti] = &Trace{
			TraceID:           makeWriteTestTraceID(ti),
			StartTimeUnixNano: uint64(tStart.UnixNano()),
			EndTimeUnixNano:   uint64(tStart.Add(time.Second).UnixNano()),
			ResourceSpans: []ResourceSpans{{
				Resource: Resource{
					ServiceName: services[ti%len(services)],
					Attrs:       resAttrs,
					DedicatedAttributes: DedicatedAttributes{
						String01: []string{clusters[ti%len(clusters)]},
						String02: []string{envs[ti%len(envs)]},
					},
				},
				ScopeSpans: []ScopeSpans{{
					Scope: InstrumentationScope{
						Name:  "tracer",
						Attrs: []Attribute{{Key: "scope.ver", Value: []string{"1.0"}}},
					},
					Spans:     spans,
					SpanCount: int32(len(spans)),
				}},
			}},
		}
	}
	return traces, dcs, start, end
}

func TestAttributeIndexAddRawMatchesAddTrace(t *testing.T) {
	for _, spilled := range []bool{false, true} {
		mode := "clean"
		if spilled {
			mode = "spilled"
		}
		t.Run(mode, func(t *testing.T) {
			traces, dcs, _, _ := buildWritePathTestTraces(60, 5, spilled)
			schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: dcs})
			meta := backend.NewBlockMeta("tenant-raw", uuid.New(), VersionString)
			meta.DedicatedColumns = dcs
			meta.TotalObjects = int64(len(traces))

			opts := attributeIndexWriterOptions{
				FlushBudgetBytes:        0,
				SkipHighCardinalityRuns: true,
				IncludeIterators:        true,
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

func TestAttributeIndexMidRGFlushMetadata(t *testing.T) {
	dir := t.TempDir()
	rawR, rawW, _, err := local.New(&local.Config{Path: dir})
	require.NoError(t, err)
	r := backend.NewReader(rawR)
	w := backend.NewWriter(rawW)
	ctx := context.Background()

	traces, dcs, blockStart, blockEnd := buildWritePathTestTraces(200, 10, true)
	cfg := &common.BlockConfig{
		BloomFP:                        0.01,
		BloomShardSizeBytes:            100 * 1024,
		RowGroupSizeBytes:              250_000,
		DedicatedColumns:               dcs,
		AttributeIndexEnabled:          true,
		AttributeIndexMaxBufferedBytes: 4096, // force many mid-RG flushes inside every RG
	}
	meta, _, midFlushes := createLocalBlockFromTracesWithStats(t, ctx, cfg, r, w, "tenant-mid", traces, blockStart, blockEnd, false)
	require.Positive(t, midFlushes, "expected mid-RG flushes to trigger")

	aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
	st, err := os.Stat(aiPath)
	require.NoError(t, err)
	aiSize := uint64(st.Size())

	idxOpts := common.DefaultSearchOptions()
	idxOpts.AttributeIndexSize = aiSize
	pqBlock := newBackendBlock(meta, r)
	idxBlock := newBackendBlock(meta, r)

	idxReader, err := idxBlock.getAttributeIndex(ctx, idxOpts)
	require.NoError(t, err)
	require.Greater(t, len(idxReader.directory.Flushes), int(idxReader.directory.RowGroups)*int(attributeIndexScopeCount))

	pqTags := map[string]struct{}{}
	idxTags := map[string]struct{}{}
	require.NoError(t, pqBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		pqTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, common.DefaultSearchOptions()))
	require.NoError(t, idxBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		idxTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, idxOpts))
	require.Equal(t, pqTags, idxTags)

	for _, ident := range []string{"span.tenant.tier", "span.http.method", "span.http.status_code", "resource.cluster"} {
		tag := traceql.MustParseIdentifier(ident)
		collect := func(b *backendBlock, o common.SearchOptions) map[string]struct{} {
			vals := map[string]struct{}{}
			require.NoError(t, b.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
				vals[fmt.Sprintf("%d:%s", v.Type, v.EncodeToString(false))] = struct{}{}
				return false
			}, func(uint64) {}, o))
			return vals
		}
		require.Equal(t, collect(pqBlock, common.DefaultSearchOptions()), collect(idxBlock, idxOpts), ident)
	}
}

func TestAttributeIndexStreamingBlockAndCompactionE2E(t *testing.T) {
	dir := t.TempDir()
	rawR, rawW, _, err := local.New(&local.Config{Path: dir})
	require.NoError(t, err)
	r := backend.NewReader(rawR)
	w := backend.NewWriter(rawW)
	ctx := context.Background()

	traces, dcs, blockStart, blockEnd := buildWritePathTestTraces(200, 10, true)
	cfg := &common.BlockConfig{
		BloomFP:                        0.01,
		BloomShardSizeBytes:            100 * 1024,
		RowGroupSizeBytes:              200_000, // force multiple row groups per block
		DedicatedColumns:               dcs,
		AttributeIndexEnabled:          true,
		AttributeIndexMaxBufferedBytes: 64 * 1024,
	}

	var inputs []*backend.BlockMeta
	const numInputs = 4
	chunkSize := len(traces) / numInputs
	for bi := range numInputs {
		start := bi * chunkSize
		end := start + chunkSize
		if bi == numInputs-1 {
			end = len(traces)
		}
		sliceStart := start
		if bi > 0 {
			sliceStart = max(0, start-5)
		}
		meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-e2e", traces[sliceStart:end], blockStart, blockEnd, false)
		inputs = append(inputs, meta)

		aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
		st, statErr := os.Stat(aiPath)
		require.NoError(t, statErr, "expected attribute.index on disk for input block %d", bi)
		require.Greater(t, st.Size(), int64(attributeIndexHeaderSize+attributeIndexTrailerSize))
	}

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

	insp, err := InspectAttributeIndex(ctx, r, outMeta, aiSize)
	require.NoError(t, err)
	require.Greater(t, insp.Entries, uint64(0))

	pqBlock := newBackendBlock(outMeta, r)
	idxBlock := newBackendBlock(outMeta, r)
	pqOpts := common.DefaultSearchOptions()
	idxOpts := common.DefaultSearchOptions()
	idxOpts.AttributeIndexSize = aiSize

	pqTags := map[string]struct{}{}
	idxTags := map[string]struct{}{}
	require.NoError(t, pqBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		pqTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, pqOpts))
	require.NoError(t, idxBlock.SearchTags(ctx, traceql.AttributeScopeNone, func(tag string, sc traceql.AttributeScope) {
		idxTags[fmt.Sprintf("%v:%s", sc, tag)] = struct{}{}
	}, func(uint64) {}, idxOpts))
	require.Equal(t, pqTags, idxTags)
}

func TestAttributeIndexStreamingSkipsGUIDRuns(t *testing.T) {
	dir := t.TempDir()
	rawR, rawW, _, err := local.New(&local.Config{Path: dir})
	require.NoError(t, err)
	r := backend.NewReader(rawR)
	w := backend.NewWriter(rawW)
	ctx := context.Background()

	bStart := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	bEnd := bStart.Add(time.Minute)
	traces := make([]*Trace, 200)
	for ti := range traces {
		spans := make([]Span, 10)
		for si := range spans {
			g := ti*10 + si
			var seed [8]byte
			binary.LittleEndian.PutUint64(seed[:], uint64(g+1))
			sum := sha256.Sum256(seed[:])
			guid := fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
			spans[si] = Span{
				SpanID:            makeWriteTestSpanID(ti, si),
				Name:              "op",
				StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(g*1000),
				DurationNano:      500_000,
				Attrs: []Attribute{
					{Key: "req.guid", Value: []string{guid}},
					{Key: "tenant.tier", Value: []string{"standard"}},
				},
			}
		}
		traces[ti] = &Trace{
			TraceID:           makeWriteTestTraceID(ti),
			StartTimeUnixNano: uint64(bStart.UnixNano()) + uint64(ti*10000),
			EndTimeUnixNano:   uint64(bStart.UnixNano()) + uint64(ti*10000+500000),
			ResourceSpans: []ResourceSpans{{
				Resource:   Resource{ServiceName: "svc"},
				ScopeSpans: []ScopeSpans{{Spans: spans, SpanCount: int32(len(spans))}},
			}},
		}
	}

	cfg := &common.BlockConfig{
		BloomFP:               0.01,
		BloomShardSizeBytes:   100 * 1024,
		RowGroupSizeBytes:     2_000_000,
		AttributeIndexEnabled: true,
	}
	meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-guid", traces, bStart, bEnd, false)
	aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
	st, err := os.Stat(aiPath)
	require.NoError(t, err)

	// High-cardinality GUID payload is dropped, keeping attribute.index tiny relative to data.parquet.
	require.Less(t, float64(st.Size())/float64(meta.Size_), 0.15, "idx=%d pq=%d", st.Size(), meta.Size_)

	idx, err := openAttributeIndex(ctx, r, meta, uint64(st.Size()))
	require.NoError(t, err)
	sawSkippedGUID := false
	for _, run := range idx.directory.Runs {
		if idx.directory.Keys[run.KeyID].Key == "req.guid" {
			require.True(t, run.Skipped)
			require.Zero(t, run.Length)
			sawSkippedGUID = true
		}
	}
	require.True(t, sawSkippedGUID)
}

func TestAttributeIndexFailOpenGuardrails(t *testing.T) {
	ctx := context.Background()

	t.Run("cardinality_bomb_max_unique_keys", func(t *testing.T) {
		dir := t.TempDir()
		rawR, rawW, _, err := local.New(&local.Config{Path: dir})
		require.NoError(t, err)
		r := backend.NewReader(rawR)
		w := backend.NewWriter(rawW)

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
					SpanID:            makeWriteTestSpanID(ti, si),
					Name:              "op",
					StartTimeUnixNano: uint64(1_000_000 + g*100),
					DurationNano:      500,
					Attrs:             attrs,
				}
			}
			traces[ti] = &Trace{
				TraceID:           makeWriteTestTraceID(ti),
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

		blk := newBackendBlock(meta, r)
		found := false
		require.NoError(t, blk.SearchTags(ctx, traceql.AttributeScopeSpan, func(tag string, _ traceql.AttributeScope) {
			if tag == "bomb.key.00010" {
				found = true
			}
		}, func(uint64) {}, common.DefaultSearchOptions()))
		require.True(t, found)
	})

	t.Run("max_index_bytes_abort_and_cleanup", func(t *testing.T) {
		dir := t.TempDir()
		rawR, rawW, _, err := local.New(&local.Config{Path: dir})
		require.NoError(t, err)
		r := backend.NewReader(rawR)
		w := backend.NewWriter(rawW)

		traces, dcs, bStart, bEnd := buildWritePathTestTraces(100, 10, false)
		cfg := &common.BlockConfig{
			BloomFP:                0.01,
			BloomShardSizeBytes:    100 * 1024,
			RowGroupSizeBytes:      50_000,
			DedicatedColumns:       dcs,
			AttributeIndexEnabled:  true,
			AttributeIndexMaxBytes: 1024,
		}
		meta := createLocalBlockFromTraces(t, ctx, cfg, r, w, "tenant-cap", traces, bStart, bEnd, false)
		aiPath := filepath.Join(dir, meta.TenantID, uuid.UUID(meta.BlockID).String(), AttributeIndexFileName)
		_, statErr := os.Stat(aiPath)
		require.True(t, os.IsNotExist(statErr), "partial attribute.index must be deleted when MaxIndexBytes aborts after append")

		blk := newBackendBlock(meta, r)
		found := false
		require.NoError(t, blk.SearchTags(ctx, traceql.AttributeScopeSpan, func(tag string, _ traceql.AttributeScope) {
			if tag == "tenant.tier" {
				found = true
			}
		}, func(uint64) {}, common.DefaultSearchOptions()))
		require.True(t, found)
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

	traces, dcs, bStart, bEnd := buildWritePathTestTraces(10_000, 10, false)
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
				RowGroupSizeBytes:     2_500_000,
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

	// 3. Adversarial High-Cardinality GUID Workload: 100k spans, 100% unique req.uuid + session.tok on every span.
	{
		hcTraces := make([]*Trace, 10_000)
		for ti := range hcTraces {
			spans := make([]Span, 10)
			for si := range spans {
				g := ti*10 + si
				spans[si] = Span{
					SpanID:            makeWriteTestSpanID(ti, si),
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
				TraceID:           makeWriteTestTraceID(ti),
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
		} {
			b.Run("3_HighCardGUID_100kSpans/"+v.name, func(b *testing.B) {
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
}
