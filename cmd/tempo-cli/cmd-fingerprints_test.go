package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/alecthomas/kong"
	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	commonv1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resourcev1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// fpSpan is one span of a test trace: its ID, its parent's ID (0 for a
// root), service and name.
type fpSpan struct {
	id, parent    byte
	service, name string
}

func fpTraceID(n byte) []byte {
	id := make([]byte, 16)
	id[15] = n
	return id
}

func fpTrace(traceID []byte, spans ...fpSpan) *tempopb.Trace {
	tr := &tempopb.Trace{}
	for _, s := range spans {
		span := &tracev1.Span{
			TraceId:           traceID,
			SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, s.id},
			Name:              s.name,
			Kind:              tracev1.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: 1_000_000_000,
			EndTimeUnixNano:   2_000_000_000,
		}
		if s.parent != 0 {
			span.ParentSpanId = []byte{0, 0, 0, 0, 0, 0, 0, s.parent}
		}
		tr.ResourceSpans = append(tr.ResourceSpans, &tracev1.ResourceSpans{
			Resource: &resourcev1.Resource{Attributes: []*commonv1.KeyValue{{
				Key:   "service.name",
				Value: &commonv1.AnyValue{Value: &commonv1.AnyValue_StringValue{StringValue: s.service}},
			}}},
			ScopeSpans: []*tracev1.ScopeSpans{{Spans: []*tracev1.Span{span}}},
		})
	}
	return tr
}

// Shapes of the test traces. shapeB shares most of shapeA's structure, and
// unrelated traces share none of it.
var (
	shapeA = []fpSpan{
		{1, 0, "frontend", "GET /cart"},
		{2, 1, "cart", "load cart"},
		{3, 2, "cart", "SELECT cart"},
		{4, 1, "auth", "check token"},
		{5, 4, "auth", "decode"},
		{6, 1, "pricing", "quote"},
		{7, 6, "pricing", "rules"},
	}
	shapeB = append(slices.Clone(shapeA), fpSpan{8, 6, "tax", "compute tax"})
)

func unrelatedShape(n int) []fpSpan {
	return []fpSpan{
		{1, 0, fmt.Sprintf("batch-%d", n), fmt.Sprintf("job %d", n)},
		{2, 1, fmt.Sprintf("worker-%d", n), fmt.Sprintf("step %d", n)},
		{3, 2, fmt.Sprintf("store-%d", n), fmt.Sprintf("write %d", n)},
	}
}

type fpBlockOptions struct {
	dedicated backend.DedicatedColumns
	// rowGroupBytes is small to spread rows over several row groups.
	rowGroupBytes int
	unsigned      bool
	// tenant is "tenant" when empty.
	tenant string
	// blockID is random when zero.
	blockID uuid.UUID
}

// writeFingerprintBlock writes traces, keyed by their trace ID, as a
// vParquet5 block and returns the block directory.
func writeFingerprintBlock(t *testing.T, traces map[string]*tempopb.Trace, opts fpBlockOptions) string {
	t.Helper()
	byID := make([]testTrace, 0, len(traces))
	for id, tr := range traces {
		byID = append(byID, testTrace{traceID: []byte(id), trace: tr})
	}
	return writeTestBlock(t, byID, opts)
}

// writeTestBlock writes traces as a vParquet5 block, with v1 fingerprints
// computed by CreateBlock unless opts.unsigned is set, and returns the block
// directory.
func writeTestBlock(t *testing.T, traces []testTrace, opts fpBlockOptions) string {
	t.Helper()
	root := t.TempDir()
	rawR, rawW, _, err := local.New(&local.Config{Path: root})
	require.NoError(t, err)
	slices.SortFunc(traces, func(a, b testTrace) int { return bytes.Compare(a.traceID, b.traceID) })

	blockID := opts.blockID
	if blockID == uuid.Nil {
		blockID = uuid.New()
	}
	tenant := opts.tenant
	if tenant == "" {
		tenant = "tenant"
	}
	meta := backend.NewBlockMeta(tenant, blockID, vparquet5.VersionString)
	meta.TotalObjects = int64(len(traces))
	meta.DedicatedColumns = opts.dedicated
	cfg := &common.BlockConfig{BloomFP: 0.01, BloomShardSizeBytes: 100 * 1024, RowGroupSizeBytes: 1 << 20}
	if opts.rowGroupBytes > 0 {
		cfg.RowGroupSizeBytes = opts.rowGroupBytes
	}
	if !opts.unsigned {
		meta.Options = map[string]string{vparquet5.TraceSignatureVersionOption: vparquet5.TraceSignatureVersionV1}
		cfg.ComputeTraceFingerprints = true
	}
	_, err = vparquet5.CreateBlock(context.Background(), cfg, meta, &testIterator{traces: traces}, backend.NewReader(rawR), backend.NewWriter(rawW))
	require.NoError(t, err)
	return filepath.Join(root, meta.TenantID, meta.BlockID.String())
}

