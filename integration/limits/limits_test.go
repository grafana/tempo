package e2e

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/modules/overrides"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/dskit/tenant"
	"github.com/grafana/e2e"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"

	"github.com/grafana/tempo/v3/integration/util"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	tempoUtil "github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
)

const (
	configIngestPartialSucess  = "config-ingest-partial-success.yaml"
	configQueryRate            = "config-query-rate.yaml"
	configIngest               = "config-ingest.yaml"
	configTenantMetadata       = "config-tenant-metadata.yaml"
	configTenantMetadataGlobal = "config-tenant-metadata-global.yaml"
	configQueryScannedBytes    = "config-query-scanned-bytes.yaml"
	configQueryBudget          = "config-query-budget.yaml"
)

func TestIngestionLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configIngest,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// should fail b/c the trace is too large. each batch should be ~70 bytes
		batch := util.MakeThriftBatchWithSpanCount(2)
		require.NoError(t, h.WriteJaegerBatch(batch, ""))

		// push a trace
		require.NoError(t, h.WriteJaegerBatch(util.MakeThriftBatchWithSpanCount(1), ""))

		// should fail b/c this will be too many traces
		batch = util.MakeThriftBatch()
		require.NoError(t, h.WriteJaegerBatch(batch, ""))

		// should fail b/c due to ingestion rate limit
		batch = util.MakeThriftBatchWithSpanCount(10)
		err := h.WriteJaegerBatch(batch, "")

		// The batch exceeds the burst capacity, so retrying cannot make it fit.
		require.Error(t, err)
		st := status.Convert(err)
		require.Equal(t, codes.InvalidArgument, st.Code())
		require.Empty(t, st.Details(), "oversized batches must not advertise retries")

		// test limit metrics
		liveStore := h.Services[util.ServiceLiveStoreZoneA]
		err = liveStore.WaitSumMetricsWithOptions(
			e2e.Equals(2),
			[]string{"tempo_discarded_spans_total"},
			e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "reason", "trace_too_large")),
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)
		err = liveStore.WaitSumMetricsWithOptions(
			e2e.Equals(1),
			[]string{"tempo_discarded_spans_total"},
			e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "reason", "live_traces_exceeded")),
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)
		err = h.Services[util.ServiceDistributor].WaitSumMetricsWithOptions(
			e2e.Equals(10),
			[]string{"tempo_discarded_spans_total"},
			e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "reason", "rate_limited")),
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)
	})
}

