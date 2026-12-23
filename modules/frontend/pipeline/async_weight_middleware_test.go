package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"testing"

	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var nextRequest = AsyncRoundTripperFunc[combiner.PipelineResponse](func(_ Request) (Responses[combiner.PipelineResponse], error) {
	return NewHTTPToAsyncResponse(&http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(bytes.NewReader([]byte{})),
	}), nil
})

const (
	DefaultWeight       int = 1
	TraceQLSearchWeight int = 1
	TraceByIDWeight     int = 2
)

func TestWeightMiddlewareForTraceByIDRequest(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights: true,
	}
	roundTrip := NewWeightRequestWare(TraceByID, config).Wrap(nextRequest)
	req := DoWeightedRequest(t, "http://localhost:8080/api/v2/traces/123345", roundTrip)

	assert.Equal(t, TraceByIDWeight, req.Weight())
}

func TestDisabledWeightMiddlewareForTraceByIDRequest(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights: false,
	}
	roundTrip := NewWeightRequestWare(TraceByID, config).Wrap(nextRequest)
	req := DoWeightedRequest(t, "http://localhost:8080/api/v2/traces/123345", roundTrip)

	assert.Equal(t, DefaultWeight, req.Weight())
}

func TestWeightMiddlewareForDefaultRequest(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights: true,
	}
	roundTrip := NewWeightRequestWare(Default, config).Wrap(nextRequest)
	req := DoWeightedRequest(t, "http://localhost:8080/api/v2/search/tags", roundTrip)

	assert.Equal(t, DefaultWeight, req.Weight())
}

func TestWeightMiddlewareForTraceQLRequest(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights:   true,
		MaxTraceQLConditions: 4,
		MaxRegexConditions:   1,
	}
	roundTrip := NewWeightRequestWare(TraceQLSearch, config).Wrap(nextRequest)
	cases := []struct {
		query    string
		expected int
	}{
		{
			// Wrong query, this will be catched by the validator middlware
			query:    "{ span.http.status_code }",
			expected: TraceQLSearchWeight,
		},
		{
			// All traces
			query:    "{}",
			expected: TraceQLSearchWeight,
		},
		{
			// Simple query
			query:    "{ span.http.status_code >= 200 }",
			expected: TraceQLSearchWeight,
		},
		{
			// Simple query with OR operation
			query:    "{ span.http.status_code >= 200 || span.http.status_code < 300 }",
			expected: TraceQLSearchWeight + 1, // +1 for OR operation
		},
		{
			// Regex, complex query
			query:    "{span.a =~ \"postgresql|mysql\"}",
			expected: TraceQLSearchWeight + 1,
		},
		{
			// Regex, complex query
			query:    "{span.a !~ \"postgresql|mysql\"}",
			expected: TraceQLSearchWeight + 1,
		},

		{
			// 4 conditions
			query:    "{span.http.method = \"DELETE\" && status != ok && span.http.status_code >= 200 && span.attr < 300 }",
			expected: TraceQLSearchWeight + 1, // complex query
		},
		{
			// 4 conditions (+1) and OR operation (+1) = +2
			query:    "{span.http.method = \"DELETE\" || status != ok || span.http.status_code >= 200 || span.http.status_code < 300 }",
			expected: TraceQLSearchWeight + 2,
		},
		{
			// OR operation (AllConditions=false)
			query:    "{span.foo = \"bar\" || span.baz = \"qux\"}",
			expected: TraceQLSearchWeight + 1,
		},
		// Structural operators
		{
			query:    "{span.foo = \"bar\"} >> {span.baz = \"qux\"}",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for NeedsFullTrace
		},
		{
			query:    "{span.foo = \"bar\"} > {span.baz = \"qux\"}",
			expected: TraceQLSearchWeight + 2,
		},
		{
			query:    "{span.foo = \"bar\"} << {span.baz = \"qux\"}",
			expected: TraceQLSearchWeight + 2,
		},
		{
			query:    "{} < {}",
			expected: TraceQLSearchWeight + 2,
		},
		{
			query:    "{span.a = \"1\"} ~ {span.b = \"2\"}",
			expected: TraceQLSearchWeight + 2,
		},
		{
			// Two sub-queries (deduplicated to one since they're identical)
			query: "({ span.http.status_code >= 200 || span.http.status_code < 300 } | rate()) + " +
				"({ span.http.status_code >= 200 || span.http.status_code < 300 } | rate())",
			expected: TraceQLSearchWeight + 1, // +1 for OR operation (deduplicated to single sub-query)
		},
		{
			// Two sub-queries
			query: "({ span.http.status_code >= 200 || span.http.status_code < 300 } | count_over_time()) + " +
				"({ span.http.status_code >= 200 || span.http.status_code < 300 } | rate())",
			expected: TraceQLSearchWeight + 3, // +2 for OR in each sub-query, +1 for fan-out
		},
		{
			// Aggregate requiring full trace
			query:    "{} | count() > 5",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for NeedsFullTrace
		},
		{
			// Spanset AND operation
			query:    "{} && {}",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for NeedsFullTrace
		},
		{
			// Complex: regex + OR operation
			query:    "{span.a =~ \"foo.*\" || span.b = \"bar\"}",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for complex query
		},
		{
			// Complex: structural operator with OR inside spanset
			// The OR inside the spanset makes AllConditions=false
			query:    "{span.a = \"1\" || span.b = \"2\"} >> {span.c = \"3\"}",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for NeedsFullTrace
		},
		{
			// Complex: regex + structural operator
			query:    "{span.a =~ \"foo.*\"} >> {span.b = \"bar\"}",
			expected: TraceQLSearchWeight + 3, // +1 for regex, +1 for AllConditions is false, +1 for NeedsFullTrace
		},

		// TraceQL Metrics queries
		{
			query:    "{} && {} | rate()",
			expected: TraceQLSearchWeight + 2, // +1 for AllConditions is false, +1 for NeedsFullTrace
		},
		{
			query:    "{} | compare({status=error})",
			expected: TraceQLSearchWeight + 1, // +1 for SecondPassSelectAll
		},
	}
	for _, c := range cases {
		req := fmt.Sprintf("http://localhost:8080/api/search?query=%s", url.QueryEscape(c.query))
		actual := DoWeightedRequest(t, req, roundTrip)
		if actual.Weight() != c.expected {
			t.Errorf("query: %s, expected %d, got %d", c.query, c.expected, actual.Weight())
		}
	}
}