func fpTraces(traces ...*tempopb.Trace) map[string]*tempopb.Trace {
	m := make(map[string]*tempopb.Trace, len(traces))
	for _, tr := range traces {
		m[string(tr.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId)] = tr
	}
	return m
}

func fingerprintOf(t *testing.T, tr *tempopb.Trace) tracefingerprint.Result {
	t.Helper()
	var f tracefingerprint.Fingerprinter
	res := f.Fingerprint(tr)
	require.Equal(t, tracefingerprint.StatusComputed, res.Status)
	return res
}

func exactJaccard(t *testing.T, a, b *tempopb.Trace) float64 {
	t.Helper()
	var f tracefingerprint.Fingerprinter
	sa, ok := f.ShingleHashes(nil, a)
	require.True(t, ok)
	sb, ok := f.ShingleHashes(nil, b)
	require.True(t, ok)
	return jaccard(sa, sb)
}

func similarity(t *testing.T, a, b tracefingerprint.Result) float64 {
	t.Helper()
	s, err := tracefingerprint.Similarity(&a, &b)
	require.NoError(t, err)
	return s
}

func relabelBlock(t *testing.T, dir string, edit func(*backend.BlockMeta)) {
	t.Helper()
	meta, err := readBlockMeta(dir)
	require.NoError(t, err)
	edit(meta)
	data, err := json.Marshal(meta)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, backend.MetaName), data, 0o600))
}

func candidateIDs(cs []similarCandidate) []string {
	ids := make([]string, len(cs))
	for i, c := range cs {
		ids[i] = c.TraceID
	}
	return ids
}

func TestFingerprintsInspect(t *testing.T) {
	a1 := fpTrace(fpTraceID(1), shapeA...)
	b := fpTrace(fpTraceID(2), shapeB...)
	empty := &tempopb.Trace{}
	traces := fpTraces(a1, b)
	traces[string(fpTraceID(3))] = empty
	signed := writeFingerprintBlock(t, traces, fpBlockOptions{})

	cmd := fingerprintsInspectCmd{Blocks: []string{signed}, Traces: 10}
	res, err := cmd.inspect(signed)
	require.NoError(t, err)
	require.Equal(t, vparquet5.TraceSignatureVersionV1, res.FingerprintVersion)
	require.EqualValues(t, 3, res.Rows)
	require.EqualValues(t, 2, *res.WithFingerprint)
	require.EqualValues(t, 1, *res.WithoutFingerprint)
	require.NotNil(t, res.Shingles)
	require.EqualValues(t, 2, res.Shingles.Count)
	require.Positive(t, res.SimilarityColumnBytes)

	require.Len(t, res.Traces, 3)
	for i, tr := range []*tempopb.Trace{a1, b} {
		want := fingerprintOf(t, tr)
		require.Equal(t, hex.EncodeToString(fpTraceID(byte(i+1))), res.Traces[i].TraceID)
		require.Equal(t, want.ShingleCount, res.Traces[i].ShingleCount)
		require.Equal(t, hex.EncodeToString(want.Fingerprint[:]), res.Traces[i].Fingerprint)
	}
	require.Zero(t, res.Traces[2].ShingleCount)
	require.Empty(t, res.Traces[2].Fingerprint, "a trace without a fingerprint shows none")

	cmd.Traces = 1
	res, err = cmd.inspect(signed)
	require.NoError(t, err)
	require.Len(t, res.Traces, 1)

	cmd.Out = filepath.Join(signed, backend.DeletedMetaName)
	require.ErrorContains(t, cmd.Run(nil), "--out cannot create meta.deleted.json")
	require.NoFileExists(t, cmd.Out, "the output would mark the block for deletion")
	cmd.Out = ""

	unsigned := writeFingerprintBlock(t, fpTraces(a1), fpBlockOptions{unsigned: true})
	res, err = cmd.inspect(unsigned)
	require.NoError(t, err)
	require.Empty(t, res.FingerprintVersion)
	require.EqualValues(t, 1, res.Rows)
	require.Zero(t, *res.WithFingerprint)
	require.EqualValues(t, 1, *res.WithoutFingerprint, "no trace in an unsigned block has a fingerprint")
	data, err := json.Marshal(res)
	require.NoError(t, err)
	require.Contains(t, string(data), `"withFingerprint":0`)
	require.Nil(t, res.Shingles)

	relabelBlock(t, signed, func(m *backend.BlockMeta) { m.Options[vparquet5.TraceSignatureVersionOption] = "v9" })
	res, err = cmd.inspect(signed)
	require.NoError(t, err)
	require.Equal(t, "v9", res.FingerprintVersion, "an unknown version is reported as it is")
	require.Nil(t, res.WithFingerprint)
	require.Nil(t, res.WithoutFingerprint)
	require.Nil(t, res.Traces)
	data, err = json.Marshal(res)
	require.NoError(t, err)
	require.NotContains(t, string(data), "withFingerprint", "counts this command did not read are left out")

	relabelBlock(t, unsigned, func(m *backend.BlockMeta) { m.Version = "vParquet4" })
	_, err = cmd.inspect(unsigned)
	require.ErrorContains(t, err, "fingerprints need vParquet5")
}