// TestIngestionLimitsTenantMetadata checks that an org ID with tenant metadata ("tenant:key=value")
// is rate limited by that key's own limits, with discards recorded against the tenant.
func TestIngestionLimitsTenantMetadata(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configTenantMetadata,
	}, func(h *util.TempoHarness) {
		const (
			tenant      = "single-tenant"
			metadataKey = "single-tenant:source=foo"
		)

		h.WaitTracesWritable(t)

		// the metadata key gets a budget that rejects any batch, the tenant itself a generous one
		require.NoError(t, h.UpdateOverrides(map[string]*overrides.Overrides{
			tenant: {
				Ingestion: overrides.IngestionOverrides{
					RateLimitBytes: 1_000_000,
					BurstSizeBytes: 1_000_000,
				},
			},
			metadataKey: {
				Ingestion: overrides.IngestionOverrides{
					RateLimitBytes: 1,
					BurstSizeBytes: 1,
				},
			},
		}))

		// pushes with the metadata key are rejected by that key's burst, which no batch fits
		err := h.WriteJaegerBatch(util.MakeThriftBatchWithSpanCount(10), metadataKey)
		require.Error(t, err)
		st := status.Convert(err)
		require.Equal(t, codes.InvalidArgument, st.Code())
		require.Contains(t, st.Message(), "for user "+tenant+" (limits key "+metadataKey+")")
		require.Empty(t, st.Details(), "oversized batches must not advertise retries")

		// pushes with the tenant alone draw from the tenant's own bucket
		require.NoError(t, h.WriteJaegerBatch(util.MakeThriftBatchWithSpanCount(10), tenant))

		// discards are recorded against the tenant, not the metadata key
		err = h.Services[util.ServiceDistributor].WaitSumMetricsWithOptions(
			e2e.Equals(10),
			[]string{"tempo_discarded_spans_total"},
			e2e.WithLabelMatchers(
				labels.MustNewMatcher(labels.MatchEqual, "reason", "rate_limited"),
				labels.MustNewMatcher(labels.MatchEqual, "tenant", tenant),
			),
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)

		// malformed metadata is rejected
		err = h.WriteJaegerBatch(util.MakeThriftBatchWithSpanCount(1), tenant+":garbage")
		st, ok := status.FromError(err)
		require.True(t, ok)
		require.Equal(t, codes.InvalidArgument, st.Code())

		// a reload with keys that never match a request still applies the other entries
		require.NoError(t, h.UpdateOverrides(map[string]*overrides.Overrides{
			metadataKey: {
				Ingestion: overrides.IngestionOverrides{
					RateLimitBytes: 1_000_000,
					BurstSizeBytes: 1_000_000,
				},
			},
			tenant + ":garbage":        {Ingestion: overrides.IngestionOverrides{RateLimitBytes: 1, BurstSizeBytes: 1}},
			tenant + ":source=b:env=a": {Ingestion: overrides.IngestionOverrides{RateLimitBytes: 1, BurstSizeBytes: 1}},
			tenant + ":source=has.dot": {Ingestion: overrides.IngestionOverrides{RateLimitBytes: 1, BurstSizeBytes: 1}},
			"*:source=foo":             {Ingestion: overrides.IngestionOverrides{RateLimitBytes: 1, BurstSizeBytes: 1}},
			"not a tenant/id":          {Ingestion: overrides.IngestionOverrides{RateLimitBytes: 1, BurstSizeBytes: 1}},
		}))

		distributor := h.Services[util.ServiceDistributor]
		require.NoError(t, distributor.WaitSumMetricsWithOptions(e2e.Equals(1), []string{"tempo_runtime_config_last_reload_successful"}, e2e.WaitMissingMetrics))

		// the distributor rechecks the limits of a key every 10 seconds
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			require.NoError(c, h.WriteJaegerBatch(util.MakeThriftBatchWithSpanCount(10), metadataKey))
		}, 30*time.Second, time.Second, "the reloaded limits were not applied")
	})
}

// TestTenantMetadataOTLPReceivers checks the status codes of the OTLP gRPC and HTTP receivers for
// org IDs with tenant metadata. An invalid org ID is a client error that must not be retried.
func TestTenantMetadataOTLPReceivers(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configTenantMetadata,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		testCases := []struct {
			name     string
			orgID    string
			grpcCode codes.Code
			httpCode int
		}{
			{name: "tenant", orgID: "tenant-a", grpcCode: codes.OK, httpCode: http.StatusOK},
			{name: "tenant with metadata", orgID: "tenant-a:source=foo", grpcCode: codes.OK, httpCode: http.StatusOK},
			{name: "tenant with two metadata pairs", orgID: "tenant-a:env=prod:source=foo", grpcCode: codes.OK, httpCode: http.StatusOK},
			{name: "invalid tenant", orgID: "bad tenant", grpcCode: codes.InvalidArgument, httpCode: http.StatusBadRequest},
			{name: "too long tenant", orgID: strings.Repeat("a", tenant.MaxTenantIDLength+1), grpcCode: codes.InvalidArgument, httpCode: http.StatusBadRequest},
			{name: "invalid tenant with metadata", orgID: "bad tenant:source=foo", grpcCode: codes.InvalidArgument, httpCode: http.StatusBadRequest},
			{name: "malformed metadata", orgID: "tenant-a:garbage", grpcCode: codes.InvalidArgument, httpCode: http.StatusBadRequest},
			{name: "unsorted metadata", orgID: "tenant-a:source=foo:env=prod", grpcCode: codes.InvalidArgument, httpCode: http.StatusBadRequest},
		}

		for _, tc := range testCases {
			t.Run(tc.name+" grpc", func(t *testing.T) {
				client := otlptracegrpc.NewClient(
					otlptracegrpc.WithEndpoint(h.Services[util.ServiceDistributor].Endpoint(4317)),
					otlptracegrpc.WithInsecure(),
					otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{Enabled: false}),
					otlptracegrpc.WithHeaders(map[string]string{"x-scope-orgid": tc.orgID}),
				)
				require.NoError(t, client.Start(context.Background()))
				defer func() { _ = client.Stop(context.Background()) }()

				err := client.UploadTraces(context.Background(), test.MakeProtoSpans(1))
				require.Equal(t, tc.grpcCode, status.Code(err), "error: %v", err)
				require.Empty(t, status.Convert(err).Details(), "the response must not advertise retries")
			})

			t.Run(tc.name+" http", func(t *testing.T) {
				payload, err := test.MakeTrace(1, nil).Marshal()
				require.NoError(t, err)

				req, err := http.NewRequest(http.MethodPost, "http://"+h.Services[util.ServiceDistributor].Endpoint(4318)+"/v1/traces", bytes.NewReader(payload))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/x-protobuf")
				req.Header.Set("X-Scope-OrgID", tc.orgID)

				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, err)

				require.Equal(t, tc.httpCode, resp.StatusCode, "body: %s", body)
				require.Empty(t, resp.Header.Get("Retry-After"), "the response must not advertise retries")
			})
		}
	})
}

