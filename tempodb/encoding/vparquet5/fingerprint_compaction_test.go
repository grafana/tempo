package vparquet5

import (
	"testing"

	"github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	tempo_io "github.com/grafana/tempo/v3/pkg/io"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

func fingerprintFragment(id byte, spans ...Span) *Trace {
	tr := &Trace{TraceID: make([]byte, 16)}
	tr.TraceID[15] = id
	if len(spans) > 0 {
		tr.ResourceSpans = []ResourceSpans{{
			Resource:   Resource{ServiceName: "api"},
			ScopeSpans: []ScopeSpans{{Spans: spans, SpanCount: int32(len(spans))}},
		}}
	}
	var f tracefingerprint.Fingerprinter
	tr.Similarity = newTraceSimilarity(f.Fingerprint(ParquetTraceToTempopbTrace(&backend.BlockMeta{}, tr)))
	return tr
}

func TestCompactTraceFingerprints(t *testing.T) {
	ctx := t.Context()
	rawR, rawW, _, err := local.New(&local.Config{Path: t.TempDir()})
	require.NoError(t, err)
	r, w := backend.NewReader(rawR), backend.NewWriter(rawW)
	opts := common.CompactionOptions{
		BlockConfig:       common.BlockConfig{BloomFP: 0.01, BloomShardSizeBytes: 100 * 1024, RowGroupSizeBytes: 1 << 20},
		OutputBlocks:      1,
		ObjectsCombined:   func(_, _ int) {},
		DedupedSpans:      func(_, _ int) {},
		DisconnectedTrace: func() {},
		RootlessTrace:     func() {},
	}
	write := func(t *testing.T, version string, traces ...*Trace) *backend.BlockMeta {
		t.Helper()
		meta := backend.NewBlockMeta(tenantID, uuid.New(), VersionString)
		if version != TraceSignatureVersionNone {
			meta.Options = map[string]string{TraceSignatureVersionOption: version}
		}
		meta.TotalObjects = int64(len(traces))
		s, out := newStreamingBlock(ctx, &opts.BlockConfig, meta, r, w, tempo_io.NewBufferedWriter)
		for _, tr := range traces {
			require.NoError(t, s.Add(tr, 1, 2))
		}
		_, err := s.Complete()
		require.NoError(t, err)
		return out
	}
	read := func(t *testing.T, meta *backend.BlockMeta) []*Trace {
		t.Helper()
		stored, err := r.BlockMeta(ctx, uuid.UUID(meta.BlockID), meta.TenantID)
		require.NoError(t, err)
		require.Equal(t, meta.Options, stored.Options)
		data, err := r.Read(ctx, DataFileName, uuid.UUID(meta.BlockID), meta.TenantID, nil)
		require.NoError(t, err)
		return readTraceTestFile(t, TraceSchemaConfig{Options: meta.Options, DedicatedColumns: meta.DedicatedColumns}, data, int(meta.TotalObjects))
	}

	compact := func(t *testing.T, cfg common.CompactionOptions, inputs ...*backend.BlockMeta) []*Trace {
		t.Helper()
		out, err := NewCompactor(cfg).Compact(ctx, log.NewNopLogger(), r, w, inputs)
		require.NoError(t, err)
		require.Len(t, out, int(cfg.OutputBlocks))
		var traces []*Trace
		for _, meta := range out {
			require.Equal(t, inputs[0].Options, meta.Options)
			flag, err := r.HasNoCompactFlag(ctx, uuid.UUID(meta.BlockID), meta.TenantID)
			require.NoError(t, err)
			require.Equal(t, cfg.BlockConfig.CreateWithNoCompactFlag, flag)
			traces = append(traces, read(t, meta)...)
		}
		return traces
	}
	const v1 = TraceSignatureVersionV1
	root := Span{SpanID: []byte{1}, Name: "GET"}
	child := Span{SpanID: []byte{2}, ParentSpanID: root.SpanID, Name: "db"}
	t.Run("merged fragments", func(t *testing.T) {
		first, second := fingerprintFragment(1, root), fingerprintFragment(1, child)
		require.NotEqual(t, first.Similarity, second.Similarity)
		rows := compact(t, opts, write(t, v1, first), write(t, v1, second))
		require.Len(t, rows, 1)
		var f tracefingerprint.Fingerprinter
		want := newTraceSimilarity(f.Fingerprint(ParquetTraceToTempopbTrace(&backend.BlockMeta{}, rows[0])))
		require.Equal(t, uint32(3), want.ShingleCount)
		require.NotEqual(t, first.Similarity, want)
		require.NotEqual(t, second.Similarity, want)
		require.Equal(t, want, rows[0].Similarity)
	})

	t.Run("merge creates a parent cycle", func(t *testing.T) {
		cycle := root
		cycle.ParentSpanID = child.SpanID
		first, second := fingerprintFragment(1, cycle), fingerprintFragment(1, child)
		require.NotZero(t, first.Similarity.ShingleCount)
		require.NotZero(t, second.Similarity.ShingleCount)
		rows := compact(t, opts, write(t, v1, first), write(t, v1, second))
		require.Len(t, rows, 1)
		require.Zero(t, rows[0].Similarity)
	})

	t.Run("deduplicate overlapping fragments", func(t *testing.T) {
		first, second := fingerprintFragment(1, root), fingerprintFragment(1, root, child)
		rows := compact(t, opts, write(t, v1, first), write(t, v1, second))
		require.Len(t, rows, 1)
		require.Equal(t, second.Similarity, rows[0].Similarity)
	})

	t.Run("recompute identical duplicates but preserve a single row", func(t *testing.T) {
		duplicate := fingerprintFragment(1, root)
		single := fingerprintFragment(2, child)
		want := duplicate.Similarity
		// Mark both signatures so recomputation is observable.
		duplicate.Similarity.Signature[0] ^= 1
		single.Similarity.Signature[0] ^= 1
		cfg := opts
		cfg.ObjectsCombined = func(_, _ int) { t.Fatal("identical trace data must not be merged") }
		rows := compact(t, cfg, write(t, v1, duplicate, single), write(t, v1, duplicate))
		require.Len(t, rows, 2)
		require.Equal(t, want, rows[0].Similarity)
		require.Equal(t, single.Similarity, rows[1].Similarity)
	})

	t.Run("conflicting signatures do not change duplicate detection", func(t *testing.T) {
		good := fingerprintFragment(1, root)
		bad := *good
		bad.Similarity.Signature[0] ^= 1
		cfg := opts
		cfg.ObjectsCombined = func(_, _ int) { t.Fatal("identical trace data must not be merged") }
		rows := compact(t, cfg, write(t, v1, &bad), write(t, v1, good))
		require.Len(t, rows, 1)
		require.Equal(t, good.Similarity, rows[0].Similarity)
	})

	t.Run("missing, empty and unavailable across output blocks", func(t *testing.T) {
		cycle := root
		cycle.ParentSpanID = child.SpanID
		traces := []*Trace{
			fingerprintFragment(1, root), fingerprintFragment(2, child),
			fingerprintFragment(3), fingerprintFragment(4, cycle, child),
		}
		for _, tr := range traces {
			tr.Similarity = TraceSimilarity{Signature: [64]byte{42}}
		}
		cfg := opts
		cfg.OutputBlocks = 2
		rows := compact(t, cfg, write(t, v1, traces...))
		require.Len(t, rows, 4)
		var f tracefingerprint.Fingerprinter
		for i, status := range []tracefingerprint.Status{
			tracefingerprint.StatusComputed, tracefingerprint.StatusComputed,
			tracefingerprint.StatusEmpty, tracefingerprint.StatusUnavailable,
		} {
			want := f.Fingerprint(ParquetTraceToTempopbTrace(&backend.BlockMeta{}, rows[i]))
			require.Equal(t, status, want.Status)
			require.Equal(t, newTraceSimilarity(want), rows[i].Similarity)
		}
	})

	t.Run("trace limit and reported size exclude similarity", func(t *testing.T) {
		first, second := fingerprintFragment(1, root), fingerprintFragment(1, child)
		sch, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{})
		limit := estimateProtoSizeFromParquetRow(sch.Deconstruct(nil, first)) + estimateProtoSizeFromParquetRow(sch.Deconstruct(nil, second))
		for _, maxBytes := range []int{limit, limit - 1} {
			cfg := opts
			cfg.MaxBytesPerTrace = maxBytes
			var sizes, discards []int
			cfg.TraceWritten = func(_, bytes int) { sizes = append(sizes, bytes) }
			cfg.SpansDiscarded = func(_, _, _ string, n int) { discards = append(discards, n) }
			unsigned := compact(t, cfg, write(t, "", first), write(t, "", second))
			// A discarded fragment must invalidate even a nonzero count.
			stale := *first
			stale.Similarity = second.Similarity
			signed := compact(t, cfg, write(t, v1, &stale), write(t, v1, second))
			require.Len(t, signed, 1)
			require.Len(t, sizes, 2)
			require.Equal(t, sizes[0], sizes[1])
			if maxBytes == limit {
				require.Empty(t, discards)
				require.Equal(t, fingerprintFragment(1, root, child).Similarity, signed[0].Similarity)
			} else {
				require.Equal(t, []int{1, 1}, discards)
				require.Equal(t, first.Similarity, signed[0].Similarity)
			}
			signed[0].Similarity = TraceSimilarity{}
			require.Equal(t, unsigned, signed)
		}
	})

	t.Run("redaction drops only selected rows", func(t *testing.T) {
		keep := fingerprintFragment(2, child)
		cfg := opts
		cfg.DropObject = func(id common.ID) bool { return id[15] == 1 }
		cfg.BlockConfig.CreateWithNoCompactFlag = true
		rows := compact(t, cfg, write(t, v1, fingerprintFragment(1, root), keep))
		require.Len(t, rows, 1)
		require.Equal(t, keep.TraceID, rows[0].TraceID)
		require.Equal(t, keep.Similarity, rows[0].Similarity)
	})

	t.Run("unknown version rejected before reading", func(t *testing.T) {
		meta := &backend.BlockMeta{Options: map[string]string{TraceSignatureVersionOption: "future"}}
		out, err := NewCompactor(opts).Compact(ctx, log.NewNopLogger(), nil, nil, []*backend.BlockMeta{meta})
		require.ErrorContains(t, err, "unsupported trace fingerprint version")
		require.Nil(t, out)
	})
}

