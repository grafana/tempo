package vparquet5

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
)

const (
	expFileNameA       = "attribute.expA.index"
	expFileNameB       = "attribute.expB.index"
	expFileNameBNoSkip = "attribute.expB_noskip.index"
)

type expTrackingBackendReader struct {
	backend.Reader
	files        map[string][]byte
	parquetGets  atomic.Int64
	parquetBytes atomic.Int64
	indexGets    atomic.Int64
	indexBytes   atomic.Int64
}

func (r *expTrackingBackendReader) ReadRange(ctx context.Context, name string, blockID uuid.UUID, tenantID string, offset uint64, buffer []byte, cacheInfo *backend.CacheInfo) error {
	if obj, ok := r.files[name]; ok {
		r.indexGets.Add(1)
		r.indexBytes.Add(int64(len(buffer)))
		if offset > uint64(len(obj)) || len(buffer) > len(obj)-int(offset) {
			return io.ErrUnexpectedEOF
		}
		copy(buffer, obj[offset:])
		return nil
	}
	r.parquetGets.Add(1)
	r.parquetBytes.Add(int64(len(buffer)))
	return r.Reader.ReadRange(ctx, name, blockID, tenantID, offset, buffer, cacheInfo)
}

func (r *expTrackingBackendReader) reset() {
	r.parquetGets.Store(0)
	r.parquetBytes.Store(0)
	r.indexGets.Store(0)
	r.indexBytes.Store(0)
}

// buildExpBenchmarkFixture builds a realistic 32-row-group vParquet5 block (160,000 spans
// across 16,000 traces) containing generic attributes, dedicated columns, and intrinsics
// spanning every selectivity regime: no-match, clustered rare (2/32 RGs), sparse rare
// (0.15% across all 32/32 RGs), medium (~10%), dense (~85%), and 100% unique GUIDs.
type expBenchmarkFixture struct {
	parquetBytes []byte
	meta         *backend.BlockMeta
	pf           *parquet.File

	m3Bytes      []byte
	m3BuildDur   time.Duration
	expABytes    []byte
	expAStats    expBuildStats
	expABuildDur time.Duration
	expBBytes    []byte
	expBStats    expBuildStats
	expBBuildDur time.Duration
	expBNoSkip   []byte
	expBNoStats  expBuildStats
	expBNoDur    time.Duration
}

