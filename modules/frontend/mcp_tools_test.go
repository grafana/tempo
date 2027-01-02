package frontend

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gorilla/mux"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/model/tracediff"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

type expectedResult struct {
	err    string
	path   string
	params map[string]string
	meta   map[string]any
}

func TestInjectMuxVars(t *testing.T) {
	ctx := context.Background()
	req := &http.Request{
		Method: "GET",
		URL:    &url.URL{Path: "/test"},
	}

	vars := map[string]string{
		"traceID": "test-trace-id",
		"tagName": "test-tag",
	}

	newReq, newCtx := injectMuxVars(ctx, req, vars)

	// Verify vars are set in the request
	actualVars := mux.Vars(newReq)
	require.Equal(t, "test-trace-id", actualVars["traceID"])
	require.Equal(t, "test-tag", actualVars["tagName"])

	require.Equal(t, newReq.Context(), newCtx)
}

func TestHandleSearch(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name: "query only",
			request: callToolRequest(map[string]any{
				"query": "{ span.foo = \"bar\" }",
			}),
			expected: expectedResult{
				path: "/api/search",
				params: map[string]string{
					"q": "{ span.foo = \"bar\" }",
				},
				meta: map[string]any{
					"type":     "search-results",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name:    "no query!",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				err: "required argument \"query\" not found",
			},
		},
		{
			name: "query + start + end",
			request: callToolRequest(map[string]any{
				"query": "{ span.foo = \"bar\" }",
				"start": "2022-01-01T00:00:00Z",
				"end":   "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/search",
				params: map[string]string{
					"q":     "{ span.foo = \"bar\" }",
					"start": "1640995200",
					"end":   "1641081600",
				},
				meta: map[string]any{
					"type":     "search-results",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name: "bad query",
			request: callToolRequest(map[string]any{
				"query": "{ foo bar baz }",
			}),
			expected: expectedResult{
				err: "query parse error. Consult TraceQL docs tools: parse error at line 1, col 3: unknown identifier: foo",
			},
		},
		{
			name: "metrics query",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
			}),
			expected: expectedResult{
				err: "TraceQL metrics query received on traceql-search tool. Use the traceql-metrics-instant or traceql-metrics-range tool instead",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleSearch, tt.expected)
		})
	}
}

func TestMCPRejectsOversizedQueryBeforeParsing(t *testing.T) {
	server, callAndTestResults := testFrontend()
	server.maxQueryExpressionSizeBytes = 10
	tests := []struct {
		name    string
		request mcp.CallToolRequest
		handler func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
	}{
		{
			name: "search",
			request: callToolRequest(map[string]any{
				"query": oversizedTraceQLQuery(),
			}),
			handler: server.handleSearch,
		},
		{
			name: "instant metrics",
			request: callToolRequest(map[string]any{
				"query": oversizedTraceQLQuery(),
			}),
			handler: server.handleInstantQuery,
		},
		{
			name: "range metrics",
			request: callToolRequest(map[string]any{
				"query": oversizedTraceQLQuery(),
			}),
			handler: server.handleRangeQuery,
		},
		{
			name: "attribute values filter query",
			request: callToolRequest(map[string]any{
				"name":         "span.name",
				"filter-query": oversizedTraceQLQuery(),
			}),
			handler: server.handleGetAttributeValues,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, tt.handler, expectedResult{
				err: "TraceQL expression exceeds the configured maximum size of 10 bytes, reduce the query expression size or contact your system administrator",
			})
		})
	}
}

func TestHandleInstantQuery(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name: "query only",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
			}),
			expected: expectedResult{
				path: "/api/metrics/query",
				params: map[string]string{
					"q": "{} | rate()",
				},
				meta: map[string]any{
					"type":     "metrics-instant",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name:    "no query",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				err: "required argument \"query\" not found",
			},
		},
		{
			name: "query + start + end",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
				"start": "2022-01-01T00:00:00Z",
				"end":   "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/metrics/query",
				params: map[string]string{
					"q":     "{} | rate()",
					"start": "1640995200000000000",
					"end":   "1641081600000000000",
				},
				meta: map[string]any{
					"type":     "metrics-instant",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name: "bad query",
			request: callToolRequest(map[string]any{
				"query": "{ foo bar baz }",
			}),
			expected: expectedResult{
				err: "query parse error. Consult TraceQL docs tools: parse error at line 1, col 3: unknown identifier: foo",
			},
		},
		{
			name: "no metrics query",
			request: callToolRequest(map[string]any{
				"query": "{}",
			}),
			expected: expectedResult{
				err: "TraceQL search query received on instant query tool. Use the traceql-search tool instead",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleInstantQuery, tt.expected)
		})
	}
}