func TestWeightMiddlewareForTraceQLRequestURL(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights:   true,
		MaxTraceQLConditions: 4,
		MaxRegexConditions:   1,
	}
	roundTrip := NewWeightRequestWare(TraceQLSearch, config).Wrap(nextRequest)

	query := "{} && {}"
	expected := TraceQLSearchWeight + 2

	req := fmt.Sprintf("http://localhost:8080/api/search?query=%s", url.QueryEscape(query))
	actual := DoWeightedRequest(t, req, roundTrip)
	assert.Equal(t, expected, actual.Weight())

	req = fmt.Sprintf("http://example.com:3000/api/metrics/query_range?q=%s", url.QueryEscape(query))
	actual = DoWeightedRequest(t, req, roundTrip)
	assert.Equal(t, expected, actual.Weight())
}

func DoWeightedRequest(t *testing.T, url string, rt AsyncRoundTripper[combiner.PipelineResponse]) *HTTPRequest {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req = req.WithContext(WithQueryShapeCell(req.Context()))
	request := NewHTTPRequest(req)
	resp, _ := rt.RoundTrip(request)
	_, _, err := resp.Next(context.Background())
	require.NoError(t, err)
	return request
}

func TestWeightMiddlewareStampsQueryShape(t *testing.T) {
	config := WeightsConfig{
		RequestWithWeights:   true,
		MaxTraceQLConditions: 4,
		MaxRegexConditions:   1,
	}

	t.Run("trace-by-id stamps Type=traces", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceByID, config).Wrap(nextRequest)
		req := DoWeightedRequest(t, "http://localhost:8080/api/v2/traces/123345", rt)
		qs := req.QueryShape()
		assert.Equal(t, QueryTypeTraces, qs.Type)
		assert.Equal(t, TraceByIDWeight, qs.Weight)
		assert.False(t, qs.HasOr)
		assert.False(t, qs.NeedsFullTrace)
		assert.False(t, qs.SelectAll)
		// Context carries the shape too.
		ctxShape, ok := QueryShapeFromContext(req.Context())
		require.True(t, ok)
		assert.Equal(t, qs, ctxShape)
	})

	t.Run("default tag-search stamps Type=metadata", func(t *testing.T) {
		rt := NewWeightRequestWare(Default, config).Wrap(nextRequest)
		req := DoWeightedRequest(t, "http://localhost:8080/api/v2/search/tags", rt)
		qs := req.QueryShape()
		assert.Equal(t, QueryTypeMetadata, qs.Type)
		assert.Equal(t, DefaultWeight, qs.Weight)
	})

	t.Run("traceql search records condition counts and flags", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceQLSearch, config).Wrap(nextRequest)
		// An OR-bearing query that also has a regex condition.
		query := `{ span.http.status_code = 200 || span.http.status_code =~ "5.." }`
		req := DoWeightedRequest(t, fmt.Sprintf("http://localhost:8080/api/search?q=%s", url.QueryEscape(query)), rt)
		qs := req.QueryShape()
		assert.Equal(t, QueryTypeSearch, qs.Type)
		assert.True(t, qs.HasOr, "expected HasOr from OR-bearing query")
		assert.GreaterOrEqual(t, qs.RegexConditions, 1)
		assert.GreaterOrEqual(t, qs.Conditions, 2)
		ctxShape, ok := QueryShapeFromContext(req.Context())
		require.True(t, ok)
		assert.Equal(t, qs, ctxShape)
	})

	t.Run("metrics math query stamps SubQueries and fan-out weight", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceQLMetrics, config).Wrap(nextRequest)
		query := `({} | rate()) / ({span.status = "error"} | rate())`
		req := DoWeightedRequest(t, fmt.Sprintf("http://localhost:8080/api/metrics/query_range?q=%s", url.QueryEscape(query)), rt)
		qs := req.QueryShape()
		assert.Equal(t, QueryTypeMetrics, qs.Type)
		assert.Equal(t, 2, qs.SubQueries)
		assert.Equal(t, TraceQLSearchWeight+1, qs.Weight) // base + fan-out for 2 sub-queries
	})

	t.Run("empty query still stamps Type and Weight", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceQLSearch, config).Wrap(nextRequest)
		req := DoWeightedRequest(t, "http://localhost:8080/api/search", rt)
		qs := req.QueryShape()
		assert.Equal(t, QueryTypeSearch, qs.Type)
		assert.Equal(t, TraceQLSearchWeight, qs.Weight)
	})

	// This is the regression test for the cell-based propagation: handlers keep
	// a reference to the *http.Request they passed into the pipeline, and that
	// reference must see the populated cell after RoundTrip returns.
	t.Run("outer *http.Request sees stamped shape after RoundTrip", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceByID, config).Wrap(nextRequest)
		outer, _ := http.NewRequest(http.MethodGet, "http://localhost:8080/api/v2/traces/abc", nil)
		outer = outer.WithContext(WithQueryShapeCell(outer.Context()))

		resp, err := rt.RoundTrip(NewHTTPRequest(outer))
		require.NoError(t, err)
		_, _, err = resp.Next(context.Background())
		require.NoError(t, err)

		// Read from the outer http.Request the caller still holds (NOT the wrapped
		// *HTTPRequest). This is what the handler-side log functions see.
		qs, ok := QueryShapeFromContext(outer.Context())
		require.True(t, ok, "cell should be populated on outer context")
		assert.Equal(t, QueryTypeTraces, qs.Type)
		assert.Equal(t, TraceByIDWeight, qs.Weight)
	})

	// a trace diff runs two trace by ID queries on the same cell concurrently
	t.Run("concurrent requests on the same cell", func(t *testing.T) {
		rt := NewWeightRequestWare(TraceByID, config).Wrap(nextRequest)
		ctx := WithQueryShapeCell(context.Background())

		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost:8080/api/v2/traces/abc", nil)
				require.NoError(t, err)
				resp, err := rt.RoundTrip(NewHTTPRequest(req))
				require.NoError(t, err)
				_, _, err = resp.Next(context.Background())
				require.NoError(t, err)
			})
		}
		wg.Wait()

		qs, ok := QueryShapeFromContext(ctx)
		require.True(t, ok)
		assert.Equal(t, QueryTypeTraces, qs.Type)
		assert.Equal(t, TraceByIDWeight, qs.Weight)
	})
}