func buildExpBenchmarkFixture(tb testing.TB, numRGs, tracesPerRG, spansPerTrace int) *expBenchmarkFixture {
	tb.Helper()

	dcs := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Type: backend.DedicatedColumnTypeString, Name: LabelK8sPodName},
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeString, Name: LabelHTTPMethod},
		{Scope: backend.DedicatedColumnScopeSpan, Type: backend.DedicatedColumnTypeInt, Name: LabelHTTPStatusCode},
	}

	commonServices := []string{"frontend", "api-gateway", "checkout", "payments", "inventory", "cart", "auth", "search", "catalog", "shipping"}
	commonOps := []string{"GET /home", "POST /checkout", "GET /items", "POST /pay", "GET /cart", "POST /login", "GET /search", "GET /catalog", "POST /ship", "GET /health", "GET /profile", "POST /order"}
	components := []string{"http", "grpc", "sql", "redis", "kafka", "worker"}
	dbSystems := []string{"postgresql", "mysql", "redis", "dynamodb", "clickhouse"}
	regions := []string{"us-east", "eu-west", "ap-south"}
	errorCodes := []string{"E_TIMEOUT", "E_OOM", "E_CONFLICT"}

	var parquetBuf bytes.Buffer
	schema, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: dcs})
	pw := parquet.NewGenericWriter[*Trace](&parquetBuf, schema, parquet.Compression(&parquet.Zstd))

	traceNum := 0
	spanSeq := 0
	baseTime := uint64(1_700_000_000_000_000_000)

	for rg := range numRGs {
		for tIdx := range tracesPerRG {
			svc := commonServices[(traceNum)%len(commonServices)]
			// Clustered canary service in RGs 14..15 only (~10% of traces in those 2 RGs).
			if (rg == 14 || rg == 15) && tIdx%10 == 0 {
				svc = "canary-billing"
			}
			// Realistic rolling deployment: each pod lives in ~2 contiguous row groups.
			podGroup := rg / 2
			podName := fmt.Sprintf("pod-g%02d-%02d", podGroup, tIdx%4)
			if rg == 7 && tIdx < 15 {
				podName = "pod-canary-01"
			}

			spans := make([]Span, spansPerTrace)
			for sIdx := range spansPerTrace {
				// Intrinsic: span name
				opName := commonOps[spanSeq%len(commonOps)]
				switch {
				case (rg == 10 || rg == 11) && spanSeq%35 == 0:
					opName = "canary_checkout_v2" // Clustered rare (2/32 RGs)
				case spanSeq%667 == 0:
					opName = "deadlock_retry" // Sparse rare (~0.15% across ALL 32/32 RGs)
				case spanSeq%10 == 0:
					opName = "auth_verify" // Medium (~10% across all RGs)
				}

				// Intrinsic: status code (0=UNSET, 1=OK, 2=ERROR)
				statusCode := 1
				switch {
				case spanSeq%67 == 0:
					statusCode = 2 // ~1.5% ERROR across all 32 RGs
				case spanSeq%200 == 0:
					statusCode = 0 // ~0.5% UNSET
				}

				// Dedicated: http.method
				httpMethod := "GET"
				switch m := spanSeq % 1000; {
				case m == 0:
					httpMethod = "PATCH" // 0.1% across all 32 RGs
				case m < 20:
					httpMethod = "DELETE"
				case m < 100:
					httpMethod = "PUT"
				case m < 400:
					httpMethod = "POST"
				}

				// Dedicated: http.status_code
				httpStatus := int64(200)
				switch c := spanSeq % 2000; {
				case c < 3:
					httpStatus = 500 // 0.15% across ALL 32/32 RGs
				case (rg >= 20 && rg < 24) && c == 17:
					httpStatus = 503 // Clustered rare (4/32 RGs)
				case c < 60:
					httpStatus = 404
				case c < 140:
					httpStatus = 400
				case c < 300:
					httpStatus = 201
				}

				// Generic attributes (realistic 8-9 attrs per span)
				tenantTier := "free"
				switch {
				case spanSeq%667 == 1:
					tenantTier = "enterprise-vip" // Sparse rare (~0.15% across ALL 32/32 RGs)
				case spanSeq%7 == 0:
					tenantTier = "pro" // ~14%
				}
				region := regions[spanSeq%len(regions)]
				if (rg == 4 || rg == 5) && spanSeq%25 == 0 {
					region = "sa-rare" // Clustered rare (2/32 RGs)
				}
				featureFlag := "v1"
				switch {
				case (rg == 26 || rg == 27) && spanSeq%20 == 0:
					featureFlag = "canary-x" // Clustered rare (2/32 RGs)
				case spanSeq%11 == 0:
					featureFlag = "v2"
				}

				attrs := []Attribute{
					{Key: "tenant.tier", Value: []string{tenantTier}},
					{Key: "region", Value: []string{region}},
					{Key: "feature.flag", Value: []string{featureFlag}},
					{Key: "component", Value: []string{components[spanSeq%len(components)]}},
					{Key: "db.system", Value: []string{dbSystems[spanSeq%len(dbSystems)]}},
					{Key: "net.peer", Value: []string{fmt.Sprintf("10.0.%d.%d", (spanSeq/16)%16, spanSeq%16)}},
					{Key: "retry.count", ValueInt: []int64{int64(spanSeq % 4)}},
					{Key: "cache.hit", ValueBool: []bool{spanSeq%3 == 0}},
					{Key: "request.id", Value: []string{fmt.Sprintf("req-%08x-%08x", spanSeq, spanSeq*2654435761)}},
				}
				if spanSeq%100 == 0 {
					attrs = append(attrs, Attribute{Key: "error.code", Value: []string{errorCodes[(spanSeq/100)%len(errorCodes)]}})
				}

				spans[sIdx] = Span{
					SpanID:              makeSpanID(traceNum, sIdx),
					Name:                opName,
					Kind:                (spanSeq % 5) + 1,
					StatusCode:          statusCode,
					StartTimeUnixNano:   baseTime + uint64(spanSeq)*1000,
					DurationNano:        uint64(100 + (spanSeq%500)*10),
					Attrs:               attrs,
					DedicatedAttributes: DedicatedAttributes{String01: []string{httpMethod}, Int01: []int64{httpStatus}},
				}
				spanSeq++
			}

			tr := &Trace{
				TraceID:           makeTraceID(traceNum),
				StartTimeUnixNano: baseTime + uint64(traceNum)*10000,
				DurationNano:      50000,
				RootServiceName:   svc,
				RootSpanName:      spans[0].Name,
				ResourceSpans: []ResourceSpans{{
					Resource: Resource{
						ServiceName:         svc,
						DedicatedAttributes: DedicatedAttributes{String01: []string{podName}},
						Attrs:               []Attribute{{Key: "env", Value: []string{"prod"}}},
					},
					ScopeSpans: []ScopeSpans{{
						Spans:     spans,
						SpanCount: int32(len(spans)),
					}},
				}},
			}
			_, err := pw.Write([]*Trace{tr})
			require.NoError(tb, err)
			traceNum++
		}
		if rg+1 < numRGs {
			require.NoError(tb, pw.Flush())
		}
	}
	require.NoError(tb, pw.Close())

	pqBytes := parquetBuf.Bytes()
	footerSize := binary.LittleEndian.Uint32(pqBytes[len(pqBytes)-8 : len(pqBytes)-4])
	pf, err := parquet.OpenFile(bytes.NewReader(pqBytes), int64(len(pqBytes)))
	require.NoError(tb, err)
	require.Len(tb, pf.RowGroups(), numRGs)

	meta := backend.NewBlockMeta("bench-tenant", uuid.New(), VersionString)
	meta.Size_ = uint64(len(pqBytes))
	meta.FooterSize = footerSize
	meta.TotalObjects = int64(traceNum)
	meta.DedicatedColumns = dcs

	fix := &expBenchmarkFixture{
		parquetBytes: pqBytes,
		meta:         meta,
		pf:           pf,
	}

	// Build M3 Owner-Major index (with GUID skip enabled for fair comparison).
	var m3Buf bytes.Buffer
	t0 := time.Now()
	_, err = BuildAttributeIndexWithOptions(pf, meta, &m3Buf, [32]byte{}, attributeIndexWriterOptions{
		FlushBudgetBytes:        256 * 1024 * 1024,
		IncludeIterators:        true,
		SkipHighCardinalityRuns: true,
	})
	require.NoError(tb, err)
	fix.m3BuildDur = time.Since(t0)
	fix.m3Bytes = m3Buf.Bytes()

	// Build ExpA (RG bitsets on dictionaries, NO valuesData, NO postings).
	var aBuf bytes.Buffer
	t0 = time.Now()
	fix.expAStats, err = buildExpAttributeIndex(pf, meta, &aBuf, expBuildOptions{Mode: expModeRGBitset})
	require.NoError(tb, err)
	fix.expABuildDur = time.Since(t0)
	fix.expABytes = aBuf.Bytes()

	// Build ExpB (Inverted postings with 25% dense-value skip).
	var bBuf bytes.Buffer
	t0 = time.Now()
	fix.expBStats, err = buildExpAttributeIndex(pf, meta, &bBuf, expBuildOptions{Mode: expModeInverted, DensePostingMaxRatio: 0.25})
	require.NoError(tb, err)
	fix.expBBuildDur = time.Since(t0)
	fix.expBBytes = bBuf.Bytes()

	// Build ExpB without dense-value skip (to measure storage impact of skipping dense values).
	var bNoBuf bytes.Buffer
	t0 = time.Now()
	fix.expBNoStats, err = buildExpAttributeIndex(pf, meta, &bNoBuf, expBuildOptions{Mode: expModeInverted, DensePostingMaxRatio: 0})
	require.NoError(tb, err)
	fix.expBNoDur = time.Since(t0)
	fix.expBNoSkip = bNoBuf.Bytes()

	return fix
}