// TestTenantMetadataGlobalRateStrategy checks that with the global rate strategy the limits of an
// org ID with tenant metadata are divided across the distributors, like the tenant's own limits.
func TestTenantMetadataGlobalRateStrategy(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configTenantMetadataGlobal,
	}, func(h *util.TempoHarness) {
		const (
			tenant      = "tenant-a"
			metadataKey = "tenant-a:source=foo"
		)

		h.WaitTracesWritable(t)

		secondDistributor := util.NewTempoService(
			"distributor-2", "distributor",
			e2e.NewHTTPReadinessProbe(3200, "/ready", 200, 299),
			[]int{4317},
		)
		require.NoError(t, h.TestScenario.StartAndWaitReady(secondDistributor))

		// a burst of 1 byte rejects every batch with an error that names the local and global rates
		require.NoError(t, h.UpdateOverrides(map[string]*overrides.Overrides{
			tenant: {
				Ingestion: overrides.IngestionOverrides{
					RateLimitBytes: 4000,
					BurstSizeBytes: 1,
				},
			},
			metadataKey: {
				Ingestion: overrides.IngestionOverrides{
					RateLimitBytes: 1000,
				},
			},
		}))

		for _, distributor := range []*e2e.HTTPService{h.Services[util.ServiceDistributor], secondDistributor} {
			exporter, err := util.NewJaegerToOTLPExporterWithAuth(distributor.Endpoint(4317), metadataKey, "", false)
			require.NoError(t, err)
			tenantExporter, err := util.NewJaegerToOTLPExporterWithAuth(distributor.Endpoint(4317), tenant, "", false)
			require.NoError(t, err)

			// the distributors need a moment to see each other in the ring
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				err := exporter.EmitBatch(context.Background(), util.MakeThriftBatchWithSpanCount(1))
				require.Error(c, err)
				require.Equal(c, codes.InvalidArgument, status.Code(err))
				require.Contains(c, err.Error(), "local: 500 bytes/s, global: 1000 bytes/s, burst: 1 bytes")
				require.Contains(c, err.Error(), "for user "+tenant+" (limits key "+metadataKey+")")

				err = tenantExporter.EmitBatch(context.Background(), util.MakeThriftBatchWithSpanCount(1))
				require.Error(c, err)
				require.Contains(c, err.Error(), "local: 2000 bytes/s, global: 4000 bytes/s, burst: 1 bytes")
				require.Contains(c, err.Error(), "for user "+tenant+". ")
			}, time.Minute, time.Second, "%s doesn't divide the limits across two distributors", distributor.Name())
		}
	})
}

func TestOTLPLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configIngest,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)
		protoSpans := test.MakeProtoSpans(100)

		// gRPC
		grpcClient := otlptracegrpc.NewClient(
			otlptracegrpc.WithEndpoint(h.Services[util.ServiceDistributor].Endpoint(4317)),
			otlptracegrpc.WithInsecure(),
			otlptracegrpc.WithRetry(otlptracegrpc.RetryConfig{Enabled: false}),
		)
		require.NoError(t, grpcClient.Start(context.Background()))

		grpcErr := grpcClient.UploadTraces(context.Background(), protoSpans)
		assert.Error(t, grpcErr)
		require.Equal(t, codes.InvalidArgument, status.Code(grpcErr))

		// HTTP
		httpClient := otlptracehttp.NewClient(
			otlptracehttp.WithEndpoint(h.Services[util.ServiceDistributor].Endpoint(4318)),
			otlptracehttp.WithInsecure(),
			otlptracehttp.WithRetry(otlptracehttp.RetryConfig{Enabled: false}),
		)
		require.NoError(t, httpClient.Start(context.Background()))

		httpErr := httpClient.UploadTraces(context.Background(), protoSpans)
		assert.Error(t, httpErr)
		require.Contains(t, httpErr.Error(), "400 Bad Request")
		require.NotContains(t, httpErr.Error(), "retry-able request failure")
	})
}

func TestOTLPLimitsVanillaClient(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configIngest,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		trace := test.MakeTrace(10, []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})

		testCases := []struct {
			name    string
			payload func() []byte
			headers map[string]string
		}{
			// TODO There is an issue when sending the payload in json format. The server returns a 200 instead of a 400.
			// {
			// 	"JSON format",
			// 	func() []byte {
			// 		b := &bytes.Buffer{}
			// 		err := (&jsonpb.Marshaler{}).Marshal(b, trace)
			// 		require.NoError(t, err)
			// 		return b.Bytes()
			// 	},
			// 	map[string]string{
			// 		"Content-Type": "application/json",
			// 	},
			// },
			{
				"Proto format",
				func() []byte {
					b, err := trace.Marshal()
					require.NoError(t, err)
					return b
				},
				map[string]string{
					"Content-Type": "application/x-protobuf",
				},
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				req, err := http.NewRequest(http.MethodPost, "http://"+h.Services[util.ServiceDistributor].Endpoint(4318)+"/v1/traces", bytes.NewReader(tc.payload()))
				require.NoError(t, err)
				for k, v := range tc.headers {
					req.Header.Set(k, v)
				}

				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				defer func() { _ = resp.Body.Close() }()
				bodyBytes, err := io.ReadAll(resp.Body)
				require.NoError(t, err)
				fmt.Println(string(bodyBytes))

				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
	})
}

func TestQueryLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		batch := util.MakeThriftBatchWithSpanCount(5)
		require.NoError(t, h.WriteJaegerBatch(batch, ""))

		// confirm the trace is queryable before adjusting overrides. otherwise the override
		// update might beat the ingestion into livestore and the test will be flaky
		h.WaitTracesQueryable(t, 1)

		// retroactively make the trace too large so it will fail on querying
		err := h.UpdateOverrides(map[string]*overrides.Overrides{
			"single-tenant": {
				Global: overrides.GlobalOverrides{
					MaxBytesPerTrace: 1,
				},
			},
		})
		require.NoError(t, err)

		// calc trace id
		traceID := [16]byte{}
		binary.BigEndian.PutUint64(traceID[:8], uint64(batch.Spans[0].TraceIdHigh))
		binary.BigEndian.PutUint64(traceID[8:], uint64(batch.Spans[0].TraceIdLow))

		// now try to query it back. this should fail b/c the trace is too large
		apiClient := h.APIClientHTTP("")

		_, err = apiClient.QueryTrace(tempoUtil.TraceIDToHexString(traceID[:]))
		require.ErrorContains(t, err, trace.ErrTraceTooLarge.Error())
		require.ErrorContains(t, err, "failed with response: 422") // confirm frontend returns 422

		// wait for live store to complete the block
		liveStore := h.Services[util.ServiceLiveStoreZoneA]
		err = liveStore.WaitSumMetricsWithOptions(
			e2e.Greater(0),
			[]string{"tempo_live_store_blocks_completed_total"},
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)

		_, err = apiClient.QueryTrace(tempoUtil.TraceIDToHexString(traceID[:]))
		require.ErrorContains(t, err, trace.ErrTraceTooLarge.Error())
		require.ErrorContains(t, err, "failed with response: 422") // confirm frontend returns 422
	})
}