func TestHandleRangeQuery(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name: "query only",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
			}),
			expected: expectedResult{
				path: "/api/metrics/query_range",
				params: map[string]string{
					"q": "{} | rate()",
				},
				meta: map[string]any{
					"type":     "metrics-range",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name:    "no query",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				err: "required argument \"query\" not found",
			},
		},
		{
			name: "query + start + end",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
				"start": "2022-01-01T00:00:00Z",
				"end":   "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/metrics/query_range",
				params: map[string]string{
					"q":     "{} | rate()",
					"start": "1640995200000000000", // query range uses nanos
					"end":   "1641081600000000000",
				},
				meta: map[string]any{
					"type":     "metrics-range",
					"encoding": "json",
					"version":  "1",
				},
			},
		},
		{
			name: "bad query",
			request: callToolRequest(map[string]any{
				"query": "{ foo bar baz }",
			}),
			expected: expectedResult{
				err: "query parse error. Consult TraceQL docs tools: parse error at line 1, col 3: unknown identifier: foo",
			},
		},
		{
			name: "no metrics query",
			request: callToolRequest(map[string]any{
				"query": "{}",
			}),
			expected: expectedResult{
				err: "TraceQL search query received on range query tool. Use the traceql-search tool instead",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleRangeQuery, tt.expected)
		})
	}
}

func TestHandleGetTrace(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name: "valid trace ID",
			request: callToolRequest(map[string]any{
				"trace_id": "12345678abcdef90",
			}),
			expected: expectedResult{
				path:   "/api/v2/traces/12345678abcdef90",
				params: map[string]string{},
				meta: map[string]any{
					"type":     "trace",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "valid trace ID with time range",
			request: callToolRequest(map[string]any{
				"trace_id": "12345678abcdef90",
				"start":    "2022-01-01T00:00:00Z",
				"end":      "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/v2/traces/12345678abcdef90",
				params: map[string]string{
					"start": "1640995200",
					"end":   "1641081600",
				},
				meta: map[string]any{
					"type":     "trace",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "start without end",
			request: callToolRequest(map[string]any{
				"trace_id": "12345678abcdef90",
				"start":    "2022-01-01T00:00:00Z",
			}),
			expected: expectedResult{
				err: `arguments "start" and "end" must be provided together`,
			},
		},
		{
			name:    "no trace ID",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				err: "required argument \"trace_id\" not found",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleGetTrace, tt.expected)
		})
	}
}

func TestHandleTraceDiff(t *testing.T) {
	tests := []struct {
		name         string
		args         map[string]any
		expectedBody string
		expectedErr  string
	}{
		{
			name: "required arguments use composed format",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
			},
			expectedBody: `{
				"base": {"traceId": "12345678abcdef90"},
				"compare": {"traceId": "abcdef9012345678"},
				"format": "trace-summary-v0-composed"
			}`,
		},
		{
			name: "explicit format and time ranges",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"base_start":       "2022-01-01T00:00:00Z",
				"base_end":         "2022-01-02T00:00:00Z",
				"compare_start":    "2022-01-03T00:00:00Z",
				"compare_end":      "2022-01-04T00:00:00Z",
				"format":           tracediff.VersionTracePatchV0,
			},
			expectedBody: `{
				"base": {"traceId": "12345678abcdef90", "start": 1640995200, "end": 1641081600},
				"compare": {"traceId": "abcdef9012345678", "start": 1641168000, "end": 1641254400},
				"format": "trace-patch-v0"
			}`,
		},
		{
			name:        "missing base trace ID",
			args:        map[string]any{"compare_trace_id": "abcdef9012345678"},
			expectedErr: `required argument "base_trace_id" not found`,
		},
		{
			name:        "missing compare trace ID",
			args:        map[string]any{"base_trace_id": "12345678abcdef90"},
			expectedErr: `required argument "compare_trace_id" not found`,
		},
		{
			name: "empty format",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"format":           "",
			},
			expectedErr: `argument "format" must not be empty`,
		},
		{
			name: "non-string format",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"format":           1,
			},
			expectedErr: `argument "format" is not a string`,
		},
		{
			name: "incomplete time range",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"base_start":       "2022-01-01T00:00:00Z",
			},
			expectedErr: `arguments "base_start" and "base_end" must be provided together`,
		},
		{
			name: "non-string time",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"compare_start":    1641168000,
				"compare_end":      "2022-01-04T00:00:00Z",
			},
			expectedErr: `argument "compare_start" is not a string`,
		},
		{
			name: "invalid time",
			args: map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
				"base_start":       "not-a-time",
				"base_end":         "2022-01-02T00:00:00Z",
			},
			expectedErr: "invalid base_start: parsing time",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedRequest *http.Request
			var capturedBody []byte
			mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedRequest = r
				var err error
				capturedBody, err = io.ReadAll(r.Body)
				require.NoError(t, err)
				_, err = w.Write([]byte(`{"version":"trace-summary-v0-composed"}`))
				require.NoError(t, err)
			})
			server := &MCPServer{
				frontend:   &QueryFrontend{TraceDiffHandler: mockHandler},
				logger:     log.NewNopLogger(),
				pathPrefix: "",
			}

			result, err := server.handleTraceDiff(context.Background(), callToolRequest(tt.args))
			require.NoError(t, err)
			require.NotNil(t, result)

			if tt.expectedErr != "" {
				require.True(t, result.IsError)
				require.Len(t, result.Content, 1)
				textContent, ok := result.Content[0].(mcp.TextContent)
				require.True(t, ok)
				require.Contains(t, textContent.Text, tt.expectedErr)
				require.Nil(t, capturedRequest)
				return
			}

			require.False(t, result.IsError)
			require.NotNil(t, capturedRequest)
			require.Equal(t, http.MethodPost, capturedRequest.Method)
			require.Equal(t, api.PathTraceDiffV2, capturedRequest.URL.Path)
			require.Equal(t, api.HeaderAcceptJSON, capturedRequest.Header.Get(api.HeaderContentType))
			require.JSONEq(t, tt.expectedBody, string(capturedBody))
			require.Equal(t, map[string]any{
				"type":     MetaTypeTraceDiff,
				"encoding": "json",
				"version":  "2",
			}, result.Meta.AdditionalFields)
		})
	}
}

