package frontend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level" //nolint:all //deprecated
	"github.com/gorilla/mux"
	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/cache"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util/tracing"
	"golang.org/x/sync/errgroup"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	traceByIDStartParam = "start"
	traceByIDEndParam   = "end"
)

var (
	errTraceDiffTraceNotFound = errors.New("trace not found")
	errTraceDiffPartialTrace  = errors.New("partial traces cannot be diffed")
)

// newTraceDiffHandler creates an HTTP handler for trace diff requests.
// EXPERIMENTAL: this endpoint is not yet a stable API contract.
func newTraceDiffHandler(_ Config, apiPrefix string, tracePipeline pipeline.AsyncRoundTripper[combiner.PipelineResponse], o overrides.Interface, combinerFn func(int, api.MarshallingFormat, combiner.TraceRedactor, combiner.TraceByIDV2Options, ...combiner.Option) combiner.GRPCCombiner[*tempopb.TraceByIDResponse], reporter *jobReporter, _ cache.Provider, logger log.Logger, dataAccessController DataAccessController) http.RoundTripper {
	fetchTrace := func(ctx context.Context, tenant string, traceReq api.TraceDiffTraceRequest, headers http.Header) (*tempopb.TraceByIDResponse, error) {
		return fetchTraceForDiff(ctx, tenant, traceReq, headers, apiPrefix, tracePipeline, o, combinerFn, reporter, logger, dataAccessController)
	}

	return RoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost {
			return &http.Response{
				StatusCode: http.StatusMethodNotAllowed,
				Status:     http.StatusText(http.StatusMethodNotAllowed),
				Body:       io.NopCloser(strings.NewReader(http.StatusText(http.StatusMethodNotAllowed))),
			}, nil
		}

		tenant, errResp := extractTenant(req, logger)
		if errResp != nil {
			return errResp, nil
		}

		diffReq, err := api.ParseTraceDiffRequest(req)
		if err != nil {
			return httpInvalidRequest(err), nil
		}

		level.Info(logger).Log(
			"msg", "trace diff request",
			"tenant", tenant,
			"path", req.URL.Path,
			"format", diffReq.Format,
			"base_trace_id", diffReq.Base.TraceID,
			"base_start", traceDiffTimeParam(diffReq.Base.Start),
			"base_end", traceDiffTimeParam(diffReq.Base.End),
			"base_range", traceRange(diffReq.Base.StartTime, diffReq.Base.EndTime),
			"base_range_nanos", traceRange(diffReq.Base.StartTime, diffReq.Base.EndTime).Nanoseconds(),
			"compare_trace_id", diffReq.Compare.TraceID,
			"compare_start", traceDiffTimeParam(diffReq.Compare.Start),
			"compare_end", traceDiffTimeParam(diffReq.Compare.End),
			"compare_range", traceRange(diffReq.Compare.StartTime, diffReq.Compare.EndTime),
			"compare_range_nanos", traceRange(diffReq.Compare.StartTime, diffReq.Compare.EndTime).Nanoseconds(),
		)

		var (
			baseResp, compareResp *tempopb.TraceByIDResponse
			diffErr               error
		)
		start := time.Now()
		// every diff is logged, also if it failed. the inspected bytes are those of the traces that were fetched
		defer func() {
			inspectedBytes := baseResp.GetMetrics().GetInspectedBytes() + compareResp.GetMetrics().GetInspectedBytes()
			traceID, _ := tracing.ExtractTraceID(req.Context())
			recordResult(
				level.Info(logger), req.Context(), nil,
				"msg", "trace diff response",
				"tenant", tenant,
				"traceID", traceID,
				"path", req.URL.Path,
				"format", diffReq.Format,
				"base_trace_id", diffReq.Base.TraceID,
				"compare_trace_id", diffReq.Compare.TraceID,
				"duration_seconds", time.Since(start).Seconds(),
				"inspected_bytes", inspectedBytes,
				"err", diffErr,
			)
		}()

		baseResp, compareResp, diffErr = fetchTracesForDiff(req.Context(), tenant, diffReq, req.Header, fetchTrace)
		if diffErr != nil {
			return traceDiffErrorResponse(diffErr), nil
		}
		// Trace diff intentionally uses the single-trace limit as a combined input budget.
		// Diffing holds both traces plus normalized/indexed structures in memory, so allowing
		// two max-sized traces would preserve the worst case this guard is meant to avoid.
		if diffErr = validateTraceDiffInputSize(baseResp.Trace, compareResp.Trace, o.MaxBytesPerTrace(tenant)); diffErr != nil {
			return traceDiffErrorResponse(diffErr), nil
		}

		var result any
		if result, diffErr = buildTraceDiffResponse(baseResp.Trace, compareResp.Trace, diffReq.Format); diffErr != nil {
			return traceDiffErrorResponse(diffErr), nil
		}

		body, err := json.Marshal(result)
		if err != nil {
			diffErr = fmt.Errorf("marshal trace diff response: %w", err)
			return nil, diffErr
		}
		return traceDiffJSONResponse(body), nil
	})
}

