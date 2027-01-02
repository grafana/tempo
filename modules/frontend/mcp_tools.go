package frontend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"time"

	"github.com/go-kit/log/level"
	"github.com/gorilla/mux"
	"github.com/grafana/tempo/v3/modules/frontend/docs"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// add a mcp calls metric counter
var metricMCPToolCalls = promauto.NewCounterVec(prometheus.CounterOpts{
	Namespace: "tempo",
	Name:      "query_frontend_mcp_calls_total",
	Help:      "Total number of MCP calls",
}, []string{"tool"})

const (
	MetaTypeDocumentation   = "documentation"
	MetaTypeSearchResults   = "search-results"
	MetaTypeMetricsRange    = "metrics-range"
	MetaTypeMetricsInstant  = "metrics-instant"
	MetaTypeTrace           = "trace"
	MetaTypeTraceDiff       = "trace-diff"
	MetaTypeAttributeNames  = "attribute-names"
	MetaTypeAttributeValues = "attribute-values"
)

func (s *MCPServer) handleTraceQLDocs(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolDocsTraceQL).Inc()

	docType, err := request.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	level.Info(s.logger).Log("msg", "traceql docs requested", "doc_type", docType)

	// Get the appropriate documentation content based on the requested type
	content := docs.GetDocsContent(docType)

	return toolResult(content, MetaTypeDocumentation, "markdown", "1"), nil
}

func (s *MCPServer) handleConfigDocs(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolDocsConfig).Inc()

	docType, err := request.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	level.Info(s.logger).Log("msg", "config docs requested", "doc_type", docType)

	// Get the appropriate configuration documentation based on the requested type
	content := docs.GetConfigDocsContent(docType)

	return toolResult(content, MetaTypeDocumentation, "markdown", "1"), nil
}

// handleSearch handles the traceql-search tool
func (s *MCPServer) handleSearch(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolTraceQLSearch).Inc()

	query, err := request.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if result := s.validateTraceQLQuerySize(query); result != nil {
		return result, nil
	}

	var startEpoch, endEpoch int64

	start := request.GetString("start", "")
	end := request.GetString("end", "")

	level.Info(s.logger).Log("msg", "searching traces", "query", query, "start", start, "end", end)

	if start == "" {
		startEpoch = time.Now().Add(-1 * time.Hour).Unix()
	} else {
		startTS, err := time.Parse(time.RFC3339, start)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid start time: %v", err)), nil
		}
		startEpoch = startTS.Unix()
	}
	if end == "" {
		endEpoch = time.Now().Unix()
	} else {
		endTS, err := time.Parse(time.RFC3339, end)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid end time: %v", err)), nil
		}
		endEpoch = endTS.Unix()
	}

	parsed, err := traceql.ParseNoOptimizations(query)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("query parse error. Consult TraceQL docs tools: %v", err)), nil
	}

	if len(parsed.BatchSpanProcessor) > 0 || len(parsed.SeriesProcessor) > 0 {
		return mcp.NewToolResultError("TraceQL metrics query received on traceql-search tool. Use the traceql-metrics-instant or traceql-metrics-range tool instead"), nil
	}

	searchReq := &tempopb.SearchRequest{
		Query: query,
		Start: uint32(startEpoch),
		End:   uint32(endEpoch),
	}

	req, err := api.BuildSearchRequest(nil, searchReq)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to build search request: %v", err)), nil
	}
	req.URL.Path = s.buildPath(api.PathSearch)

	body, err := handleHTTP(ctx, s.frontend.SearchHandler, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeSearchResults, "json", "1"), nil
}