func TestQueryShapeCellWithoutCell(t *testing.T) {
	typedNil := context.WithValue(context.Background(), queryShapeCtxKey{}, (*queryShapeCell)(nil))

	for name, ctx := range map[string]context.Context{
		"nil context":     nil,
		"no cell":         context.Background(),
		"typed nil cell":  typedNil,
		"other value set": context.WithValue(context.Background(), queryShapeCtxKey{}, "not a cell"),
	} {
		t.Run(name, func(t *testing.T) {
			require.NotPanics(t, func() {
				_, ok := QueryShapeFromContext(ctx)
				require.False(t, ok)

				_, ok = EstimatedBytesFromContext(ctx)
				require.False(t, ok)

				EstimatedBytesAdder(ctx)(10)
				setQueryShapeOnContext(ctx, QueryShape{Type: QueryTypeSearch})
			})
		})
	}
}

func TestEstimatedBytesCell(t *testing.T) {
	t.Run("without a cell", func(t *testing.T) {
		for _, ctx := range []context.Context{nil, context.Background()} {
			_, ok := EstimatedBytesFromContext(ctx)
			require.False(t, ok)
			require.NotPanics(t, func() { EstimatedBytesAdder(ctx)(10) })
		}
	})

	t.Run("sums up the estimates of concurrent jobs", func(t *testing.T) {
		ctx := WithQueryShapeCell(context.Background())

		bytes, ok := EstimatedBytesFromContext(ctx)
		require.True(t, ok)
		require.Zero(t, bytes)

		add := EstimatedBytesAdder(ctx)
		var wg sync.WaitGroup
		for range 50 {
			wg.Go(func() {
				for range 100 {
					add(3)
				}
			})
		}
		wg.Wait()

		bytes, _ = EstimatedBytesFromContext(ctx)
		require.Equal(t, uint64(50*100*3), bytes)

		// the shape is independent of the estimates
		_, ok = QueryShapeFromContext(ctx)
		require.False(t, ok)
	})

	t.Run("cells of different queries are independent", func(t *testing.T) {
		a := WithQueryShapeCell(context.Background())
		b := WithQueryShapeCell(context.Background())
		EstimatedBytesAdder(a)(7)

		bytesA, _ := EstimatedBytesFromContext(a)
		bytesB, _ := EstimatedBytesFromContext(b)
		require.Equal(t, uint64(7), bytesA)
		require.Zero(t, bytesB)
	})
}