func TestHandleGetAttributeNames(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name:    "no scope",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				path:   "/api/v2/search/tags",
				params: map[string]string{},
				meta: map[string]any{
					"type":     "attribute-names",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "with scope",
			request: callToolRequest(map[string]any{
				"scope": "span",
			}),
			expected: expectedResult{
				path: "/api/v2/search/tags",
				params: map[string]string{
					"scope": "span",
				},
				meta: map[string]any{
					"type":     "attribute-names",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "with scope and time range",
			request: callToolRequest(map[string]any{
				"scope": "resource",
				"start": "2022-01-01T00:00:00Z",
				"end":   "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/v2/search/tags",
				params: map[string]string{
					"scope": "resource",
					"start": "1640995200",
					"end":   "1641081600",
				},
				meta: map[string]any{
					"type":     "attribute-names",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "start without end",
			request: callToolRequest(map[string]any{
				"start": "2022-01-01T00:00:00Z",
			}),
			expected: expectedResult{
				err: `arguments "start" and "end" must be provided together`,
			},
		},

	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleGetAttributeNames, tt.expected)
		})
	}
}

func TestHandleGetAttributeValues(t *testing.T) {
	server, callAndTestResults := testFrontend()

	tests := []struct {
		name     string
		request  mcp.CallToolRequest
		expected expectedResult
	}{
		{
			name: "name only",
			request: callToolRequest(map[string]any{
				"name": "service.name",
			}),
			expected: expectedResult{
				path:   "/api/v2/search/tag/service.name/values",
				params: map[string]string{},
				meta: map[string]any{
					"type":     "attribute-values",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name:    "no name",
			request: callToolRequest(map[string]any{}),
			expected: expectedResult{
				err: "required argument \"name\" not found",
			},
		},
		{
			name: "name + filter query",
			request: callToolRequest(map[string]any{
				"name":         "service.name",
				"filter-query": "{ span.status = \"error\" }",
			}),
			expected: expectedResult{
				path: "/api/v2/search/tag/service.name/values",
				params: map[string]string{
					"q": "{ span.status = \"error\" }",
				},
				meta: map[string]any{
					"type":     "attribute-values",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "invalid filter",
			request: callToolRequest(map[string]any{
				"name":         "service.name",
				"filter-query": "{ foo bar baz }",
			}),
			expected: expectedResult{
				err: "filter-query invalid. It must have a single spanset filter with &&/|| conditions like { <cond> && <cond> } or { <cond> || <cond> }",
			},
		},
		{
			name: "name + filter query + time range",
			request: callToolRequest(map[string]any{
				"name":         "resource.service.name",
				"filter-query": "{ span.status = \"error\" }",
				"start":        "2022-01-01T00:00:00Z",
				"end":          "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				path: "/api/v2/search/tag/resource.service.name/values",
				params: map[string]string{
					"q":     "{ span.status = \"error\" }",
					"start": "1640995200",
					"end":   "1641081600",
				},
				meta: map[string]any{
					"type":     "attribute-values",
					"encoding": "json",
					"version":  "2",
				},
			},
		},
		{
			name: "end without start",
			request: callToolRequest(map[string]any{
				"name": "service.name",
				"end":  "2022-01-02T00:00:00Z",
			}),
			expected: expectedResult{
				err: `arguments "start" and "end" must be provided together`,
			},
		},

	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			callAndTestResults(t, tt.request, server.handleGetAttributeValues, tt.expected)
		})
	}
}

func TestHandleAttributeToolsDefaultTimeRange(t *testing.T) {
	tests := []struct {
		name    string
		request mcp.CallToolRequest
		handler func(*MCPServer, context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)
	}{
		{
			name:    "attribute names",
			request: callToolRequest(map[string]any{"scope": "resource"}),
			handler: (*MCPServer).handleGetAttributeNames,
		},
		{
			name:    "attribute values",
			request: callToolRequest(map[string]any{"name": "resource.service.name"}),
			handler: (*MCPServer).handleGetAttributeValues,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedRequest *http.Request
			mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedRequest = r
				w.WriteHeader(http.StatusOK)
			})

			server := &MCPServer{
				frontend: &QueryFrontend{
					SearchTagsV2Handler:       mockHandler,
					SearchTagsValuesV2Handler: mockHandler,
				},
				logger:                      log.NewNopLogger(),
				pathPrefix:                  "",
				maxQueryExpressionSizeBytes: 100000,
			}

			before := time.Now().Unix()
			result, err := tt.handler(server, context.Background(), tt.request)
			after := time.Now().Unix()
			require.NoError(t, err)
			require.NotNil(t, result)
			require.False(t, result.IsError)
			require.NotNil(t, capturedRequest)

			query := capturedRequest.URL.Query()
			start, err := strconv.ParseInt(query.Get("start"), 10, 64)
			require.NoError(t, err)
			end, err := strconv.ParseInt(query.Get("end"), 10, 64)
			require.NoError(t, err)
			require.Equal(t, int64(time.Hour/time.Second), end-start)
			require.GreaterOrEqual(t, end, before)
			require.LessOrEqual(t, end, after)
		})
	}
}

func TestHandleTraceQLDocs(t *testing.T) {
	server := &MCPServer{
		logger: log.NewNopLogger(),
	}

	ctx := context.Background()
	request := callToolRequest(map[string]any{})

	result, err := server.handleTraceQLDocs(ctx, request)

	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotEmpty(t, result.Content)
}

func TestAcceptHeaderIsSet(t *testing.T) {
	tests := []struct {
		name    string
		request mcp.CallToolRequest
		handler func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error)
	}{
		{
			name: "handleSearch sets Accept header",
			request: callToolRequest(map[string]any{
				"query": "{ span.foo = \"bar\" }",
			}),
		},
		{
			name: "handleInstantQuery sets Accept header",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
			}),
		},
		{
			name: "handleRangeQuery sets Accept header",
			request: callToolRequest(map[string]any{
				"query": "{} | rate()",
			}),
		},
		{
			name: "handleGetTrace sets Accept header",
			request: callToolRequest(map[string]any{
				"trace_id": "12345678abcdef90",
			}),
		},
		{
			name: "handleTraceDiff sets Accept header",
			request: callToolRequest(map[string]any{
				"base_trace_id":    "12345678abcdef90",
				"compare_trace_id": "abcdef9012345678",
			}),
		},
		{
			name:    "handleGetAttributeNames sets Accept header",
			request: callToolRequest(map[string]any{}),
		},
		{
			name: "handleGetAttributeValues sets Accept header",
			request: callToolRequest(map[string]any{
				"name": "service.name",
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedRequest *http.Request

			// Mock handler that captures the request
			mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedRequest = r
				w.WriteHeader(http.StatusOK)
			})

			server := &MCPServer{
				frontend: &QueryFrontend{
					SearchHandler:              mockHandler,
					TraceByIDHandlerV2:         mockHandler,
					TraceDiffHandler:           mockHandler,
					SearchTagsV2Handler:        mockHandler,
					SearchTagsValuesV2Handler:  mockHandler,
					MetricsQueryInstantHandler: mockHandler,
					MetricsQueryRangeHandler:   mockHandler,
				},
				logger:                      log.NewNopLogger(),
				pathPrefix:                  "",
				maxQueryExpressionSizeBytes: 100000,
			}

			ctx := context.Background()

			// Call the appropriate handler based on test name
			var result *mcp.CallToolResult
			var err error
			switch tt.name {
			case "handleSearch sets Accept header":
				result, err = server.handleSearch(ctx, tt.request)
			case "handleInstantQuery sets Accept header":
				result, err = server.handleInstantQuery(ctx, tt.request)
			case "handleRangeQuery sets Accept header":
				result, err = server.handleRangeQuery(ctx, tt.request)
			case "handleGetTrace sets Accept header":
				result, err = server.handleGetTrace(ctx, tt.request)
			case "handleTraceDiff sets Accept header":
				result, err = server.handleTraceDiff(ctx, tt.request)
			case "handleGetAttributeNames sets Accept header":
				result, err = server.handleGetAttributeNames(ctx, tt.request)
			case "handleGetAttributeValues sets Accept header":
				result, err = server.handleGetAttributeValues(ctx, tt.request)
			}

			require.NoError(t, err)
			require.NotNil(t, result)

			// Verify the Accept header was set correctly
			require.NotNil(t, capturedRequest)
			require.Equal(t, api.HeaderAcceptLLM, capturedRequest.Header.Get(api.HeaderAccept))
		})
	}
}