func TestFingerprintsSimilar(t *testing.T) {
	a1 := fpTrace(fpTraceID(1), shapeA...)
	a2 := fpTrace(fpTraceID(2), shapeA...)
	b := fpTrace(fpTraceID(3), shapeB...)
	traces := []*tempopb.Trace{a1, a2, b}
	for i := range 8 {
		traces = append(traces, fpTrace(fpTraceID(byte(10+i)), unrelatedShape(i)...))
	}
	all := fpTraces(traces...)
	all[string(fpTraceID(40))] = &tempopb.Trace{}
	block := writeFingerprintBlock(t, all, fpBlockOptions{})
	ctx := context.Background()

	queryFP := fingerprintOf(t, a1)
	cmd := fingerprintsSimilarCmd{Blocks: []string{block}, TraceID: hex.EncodeToString(fpTraceID(1)), Limit: 100}
	res, err := cmd.run(ctx)
	require.NoError(t, err)

	require.Equal(t, "trace-id", res.Query.Source)
	require.Equal(t, queryFP.ShingleCount, res.Query.ShingleCount)
	require.Len(t, res.Query.Blocks, 1)
	require.Equal(t, similarScanned{Blocks: 1, Rows: 12, WithFingerprint: 11, WithoutFingerprint: 1}, res.Scanned)

	require.NotEmpty(t, res.Candidates)
	require.Equal(t, hex.EncodeToString(fpTraceID(2)), res.Candidates[0].TraceID)
	require.InDelta(t, 1, res.Candidates[0].Similarity, 0)
	require.Equal(t, hex.EncodeToString(fpTraceID(3)), res.Candidates[1].TraceID)

	zeros := 0
	byID := map[string]float64{}
	for _, c := range res.Candidates {
		byID[c.TraceID] = c.Similarity
		require.Positive(t, c.Similarity)
	}
	for _, tr := range traces {
		id := hex.EncodeToString(tr.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId)
		if tr == a1 {
			require.NotContains(t, byID, id, "the query is not its own candidate")
			continue
		}
		want := similarity(t, queryFP, fingerprintOf(t, tr))
		if want == 0 {
			zeros++
			require.NotContains(t, byID, id, "a score of 0 is no evidence of similarity")
			continue
		}
		require.Equal(t, want, byID[id], "scores are the library's Similarity")
	}
	require.Positive(t, zeros, "the unrelated traces include one scoring 0")
	require.True(t, slices.IsSortedFunc(res.Candidates, func(x, y similarCandidate) int {
		if x.better(y) {
			return -1
		}
		return 1
	}))

	t.Run("min similarity", func(t *testing.T) {
		cmd := cmd
		cmd.MinSimilarity = 0.6
		res, err := cmd.run(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{hex.EncodeToString(fpTraceID(2)), hex.EncodeToString(fpTraceID(3))}, candidateIDs(res.Candidates))
	})

	t.Run("trace file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a1.json")
		require.NoError(t, writeTraceJSON(path, a1))
		fileCmd := fingerprintsSimilarCmd{Blocks: []string{block}, Trace: path, Limit: 100}
		fileRes, err := fileCmd.run(ctx)
		require.NoError(t, err)
		require.Equal(t, "file", fileRes.Query.Source)
		require.Equal(t, hex.EncodeToString(fpTraceID(1)), fileRes.Query.TraceID)
		require.Equal(t, res.Candidates, fileRes.Candidates, "a trace file gives the same candidates as its trace ID")
	})

	t.Run("otlp trace file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "a1.json")
		writeOTLPJSON(t, path, a1)
		fileCmd := fingerprintsSimilarCmd{Blocks: []string{block}, Trace: path, Limit: 100}
		fileRes, err := fileCmd.run(ctx)
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(fpTraceID(1)), fileRes.Query.TraceID, "hex IDs are decoded as hex")
		require.Equal(t, res.Candidates, fileRes.Candidates, "the query is left out of its own candidates")
	})

	t.Run("partial trace file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "a1.json")
		require.NoError(t, writeTraceJSON(path, &tempopb.TraceByIDResponse{Trace: a1, Status: tempopb.PartialStatus_PARTIAL, Message: "too large"}))
		fileCmd := fingerprintsSimilarCmd{Blocks: []string{block}, Trace: path, Limit: 1, WriteTraces: dir}
		fileRes, err := fileCmd.run(ctx)
		require.NoError(t, err)
		require.Len(t, fileRes.Warnings, 1)
		require.Equal(t, tracediff.WarningPartialTrace, fileRes.Warnings[0].Code)
		resp, warnings, err := readTraceJSONFile(fileRes.Query.TraceFile, "trace-a")
		require.NoError(t, err)
		require.Equal(t, fingerprintOf(t, a1), fingerprintOf(t, resp.Trace))
		require.Len(t, warnings, 1, "traces-diff still warns that the exported query is partial")
		require.Contains(t, warnings[0].Message, "too large")
	})

	t.Run("exact and trace files", func(t *testing.T) {
		dir := t.TempDir()
		cmd := cmd
		cmd.Limit = 2
		cmd.Exact = true
		cmd.WriteTraces = dir
		res, err := cmd.run(ctx)
		require.NoError(t, err)
		require.Len(t, res.Candidates, 2)
		require.InDelta(t, 1, *res.Candidates[0].ExactJaccard, 0)
		exact := exactJaccard(t, a1, b)
		require.GreaterOrEqual(t, exact, 0.6)
		require.InDelta(t, exact, *res.Candidates[1].ExactJaccard, 1e-12)
		require.InDelta(t, exact, res.Candidates[1].Similarity, 0.2, "the estimate is close to the exact similarity")

		query, _, err := readTraceJSONFile(res.Query.TraceFile, "query")
		require.NoError(t, err)
		for i, want := range []*tempopb.Trace{a2, b} {
			c := res.Candidates[i]
			require.Equal(t, filepath.Join(dir, c.BlockID+"-"+c.TraceID+".json"), c.TraceFile)
			got, _, err := readTraceJSONFile(c.TraceFile, "candidate")
			require.NoError(t, err)
			require.Equal(t, fingerprintOf(t, want), fingerprintOf(t, got.Trace))
			info, err := os.Stat(c.TraceFile)
			require.NoError(t, err)
			if runtime.GOOS != "windows" {
				require.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "only the user can read a trace file")
			}
			_, err = buildTraceDiffOutput(query.Trace, got.Trace, tracediff.VersionTracePatchV0, nil)
			require.NoError(t, err, "the files feed traces-diff")
		}

		_, err = cmd.run(ctx)
		require.ErrorIs(t, err, fs.ErrExist, "existing trace files are not replaced")

		// A run that fails on a later file removes the files it wrote and
		// keeps the one that was there.
		kept := res.Candidates[1].TraceFile
		before, err := os.ReadFile(kept)
		require.NoError(t, err)
		require.NoError(t, os.Remove(res.Query.TraceFile))
		require.NoError(t, os.Remove(res.Candidates[0].TraceFile))
		require.ErrorIs(t, cmd.Run(nil), fs.ErrExist)
		after, err := os.ReadFile(kept)
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.NoFileExists(t, res.Query.TraceFile)
		require.NoFileExists(t, res.Candidates[0].TraceFile)
	})

	t.Run("json output", func(t *testing.T) {
		cmd := cmd
		cmd.Out = filepath.Join(t.TempDir(), "out.json")
		require.NoError(t, cmd.Run(nil))
		data, err := os.ReadFile(cmd.Out)
		require.NoError(t, err)
		var got struct {
			Candidates []struct {
				TraceID    string  `json:"traceID"`
				Similarity float64 `json:"similarity"`
			} `json:"candidates"`
		}
		require.NoError(t, json.Unmarshal(data, &got))
		require.Len(t, got.Candidates, len(res.Candidates))
		require.Equal(t, res.Candidates[0].TraceID, got.Candidates[0].TraceID)
	})

	t.Run("output file is never replaced", func(t *testing.T) {
		dir := t.TempDir()
		cmd := cmd
		cmd.Out = filepath.Join(dir, "out.json")
		require.NoError(t, os.WriteFile(cmd.Out, []byte("keep"), 0o600))
		require.ErrorIs(t, cmd.Run(nil), fs.ErrExist)
		data, err := os.ReadFile(cmd.Out)
		require.NoError(t, err)
		require.Equal(t, "keep", string(data))

		// The output file would collide with the exported query.
		cmd.WriteTraces = filepath.Join(dir, "traces")
		require.NoError(t, os.Mkdir(cmd.WriteTraces, 0o700))
		cmd.Out = filepath.Join(cmd.WriteTraces, "query.json")
		require.ErrorIs(t, cmd.Run(nil), fs.ErrExist)
		entries, err := os.ReadDir(cmd.WriteTraces)
		require.NoError(t, err)
		require.Empty(t, entries, "a failed run leaves no files")
	})

	t.Run("output paths that Tempo acts on", func(t *testing.T) {
		dir := t.TempDir()
		for _, tc := range []struct {
			out, writeTraces, wantErr string
		}{
			{out: filepath.Join(dir, backend.DeletedMetaName), wantErr: "--out cannot create meta.deleted.json"},
			{out: filepath.Join(dir, "Meta.Compacted.JSON"), wantErr: "--out cannot create Meta.Compacted.JSON"},
			{writeTraces: filepath.Join(dir, backend.DeletedMetaName), wantErr: "--write-traces cannot create meta.deleted.json"},
			{writeTraces: filepath.Join(dir, backend.NoCompactFileName, "traces"), wantErr: "--write-traces cannot create nocompact.flg"},
		} {
			cmd := cmd
			cmd.Out = tc.out
			cmd.WriteTraces = tc.writeTraces
			require.ErrorContains(t, cmd.Run(nil), tc.wantErr)
		}
		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Empty(t, entries, "a rejected path creates nothing")
	})

	t.Run("output file in a new trace directory", func(t *testing.T) {
		cmd := cmd
		cmd.WriteTraces = filepath.Join(t.TempDir(), "new", "traces")
		cmd.Out = filepath.Join(cmd.WriteTraces, "result.json")
		require.NoError(t, cmd.Run(nil))
		require.FileExists(t, cmd.Out)
		require.FileExists(t, filepath.Join(cmd.WriteTraces, "query.json"))
	})
}