func TestCompactionFingerprintColumnOrder(t *testing.T) {
	// Repeated values can shift both fields within a row. Neither the order
	// of the two leaves nor their position at the end is part of v1.
	type similarity struct {
		ShingleCount uint32
		Other        []int32
		Signature    [tracefingerprint.Size]byte
	}
	type extendedTrace struct {
		ResourceSpans []ResourceSpans `parquet:"rs"`
		Similarity    similarity
		Extra         []int64
	}
	meta := &backend.BlockMeta{Options: map[string]string{TraceSignatureVersionOption: TraceSignatureVersionV1}}
	sch := parquet.SchemaOf(&extendedTrace{})
	fp, err := newCompactionFingerprinter(sch, meta)
	require.NoError(t, err)

	tr := fingerprintFragment(1, Span{SpanID: []byte{1}, Name: "GET"}, Span{SpanID: []byte{2}, Name: "db"})
	input := extendedTrace{ResourceSpans: tr.ResourceSpans, Similarity: similarity{Other: []int32{7, 8}}, Extra: []int64{9, 10}}
	row := sch.Deconstruct(nil, &input)
	require.NoError(t, fp.update(row, nil))
	var got extendedTrace
	require.NoError(t, sch.Reconstruct(&got, row))
	require.Equal(t, tr.Similarity.Signature, got.Similarity.Signature)
	require.Equal(t, tr.Similarity.ShingleCount, got.Similarity.ShingleCount)
	require.Equal(t, input.Similarity.Other, got.Similarity.Other)
	require.Equal(t, input.Extra, got.Extra)

	unsigned := parquet.SchemaOf(
		&extendedTrace{},
		parquet.StructTag(`parquet:"-"`, "Similarity", "Signature"),
		parquet.StructTag(`parquet:"-"`, "Similarity", "ShingleCount"),
	).Deconstruct(nil, &input)
	block := streamingBlock{rawFingerprints: fp}
	require.Equal(t, estimateProtoSizeFromParquetRow(unsigned), fp.estimateProtoSize(row))
	require.Equal(t, estimateMarshalledSizeFromParquetRow(unsigned)+similaritySize, block.estimateRawSize(row))

	// Differences in the count alone must not trigger a merge.
	input.Similarity.Signature = got.Similarity.Signature
	input.Similarity.ShingleCount = got.Similarity.ShingleCount + 1
	duplicate := sch.Deconstruct(nil, &input)
	input.Extra = []int64{9, 11}
	different := sch.Deconstruct(nil, &input)
	require.NoError(t, fp.clear([]parquet.Row{row, duplicate, different}))
	require.True(t, row.Equal(duplicate))
	require.False(t, row.Equal(different))
	require.NoError(t, sch.Reconstruct(&got, row))
	require.Zero(t, got.Similarity.Signature)
	require.Zero(t, got.Similarity.ShingleCount)
	require.Equal(t, input.Similarity.Other, got.Similarity.Other)
	require.Equal(t, []int64{9, 10}, got.Extra)
}