func TestLimitsPartialSuccess(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configIngestPartialSucess,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)
		// make request
		traceIDs := make([][]byte, 6)
		for index := range traceIDs {
			traceID := make([]byte, 16)
			_, err := crand.Read(traceID)
			require.NoError(t, err)
			traceIDs[index] = traceID
		}

		// 3 traces with trace_too_large and 3 with no error
		spanCountsByTrace := []int{1, 4, 1, 5, 6, 1}
		trace := test.MakeReqWithMultipleTraceWithSpanCount(spanCountsByTrace, traceIDs)

		// send traces to tempo
		// partial success = no error
		require.NoError(t, h.WriteTempoProtoTraces(trace, ""))

		// wait for live store to ingest traces
		h.WaitTracesQueryable(t, 3) // only 3 traces are small enough to be ingested

		// query for the traces that didn't trigger an error
		apiClient := h.APIClientHTTP("")
		for i, count := range spanCountsByTrace {
			if count == 1 {
				result, err := apiClient.QueryTrace(tempoUtil.TraceIDToHexString(traceIDs[i]))
				require.NoError(t, err)
				assert.Equal(t, 1, len(result.ResourceSpans))
			}
		}

		// test metrics
		// 3 traces with trace_too_large each with 4+5+6 spans
		liveStore := h.Services[util.ServiceLiveStoreZoneA]
		err := liveStore.WaitSumMetricsWithOptions(
			e2e.Equals(15),
			[]string{"tempo_discarded_spans_total"},
			e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "reason", "trace_too_large")),
			e2e.WaitMissingMetrics,
		)
		require.NoError(t, err)
	})
}

func TestQueryRateLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configQueryRate,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)
		// todo: do we even need to push a trace?
		batch := util.MakeThriftBatchWithSpanCount(5)
		require.NoError(t, h.WriteJaegerBatch(batch, ""))

		// now try to query it back. this should fail b/c the frontend queue doesn't have room
		apiClient := h.APIClientHTTP("")

		// 429 HTTP Trace ID Lookup
		traceID := []byte{0x01, 0x02}
		_, err := apiClient.QueryTrace(tempoUtil.TraceIDToHexString(traceID))
		require.ErrorContains(t, err, "job queue full")
		require.ErrorContains(t, err, "failed with response: 429")

		start := time.Now().Add(-1 * time.Hour).Unix()
		end := time.Now().Add(1 * time.Hour).Unix()

		// 429 HTTP Search
		_, err = apiClient.SearchTraceQLWithRange("{}", start, end)
		require.ErrorContains(t, err, "job queue full")
		require.ErrorContains(t, err, "failed with response: 429")

		// 429 GRPC Search
		grpcClient, ctx, err := h.APIClientGRPC("")
		require.NoError(t, err)

		resp, err := grpcClient.Search(ctx, &tempopb.SearchRequest{
			Query: "{}",
			Start: uint32(start),
			End:   uint32(end),
		})
		require.NoError(t, err)

		// loop until we get io.EOF or an error
		for {
			_, err = resp.Recv()
			if err != nil {
				break
			}
		}
		require.ErrorContains(t, err, "job queue full")
		require.ErrorContains(t, err, "code = ResourceExhausted")
	})
}

func TestQueryBudgetLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configQueryBudget,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)
		// the first search must succeed, it can't be retried because it puts the tenant in debt
		require.NoError(t, h.WriteTraceInfo(tempoUtil.NewTraceInfo(time.Now(), ""), ""))
		h.WaitTracesQueryable(t, 1)

		start := time.Now().Add(-1 * time.Hour).Unix()
		end := time.Now().Add(1 * time.Hour).Unix()

		// the first search is admitted and puts the tenant in debt
		_, err := h.APIClientHTTP("").SearchTraceQLWithRange("{}", start, end)
		require.NoError(t, err)

		// 429 HTTP Search with Retry-After
		resp, err := http.Get(fmt.Sprintf("%s/api/search?q=%s&start=%d&end=%d", h.BaseURL(), url.QueryEscape("{}"), start, end))
		require.NoError(t, err)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
		require.Contains(t, string(body), "query budget used up")
		retryAfter, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		require.NoError(t, err)
		require.Greater(t, retryAfter, 0)
		require.LessOrEqual(t, retryAfter, 100)

		// 429 GRPC Search with RetryInfo
		grpcClient, ctx, err := h.APIClientGRPC("")
		require.NoError(t, err)
		stream, err := grpcClient.Search(ctx, &tempopb.SearchRequest{
			Query: "{}",
			Start: uint32(start),
			End:   uint32(end),
		})
		require.NoError(t, err)
		for {
			_, err = stream.Recv()
			if err != nil {
				break
			}
		}
		st, ok := status.FromError(err)
		require.True(t, ok, "unexpected error: %v", err)
		require.Equal(t, codes.ResourceExhausted, st.Code())
		require.Contains(t, st.Message(), "query budget used up")
		var retryDelays []time.Duration
		for _, d := range st.Details() {
			if ri, ok := d.(*errdetails.RetryInfo); ok {
				retryDelays = append(retryDelays, ri.GetRetryDelay().AsDuration())
			}
		}
		require.Len(t, retryDelays, 1)
		require.Greater(t, retryDelays[0], time.Duration(0))
		require.LessOrEqual(t, retryDelays[0], 100*time.Second)

		queryFrontend := h.Services[util.ServiceQueryFrontend]
		require.NoError(t, queryFrontend.WaitSumMetricsWithOptions(
			e2e.Equals(2),
			[]string{"tempo_query_frontend_query_budget_rejected_queries_total"},
			e2e.WithLabelMatchers(
				labels.MustNewMatcher(labels.MatchEqual, "op", "search"),
				labels.MustNewMatcher(labels.MatchEqual, "mode", "enabled"),
			),
			e2e.WaitMissingMetrics,
		))
		require.NoError(t, queryFrontend.WaitSumMetricsWithOptions(
			e2e.Greater(0),
			[]string{"tempo_query_frontend_query_budget_charged_total"},
			e2e.WithLabelMatchers(labels.MustNewMatcher(labels.MatchEqual, "op", "search")),
			e2e.WaitMissingMetrics,
		))
		require.NoError(t, queryFrontend.WaitSumMetricsWithOptions(
			e2e.Less(0),
			[]string{"tempo_query_frontend_query_budget_balance"},
			e2e.WaitMissingMetrics,
		))
	})
}

