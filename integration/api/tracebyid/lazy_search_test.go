package tracebyid

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	"github.com/grafana/e2e"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/integration/util"
	tempoUtil "github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
)

// TestLazySearch verifies that trace by id requests without start and end are searched lazily when
// query_frontend.trace_by_id.lazy_search is enabled, and return the same trace as requests with a
// time range, which always search all blocks. Aged blocks can't be created here, because block times
// follow the ingestion time. The stop rule and the growth of the waves are covered by unit tests.
func TestLazySearch(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: "config-lazy-search.yaml",
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		traceID := []byte{0x1A, 0x2B, 0x3C, 0x4D, 0x5E, 0x6F, 0x70, 0x81, 0x92, 0xA3, 0xB4, 0xC5, 0xD6, 0xE7, 0xF8, 0x09}
		require.NoError(t, h.WriteTempoProtoTraces(test.MakeTrace(5, traceID), ""))
		h.WaitTracesQueryable(t, 1)

		client := h.APIClientHTTP("")
		hexID := hex.EncodeToString(traceID)

		t.Run("trace without range is the same as with range", func(t *testing.T) {
			lazy, err := client.QueryTrace(hexID)
			require.NoError(t, err)
			require.NotEmpty(t, test.AllSpansInTrace(lazy))

			now := time.Now()
			full, err := client.QueryTraceWithRange(context.Background(), hexID, now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())
			require.NoError(t, err)
			require.Len(t, test.AllSpansInTrace(lazy), len(test.AllSpansInTrace(full)))
		})

		t.Run("v2 returns the trace", func(t *testing.T) {
			resp, err := client.QueryTraceV2(hexID)
			require.NoError(t, err)
			require.NotEmpty(t, test.AllSpansInTrace(resp.Trace))
		})

		t.Run("trace that doesn't exist is not found", func(t *testing.T) {
			_, err := client.QueryTrace(hex.EncodeToString([]byte{0xFF, 0xEE, 0xDD, 0xCC, 0xBB, 0xAA, 0x99, 0x88, 0x77, 0x66, 0x55, 0x44, 0x33, 0x22, 0x11, 0x00}))
			require.ErrorIs(t, err, tempoUtil.ErrTraceNotFound)
		})

		t.Run("the frontend searched lazily", func(t *testing.T) {
			// two lookups without range found a trace, one did not
			frontend := h.Services[util.ServiceQueryFrontend]
			require.NoError(t, frontend.WaitSumMetricsWithOptions(
				e2e.GreaterOrEqual(3),
				[]string{"tempo_query_frontend_trace_by_id_lazy_total"},
				e2e.WaitMissingMetrics,
			))
			require.NoError(t, frontend.WaitSumMetricsWithOptions(
				e2e.GreaterOrEqual(1),
				[]string{"tempo_query_frontend_trace_by_id_lazy_waves_count"},
				e2e.WaitMissingMetrics,
			))
		})
	})
}