func TestCompactionFingerprintRow(t *testing.T) {
	meta := &backend.BlockMeta{Options: map[string]string{TraceSignatureVersionOption: TraceSignatureVersionV1}, DedicatedColumns: backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeResource, Name: LabelServiceName, Type: backend.DedicatedColumnTypeString},
	}}
	sch, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{Options: meta.Options, DedicatedColumns: meta.DedicatedColumns})
	unsigned, _, _ := SchemaWithDynamicChanges(TraceSchemaConfig{DedicatedColumns: meta.DedicatedColumns})
	_, err := newCompactionFingerprinter(unsigned, meta)
	require.ErrorContains(t, err, "incompatible")
	fp, err := newCompactionFingerprinter(sch, meta)
	require.NoError(t, err)
	tr := fingerprintFragment(1, Span{SpanID: []byte{1}, Name: "GET"})
	tr.ResourceSpans[0].Resource = Resource{DedicatedAttributes: DedicatedAttributes{String01: []string{"cart"}}}
	tr.Similarity = TraceSimilarity{}
	row := sch.Deconstruct(nil, tr)
	for column, name := range map[int]string{
		fp.emptySignature.Column(): "Similarity.Signature",
		fp.emptyCount.Column():     "Similarity.ShingleCount",
	} {
		var missing, repeated parquet.Row
		for _, v := range row {
			repeated = append(repeated, v)
			if v.Column() == column {
				repeated = append(repeated, v)
			} else {
				missing = append(missing, v)
			}
		}
		require.ErrorContains(t, fp.update(missing, nil), name+": missing column")
		require.ErrorContains(t, fp.update(repeated, nil), name+": repeated column")
	}
	block := streamingBlock{rawFingerprints: fp}
	require.Equal(t, estimateMarshalledSizeFromParquetRow(unsigned.Deconstruct(nil, tr))+tracefingerprint.Size+4, block.estimateRawSize(row))
	require.NoError(t, fp.update(row, nil))
	requireRowReleased(t, fp.collector)
	var got Trace
	require.NoError(t, sch.Reconstruct(&got, row))
	var f tracefingerprint.Fingerprinter
	require.Equal(t, newTraceSimilarity(f.Fingerprint(ParquetTraceToTempopbTrace(meta, &got))), got.Similarity)

	row = sch.Deconstruct(nil, tr)
	row[0] = parquet.NullValue().Level(0, 0, 1)
	require.ErrorContains(t, block.AddRaw(tr.TraceID, row, 0, 0), "fingerprinting compacted trace")
	requireRowReleased(t, fp.collector)
	require.Zero(t, block.CurrentBufferedObjects())
}
