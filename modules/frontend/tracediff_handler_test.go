package frontend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/protobuf/proto"
	"github.com/grafana/dskit/user"
	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/frontend/querybudget"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	tempotest "github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestBuildTraceDiffTraceByIDRequest(t *testing.T) {
	start := int64(100)
	end := int64(200)

	req := buildTraceDiffTraceByIDRequest(context.Background(), "", api.TraceDiffTraceRequest{
		TraceID: "abc123",
		Start:   &start,
		End:     &end,
	}, nil)

	require.Equal(t, http.MethodGet, req.Method)
	require.Equal(t, "/api/v2/traces/abc123", req.URL.Path)
	require.Equal(t, "100", req.URL.Query().Get("start"))
	require.Equal(t, "200", req.URL.Query().Get("end"))
	require.Equal(t, api.HeaderAcceptProtobuf, req.Header.Get(api.HeaderAccept))
	// a diff can't use a trace that is missing its oldest spans
	require.True(t, fullTraceByIDSearchRequested(req.Context()))

	_, err := api.ParseTraceID(req)
	require.NoError(t, err)

	traceByIDReq, err := api.ParseTraceByIDRequest(req)
	require.NoError(t, err)
	require.Equal(t, api.QueryModeAll, traceByIDReq.QueryMode)
	require.Equal(t, time.Unix(start, 0), traceByIDReq.Start)
	require.Equal(t, time.Unix(end, 0), traceByIDReq.End)
}

func TestTraceDiffHandlerFetchTraceForDiff(t *testing.T) {
	traceID := "abc123"
	trace := tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})
	traceByIDResp := &tempopb.TraceByIDResponse{
		Trace: trace,
		Metrics: &tempopb.TraceByIDMetrics{
			InspectedBytes: 123,
		},
	}
	respBytes, err := proto.Marshal(traceByIDResp)
	require.NoError(t, err)

	var gotReq *http.Request
	tracePipeline := pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(req pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
		gotReq = req.HTTPRequest()
		return pipeline.NewHTTPToAsyncResponse(&http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				api.HeaderContentType: []string{api.HeaderAcceptProtobuf},
			},
			Body: io.NopCloser(bytes.NewReader(respBytes)),
		}), nil
	})

	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)

	actual, err := fetchTraceForDiff(context.Background(), "test-tenant", api.TraceDiffTraceRequest{TraceID: traceID}, nil, "/tempo", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), log.NewNopLogger(), nil)
	require.NoError(t, err)
	require.NotNil(t, actual)
	require.True(t, proto.Equal(trace, actual.Trace))
	require.Equal(t, uint64(123), actual.Metrics.GetInspectedBytes())
	require.NotNil(t, gotReq)
	require.Equal(t, "/tempo/api/v2/traces/abc123", gotReq.URL.Path)
	require.Equal(t, api.HeaderAcceptProtobuf, gotReq.Header.Get(api.HeaderAccept))
}