// handleInstantQuery handles the traceql-metrics-instant tool
func (s *MCPServer) handleInstantQuery(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolTraceQLMetricsInstant).Inc()

	query, err := request.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if result := s.validateTraceQLQuerySize(query); result != nil {
		return result, nil
	}

	var startEpochNanos, endEpochNanos int64

	start := request.GetString("start", "")
	end := request.GetString("end", "")

	level.Info(s.logger).Log("msg", "executing instant metrics query", "query", query, "start", start, "end", end)

	if start == "" {
		startEpochNanos = time.Now().Add(-1 * time.Hour).UnixNano()
	} else {
		startTS, err := time.Parse(time.RFC3339, start)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid start time: %v", err)), nil
		}
		startEpochNanos = startTS.UnixNano()
	}
	if end == "" {
		endEpochNanos = time.Now().UnixNano()
	} else {
		endTS, err := time.Parse(time.RFC3339, end)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid end time: %v", err)), nil
		}
		endEpochNanos = endTS.UnixNano()
	}

	parsed, err := traceql.ParseNoOptimizations(query)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("query parse error. Consult TraceQL docs tools: %v", err)), nil
	}

	if len(parsed.BatchSpanProcessor) == 0 {
		return mcp.NewToolResultError("TraceQL search query received on instant query tool. Use the traceql-search tool instead"), nil
	}

	queryInstantReq := &tempopb.QueryInstantRequest{
		Query: query,
		Start: uint64(startEpochNanos),
		End:   uint64(endEpochNanos),
	}

	req := api.BuildQueryInstantRequest(nil, queryInstantReq)
	req.URL.Path = s.buildPath(api.PathMetricsQueryInstant)

	body, err := handleHTTP(ctx, s.frontend.MetricsQueryInstantHandler, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeMetricsInstant, "json", "1"), nil
}

func (s *MCPServer) handleRangeQuery(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolTraceQLMetricsRange).Inc()

	query, err := request.RequireString("query")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	if result := s.validateTraceQLQuerySize(query); result != nil {
		return result, nil
	}

	var startEpochNanos, endEpochNanos int64

	start := request.GetString("start", "")
	end := request.GetString("end", "")

	level.Info(s.logger).Log("msg", "executing range metrics query", "query", query, "start", start, "end", end)

	if start == "" {
		startEpochNanos = time.Now().Add(-1 * time.Hour).UnixNano()
	} else {
		startTS, err := time.Parse(time.RFC3339, start)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid start time: %v", err)), nil
		}
		startEpochNanos = startTS.UnixNano()
	}
	if end == "" {
		endEpochNanos = time.Now().UnixNano()
	} else {
		endTS, err := time.Parse(time.RFC3339, end)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("invalid end time: %v", err)), nil
		}
		endEpochNanos = endTS.UnixNano()
	}

	parsed, err := traceql.ParseNoOptimizations(query)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("query parse error. Consult TraceQL docs tools: %v", err)), nil
	}

	if len(parsed.BatchSpanProcessor) == 0 {
		return mcp.NewToolResultError("TraceQL search query received on range query tool. Use the traceql-search tool instead"), nil
	}

	queryRangeReq := &tempopb.QueryRangeRequest{
		Query: query,
		Start: uint64(startEpochNanos),
		End:   uint64(endEpochNanos),
	}

	req := api.BuildQueryRangeRequest(nil, queryRangeReq, "")
	req.URL.Path = s.buildPath(api.PathMetricsQueryRange)

	body, err := handleHTTP(ctx, s.frontend.MetricsQueryRangeHandler, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeMetricsRange, "json", "1"), nil
}

// handleGetTrace handles the get-trace tool
func (s *MCPServer) handleGetTrace(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolGetTrace).Inc()

	traceID, err := request.RequireString("trace_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	start, end, err := parseTimeRange(request, "start", "end")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	level.Info(s.logger).Log("msg", "getting trace", "trace_id", traceID)

	u := &url.URL{Path: s.buildPath("/api/v2/traces/" + url.PathEscape(traceID))}
	if start != nil {
		u.RawQuery = url.Values{
			"start": {strconv.FormatInt(*start, 10)},
			"end":   {strconv.FormatInt(*end, 10)},
		}.Encode()
	}
	httpReq := &http.Request{
		Method: "GET",
		URL:    u,
	}
	httpReq, ctx = injectMuxVars(ctx, httpReq, map[string]string{"traceID": traceID})

	body, err := handleHTTP(ctx, s.frontend.TraceByIDHandlerV2, httpReq)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeTrace, "json", "2"), nil
}