// TestFingerprintsSimilarTies checks that equal scores are ordered by block
// ID, then trace ID, whatever the order of the block arguments, and that the
// ties left out are counted.
func TestFingerprintsSimilarTies(t *testing.T) {
	query := fpTrace(fpTraceID(1), shapeA...)
	lowerBlock := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	higherBlock := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	// The lower block holds the higher trace ID, so ordering by trace ID alone
	// would give a different result.
	lower := writeFingerprintBlock(t, fpTraces(query, fpTrace(fpTraceID(9), shapeA...)), fpBlockOptions{blockID: lowerBlock})
	higher := writeFingerprintBlock(t, fpTraces(fpTrace(fpTraceID(2), shapeA...), fpTrace(fpTraceID(3), shapeA...)), fpBlockOptions{blockID: higherBlock})
	ctx := context.Background()

	run := func(t *testing.T, limit int, blocks ...string) *similarResult {
		t.Helper()
		cmd := fingerprintsSimilarCmd{Blocks: blocks, TraceID: hex.EncodeToString(fpTraceID(1)), Limit: limit}
		res, err := cmd.run(ctx)
		require.NoError(t, err)
		return res
	}

	forward := run(t, 10, lower, higher)
	backward := run(t, 10, higher, lower)
	require.Equal(t, candidatesJSON(t, forward.Candidates), candidatesJSON(t, backward.Candidates), "block order does not change the result")
	require.Equal(t, []string{hex.EncodeToString(fpTraceID(9)), hex.EncodeToString(fpTraceID(2)), hex.EncodeToString(fpTraceID(3))}, candidateIDs(forward.Candidates))
	require.Equal(t, lowerBlock.String(), forward.Candidates[0].BlockID)
	require.Zero(t, forward.TiesAtCutoff)

	limited := run(t, 1, higher, lower)
	require.Equal(t, candidatesJSON(t, forward.Candidates[:1]), candidatesJSON(t, limited.Candidates))
	require.Equal(t, 2, limited.TiesAtCutoff, "two equally similar traces were left out")
}