// buildTraceDiffResponse dispatches the already-validated request format to
// the tracediff builder for that format.
func buildTraceDiffResponse(base, compare *tempopb.Trace, format string) (any, error) {
	switch format {
	case tracediff.VersionTraceSummaryV0Composed:
		return tracediff.Compose(base, compare, tracediff.DefaultPatchBudgetBytes, nil)
	case tracediff.VersionTracePatchV0:
		return tracediff.Diff(base, compare, tracediff.FormatTracePatchV0)
	case tracediff.VersionTraceSummaryV0Native:
		return tracediff.Summarize(base, compare)
	default:
		return nil, fmt.Errorf("%q: %w", format, tracediff.ErrUnsupportedFormat)
	}
}

func traceDiffTimeParam(v *int64) any {
	if v == nil {
		return ""
	}
	return *v
}

func validateTraceDiffInputSize(base, compare *tempopb.Trace, maxBytes int) error {
	if maxBytes <= 0 {
		return nil
	}

	maxBytes64 := int64(maxBytes)
	inputBytes := traceDiffInputSize(base) + traceDiffInputSize(compare)
	if inputBytes <= maxBytes64 {
		return nil
	}

	return status.Errorf(codes.ResourceExhausted, "trace diff input too large: combined trace size %d bytes exceeds limit %d bytes", inputBytes, maxBytes64)
}

func traceDiffInputSize(trace *tempopb.Trace) int64 {
	if trace == nil {
		return 0
	}
	return int64(trace.Size())
}

// It builds an http request to pass to the TraceByIdHandler
func buildTraceDiffTraceByIDRequest(ctx context.Context, apiPrefix string, traceReq api.TraceDiffTraceRequest, headers http.Header) *http.Request {
	u := &url.URL{
		Path: path.Join(apiPrefix, "/api/v2/traces", traceReq.TraceID),
	}
	q := u.Query()
	if traceReq.Start != nil {
		q.Set(traceByIDStartParam, strconv.FormatInt(*traceReq.Start, 10))
	}
	if traceReq.End != nil {
		q.Set(traceByIDEndParam, strconv.FormatInt(*traceReq.End, 10))
	}
	u.RawQuery = q.Encode()

	reqHeaders := headers.Clone()
	if reqHeaders == nil {
		reqHeaders = http.Header{}
	}

	req := (&http.Request{
		Method: http.MethodGet,
		URL:    u,
		Header: reqHeaders,
		Body:   http.NoBody,
	}).WithContext(withFullTraceByIDSearch(ctx)) // a diff can't use a trace that is missing its oldest spans
	req.Header.Set(api.HeaderAccept, api.HeaderAcceptProtobuf)

	return mux.SetURLVars(req, map[string]string{"traceID": traceReq.TraceID})
}

func fetchTraceForDiff(ctx context.Context, tenant string, traceReq api.TraceDiffTraceRequest, headers http.Header, apiPrefix string, tracePipeline pipeline.AsyncRoundTripper[combiner.PipelineResponse], o overrides.Interface, combinerFn func(int, api.MarshallingFormat, combiner.TraceRedactor, combiner.TraceByIDV2Options, ...combiner.Option) combiner.GRPCCombiner[*tempopb.TraceByIDResponse], reporter *jobReporter, logger log.Logger, dataAccessController DataAccessController) (*tempopb.TraceByIDResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	traceByIDReq := buildTraceDiffTraceByIDRequest(ctx, apiPrefix, traceReq, headers)
	traceRedactor, err := traceRedactorForDiff(traceByIDReq, logger, dataAccessController)
	if err != nil {
		return nil, fmt.Errorf("authorize trace %s: %w", traceReq.TraceID, err)
	}

	resps, err := tracePipeline.RoundTrip(pipeline.NewHTTPRequest(traceByIDReq))
	if err != nil {
		return nil, fmt.Errorf("fetch trace %s: %w", traceReq.TraceID, err)
	}

	// diff works on full traces, so no spanset filter. the jobs are reported like the jobs of a trace by id query.
	comb := combinerFn(o.MaxBytesPerTrace(tenant), api.MarshallingFormatProtobuf, traceRedactor, combiner.TraceByIDV2Options{}, reporter.option(ctx, tenant))
	for {
		resp, done, err := resps.Next(ctx)
		if err != nil {
			return nil, fmt.Errorf("read trace %s response: %w", traceReq.TraceID, err)
		}
		if resp != nil {
			if err := comb.AddResponse(resp); err != nil {
				return nil, fmt.Errorf("combine trace %s response: %w", traceReq.TraceID, err)
			}
		}
		if comb.ShouldQuit() || done {
			break
		}
	}

	traceResp, err := comb.GRPCFinal(ctx)
	if err != nil {
		return nil, fmt.Errorf("finalize trace %s response: %w", traceReq.TraceID, err)
	}
	// the response is also returned with these errors, for the bytes its jobs inspected
	if traceResp == nil || !traceHasSpans(traceResp.Trace) {
		return traceResp, fmt.Errorf("trace %s: %w", traceReq.TraceID, errTraceDiffTraceNotFound)
	}
	if traceResp.GetStatus() == tempopb.PartialStatus_PARTIAL {
		return traceResp, fmt.Errorf("trace %s: %w", traceReq.TraceID, errTraceDiffPartialTrace)
	}
	return traceResp, nil
}