type expQueryRunResult struct {
	spans        []string
	parquetBytes int64
	parquetGets  int64
	indexBytes   int64
	indexGets    int64
	cpuDur       time.Duration
}

func (r expQueryRunResult) totalBytes() int64 { return r.parquetBytes + r.indexBytes }
func (r expQueryRunResult) totalGets() int64  { return r.parquetGets + r.indexGets }

// simLatencyMS estimates object-store latency using the same model as pkg/benchmark:
// 10 ms RTT per backend range read + 200 MiB/s transfer bandwidth.
func (r expQueryRunResult) simLatencyMS() float64 {
	const rttMS = 10.0
	const bytesPerMS = 200.0 * 1024.0 * 1024.0 / 1000.0
	return float64(r.totalGets())*rttMS + float64(r.totalBytes())/bytesPerMS
}

func runQueryMode(t *testing.T, fix *expBenchmarkFixture, mode string, req traceql.FetchSpansRequest, m3Block *backendBlock, m3Reader *expTrackingBackendReader, expAReader, expBReader *expAttributeIndexReader, expTrack *expTrackingBackendReader) expQueryRunResult {
	t.Helper()
	ctx := context.Background()
	coalesceConditions(&req)

	collectSpansFromIter := func(iter *spansetIterator) []string {
		defer iter.Close()
		var ids []string
		for {
			ss, err := iter.Next(ctx)
			require.NoError(t, err)
			if ss == nil {
				break
			}
			for _, sp := range ss.Spans {
				ids = append(ids, fmt.Sprintf("%x:%x", ss.TraceID, sp.ID()))
			}
		}
		sort.Strings(ids)
		return ids
	}

	switch mode {
	case "parquet":
		tr := &expTrackingBackendReader{Reader: &bytesBackendReader{data: fix.parquetBytes}}
		blk := newBackendBlock(fix.meta, tr)
		// Warm Parquet footer outside timed measurement (fair warm-footer baseline).
		pf, _, err := blk.openForSearch(ctx, common.DefaultSearchOptions())
		require.NoError(t, err)
		tr.reset()

		t0 := time.Now()
		iter, err := fetchWithPlanner(ctx, req, pf, pf.RowGroups(), fix.meta.DedicatedColumns, nil)
		require.NoError(t, err)
		spans := collectSpansFromIter(iter)
		return expQueryRunResult{
			spans:        spans,
			parquetBytes: tr.parquetBytes.Load(),
			parquetGets:  tr.parquetGets.Load(),
			cpuDur:       time.Since(t0),
		}

	case "m3":
		opts := common.DefaultSearchOptions()
		opts.AttributeIndexSize = uint64(len(fix.m3Bytes))
		// Warm footer + directory outside measurement.
		pf, _, err := m3Block.openForSearch(ctx, opts)
		require.NoError(t, err)
		planner, err := m3Block.openAttributeIndexPlanner(ctx, pf, opts)
		require.NoError(t, err)
		// Clear M3 topology cache so each query pays real topology reads.
		planner.reader.topologyMu.Lock()
		planner.reader.topologyCache = make(map[uint32]*attributeIndexRowGroupTopologyData)
		planner.reader.topologyMu.Unlock()
		m3Reader.reset()

		t0 := time.Now()
		iter, err := fetchWithPlanner(ctx, req, pf, pf.RowGroups(), fix.meta.DedicatedColumns, planner)
		require.NoError(t, err)
		spans := collectSpansFromIter(iter)
		return expQueryRunResult{
			spans:        spans,
			parquetBytes: m3Reader.parquetBytes.Load(),
			parquetGets:  m3Reader.parquetGets.Load(),
			indexBytes:   m3Reader.indexBytes.Load(),
			indexGets:    m3Reader.indexGets.Load(),
			cpuDur:       time.Since(t0),
		}

	case "expA", "expB":
		expReader := expAReader
		if mode == "expB" {
			expReader = expBReader
		}
		// Fresh Parquet file over expTrack with warm footer.
		blk := newBackendBlock(fix.meta, expTrack)
		pf, _, err := blk.openForSearch(ctx, common.DefaultSearchOptions())
		require.NoError(t, err)
		expReader.resetQueryCache()
		expTrack.reset()

		t0 := time.Now()
		planner := expReader.newExpPlanner(ctx, pf, fix.meta.DedicatedColumns, 0)
		iter, err := fetchWithPlanner(ctx, req, pf, pf.RowGroups(), fix.meta.DedicatedColumns, planner)
		require.NoError(t, err)
		spans := collectSpansFromIter(iter)
		return expQueryRunResult{
			spans:        spans,
			parquetBytes: expTrack.parquetBytes.Load(),
			parquetGets:  expTrack.parquetGets.Load(),
			indexBytes:   expTrack.indexBytes.Load(),
			indexGets:    expTrack.indexGets.Load(),
			cpuDur:       time.Since(t0),
		}
	default:
		t.Fatalf("unknown mode %q", mode)
		return expQueryRunResult{}
	}
}