// TestFingerprintsSimilarQueryOrder checks that a query trace whose
// fragments disagree about a span is combined the same way whatever the
// order of the block arguments: in block ID order.
func TestFingerprintsSimilarQueryOrder(t *testing.T) {
	queryID := fpTraceID(1)
	renamed := slices.Clone(shapeA)
	renamed[0].name = "GET /other"
	lowerBlock := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	higherBlock := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	lower := writeFingerprintBlock(t, fpTraces(fpTrace(queryID, shapeA...)), fpBlockOptions{blockID: lowerBlock})
	higher := writeFingerprintBlock(t, fpTraces(fpTrace(queryID, renamed...), fpTrace(fpTraceID(2), shapeA...)), fpBlockOptions{blockID: higherBlock})
	for _, blocks := range [][]string{{lower, higher}, {higher, lower}} {
		cmd := fingerprintsSimilarCmd{Blocks: blocks, TraceID: hex.EncodeToString(queryID), Limit: 10}
		res, err := cmd.run(context.Background())
		require.NoError(t, err)
		require.Equal(t, []string{lowerBlock.String(), higherBlock.String()}, res.Query.Blocks)
		require.Equal(t, hex.EncodeToString(fpTraceID(2)), res.Candidates[0].TraceID)
		require.InDelta(t, 1, res.Candidates[0].Similarity, 0, "the query has the lower block's copy of the span")
	}
}