func (s *MCPServer) handleTraceDiff(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolTraceDiff).Inc()

	baseTraceID, err := request.RequireString("base_trace_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	compareTraceID, err := request.RequireString("compare_trace_id")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	format, err := traceDiffFormat(request)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	baseStart, baseEnd, err := parseTimeRange(request, "base_start", "base_end")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	compareStart, compareEnd, err := parseTimeRange(request, "compare_start", "compare_end")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	level.Info(s.logger).Log(
		"msg", "comparing traces",
		"base_trace_id", baseTraceID,
		"compare_trace_id", compareTraceID,
		"format", format,
	)

	diffReq := api.TraceDiffRequest{
		Base: api.TraceDiffTraceRequest{
			TraceID: baseTraceID,
			Start:   baseStart,
			End:     baseEnd,
		},
		Compare: api.TraceDiffTraceRequest{
			TraceID: compareTraceID,
			Start:   compareStart,
			End:     compareEnd,
		},
		Format: format,
	}
	reqBody, err := json.Marshal(diffReq)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to build trace diff request: %v", err)), nil
	}

	httpReq := &http.Request{
		Method: http.MethodPost,
		URL:    &url.URL{Path: s.buildPath(api.PathTraceDiffV2)},
		Header: http.Header{api.HeaderContentType: {api.HeaderAcceptJSON}},
		Body:   io.NopCloser(bytes.NewReader(reqBody)),
	}
	body, err := handleHTTP(ctx, s.frontend.TraceDiffHandler, httpReq)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeTraceDiff, "json", "2"), nil
}

func traceDiffFormat(request mcp.CallToolRequest) (string, error) {
	if _, ok := request.GetArguments()["format"]; !ok {
		return tracediff.VersionTraceSummaryV0Composed, nil
	}

	format, err := request.RequireString("format")
	if err != nil {
		return "", err
	}
	if format == "" {
		return "", fmt.Errorf("argument %q must not be empty", "format")
	}
	return format, nil
}

func parseTimeRange(request mcp.CallToolRequest, startName, endName string) (*int64, *int64, error) {
	args := request.GetArguments()
	_, hasStart := args[startName]
	_, hasEnd := args[endName]
	if hasStart != hasEnd {
		return nil, nil, fmt.Errorf("arguments %q and %q must be provided together", startName, endName)
	}
	if !hasStart {
		return nil, nil, nil
	}

	startValue, err := request.RequireString(startName)
	if err != nil {
		return nil, nil, err
	}
	endValue, err := request.RequireString(endName)
	if err != nil {
		return nil, nil, err
	}
	start, err := parseRFC3339Epoch(startValue, startName)
	if err != nil {
		return nil, nil, err
	}
	end, err := parseRFC3339Epoch(endValue, endName)
	if err != nil {
		return nil, nil, err
	}
	return start, end, nil
}

func parseRFC3339Epoch(value, name string) (*int64, error) {
	timestamp, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, fmt.Errorf("invalid %s: %w", name, err)
	}
	epoch := timestamp.Unix()
	return &epoch, nil
}

func attributeTimeRange(request mcp.CallToolRequest) (uint32, uint32, error) {
	start, end, err := parseTimeRange(request, "start", "end")
	if err != nil {
		return 0, 0, err
	}
	if start == nil {
		endTime := time.Now()
		startTime := endTime.Add(-time.Hour)
		startEpoch, endEpoch := startTime.Unix(), endTime.Unix()
		start, end = &startEpoch, &endEpoch
	}
	maxUint32 := int64(^uint32(0))
	if *start < 0 || *end < 0 || *start > maxUint32 || *end > maxUint32 {
		return 0, 0, fmt.Errorf("start and end must be Unix timestamps between 0 and %d", maxUint32)
	}
	if *start >= *end {
		return 0, 0, fmt.Errorf("start must be before end")
	}
	return uint32(*start), uint32(*end), nil
}

// handleGetAttributeNames handles the get-attribute-names tool
func (s *MCPServer) handleGetAttributeNames(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolGetAttributeNames).Inc()
	start, end, err := attributeTimeRange(request)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	level.Info(s.logger).Log("msg", "getting attribute names")

	searchTagsReq := &tempopb.SearchTagsRequest{
		Scope: request.GetString("scope", ""),
		Start: start,
		End:   end,
	}

	req, err := api.BuildSearchTagsRequest(nil, searchTagsReq)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to build search request: %v", err)), nil
	}
	req.URL.Path = s.buildPath(api.PathSearchTagsV2)

	body, err := handleHTTP(ctx, s.frontend.SearchTagsV2Handler, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeAttributeNames, "json", "2"), nil
}