func TestExpAttributeIndexEquivalenceAndBenchmark(t *testing.T) {
	// 32 row groups × 500 traces × 10 spans = 160,000 spans across 16,000 traces.
	fix := buildExpBenchmarkFixture(t, 32, 500, 10)
	ctx := context.Background()

	// Set up M3 block.
	m3Track := &expTrackingBackendReader{
		Reader: &bytesBackendReader{data: fix.parquetBytes},
		files:  map[string][]byte{AttributeIndexFileName: fix.m3Bytes},
	}
	m3Block := newBackendBlock(fix.meta, m3Track)

	// Set up ExpA & ExpB readers (directory warm, per-query dict cache cleared each run).
	expTrack := &expTrackingBackendReader{
		Reader: &bytesBackendReader{data: fix.parquetBytes},
		files: map[string][]byte{
			expFileNameA: fix.expABytes,
			expFileNameB: fix.expBBytes,
		},
	}
	expAReader, err := openExpAttributeIndex(ctx, expTrack, expFileNameA, fix.meta, uint64(len(fix.expABytes)))
	require.NoError(t, err)
	expBReader, err := openExpAttributeIndex(ctx, expTrack, expFileNameB, fix.meta, uint64(len(fix.expBBytes)))
	require.NoError(t, err)

	// Print Index Size & Build Time table.
	pqSize := float64(len(fix.parquetBytes))
	t.Logf("\n=== TABLE 1: Index Size & Build Time (32 RGs, 160,000 spans, data.parquet = %.2f MiB) ===", pqSize/(1024*1024))
	t.Logf("%-28s | %10s | %7s | %10s | %10s | %10s | %8s",
		"Index Variant", "Size (KB)", "% of PQ", "Dir (KB)", "Dict (KB)", "Post (KB)", "Build")
	t.Logf("%-28s | %10.1f | %6.2f%% | %10s | %10s | %10s | %8s",
		"M3 Owner-Major", float64(len(fix.m3Bytes))/1024, float64(len(fix.m3Bytes))/pqSize*100, "-", "-", "-", fix.m3BuildDur.Round(time.Millisecond))
	t.Logf("%-28s | %10.1f | %6.2f%% | %10.1f | %10.1f | %10.1f | %8s",
		"ExpA RG-Bitset (dict only)", float64(fix.expAStats.SizeBytes)/1024, float64(fix.expAStats.SizeBytes)/pqSize*100,
		float64(fix.expAStats.DirectoryBytes)/1024, float64(fix.expAStats.DictionaryBytes)/1024, 0.0, fix.expABuildDur.Round(time.Millisecond))
	t.Logf("%-28s | %10.1f | %6.2f%% | %10.1f | %10.1f | %10.1f | %8s",
		"ExpB Inverted (25% skip)", float64(fix.expBStats.SizeBytes)/1024, float64(fix.expBStats.SizeBytes)/pqSize*100,
		float64(fix.expBStats.DirectoryBytes)/1024, float64(fix.expBStats.DictionaryBytes)/1024, float64(fix.expBStats.PostingBytes)/1024, fix.expBBuildDur.Round(time.Millisecond))
	t.Logf("%-28s | %10.1f | %6.2f%% | %10.1f | %10.1f | %10.1f | %8s",
		"ExpB Inverted (no skip)", float64(fix.expBNoStats.SizeBytes)/1024, float64(fix.expBNoStats.SizeBytes)/pqSize*100,
		float64(fix.expBNoStats.DirectoryBytes)/1024, float64(fix.expBNoStats.DictionaryBytes)/1024, float64(fix.expBNoStats.PostingBytes)/1024, fix.expBNoDur.Round(time.Millisecond))
	t.Logf("ExpB stats: highCardSkippedKeys=%d denseValuesSkipped=%d indexedPostings=%d (vs no-skip=%d)",
		fix.expBStats.SkippedHighCardKeys, fix.expBStats.SkippedDenseValues, fix.expBStats.IndexedPostings, fix.expBNoStats.IndexedPostings)

	type queryCase struct {
		name          string
		category      string
		query         string
		allConditions bool
	}
	cases := []queryCase{
		// Intrinsic queries
		{"Intrinsic: no-match name", "Intrinsic", `{ name = "nonexistent_op" }`, true},
		{"Intrinsic: clustered rare name (2/32 RG)", "Intrinsic", `{ name = "canary_checkout_v2" }`, true},
		{"Intrinsic: sparse rare name (0.15% all RG)", "Intrinsic", `{ name = "deadlock_retry" }`, true},
		{"Intrinsic: status=error (1.5% all RG)", "Intrinsic", `{ status = error }`, true},
		{"Intrinsic: medium name (10% all RG)", "Intrinsic", `{ name = "auth_verify" }`, true},
		{"Intrinsic: dense status=ok (98%)", "Intrinsic", `{ status = ok }`, true},

		// Dedicated column queries
		{"Dedicated: no-match http.status_code", "Dedicated", `{ span.http.status_code = 418 }`, true},
		{"Dedicated: clustered pod (1/32 RG)", "Dedicated", `{ resource.k8s.pod.name = "pod-canary-01" }`, true},
		{"Dedicated: clustered service (2/32 RG)", "Dedicated", `{ resource.service.name = "canary-billing" }`, true},
		{"Dedicated: clustered http 503 (4/32 RG)", "Dedicated", `{ span.http.status_code = 503 }`, true},
		{"Dedicated: sparse http 500 (0.15% all RG)", "Dedicated", `{ span.http.status_code = 500 }`, true},
		{"Dedicated: sparse PATCH (0.1% all RG)", "Dedicated", `{ span.http.method = "PATCH" }`, true},
		{"Dedicated: dense http 200 (85%)", "Dedicated", `{ span.http.status_code = 200 }`, true},

		// Generic attribute queries
		{"Generic: no-match attr value", "Generic", `{ span.tenant.tier = "phantom" }`, true},
		{"Generic: clustered region (2/32 RG)", "Generic", `{ span.region = "sa-rare" }`, true},
		{"Generic: sparse vip (0.15% all RG)", "Generic", `{ span.tenant.tier = "enterprise-vip" }`, true},
		{"Generic: regex error.code", "Generic", `{ span.error.code =~ "E_TIME.*" }`, true},
		{"Generic: unscoped sparse vip", "Generic", `{ .tenant.tier = "enterprise-vip" }`, true},
		{"Generic: dense free (85%)", "Generic", `{ span.tenant.tier = "free" }`, true},
		{"Generic: skipped GUID fallback", "Generic", `{ span.request.id = "req-0000002a-6e286066" }`, true},

		// Multi-predicate AND queries
		{"AND: dedicated 500 + generic vip", "Compound", `{ span.http.status_code = 500 && span.tenant.tier = "enterprise-vip" }`, true},
		{"AND: clustered pod + status=error", "Compound", `{ resource.k8s.pod.name = "pod-canary-01" && status = error }`, true},
	}

	fmtRes := func(r expQueryRunResult) string {
		return fmt.Sprintf("%6.1f/%3d/%5.1f", float64(r.totalBytes())/1024, r.totalGets(), r.simLatencyMS())
	}

	t.Logf("\n=== TABLE 2A: End-to-End TraceQL Fetch (Pass 1 + Pass 2 trace/span hydration) ===")
	t.Logf("%-42s | %6s | %-18s | %-18s | %-18s | %-18s",
		"Query", "Hits", "Parquet (KB/r/ms)", "M3 (KB/r/ms)", "ExpA (KB/r/ms)", "ExpB (KB/r/ms)")

	for _, tc := range cases {
		req := parseTestFetchRequest(tc.query)
		req.AllConditions = tc.allConditions
		pqRes := runQueryMode(t, fix, "parquet", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		m3Res := runQueryMode(t, fix, "m3", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		aRes := runQueryMode(t, fix, "expA", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		bRes := runQueryMode(t, fix, "expB", req, m3Block, m3Track, expAReader, expBReader, expTrack)

		// Strict 100% TraceQL result equivalence across all 4 modes!
		require.Equal(t, pqRes.spans, m3Res.spans, "M3 mismatch on %s", tc.name)
		require.Equal(t, pqRes.spans, aRes.spans, "ExpA mismatch on %s", tc.name)
		require.Equal(t, pqRes.spans, bRes.spans, "ExpB mismatch on %s", tc.name)

		t.Logf("%-42s | %6d | %-18s | %-18s | %-18s | %-18s",
			tc.name, len(pqRes.spans), fmtRes(pqRes), fmtRes(m3Res), fmtRes(aRes), fmtRes(bRes))
	}

	t.Logf("\n=== TABLE 2B: Pass-1 Filter Only (no Pass-2 trace hydration; mirrors Metrics / count_over_time) ===")
	t.Logf("%-42s | %6s | %-18s | %-18s | %-18s | %-18s",
		"Query", "Hits", "Parquet (KB/r/ms)", "M3 (KB/r/ms)", "ExpA (KB/r/ms)", "ExpB (KB/r/ms)")

	for _, tc := range cases {
		req := parseTestFetchRequest(tc.query)
		req.AllConditions = tc.allConditions
		req.SecondPass = nil
		req.SecondPassConditions = nil
		req.SecondPassSelectAll = false
		pqRes := runQueryMode(t, fix, "parquet", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		m3Res := runQueryMode(t, fix, "m3", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		aRes := runQueryMode(t, fix, "expA", req, m3Block, m3Track, expAReader, expBReader, expTrack)
		bRes := runQueryMode(t, fix, "expB", req, m3Block, m3Track, expAReader, expBReader, expTrack)

		t.Logf("%-42s | %6d | %-18s | %-18s | %-18s | %-18s",
			tc.name, len(pqRes.spans), fmtRes(pqRes), fmtRes(m3Res), fmtRes(aRes), fmtRes(bRes))
	}

	// Table 3: Sharded SearchTagValuesV2 equivalence & I/O (1 shard = 2 row groups out of 32).
	t.Logf("\n=== TABLE 3: Sharded SearchTagValuesV2 (shard = 2/32 RGs) ===")
	t.Logf("%-28s | %5s | %-20s | %-20s | %-20s",
		"Tag", "Vals", "Parquet (KB/r/ms)", "M3 (KB/r/ms)", "ExpA/B (KB/r/ms)")

	shardOpts := common.DefaultSearchOptions()
	shardOpts.StartPage = 14
	shardOpts.TotalPages = 2

	for _, tagExpr := range []string{"resource.service.name", "resource.k8s.pod.name", "span.http.status_code", "span.region", "span.tenant.tier"} {
		tag := traceql.MustParseIdentifier(tagExpr)

		// Parquet sharded
		pqTrack := &expTrackingBackendReader{Reader: &bytesBackendReader{data: fix.parquetBytes}}
		pqBlk := newBackendBlock(fix.meta, pqTrack)
		_, _, err := pqBlk.openForSearch(ctx, shardOpts)
		require.NoError(t, err)
		pqTrack.reset()
		pqVals := make(map[string]struct{})
		require.NoError(t, pqBlk.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
			pqVals[v.EncodeToString(false)] = struct{}{}
			return false
		}, func(uint64) {}, shardOpts))
		pqR := expQueryRunResult{parquetBytes: pqTrack.parquetBytes.Load(), parquetGets: pqTrack.parquetGets.Load()}

		// M3 sharded (must read valuesData because shard != full flush!)
		m3Opts := shardOpts
		m3Opts.AttributeIndexSize = uint64(len(fix.m3Bytes))
		_, err = m3Block.getAttributeIndex(ctx, m3Opts)
		require.NoError(t, err)
		m3Track.reset()
		m3Vals := make(map[string]struct{})
		require.NoError(t, m3Block.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool {
			m3Vals[v.EncodeToString(false)] = struct{}{}
			return false
		}, func(uint64) {}, m3Opts))
		m3R := expQueryRunResult{parquetBytes: m3Track.parquetBytes.Load(), parquetGets: m3Track.parquetGets.Load(), indexBytes: m3Track.indexBytes.Load(), indexGets: m3Track.indexGets.Load()}

		// ExpA/B sharded (reads ONLY dictionary + per-value RG bitsets — ZERO valuesData!)
		expAReader.resetQueryCache()
		expTrack.reset()
		expVals := make(map[string]struct{})
		require.NoError(t, expAReader.searchTagValues(ctx, tag, func(v traceql.Static) bool {
			expVals[v.EncodeToString(false)] = struct{}{}
			return false
		}, shardOpts))
		expR := expQueryRunResult{indexBytes: expTrack.indexBytes.Load(), indexGets: expTrack.indexGets.Load()}

		require.Equal(t, pqVals, m3Vals, "M3 tag values mismatch on %s", tagExpr)
		require.Equal(t, pqVals, expVals, "ExpA tag values mismatch on %s", tagExpr)

		fmtRes := func(r expQueryRunResult) string {
			return fmt.Sprintf("%6.1f/%3d/%5.1f", float64(r.totalBytes())/1024, r.totalGets(), r.simLatencyMS())
		}
		t.Logf("%-28s | %5d | %-20s | %-20s | %-20s",
			tagExpr, len(pqVals), fmtRes(pqR), fmtRes(m3R), fmtRes(expR))
	}
}

func TestExpAttributeIndexEndToEndAllModesSharded(t *testing.T) {
	// Verify auto-detection via backendBlock across all 3 sidecar modes (owner-major, rg-bitset, inverted)
	// for sharded Fetch, sharded FetchSpans (metrics path), SearchTags, and SearchTagValuesV2.
	fix := buildExpBenchmarkFixture(t, 8, 50, 5)
	ctx := context.Background()

	files := map[string][]byte{
		"attribute.owner-major.index": fix.m3Bytes,
		"attribute.rg-bitset.index":   fix.expABytes,
		"attribute.inverted.index":    fix.expBBytes,
	}
	baseTrack := &expTrackingBackendReader{
		Reader: &bytesBackendReader{data: fix.parquetBytes},
		files:  files,
	}
	parquetBlk := newBackendBlock(fix.meta, &expTrackingBackendReader{Reader: &bytesBackendReader{data: fix.parquetBytes}})

	shards := []struct{ start, total int }{
		{0, 8},
		{0, 3},
		{3, 3},
		{6, 2},
	}
	queries := []string{
		`{ name = "deadlock_retry" }`,
		`{ status = error }`,
		`{ span.http.status_code = 500 }`,
		`{ span.http.status_code = 418 }`,
		`{ resource.service.name = "frontend" }`,
		`{ span.tenant.tier = "enterprise-vip" }`,
		`{ span.error.code =~ "E_TIME.*" }`,
		`{ span.http.status_code = 500 && span.tenant.tier = "enterprise-vip" }`,
	}

	collectFetch := func(b *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions) []string {
		resp, err := b.Fetch(ctx, req, opts)
		require.NoError(t, err)
		defer resp.Results.Close()
		var ids []string
		for {
			ss, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if ss == nil {
				break
			}
			for _, sp := range ss.Spans {
				ids = append(ids, fmt.Sprintf("%x:%x", ss.TraceID, sp.ID()))
			}
		}
		sort.Strings(ids)
		return ids
	}

	collectFetchSpans := func(b *backendBlock, req traceql.FetchSpansRequest, opts common.SearchOptions) []string {
		resp, err := b.FetchSpans(ctx, req, opts)
		require.NoError(t, err)
		defer resp.Results.Close()
		var ids []string
		for {
			sp, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if sp == nil {
				break
			}
			ids = append(ids, fmt.Sprintf("%x", sp.ID()))
		}
		sort.Strings(ids)
		return ids
	}

	for _, sidecar := range []string{"attribute.owner-major.index", "attribute.rg-bitset.index", "attribute.inverted.index"} {
		t.Run(sidecar, func(t *testing.T) {
			idxBlk := newBackendBlock(fix.meta, baseTrack)
			for _, sh := range shards {
				pqOpts := common.DefaultSearchOptions()
				pqOpts.StartPage, pqOpts.TotalPages = sh.start, sh.total
				idxOpts := pqOpts
				idxOpts.AttributeIndexFile = sidecar
				idxOpts.AttributeIndexSize = uint64(len(files[sidecar]))

				// SearchTags across all scopes
				for _, sc := range []traceql.AttributeScope{
					traceql.AttributeScopeNone,
					traceql.AttributeScopeResource,
					traceql.AttributeScopeSpan,
					traceql.AttributeScopeEvent,
					traceql.AttributeScopeLink,
					traceql.AttributeScopeInstrumentation,
				} {
					pqTags := map[string]struct{}{}
					idxTags := map[string]struct{}{}
					require.NoError(t, parquetBlk.SearchTags(ctx, sc, func(k string, s traceql.AttributeScope) { pqTags[s.String()+"."+k] = struct{}{} }, func(uint64) {}, pqOpts))
					require.NoError(t, idxBlk.SearchTags(ctx, sc, func(k string, s traceql.AttributeScope) { idxTags[s.String()+"."+k] = struct{}{} }, func(uint64) {}, idxOpts))
					require.Equal(t, pqTags, idxTags, "SearchTags scope=%s shard=%+v", sc, sh)
				}

				// SearchTagValuesV2 including skipped GUID fallback
				for _, tagExpr := range []string{"resource.service.name", "span.http.status_code", "span.tenant.tier", "span.request.id"} {
					tag := traceql.MustParseIdentifier(tagExpr)
					pqVals := map[string]struct{}{}
					idxVals := map[string]struct{}{}
					require.NoError(t, parquetBlk.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool { pqVals[v.EncodeToString(false)] = struct{}{}; return false }, func(uint64) {}, pqOpts))
					require.NoError(t, idxBlk.SearchTagValuesV2(ctx, tag, func(v traceql.Static) bool { idxVals[v.EncodeToString(false)] = struct{}{}; return false }, func(uint64) {}, idxOpts))
					require.Equal(t, pqVals, idxVals, "SearchTagValuesV2 tag=%s shard=%+v", tagExpr, sh)
				}

				// Fetch & FetchSpans equivalence
				for _, q := range queries {
					req := parseTestFetchRequest(q)
					require.Equal(t, collectFetch(parquetBlk, req, pqOpts), collectFetch(idxBlk, req, idxOpts), "Fetch q=%s shard=%+v", q, sh)
					require.Equal(t, collectFetchSpans(parquetBlk, req, pqOpts), collectFetchSpans(idxBlk, req, idxOpts), "FetchSpans q=%s shard=%+v", q, sh)
				}
			}
		})
	}
}