// TestFingerprintsSimilarFragments checks that a trace split across blocks is
// combined as the query, and that a candidate split across blocks is listed
// once per block, each with its own trace file.
func TestFingerprintsSimilarFragments(t *testing.T) {
	queryID := fpTraceID(1)
	half1 := fpTrace(queryID, shapeB[:4]...)
	half2 := fpTrace(queryID, shapeB[4:]...)
	whole := fpTrace(queryID, shapeB...)
	candidateID := fpTraceID(2)
	first := writeFingerprintBlock(t, fpTraces(half1, fpTrace(candidateID, shapeA[:4]...)), fpBlockOptions{})
	second := writeFingerprintBlock(t, fpTraces(half2, fpTrace(candidateID, shapeA[4:]...), fpTrace(fpTraceID(3), shapeB...)), fpBlockOptions{})

	cmd := fingerprintsSimilarCmd{
		Blocks:      []string{first, second},
		TraceID:     hex.EncodeToString(queryID),
		Limit:       10,
		WriteTraces: t.TempDir(),
	}
	res, err := cmd.run(context.Background())
	require.NoError(t, err)
	require.Len(t, res.Query.Blocks, 2)
	wholeFP := fingerprintOf(t, whole)
	require.Equal(t, wholeFP.ShingleCount, res.Query.ShingleCount, "the query is the combined trace")

	require.Equal(t, hex.EncodeToString(fpTraceID(3)), res.Candidates[0].TraceID)
	require.InDelta(t, 1, res.Candidates[0].Similarity, 0, "the combined query matches the whole trace")
	files := map[string]bool{}
	for _, c := range res.Candidates {
		require.NotEqual(t, hex.EncodeToString(queryID), c.TraceID, "no fragment of the query is a candidate")
		require.False(t, files[c.TraceFile])
		files[c.TraceFile] = true
	}
	fragments := 0
	for _, c := range res.Candidates {
		if c.TraceID == hex.EncodeToString(candidateID) {
			fragments++
		}
	}
	require.Equal(t, 2, fragments, "each fragment of a candidate is listed with its block")
}

// TestFingerprintsSimilarRowGroups checks that candidates and the query are
// read from the right rows of a block with many row groups, and that a
// dedicated service.name column, which reads a one-element array back as a
// string, still gives identical traces a score of 1: the stored fingerprints
// are of the traces as read back.
func TestFingerprintsSimilarRowGroups(t *testing.T) {
	traces := []*tempopb.Trace{fpTrace(fpTraceID(1), shapeA...), fpTrace(fpTraceID(200), shapeA...), fpTrace(fpTraceID(201), shapeB...)}
	for i := range 150 {
		traces = append(traces, fpTrace(fpTraceID(byte(20+i)), unrelatedShape(i)...))
	}
	for _, tr := range traces {
		for _, rs := range tr.ResourceSpans {
			name := rs.Resource.Attributes[0].Value
			rs.Resource.Attributes[0].Value = &commonv1.AnyValue{Value: &commonv1.AnyValue_ArrayValue{ArrayValue: &commonv1.ArrayValue{Values: []*commonv1.AnyValue{name}}}}
		}
	}
	dedicated := backend.DedicatedColumns{{Scope: backend.DedicatedColumnScopeResource, Name: "service.name", Type: backend.DedicatedColumnTypeString}}
	block := writeFingerprintBlock(t, fpTraces(traces...), fpBlockOptions{dedicated: dedicated, rowGroupBytes: 2000})
	dir, meta, err := readFingerprintBlockMeta(block)
	require.NoError(t, err)
	b, err := openFingerprintBlock(dir, meta)
	require.NoError(t, err)
	require.Greater(t, len(b.pf.RowGroups()), 10)
	require.NoError(t, b.close())

	cmd := fingerprintsSimilarCmd{Blocks: []string{block}, TraceID: hex.EncodeToString(fpTraceID(1)), Limit: 5, MinSimilarity: 0.5, Exact: true, WriteTraces: t.TempDir()}
	res, err := cmd.run(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{hex.EncodeToString(fpTraceID(200)), hex.EncodeToString(fpTraceID(201))}, candidateIDs(res.Candidates))
	require.InDelta(t, 1, res.Candidates[0].Similarity, 0)
	for _, c := range res.Candidates {
		got, _, err := readTraceJSONFile(c.TraceFile, "candidate")
		require.NoError(t, err)
		require.Equal(t, c.TraceID, hex.EncodeToString(got.Trace.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId), "the trace file holds the candidate's row")
		service := got.Trace.ResourceSpans[0].Resource.Attributes[0]
		require.Equal(t, "service.name", service.Key)
		require.Equal(t, "frontend", service.Value.GetStringValue(), "the array is read back as a string")
	}
	require.Equal(t, meta.BlockID.String(), res.Candidates[0].BlockID)

	// The two most similar traces are the last rows, after many low-scoring
	// ones have filled the limit.
	cmd = fingerprintsSimilarCmd{Blocks: []string{block}, TraceID: hex.EncodeToString(fpTraceID(1)), Limit: 2}
	res, err = cmd.run(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{hex.EncodeToString(fpTraceID(200)), hex.EncodeToString(fpTraceID(201))}, candidateIDs(res.Candidates))

	// The query is found in a later row group.
	cmd = fingerprintsSimilarCmd{Blocks: []string{block}, TraceID: hex.EncodeToString(fpTraceID(200)), Limit: 1, WriteTraces: t.TempDir()}
	res, err = cmd.run(context.Background())
	require.NoError(t, err)
	query, _, err := readTraceJSONFile(res.Query.TraceFile, "query")
	require.NoError(t, err)
	require.Equal(t, fpTraceID(200), query.Trace.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId, "the query is the trace's row")
	require.Equal(t, []string{hex.EncodeToString(fpTraceID(1))}, candidateIDs(res.Candidates))
}