// a diff is admitted once by the query budget, and the jobs of both traces are reported, settled and logged like
// the jobs of trace by id queries, also if the diff fails after the jobs ran
func TestTraceDiffHandlerReportsJobs(t *testing.T) {
	const tenant = "test-tenant"

	traces := map[string]*tempopb.Trace{
		"abc123": tempotest.MakeTrace(1, []byte("abc123")),
		"def456": tempotest.MakeTrace(1, []byte("def456")),
	}
	// both traces fit into the limit, but not together
	maxBytes := max(traces["abc123"].Size(), traces["def456"].Size())

	for _, tc := range []struct {
		name         string
		maxBytes     int
		expectedCode int
		expectedLog  string
	}{
		{name: "diff", expectedCode: http.StatusOK, expectedLog: "err=null"},
		{name: "combined input too large", maxBytes: maxBytes, expectedCode: http.StatusTooManyRequests, expectedLog: `err="rpc error: code = ResourceExhausted desc = trace diff input too large`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := prometheus.NewRegistry()

			// the tenant is in debt, so the diff is rejected in dry run, once for both traces
			budget := querybudget.New(testBudgetLimits{tenant: {querybudget.ModeDryRun, 1, 1000}}, reg)
			budget.Admit([]string{tenant}, jobcost.OpTraceByID).Query.Charge(tenant, jobcost.Cost{Estimate: 5000})

			estimator := jobcost.NewEstimator(jobcost.DefaultConfig())
			reporter := newJobReporter(jobcost.OpTraceByID, estimator, newTestJobCostMetrics(estimator, reg))

			inspected := map[string]uint64{"abc123": 300, "def456": 500}
			tracePipeline := newQueryBudgetAdmitWare(budget, jobcost.OpTraceByID, false).Wrap(pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(req pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
				tracePath := req.HTTPRequest().URL.Path
				traceID := tracePath[strings.LastIndex(tracePath, "/")+1:]
				respBytes, err := proto.Marshal(&tempopb.TraceByIDResponse{
					Trace:   traces[traceID],
					Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: inspected[traceID]},
				})
				require.NoError(t, err)
				return pipeline.NewAsyncResponse(traceDiffJobResponse{
					resp: &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{api.HeaderContentType: []string{api.HeaderAcceptProtobuf}},
						Body:       io.NopCloser(bytes.NewReader(respBytes)),
					},
					cost:   jobcost.Cost{Kind: jobcost.KindBlock, Base: 1, Estimate: 1000},
					tenant: tenant,
				}), nil
			}))
			o, err := overrides.NewOverrides(overrides.Config{
				Defaults: overrides.Overrides{Global: overrides.GlobalOverrides{MaxBytesPerTrace: tc.maxBytes}},
			}, nil, prometheus.NewRegistry())
			require.NoError(t, err)
			var logs bytes.Buffer
			logger := log.NewLogfmtLogger(log.NewSyncWriter(&logs))
			handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, reporter, nil, logger, nil), log.NewNopLogger(), noOpQueryTracker{})

			req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
			req = req.WithContext(user.InjectOrgID(req.Context(), tenant))
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			require.Equal(t, tc.expectedCode, resp.Code)

			labels := map[string]string{"tenant": tenant, "op": "traces"}
			require.Equal(t, 1.0, counterValue(t, reg, "tempo_query_frontend_query_budget_rejected_queries_total", map[string]string{"tenant": tenant, "op": "traces", "mode": querybudget.ModeDryRun}))
			require.Equal(t, 2000.0, counterValue(t, reg, "tempo_query_frontend_job_cost_estimated_bytes_total", labels))
			require.Equal(t, 800.0, counterValue(t, reg, "tempo_query_frontend_job_cost_inspected_bytes_total", labels))
			require.Equal(t, 1200.0, counterValue(t, reg, "tempo_query_frontend_query_budget_refunded_total", labels))

			var responseLog string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, `msg="trace diff response"`) {
					require.Empty(t, responseLog, "a diff is logged once")
					responseLog = line
				}
			}
			for _, field := range []string{tc.expectedLog, "inspected_bytes=800", "estimated_bytes=2000", "query_budget=dry_run_rejected", "base_trace_id=abc123", "compare_trace_id=def456"} {
				require.Contains(t, responseLog, field)
			}
		})
	}
}

// traceDiffJobResponse is the response of a job with its cost and tenant.
type traceDiffJobResponse struct {
	resp   *http.Response
	cost   jobcost.Cost
	tenant string
}

func (r traceDiffJobResponse) HTTPResponse() *http.Response { return r.resp }
func (r traceDiffJobResponse) RequestData() any             { return nil }
func (r traceDiffJobResponse) IsMetadata() bool             { return false }
func (r traceDiffJobResponse) Cost() jobcost.Cost           { return r.cost }
func (r traceDiffJobResponse) Tenant() string               { return r.tenant }

// testTraceDiffReporter returns a reporter of trace by id jobs that doesn't write to the metrics of the frontend.
func testTraceDiffReporter() *jobReporter {
	return newJobReporter(jobcost.OpTraceByID, nil, newTestJobCostMetrics(nil, prometheus.NewRegistry()))
}