func callToolRequest(args map[string]any) mcp.CallToolRequest {
	return mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Arguments: args,
		},
	}
}

func testFrontend() (*MCPServer, func(t *testing.T, req mcp.CallToolRequest, handler func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error), expected expectedResult)) {
	var lastRequest *http.Request

	// Mock search handler that returns a successful response and stores the request
	mockHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastRequest = r
		w.WriteHeader(http.StatusOK)
	})

	server := &MCPServer{
		frontend: &QueryFrontend{
			SearchHandler:              mockHandler,
			TraceByIDHandlerV2:         mockHandler,
			TraceDiffHandler:           mockHandler,
			SearchTagsV2Handler:        mockHandler,
			SearchTagsValuesV2Handler:  mockHandler,
			MetricsQueryInstantHandler: mockHandler,
			MetricsQueryRangeHandler:   mockHandler,
		},
		logger:                      log.NewNopLogger(),
		pathPrefix:                  "",
		maxQueryExpressionSizeBytes: 100000,
	}

	callAndTestResults := func(t *testing.T, req mcp.CallToolRequest, handler func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error), expected expectedResult) {
		ctx := context.Background()
		result, err := handler(ctx, req)

		require.NoError(t, err)
		require.NotNil(t, result)

		if expected.meta != nil {
			require.Equal(t, expected.meta, result.Meta.AdditionalFields)
		}

		if expected.err != "" {
			// Check if the result contains an error
			require.True(t, result.IsError)
			require.Len(t, result.Content, 1)
			textContent, ok := result.Content[0].(mcp.TextContent)
			require.True(t, ok)
			require.Equal(t, expected.err, textContent.Text)
			return
		}

		// For successful cases, verify we have text content
		require.False(t, result.IsError)
		require.NotEmpty(t, result.Content)

		// Parse and verify the request URL
		require.Equal(t, expected.path, lastRequest.URL.Path)

		actualParams := lastRequest.URL.Query()
		for key, expectedValue := range expected.params {
			require.Equal(t, expectedValue, actualParams.Get(key), "parameter %s", key)
		}
	}

	return server, callAndTestResults
}