// TestFingerprintsReadOnlyFingerprintColumns checks that inspecting and
// ranking read only the trace ID and fingerprint columns: they still work
// when every other column chunk is unreadable.
func TestFingerprintsReadOnlyFingerprintColumns(t *testing.T) {
	query := fpTrace(fpTraceID(1), shapeA...)
	block := writeFingerprintBlock(t, fpTraces(query, fpTrace(fpTraceID(2), shapeA...)), fpBlockOptions{})
	queryFile := filepath.Join(t.TempDir(), "query.json")
	require.NoError(t, writeTraceJSON(queryFile, query))
	corruptColumns(t, block, func(path []string) bool {
		return path[0] != vparquet5.TraceIDColumnName && !isSimilarityColumn(path)
	})

	inspect := fingerprintsInspectCmd{Traces: 2}
	res, err := inspect.inspect(block)
	require.NoError(t, err)
	require.EqualValues(t, 2, *res.WithFingerprint)

	cmd := fingerprintsSimilarCmd{Blocks: []string{block}, Trace: queryFile, Limit: 10}
	sim, err := cmd.run(context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{hex.EncodeToString(fpTraceID(2))}, candidateIDs(sim.Candidates))

	cmd.Exact = true
	_, err = cmd.run(context.Background())
	require.Error(t, err, "reading the candidate traces needs the corrupted columns, so the test does corrupt them")
}