// a trace that can't be diffed is returned with the error, for the bytes its jobs inspected
func TestTraceDiffHandlerFetchTraceForDiffReturnsResponseWithError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		resp        *tempopb.TraceByIDResponse
		expectedErr error
	}{
		{
			name:        "not found",
			resp:        &tempopb.TraceByIDResponse{Trace: &tempopb.Trace{}, Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 123}},
			expectedErr: errTraceDiffTraceNotFound,
		},
		{
			name:        "partial",
			resp:        &tempopb.TraceByIDResponse{Trace: tempotest.MakeTrace(1, []byte("abc123")), Status: tempopb.PartialStatus_PARTIAL, Metrics: &tempopb.TraceByIDMetrics{InspectedBytes: 123}},
			expectedErr: errTraceDiffPartialTrace,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{"abc123": tc.resp})
			o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
			require.NoError(t, err)

			actual, err := fetchTraceForDiff(context.Background(), "test-tenant", api.TraceDiffTraceRequest{TraceID: "abc123"}, nil, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), log.NewNopLogger(), nil)
			require.ErrorIs(t, err, tc.expectedErr)
			require.Equal(t, uint64(123), actual.GetMetrics().GetInspectedBytes())
		})
	}
}

func traceDiffTestPipeline(t *testing.T, traces map[string]*tempopb.TraceByIDResponse) pipeline.AsyncRoundTripper[combiner.PipelineResponse] {
	t.Helper()
	return pipeline.AsyncRoundTripperFunc[combiner.PipelineResponse](func(req pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
		tracePath := req.HTTPRequest().URL.Path
		traceID := tracePath[strings.LastIndex(tracePath, "/")+1:]
		traceResp, ok := traces[traceID]
		if !ok {
			return pipeline.NewHTTPToAsyncResponse(&http.Response{
				StatusCode: http.StatusNotFound,
				Status:     http.StatusText(http.StatusNotFound),
				Body:       io.NopCloser(strings.NewReader("trace not found")),
			}), nil
		}

		respBytes, err := proto.Marshal(traceResp)
		require.NoError(t, err)
		return pipeline.NewHTTPToAsyncResponse(&http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				api.HeaderContentType: []string{api.HeaderAcceptProtobuf},
			},
			Body: io.NopCloser(bytes.NewReader(respBytes)),
		}), nil
	})
}

type traceDiffDataAccessController struct {
	mu       sync.Mutex
	redactor combiner.TraceRedactor
	err      error
	calls    int
}

