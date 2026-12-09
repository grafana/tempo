package search

import (
	"strings"
	"testing"
	"time"

	"github.com/grafana/e2e"
	"github.com/grafana/tempo/v3/integration/util"
	tempoUtil "github.com/grafana/tempo/v3/pkg/util"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/require"
)

func TestSingleTenantSearch(t *testing.T) {
	testSearch(t, "test")
}

func TestWildCardTenantSearch(t *testing.T) {
	testSearch(t, "*")
}

func TestTwoTenantsSearch(t *testing.T) {
	testSearch(t, "test|test2")
}

func TestThreeTenantsSearch(t *testing.T) {
	testSearch(t, "test|test2|test3")
}

func testSearch(t *testing.T, tenant string) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: "config-multi-tenant.yaml",
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		var info *tempoUtil.TraceInfo

		tenants := strings.Split(tenant, "|")
		tenantSize := len(tenants)

		// write traces for all tenants
		for _, tenant := range tenants {
			info = tempoUtil.NewTraceInfo(time.Now(), tenant)
			require.NoError(t, h.WriteTraceInfo(info, tenant))
		}

		// assert that we have one trace for each tenant and correct number of spans received
		h.WaitTracesQueryable(t, tenantSize)

		// check trace by id
		apiClient := h.APIClientHTTP(tenant)
		util.SearchTraceQLAndAssertTrace(t, apiClient, info)

		// call search tags endpoints, ensure no errors and results are not empty
		tagsV2Resp, err := apiClient.SearchTagsV2()
		require.NoError(t, err)
		require.Equal(t, 4, len(tagsV2Resp.GetScopes())) // resource, span, event, link, instrumentation intrinsics
		for _, s := range tagsV2Resp.Scopes {
			require.NotEmpty(t, s.Tags)
		}

		tagsValuesV2Resp, err := apiClient.SearchTagValuesV2("span.vulture-0", "{}")
		require.NoError(t, err)
		require.NotEmpty(t, tagsValuesV2Resp.TagValues)

		grpcClient, ctx, err := h.APIClientGRPC(tenant)
		require.NoError(t, err)

		now := time.Now()
		util.SearchStreamAndAssertTrace(t, ctx, grpcClient, info, now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix())
	})
}

// TestTenantMetadataSearch checks that tenant metadata in the org ID ("tenant:key=value") doesn't
// change where data lands or how it's read: spans written with metadata are stored, processed and
// queried under the tenant ID alone.
func TestTenantMetadataSearch(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: "config-multi-tenant.yaml",
		Components:    util.ComponentsRecentDataQuerying | util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// one trace per tenant, both written with metadata
		infoA := tempoUtil.NewTraceInfo(time.Now(), "test")
		require.NoError(t, h.WriteTraceInfo(infoA, "test:source=team-a"))
		infoB := tempoUtil.NewTraceInfo(time.Now().Add(time.Second), "test2")
		require.NoError(t, h.WriteTraceInfo(infoB, "test2:env=prod:source=team-b"))

		h.WaitTracesQueryable(t, 2)

		// the live-stores and the metrics-generator consume the data from Kafka under the tenant ID alone
		for _, tc := range []struct {
			service string
			metric  string
		}{
			{util.ServiceLiveStoreZoneA, "tempo_live_store_traces_created_total"},
			{util.ServiceLiveStoreZoneB, "tempo_live_store_traces_created_total"},
			{util.ServiceMetricsGenerator, "tempo_metrics_generator_spans_received_total"},
		} {
			svc := h.Services[tc.service]
			for _, tenant := range []string{"test", "test2"} {
				require.NoError(t, svc.WaitSumMetricsWithOptions(
					e2e.Greater(0),
					[]string{tc.metric},
					e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "tenant", tenant)),
					e2e.WaitMissingMetrics,
				), "%s has no %s for tenant %s", tc.service, tc.metric, tenant)
			}

			sums, err := svc.SumMetrics(
				[]string{tc.metric},
				e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchRegexp, "tenant", ".*:.*")),
				e2e.SkipMissingMetrics,
			)
			require.NoError(t, err)
			require.Equal(t, []float64{0}, sums, "%s reports %s for a tenant with metadata", tc.service, tc.metric)
		}

		now := time.Now()
		start, end := now.Add(-time.Hour).Unix(), now.Add(time.Hour).Unix()

		// single-tenant reads ignore the metadata, whether it's absent, the written one, another one or malformed
		for _, orgID := range []string{"test", "test:source=team-a", "test:source=other", "test:garbage"} {
			t.Run("single tenant "+orgID, func(t *testing.T) {
				apiClient := h.APIClientHTTP(orgID)
				util.QueryAndAssertTrace(t, apiClient, infoA)
				util.SearchTraceQLAndAssertTrace(t, apiClient, infoA)

				tagsResp, err := apiClient.SearchTagsV2()
				require.NoError(t, err)
				require.NotEmpty(t, tagsResp.GetScopes())

				grpcClient, ctx, err := h.APIClientGRPC(orgID)
				require.NoError(t, err)
				util.SearchStreamAndAssertTrace(t, ctx, grpcClient, infoA, start, end)
			})
		}

		// cross-tenant reads strip the metadata from every tenant
		for _, orgID := range []string{
			"test:source=team-a|test2:env=prod:source=team-b",
			"test|test2:source=other",
			"test:garbage|test2",
		} {
			t.Run("multi tenant "+orgID, func(t *testing.T) {
				apiClient := h.APIClientHTTP(orgID)
				util.SearchTraceQLAndAssertTrace(t, apiClient, infoA)
				util.SearchTraceQLAndAssertTrace(t, apiClient, infoB)

				tagsResp, err := apiClient.SearchTagsV2()
				require.NoError(t, err)
				require.NotEmpty(t, tagsResp.GetScopes())

				grpcClient, ctx, err := h.APIClientGRPC(orgID)
				require.NoError(t, err)
				util.SearchStreamAndAssertTrace(t, ctx, grpcClient, infoA, start, end)
				util.SearchStreamAndAssertTrace(t, ctx, grpcClient, infoB, start, end)
			})
		}
	})
}