// handleGetAttributeValues handles the get-attribute-values tool
func (s *MCPServer) handleGetAttributeValues(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	metricMCPToolCalls.WithLabelValues(toolGetAttributeValues).Inc()
	start, end, err := attributeTimeRange(request)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	name, err := request.RequireString("name")
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	query := request.GetString("filter-query", "")
	if result := s.validateTraceQLQuerySize(query); result != nil {
		return result, nil
	}
	if !traceql.IsEmptyQuery(query) {
		conditionGroups, _ := traceql.ExtractConditionGroups(query, traceql.DefaultMaxConditionGroupsPerTagQuery)
		if len(conditionGroups) == 0 {
			return mcp.NewToolResultError("filter-query invalid. It must have a single spanset filter with &&/|| conditions like { <cond> && <cond> } or { <cond> || <cond> }"), nil
		}
	}

	level.Info(s.logger).Log("msg", "getting attribute values", "name", name, "filter query", query)

	searchTagValuesReq := &tempopb.SearchTagValuesRequest{
		TagName: name,
		Query:   query,
		Start:   start,
		End:     end,
	}

	req, err := api.BuildSearchTagValuesRequest(nil, searchTagValuesReq)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("failed to build search request: %v", err)), nil
	}
	req.URL.Path = s.buildPath("/api/v2/search/tag/" + url.PathEscape(name) + "/values")

	req, ctx = injectMuxVars(ctx, req, map[string]string{api.MuxVarTagName: name})

	body, err := handleHTTP(ctx, s.frontend.SearchTagsValuesV2Handler, req)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	return toolResult(body, MetaTypeAttributeValues, "json", "2"), nil
}

func (s *MCPServer) validateTraceQLQuerySize(query string) *mcp.CallToolResult {
	if err := pipeline.ValidateTraceQLQuerySize(query, s.maxQueryExpressionSizeBytes); err != nil {
		return mcp.NewToolResultError(err.Error())
	}
	return nil
}

func handleHTTP(ctx context.Context, handler http.Handler, req *http.Request) (string, error) {
	rw := newResponseBuffer()
	req = req.WithContext(ctx)

	if req.Body == nil {
		req.Body = io.NopCloser(bytes.NewReader([]byte{})) // prevents panic
	}

	if req.Header == nil {
		req.Header = make(http.Header)
	}

	// tell the query frontend we want content formatted for an LLM
	req.Header.Set(api.HeaderAccept, api.HeaderAcceptLLM)

	if req.RequestURI == "" {
		req.RequestURI = req.URL.RequestURI()
	}

	handler.ServeHTTP(rw, req)

	body := rw.body.String()

	if rw.status != http.StatusOK {
		return "", fmt.Errorf("tool failed with http status code %d and reason %s", rw.status, body)
	}

	return body, nil
}

// injectMuxVars uses the mux.SetVars method to add vars into the context that can be used by downstream handlers.
// a few Tempo endpoints rely on the mux routing package extracting vars from the request path. this method allows
// us to do the same for MCP tools.
func injectMuxVars(ctx context.Context, req *http.Request, vars map[string]string) (*http.Request, context.Context) {
	req = req.WithContext(ctx)
	req = mux.SetURLVars(req, vars)

	return req, req.Context()
}

// buildPath is a helper method to build a path with the path prefix
func (s *MCPServer) buildPath(p string) string {
	return path.Join(s.pathPrefix, p)
}

func toolResult(body string, contentType string, encoding string, version string) *mcp.CallToolResult {
	res := mcp.NewToolResultText(body)
	res.Meta = &mcp.Meta{AdditionalFields: map[string]any{
		"type":     contentType,
		"encoding": encoding,
		"version":  version,
	}}

	return res
}

// responseBuffer
type responseBuffer struct {
	status      int
	header      http.Header
	body        *bytes.Buffer
	wroteHeader bool
}

func newResponseBuffer() *responseBuffer {
	return &responseBuffer{
		status: http.StatusOK,
		header: http.Header{},
		body:   bytes.NewBuffer(nil),
	}
}

func (rb *responseBuffer) Header() http.Header {
	return rb.header
}

func (rb *responseBuffer) WriteHeader(code int) {
	if rb.wroteHeader {
		return // Prevent multiple calls
	}
	rb.status = code
	rb.wroteHeader = true
}

func (rb *responseBuffer) Write(data []byte) (int, error) {
	if !rb.wroteHeader {
		rb.WriteHeader(http.StatusOK)
	}
	return rb.body.Write(data)
}