func (c *traceDiffDataAccessController) HandleHTTPSearchReq(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPTagsReq(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPTagsV2Req(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPTagValuesReq(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPTagValuesV2Req(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPQueryRangeReq(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPQueryInstantReq(_ *http.Request) error { return nil }

func (c *traceDiffDataAccessController) HandleHTTPTraceByIDReq(_ *http.Request) (combiner.TraceRedactor, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	return c.redactor, c.err
}

func (c *traceDiffDataAccessController) HandleGRPCSearchReq(_ context.Context, _ *tempopb.SearchRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCTagsReq(_ context.Context, _ *tempopb.SearchTagsRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCTagsV2Req(_ context.Context, _ *tempopb.SearchTagsRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCTagValuesReq(_ context.Context, _ *tempopb.SearchTagValuesRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCTagValuesV2Req(_ context.Context, _ *tempopb.SearchTagValuesRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCQueryRangeReq(_ context.Context, _ *tempopb.QueryRangeRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) HandleGRPCQueryInstantReq(_ context.Context, _ *tempopb.QueryInstantRequest) error {
	return nil
}

func (c *traceDiffDataAccessController) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

type traceDiffHidingRedactor struct{}

func (traceDiffHidingRedactor) RedactTraceAttributes(_ *tempopb.Trace) error {
	return combiner.ErrTraceHidden
}

func TestTraceDiffHandlerReturnsDiff(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		assertBody func(t *testing.T, body []byte)
	}{
		{
			name: "default format returns patch",
			body: `{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`,
			assertBody: func(t *testing.T, body []byte) {
				t.Helper()
				var result tracediff.Result
				require.NoError(t, json.Unmarshal(body, &result))
				require.Equal(t, tracediff.VersionTracePatchV0, result.Version)
			},
		},
		{
			name: "composed format returns summary and patch",
			body: `{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"},"format":"trace-summary-v0-composed"}`,
			assertBody: func(t *testing.T, body []byte) {
				t.Helper()
				var result tracediff.ComposedResult
				require.NoError(t, json.Unmarshal(body, &result))
				require.Equal(t, tracediff.VersionTraceSummaryV0Composed, result.Version)
				require.NotNil(t, result.Summary)
				require.Equal(t, tracediff.VersionTraceSummaryV0Native, result.Summary.Version)
				require.Nil(t, result.PatchOmitted)
				var patch tracediff.Result
				require.NoError(t, json.Unmarshal(result.Patch, &patch))
				require.Equal(t, tracediff.VersionTracePatchV0, patch.Version)
			},
		},
		{
			name: "native summary format returns bare summary",
			body: `{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"},"format":"trace-summary-v0-native"}`,
			assertBody: func(t *testing.T, body []byte) {
				t.Helper()
				var result tracediff.SummaryResult
				require.NoError(t, json.Unmarshal(body, &result))
				require.Equal(t, tracediff.VersionTraceSummaryV0Native, result.Version)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
				"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
				"def456": {Trace: tempotest.MakeTrace(1, []byte{0xde, 0xf4, 0x56})},
			})
			o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
			require.NoError(t, err)
			handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), nil), log.NewNopLogger(), noOpQueryTracker{})

			req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(tt.body))
			req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			require.Equal(t, http.StatusOK, resp.Code)
			require.Equal(t, api.HeaderAcceptJSON, resp.Header().Get(api.HeaderContentType))
			tt.assertBody(t, resp.Body.Bytes())
		})
	}
}

func TestTraceDiffErrorResponseOutputTooLarge(t *testing.T) {
	resp := traceDiffErrorResponse(fmt.Errorf("build trace diff: %w", tracediff.ErrOutputTooLarge))
	defer resp.Body.Close()

	require.Equal(t, http.StatusUnprocessableEntity, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, "build trace diff: trace diff output exceeds path budget", string(body))
}

func TestTraceDiffHandlerRejectsOversizedCombinedInput(t *testing.T) {
	baseTrace := tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})
	compareTrace := tempotest.MakeTrace(1, []byte{0xde, 0xf4, 0x56})
	maxBytes := baseTrace.Size()
	if compareTrace.Size() > maxBytes {
		maxBytes = compareTrace.Size()
	}
	require.Less(t, maxBytes, baseTrace.Size()+compareTrace.Size())

	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: baseTrace},
		"def456": {Trace: compareTrace},
	})
	o, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Global: overrides.GlobalOverrides{
				MaxBytesPerTrace: maxBytes,
			},
		},
	}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), nil), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusTooManyRequests, resp.Code)
	require.Contains(t, resp.Body.String(), "trace diff input too large")
}

func TestTraceDiffHandlerAppliesTraceRedactor(t *testing.T) {
	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
		"def456": {Trace: tempotest.MakeTrace(1, []byte{0xde, 0xf4, 0x56})},
	})
	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	dataAccessController := &traceDiffDataAccessController{redactor: traceDiffHidingRedactor{}}
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), dataAccessController), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusNotFound, resp.Code)
	require.Equal(t, http.StatusText(http.StatusNotFound), resp.Body.String())
	require.Positive(t, dataAccessController.callCount())
}

func TestTraceDiffHandlerMapsWrappedTraceFetchStatus(t *testing.T) {
	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
	})
	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), nil), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusNotFound, resp.Code)
	require.Equal(t, http.StatusText(http.StatusNotFound), resp.Body.String())
}