func fetchTracesForDiff(ctx context.Context, tenant string, diffReq *api.TraceDiffRequest, headers http.Header, fetchTrace func(context.Context, string, api.TraceDiffTraceRequest, http.Header) (*tempopb.TraceByIDResponse, error)) (*tempopb.TraceByIDResponse, *tempopb.TraceByIDResponse, error) {
	g, ctx := errgroup.WithContext(ctx)
	var (
		baseResp       *tempopb.TraceByIDResponse
		compareResp    *tempopb.TraceByIDResponse
		baseHeaders    = headers.Clone()
		compareHeaders = headers.Clone()
	)

	g.Go(func() error {
		var err error
		baseResp, err = fetchTrace(ctx, tenant, diffReq.Base, baseHeaders)
		if err != nil {
			return fmt.Errorf("fetch base trace: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		var err error
		compareResp, err = fetchTrace(ctx, tenant, diffReq.Compare, compareHeaders)
		if err != nil {
			return fmt.Errorf("fetch compare trace: %w", err)
		}
		return nil
	})

	// the responses fetched so far are also returned with an error, for the bytes their jobs inspected
	err := g.Wait()
	return baseResp, compareResp, err
}

func traceRedactorForDiff(req *http.Request, logger log.Logger, dataAccessController DataAccessController) (combiner.TraceRedactor, error) {
	if dataAccessController == nil {
		return nil, nil
	}

	traceRedactor, err := dataAccessController.HandleHTTPTraceByIDReq(req)
	if err != nil {
		level.Error(logger).Log("msg", "trace diff: failed to get trace redactor", "err", err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return traceRedactor, nil
}

func traceHasSpans(trace *tempopb.Trace) bool {
	if trace == nil {
		return false
	}
	for _, rs := range trace.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			if len(ss.Spans) > 0 {
				return true
			}
		}
	}
	return false
}

func traceDiffJSONResponse(body []byte) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     http.StatusText(http.StatusOK),
		Header: http.Header{
			api.HeaderContentType: []string{api.HeaderAcceptJSON},
		},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
}

func traceDiffErrorResponse(err error) *http.Response {
	statusCode := http.StatusInternalServerError
	switch {
	case errors.Is(err, errTraceDiffTraceNotFound):
		statusCode = http.StatusNotFound
	case errors.Is(err, tracediff.ErrOutputTooLarge):
		statusCode = http.StatusUnprocessableEntity
	case errors.Is(err, errTraceDiffPartialTrace):
		statusCode = http.StatusUnprocessableEntity
	case status.Code(err) == codes.NotFound:
		statusCode = http.StatusNotFound
	case status.Code(err) == codes.InvalidArgument:
		statusCode = http.StatusBadRequest
	case status.Code(err) == codes.ResourceExhausted:
		statusCode = http.StatusTooManyRequests
	}

	body := err.Error()
	if statusCode == http.StatusNotFound {
		body = http.StatusText(statusCode)
	}

	header := http.Header{}
	if delay, ok := retryDelay(err); ok && statusCode == http.StatusTooManyRequests {
		header.Set(api.HeaderRetryAfter, retryAfterSeconds(delay))
	}

	return &http.Response{
		StatusCode: statusCode,
		Status:     http.StatusText(statusCode),
		Header:     header,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// retryDelay returns the delay of the RetryInfo of the gRPC status of err, if it has one.
func retryDelay(err error) (time.Duration, bool) {
	st, ok := status.FromError(err)
	if !ok {
		return 0, false
	}
	for _, detail := range st.Details() {
		if ri, ok := detail.(*errdetails.RetryInfo); ok {
			return ri.GetRetryDelay().AsDuration(), true
		}
	}
	return 0, false
}
