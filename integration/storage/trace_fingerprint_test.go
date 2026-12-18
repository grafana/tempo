package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/grafana/e2e"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/integration/util"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	tempoUtil "github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

func TestTraceFingerprintBlockBuilderAndCompaction(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: "./config-trace-fingerprint.yaml",
		Components:    util.ComponentsBackendQuerying | util.ComponentsBackendWork,
		PreStartHook: func(s *e2e.Scenario, _ map[string]any) error {
			// The host test reads the local backend directly. Create its path
			// before the container does, so both users can access it.
			return os.MkdirAll(filepath.Join(s.SharedDir(), "var/tempo/backend"), 0o777)
		},
	}, func(h *util.TempoHarness) {
		ctx := t.Context()
		h.WaitTracesWritable(t)

		rawR, _, _, err := local.New(&local.Config{
			Path: filepath.Join(h.TestScenario.SharedDir(), "var/tempo/backend"),
		})
		require.NoError(t, err)
		reader := backend.NewReader(rawR)

		// Phase 1 (trace_fingerprint_version: none): block-builder flushes one unsigned L0 block.
		unsignedTrace := tempoUtil.NewTraceInfo(time.Now(), "")
		require.NoError(t, h.WriteTraceInfo(unsignedTrace, ""))
		h.WaitTracesWrittenToBackend(t, 1)

		var unsignedMeta *backend.BlockMeta
		require.Eventually(t, func() bool {
			metas := liveBlockMetas(ctx, reader)
			if len(metas) == 0 {
				return false
			}
			unsignedMeta = metas[0]
			return true
		}, 30*time.Second, 250*time.Millisecond, "expected block-builder to flush an unsigned L0 block")
		require.Equal(t, vparquet5.VersionString, unsignedMeta.Version)
		require.NotContains(t, unsignedMeta.Options, vparquet5.TraceSignatureVersionOption)

		// Phase 2 (cut over block-builder to trace_fingerprint_version: v1).
		require.NoError(t, h.RestartServiceWithConfigOverlay(t, h.Services[util.ServiceBlockBuilder], "./config-trace-fingerprint-v1.yaml"))

		// Push first v1 trace and verify the flushed L0 block has valid v1 fingerprints.
		first := tempoUtil.NewTraceInfo(time.Now(), "")
		require.NoError(t, h.WriteTraceInfo(first, ""))
		h.WaitTracesWrittenToBackend(t, 2)

		var l0V1Meta *backend.BlockMeta
		require.Eventually(t, func() bool {
			for _, meta := range liveBlockMetas(ctx, reader) {
				if meta.BlockID != unsignedMeta.BlockID {
					l0V1Meta = meta
					return true
				}
			}
			return false
		}, 30*time.Second, 250*time.Millisecond, "expected block-builder to flush a v1 L0 block")
		assertV1BlockFingerprints(t, reader, l0V1Meta, 1)

		// Push a second v1 trace in a later flush cycle so compaction has two v1 L0
		// blocks alongside the earlier unsigned L0 block.
		second := tempoUtil.NewTraceInfo(time.Now(), "")
		require.NoError(t, h.WriteTraceInfo(second, ""))
		h.WaitTracesWrittenToBackend(t, 3)

		var compactedMeta *backend.BlockMeta
		require.Eventually(t, func() bool {
			for _, meta := range liveBlockMetas(ctx, reader) {
				if meta.CompactionLevel > 0 && meta.TotalObjects == 2 {
					compactedMeta = meta
					return true
				}
			}
			return false
		}, 60*time.Second, 500*time.Millisecond, "expected backend-worker to compact the two v1 blocks")
		assertV1BlockFingerprints(t, reader, compactedMeta, 2)

		// The unsigned L0 block must remain live and uncompacted (never merged with v1 blocks).
		var foundUnsigned *backend.BlockMeta
		for _, meta := range liveBlockMetas(ctx, reader) {
			if meta.BlockID == unsignedMeta.BlockID {
				foundUnsigned = meta
				break
			}
		}
		require.NotNil(t, foundUnsigned, "unsigned L0 block should remain live and uncompacted")
		require.Zero(t, foundUnsigned.CompactionLevel)
		require.NotContains(t, foundUnsigned.Options, vparquet5.TraceSignatureVersionOption)

		// Verify ordinary backend reads return all 3 traces (unsigned + compacted v1).
		h.ForceBackendQuerying(t)
		apiClient := h.APIClientHTTP("")
		now := time.Now()
		for _, info := range []*tempoUtil.TraceInfo{unsignedTrace, first, second} {
			util.QueryAndAssertTrace(t, apiClient, info)
			util.SearchTraceQLAndAssertTraceWithRange(t, apiClient, info, now.Add(-time.Hour).Unix(), now.Unix())
		}
	})
}

func liveBlockMetas(ctx context.Context, r backend.Reader) []*backend.BlockMeta {
	tenants, err := r.Tenants(ctx)
	if err != nil {
		return nil
	}
	var metas []*backend.BlockMeta
	for _, tenant := range tenants {
		blockIDs, _, _, err := r.Blocks(ctx, tenant)
		if err != nil {
			continue
		}
		for _, id := range blockIDs {
			meta, err := r.BlockMeta(ctx, id, tenant)
			if err != nil {
				continue
			}
			metas = append(metas, meta)
		}
	}
	return metas
}

func assertV1BlockFingerprints(t *testing.T, r backend.Reader, meta *backend.BlockMeta, minRows int) {
	t.Helper()
	require.Equal(t, vparquet5.VersionString, meta.Version)
	require.Equal(t, vparquet5.TraceSignatureVersionV1, meta.Options[vparquet5.TraceSignatureVersionOption])

	data, err := r.Read(t.Context(), vparquet5.DataFileName, uuid.UUID(meta.BlockID), meta.TenantID, nil)
	require.NoError(t, err)

	_, _, readerOpts := vparquet5.SchemaWithDynamicChanges(vparquet5.TraceSchemaConfig{
		DedicatedColumns: meta.DedicatedColumns,
		Options:          meta.Options,
	})
	gr := parquet.NewGenericReader[*vparquet5.Trace](bytes.NewReader(data), readerOpts...)
	defer gr.Close()

	rows := make([]*vparquet5.Trace, meta.TotalObjects)
	n, err := gr.Read(rows)
	if err != nil && !errors.Is(err, io.EOF) {
		require.NoError(t, err)
	}
	rows = rows[:n]
	require.GreaterOrEqual(t, len(rows), minRows)

	var f tracefingerprint.Fingerprinter
	for _, row := range rows {
		want := f.Fingerprint(vparquet5.ParquetTraceToTempopbTrace(meta, row))
		require.Equal(t, tracefingerprint.StatusComputed, want.Status)
		require.Equal(t, want.ShingleCount, row.Similarity.ShingleCount)
		require.Equal(t, want.Fingerprint, row.Similarity.Signature)
	}
}