// corruptColumns overwrites the column chunks of the block in dir whose path
// matches with bytes that do not decode.
func corruptColumns(t *testing.T, dir string, match func(path []string) bool) {
	t.Helper()
	path := filepath.Join(dir, vparquet5.DataFileName)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	pf, err := parquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	corrupted := 0
	for _, rg := range pf.Metadata().RowGroups {
		for _, col := range rg.Columns {
			if !match(col.MetaData.PathInSchema) {
				continue
			}
			start := col.MetaData.DataPageOffset
			if d := col.MetaData.DictionaryPageOffset; d > 0 && d < start {
				start = d
			}
			for i := start; i < start+col.MetaData.TotalCompressedSize; i++ {
				data[i] = 0xff
			}
			corrupted++
		}
	}
	require.Positive(t, corrupted)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestFingerprintsSimilarErrors(t *testing.T) {
	a1 := fpTrace(fpTraceID(1), shapeA...)
	signed := writeFingerprintBlock(t, fpTraces(a1, fpTrace(fpTraceID(2), shapeA...)), fpBlockOptions{})
	unsigned := writeFingerprintBlock(t, fpTraces(a1), fpBlockOptions{unsigned: true})
	otherTenant := writeFingerprintBlock(t, fpTraces(a1), fpBlockOptions{tenant: "other"})
	dir := t.TempDir()
	emptyFile := filepath.Join(dir, "empty.json")
	require.NoError(t, writeTraceJSON(emptyFile, &tempopb.Trace{}))
	cyclicFile := filepath.Join(dir, "cyclic.json")
	require.NoError(t, writeTraceJSON(cyclicFile, fpTrace(fpTraceID(5), fpSpan{1, 2, "a", "x"}, fpSpan{2, 1, "b", "y"})))
	nullSpanFile := filepath.Join(dir, "null-span.json")
	require.NoError(t, os.WriteFile(nullSpanFile, []byte(`{"batches":[{"scopeSpans":[{"spans":[null]}]}]}`), 0o600))
	twoTraces := fpTrace(fpTraceID(1), shapeA...)
	twoTraces.ResourceSpans = append(twoTraces.ResourceSpans, fpTrace(fpTraceID(2), shapeA...).ResourceSpans...)
	twoTracesFile := filepath.Join(dir, "two-traces.json")
	require.NoError(t, writeTraceJSON(twoTracesFile, twoTraces))
	id := hex.EncodeToString(fpTraceID(1))

	for _, tc := range []struct {
		name    string
		cmd     fingerprintsSimilarCmd
		wantErr string
	}{
		{"unsigned block", fingerprintsSimilarCmd{Blocks: []string{signed, unsigned}, TraceID: id, Limit: 10}, "rewrite it with tempo-cli parquet rewrite --fingerprint v1"},
		{"block given twice", fingerprintsSimilarCmd{Blocks: []string{signed, filepath.Join(signed, vparquet5.DataFileName)}, TraceID: id, Limit: 10}, "is given twice"},
		{"trace not found", fingerprintsSimilarCmd{Blocks: []string{signed}, TraceID: "ff", Limit: 10}, "is in none of the blocks"},
		{"empty query", fingerprintsSimilarCmd{Blocks: []string{signed}, Trace: emptyFile, Limit: 10}, "has no spans"},
		{"cyclic query", fingerprintsSimilarCmd{Blocks: []string{signed}, Trace: cyclicFile, Limit: 10}, "form a cycle"},
		{"null span", fingerprintsSimilarCmd{Blocks: []string{signed}, Trace: nullSpanFile, Limit: 10}, "null array element"},
		{"two traces", fingerprintsSimilarCmd{Blocks: []string{signed}, Trace: twoTracesFile, Limit: 10}, "pass one trace"},
		{"two tenants", fingerprintsSimilarCmd{Blocks: []string{signed, otherTenant}, TraceID: id, Limit: 10}, "search the blocks of one tenant"},
		{"limit too small", fingerprintsSimilarCmd{Blocks: []string{signed}, TraceID: id}, "--limit must be between 1 and 10000"},
		{"limit too large", fingerprintsSimilarCmd{Blocks: []string{signed}, TraceID: id, Limit: maxSimilarLimit + 1}, "--limit must be between"},
		{"min similarity", fingerprintsSimilarCmd{Blocks: []string{signed}, TraceID: id, Limit: 10, MinSimilarity: 1.5}, "--min-similarity must be between 0 and 1"},
		{"no query", fingerprintsSimilarCmd{Blocks: []string{signed}, Limit: 10}, "exactly one of --trace-id and --trace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := tc.cmd.run(context.Background())
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFingerprintsSimilarFlags(t *testing.T) {
	parse := func(args ...string) (fingerprintsSimilarCmd, error) {
		var cli struct {
			Similar fingerprintsSimilarCmd `cmd:""`
		}
		parser, err := kong.New(&cli)
		require.NoError(t, err)
		_, err = parser.Parse(append([]string{"similar", "block"}, args...))
		return cli.Similar, err
	}

	_, err := parse()
	require.ErrorContains(t, err, "missing flags: --trace-id=STRING or --trace=STRING")
	_, err = parse("--trace-id", "1", "--trace", "q.json")
	require.ErrorContains(t, err, "can't be used together")
	cmd, err := parse("--trace-id", "1")
	require.NoError(t, err)
	require.Equal(t, 10, cmd.Limit)
}

// writeOTLPJSON writes tr to path in OTLP JSON, which has hex IDs.
func writeOTLPJSON(t *testing.T, path string, tr *tempopb.Trace) {
	t.Helper()
	wire, err := tr.Marshal()
	require.NoError(t, err)
	td, err := (&ptrace.ProtoUnmarshaler{}).UnmarshalTraces(wire)
	require.NoError(t, err)
	data, err := (&ptrace.JSONMarshaler{}).MarshalTraces(td)
	require.NoError(t, err)
	require.Contains(t, string(data), hex.EncodeToString(tr.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId))
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// candidatesJSON returns candidates as the command prints them.
func candidatesJSON(t *testing.T, cs []similarCandidate) string {
	t.Helper()
	data, err := json.Marshal(cs)
	require.NoError(t, err)
	return string(data)
}