func TestQueryScannedBytesLimits(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configQueryScannedBytes,
		// The block-builder writes the backend blocks max_scanned_bytes counts.
		Components: util.ComponentsBackendQuerying,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		require.NoError(t, h.WriteTraceInfo(tempoUtil.NewTraceInfo(time.Now(), ""), ""))
		h.WaitTracesWrittenToBackend(t, 1)

		apiClient := h.APIClientHTTP("")
		end := time.Now().Unix()
		ago := func(d time.Duration) int64 { return end - int64(d/time.Second) }

		// A max_scanned_bytes of 1 makes every backend block overflow, so the 10m min_duration sets the allowed range.
		_, err := apiClient.MetricsQueryRange("{} | rate()", ago(time.Hour), end, "60s", 0)
		require.ErrorContains(t, err, "failed with response: 400")
		require.ErrorContains(t, err, "metrics query time range of 1h0m0s reads too much data, the allowed range for tenant single-tenant is 10m0s")

		_, err = apiClient.SearchTraceQLWithRange("{}", ago(time.Hour), end)
		require.ErrorContains(t, err, "failed with response: 400")
		require.ErrorContains(t, err, "search query time range of 1h0m0s reads too much data, the allowed range for tenant single-tenant is 10m0s")

		// A query at min_duration passes.
		_, err = apiClient.MetricsQueryRange("{} | rate()", ago(10*time.Minute), end, "60s", 0)
		require.NoError(t, err)
		_, err = apiClient.SearchTraceQLWithRange("{}", ago(10*time.Minute), end)
		require.NoError(t, err)

		// A query over max_duration keeps the max_duration error.
		_, err = apiClient.MetricsQueryRange("{} | rate()", ago(3*time.Hour), end, "60s", 0)
		require.ErrorContains(t, err, "metrics query time range exceeds the maximum allowed duration of 2h0m0s")
		_, err = apiClient.SearchTraceQLWithRange("{}", ago(3*time.Hour), end)
		require.ErrorContains(t, err, "range specified by start and end exceeds 2h0m0s")

		queryFrontend := h.Services[util.ServiceQueryFrontend]
		waitResult := func(op, result string) {
			require.NoError(t, queryFrontend.WaitSumMetricsWithOptions(
				e2e.GreaterOrEqual(1),
				[]string{"tempo_query_frontend_query_range_queries_total"},
				e2e.WithLabelMatchers(
					labels.MustNewMatcher(labels.MatchEqual, "op", op),
					labels.MustNewMatcher(labels.MatchEqual, "result", result),
				),
				e2e.WaitMissingMetrics,
			), "op=%s result=%s", op, result)
		}
		for _, op := range []string{"metrics", "search"} {
			for _, result := range []string{"rejected_scanned_bytes", "rejected_max_duration"} {
				waitResult(op, result)
			}
		}

		// With a 1s min_duration, the allowed range is the time since the newest block, between min and max.
		require.NoError(t, h.UpdateOverrides(map[string]*overrides.Overrides{
			"single-tenant": {
				Read: overrides.ReadOverrides{
					MinMetricsDuration: model.Duration(time.Second),
					MinSearchDuration:  model.Duration(time.Second),
				},
			},
		}))
		allowedRange := regexp.MustCompile(`the allowed range for tenant \S+ is (\S+)`)
		end = time.Now().Unix()
		_, metricsErr := apiClient.MetricsQueryRange("{} | rate()", ago(time.Hour), end, "60s", 0)
		_, searchErr := apiClient.SearchTraceQLWithRange("{}", ago(time.Hour), end)
		for _, err := range []error{metricsErr, searchErr} {
			require.ErrorContains(t, err, "reads too much data")
			m := allowedRange.FindStringSubmatch(err.Error())
			require.Len(t, m, 2, err.Error())
			allowed, parseErr := time.ParseDuration(m[1])
			require.NoError(t, parseErr)
			require.Greater(t, allowed, time.Second)
			require.Less(t, allowed, 10*time.Minute)
		}

		// A per-tenant max_scanned_bytes, reloaded at runtime, lets a query at max_duration through.
		require.NoError(t, h.UpdateOverrides(map[string]*overrides.Overrides{
			"single-tenant": {
				Read: overrides.ReadOverrides{
					MaxMetricsScannedBytes: 1024 * 1024 * 1024,
					MaxSearchScannedBytes:  1024 * 1024 * 1024,
				},
			},
		}))

		end = time.Now().Unix()
		_, err = apiClient.MetricsQueryRange("{} | rate()", ago(2*time.Hour), end, "60s", 0)
		require.NoError(t, err)
		_, err = apiClient.SearchTraceQLWithRange("{}", ago(2*time.Hour), end)
		require.NoError(t, err)

		waitResult("metrics", "allowed")
		waitResult("search", "allowed")
	})
}