func TestTraceDiffHandlerDataAccessErrorReturnsBadRequest(t *testing.T) {
	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
		"def456": {Trace: tempotest.MakeTrace(1, []byte{0xde, 0xf4, 0x56})},
	})
	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	dataAccessController := &traceDiffDataAccessController{err: errors.New("policy rejected")}
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), dataAccessController), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusBadRequest, resp.Code)
	require.Contains(t, resp.Body.String(), "policy rejected")
	require.Positive(t, dataAccessController.callCount())
}

// a diff whose trace can't be fetched is logged once with the error
func TestTraceDiffHandlerLogsFailedDiff(t *testing.T) {
	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
	})
	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	var logs bytes.Buffer
	logger := log.NewLogfmtLogger(log.NewSyncWriter(&logs))
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, logger, nil), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	require.Equal(t, http.StatusNotFound, resp.Code)

	var responseLogs []string
	for line := range strings.Lines(logs.String()) {
		if strings.Contains(line, `msg="trace diff response"`) {
			responseLogs = append(responseLogs, line)
		}
	}
	require.Len(t, responseLogs, 1)
	require.Contains(t, responseLogs[0], `err="fetch compare trace:`)
}

func TestTraceDiffHandlerRejectsPartialTraces(t *testing.T) {
	tracePipeline := traceDiffTestPipeline(t, map[string]*tempopb.TraceByIDResponse{
		"abc123": {Trace: tempotest.MakeTrace(1, []byte{0xab, 0xc1, 0x23})},
		"def456": {
			Trace:  tempotest.MakeTrace(1, []byte{0xde, 0xf4, 0x56}),
			Status: tempopb.PartialStatus_PARTIAL,
		},
	})
	o, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.NewRegistry())
	require.NoError(t, err)
	handler := newHandler(nil, newTraceDiffHandler(Config{}, "", tracePipeline, o, combiner.NewTypedTraceByIDV2, testTraceDiffReporter(), nil, log.NewNopLogger(), nil), log.NewNopLogger(), noOpQueryTracker{})

	req := httptest.NewRequest(http.MethodPost, "/api/v2/traces/diff", strings.NewReader(`{"base":{"traceId":"abc123"},"compare":{"traceId":"def456"}}`))
	req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
	resp := httptest.NewRecorder()

	handler.ServeHTTP(resp, req)

	require.Equal(t, http.StatusUnprocessableEntity, resp.Code)
	require.Contains(t, resp.Body.String(), errTraceDiffPartialTrace.Error())
}

func TestTraceDiffHandlerSkeleton(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		body       string
		statusCode int
	}{
		{
			name:       "invalid post returns bad request",
			method:     http.MethodPost,
			body:       `{"base":{"traceId":"abc123"}}`,
			statusCode: http.StatusBadRequest,
		},
		{
			name:       "get returns method not allowed",
			method:     http.MethodGet,
			statusCode: http.StatusMethodNotAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := newHandler(nil, newTraceDiffHandler(Config{}, "", nil, nil, nil, nil, nil, log.NewNopLogger(), nil), log.NewNopLogger(), noOpQueryTracker{})
			req := httptest.NewRequest(tt.method, "/api/v2/traces/diff", strings.NewReader(tt.body))
			req = req.WithContext(user.InjectOrgID(req.Context(), "test-tenant"))
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			require.Equal(t, tt.statusCode, resp.Code)
		})
	}
}

// a trace diff answers a query rejected by the query budget with Retry-After
func TestTraceDiffErrorResponseRetryAfter(t *testing.T) {
	st, err := status.New(codes.ResourceExhausted, "query budget used up").WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(2500 * time.Millisecond)})
	require.NoError(t, err)

	resp := traceDiffErrorResponse(st.Err())
	defer resp.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	require.Equal(t, "3", resp.Header.Get(api.HeaderRetryAfter))

	resp = traceDiffErrorResponse(status.Error(codes.ResourceExhausted, "too large"))
	defer resp.Body.Close()
	require.Empty(t, resp.Header.Get(api.HeaderRetryAfter))
}
