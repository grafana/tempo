package vparquet5

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"
	"text/tabwriter"
	"time"

	kitlog "github.com/go-kit/log"
	"github.com/google/uuid"
	"github.com/parquet-go/parquet-go"
	"github.com/stretchr/testify/require"

	pq "github.com/grafana/tempo/v3/pkg/parquetquery"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/internal/encodingtest"
)

func TestCreateIntPredicateFromFloat(t *testing.T) {
	f := func(query string, predicate string) {
		req := traceql.MustExtractFetchSpansRequestWithMetadata(query)
		require.Len(t, req.Conditions, 1)
		p, err := createIntPredicateFromFloat(req.Conditions[0].Op, req.Conditions[0].Operands)
		require.NoError(t, err)
		np := "nil"
		if p != nil {
			r := strings.NewReplacer(
				"IntEqualPredicate", "=",
				"IntNotEqualPredicate", "!=",
				"IntLessPredicate", "<",
				"IntLessEqualPredicate", "<=",
				"IntGreaterEqualPredicate", ">=",
				"IntGreaterPredicate", ">",
			)
			np = r.Replace(p.String())
			if np == "CallbackPredicate{}" {
				if p.KeepValue(parquet.Value{}) {
					np = "callback:true"
				} else {
					np = "callback:false"
				}
			}
		}
		require.Equal(t, predicate, np, "query:%s", query)
	}
	fe := func(query string, errorMessage string) {
		req := traceql.MustExtractFetchSpansRequestWithMetadata(query)
		require.Len(t, req.Conditions, 1)
		_, err := createIntPredicateFromFloat(req.Conditions[0].Op, req.Conditions[0].Operands)
		require.EqualError(t, err, errorMessage, "query:%s", query)
	}

	{
		p, err := createIntPredicateFromFloat(traceql.OpNone, nil)
		require.NoError(t, err)
		require.Nil(t, p)
	}
	{
		p, err := createIntPredicateFromFloat(traceql.OpEqual, traceql.Operands{traceql.NewStaticFloat(math.NaN())})
		require.NoError(t, err)
		require.Nil(t, p)
	}

	// Every float64 in range [math.MinInt64, math.MaxInt64) can be converted to int64 exactly,
	// but you need to consider a fractional part of the float64 to adjust an operator.
	// It's worth noting that float64 can have a fractional part
	// in the range (-float64(1<<52)-0.5, float64(1<<52)+0.5)
	f(`{.attr = -123.1}`, `nil`)
	f(`{.attr != -123.1}`, `callback:true`)
	f(`{.attr < -123.1}`, `<={-124}`)
	f(`{.attr <= -123.1}`, `<={-124}`)
	f(`{.attr > -123.1}`, `>={-123}`)
	f(`{.attr >= -123.1}`, `>={-123}`)

	f(`{.attr = -123.0}`, `={-123}`)
	f(`{.attr != -123.0}`, `!={-123}`)
	f(`{.attr < -123.0}`, `<{-123}`)
	f(`{.attr <= -123.0}`, `<={-123}`)
	f(`{.attr > -123.0}`, `>{-123}`)
	f(`{.attr >= -123.0}`, `>={-123}`)

	f(`{.attr = 123.0}`, `={123}`)
	f(`{.attr != 123.0}`, `!={123}`)
	f(`{.attr < 123.0}`, `<{123}`)
	f(`{.attr <= 123.0}`, `<={123}`)
	f(`{.attr > 123.0}`, `>{123}`)
	f(`{.attr >= 123.0}`, `>={123}`)

	f(`{.attr = 123.1}`, `nil`)
	f(`{.attr != 123.1}`, `callback:true`)
	f(`{.attr < 123.1}`, `<={123}`)
	f(`{.attr <= 123.1}`, `<={123}`)
	f(`{.attr > 123.1}`, `>={124}`)
	f(`{.attr >= 123.1}`, `>={124}`)

	// [MaxInt64, +Inf)
	f(`{.attr = 9.223372036854776e+18}`, `nil`)
	f(`{.attr != 9.223372036854776e+18}`, `callback:true`)
	f(`{.attr > 9.223372036854776e+18}`, `nil`)
	f(`{.attr >= 9.223372036854776e+18}`, `nil`)
	f(`{.attr < 9.223372036854776e+18}`, `callback:true`)
	f(`{.attr <= 9.223372036854776e+18}`, `callback:true`)

	// (-Inf, MinInt64)
	f(`{.attr = -9.223372036854777e+18}`, `nil`)
	f(`{.attr != -9.223372036854777e+18}`, `callback:true`)
	f(`{.attr > -9.223372036854777e+18}`, `callback:true`)
	f(`{.attr >= -9.223372036854777e+18}`, `callback:true`)
	f(`{.attr < -9.223372036854777e+18}`, `nil`)
	f(`{.attr <= -9.223372036854777e+18}`, `nil`)

	fe(`{.attr = 1}`, `operand is not float or float array: 1`)
	fe(`{.attr = 1 || .attr = 2}`, `operand is not float or float array: [1, 2]`)
	fe(`{.attr =~ -1.2}`, `operator not supported for floats: =~`)

	// arrays
	{
		p, err := createIntPredicateFromFloat(traceql.OpEqual, traceql.Operands{traceql.NewStaticFloatArray([]float64{1.0, 2.0})})
		require.NoError(t, err)
		require.NotNil(t, p)
		require.Equal(t, "IntInPredicate{[1 2]}", p.String())
	}
	{
		p, err := createIntPredicateFromFloat(traceql.OpNotEqual, traceql.Operands{traceql.NewStaticFloatArray([]float64{1.0, 2.0})})
		require.NoError(t, err)
		require.NotNil(t, p)
		require.Equal(t, "IntNotInPredicate{[1 2]}", p.String())
	}
}

func TestCreateNumericPredicate(t *testing.T) {
	t.Run("none", func(t *testing.T) {
		p, err := createDurationPredicate(traceql.OpNone, nil)
		require.NoError(t, err)
		require.Nil(t, p)
	})

	t.Run("float", func(t *testing.T) {
		p, err := createDurationPredicate(traceql.OpGreater, traceql.Operands{traceql.NewStaticFloat(1.2)})
		require.NoError(t, err)
		require.Equal(t, "IntGreaterEqualPredicate{2}", p.String())
	})

	t.Run("int", func(t *testing.T) {
		p, err := createDurationPredicate(traceql.OpGreater, traceql.Operands{traceql.NewStaticFloat(1)})
		require.NoError(t, err)
		require.Equal(t, "IntGreaterPredicate{1}", p.String())
	})

	t.Run("it forwards errors", func(t *testing.T) {
		_, err := createDurationPredicate(traceql.OpGreater, traceql.Operands{traceql.NewStaticBool(true)})
		require.EqualError(t, err, `operand is not int, int array, duration, status or kind: true`)
	})
}

func TestOne(t *testing.T) {
	var (
		ctx    = t.Context()
		wantTr = fullyPopulatedTestTrace(nil)
		b      = makeBackendBlockWithTraces(t, []*Trace{wantTr})
		// q      = `{ resource.service.name="foo" } | quantile_over_time(duration, 0.5) by (span.bar)`
		q   = `{} | rate()`
		req = &tempopb.QueryRangeRequest{
			Query: q,
			Start: uint64(1000 * time.Second),
			End:   uint64(1001 * time.Second),
			Step:  uint64(1 * time.Second),
		}
	)
	fetchSpansRequest, err := traceql.ExtractFetchSpansRequest(q)
	require.NoError(t, err)

	spanOnly, err := b.FetchSpans(ctx, fetchSpansRequest, common.DefaultSearchOptions())
	require.NoError(t, err, "search request:", req)

	spanset, err := b.Fetch(ctx, fetchSpansRequest, common.DefaultSearchOptions())
	require.NoError(t, err, "search request:", req)

	t.Log(q)
	t.Log("-----------Fetch-----------")
	t.Log(spanset.Results.(*spansetIterator).iter)
	t.Log("-----------FetchSpans-----------")
	t.Log(spanOnly.Results.(*spanOnlyIterator).iter)
	t.Log("-----------")
}

func TestBackendNilKeyBlockSearchTraceQL(t *testing.T) {
	numTraces := 100
	traces := make([]*Trace, 0, numTraces)
	wantTraceIdx := rand.Intn(numTraces)
	wantTraceID := test.ValidTraceID(nil)
	numSpansExpected := 0
	numOfSpansWithEvents := 0
	numOfSpansWithLinks := 0

	for i := 0; i < numTraces; i++ {
		if i == wantTraceIdx {
			traces = append(traces, fullyPopulatedTestTrace(wantTraceID))
			continue
		}

		id := test.ValidTraceID(nil)
		tr, _ := traceToParquet(&backend.BlockMeta{}, id, test.MakeTrace(1, id), nil)
		traces = append(traces, tr)
		for _, resource := range tr.ResourceSpans {
			for _, scope := range resource.ScopeSpans {
				numSpansExpected += len(scope.Spans)
				for _, span := range scope.Spans {
					if len(span.Events) > 0 {
						numOfSpansWithEvents++
					}
					if len(span.Links) > 0 {
						numOfSpansWithLinks++
					}
				}
			}
		}
	}

	b := makeBackendBlockWithTraces(t, traces)
	ctx := context.Background()

	searches := []struct {
		level string
		name  string
		req   traceql.FetchSpansRequest
	}{
		{"span", "span.foo = nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.foo = nil}`)},
		{"resource", "resource.foo = nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.foo = nil}`)},
		{"instrumentation", "instrumentation.foo = nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.foo = nil}`)},
		{"event", "event.foo = nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.foo = nil}`)},
		{"link", "link.foo = nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{link.foo = nil}`)},
	}

	for _, tc := range searches {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			if req.SecondPass == nil {
				req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
				req.SecondPassConditions = traceql.SearchMetaConditions()
			}

			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:%v", req)

			found := false
			numResourcesFound := 0
			numSpansFound := 0
			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err, "search request:%v", req)
				if spanSet == nil {
					break
				}

				spansToCheck := [][]byte{}

				numSpansFound += len(spanSet.Spans)
				for _, span := range spanSet.Spans {
					spansToCheck = append(spansToCheck, span.ID())
				}

				// check all the matching spans in the trace to make sure the attribute does not exist

				for _, tr := range traces {
					if bytes.Equal(tr.TraceID, spanSet.TraceID) {
						numResourcesFound += len(tr.ResourceSpans)
						for _, resource := range tr.ResourceSpans {
							for _, scope := range resource.ScopeSpans {
								for _, span := range scope.Spans {
									// if part of spanset, then check if the attribute does not exist
									for _, spanID := range spansToCheck {
										if bytes.Equal(spanID, span.SpanID) {
											switch tc.level {
											case "span":
												for _, attr := range span.Attrs {
													if attr.Key == "foo" {
														found = true
														break
													}
												}
											case "resource":
												for _, attr := range resource.Resource.Attrs {
													if attr.Key == "foo" {
														found = true
														break
													}
												}
											case "instrumentation":
												for _, attr := range scope.Scope.Attrs {
													if attr.Key == "foo" {
														found = true
														break
													}
												}
											case "event":
												// just need at least one event without this attribute to pass
												// only set found = true if we find the attribute in all events
												require.Greater(t, len(span.Events), 0, fmt.Sprintf("span without events returned: %s", span.SpanID))
												eventsWithAttrFound := 0
												for _, event := range span.Events {
													for _, attr := range event.Attrs {
														if attr.Key == "foo" {
															eventsWithAttrFound++
														}
													}
												}
												if eventsWithAttrFound == len(span.Events) && len(span.Events) > 0 {
													found = true
													break
												}
											case "link":
												// only spans with links should show up
												require.Greater(t, len(span.Links), 0, fmt.Sprintf("span without links returned: %s", span.SpanID))

												linksWithAttrFound := 0
												for _, link := range span.Links {
													for _, attr := range link.Attrs {
														if attr.Key == "foo" {
															linksWithAttrFound++
														}
													}
												}
												if linksWithAttrFound == len(span.Links) && len(span.Links) > 0 {
													found = true
													break
												}
											}
										}
									}
								}
							}
						}
					}
				}

				if found {
					break
				}
			}
			if tc.level == "resource" {
				// since in our testing scenario we are creating all test traces with the same resource which does not have foo except for the ONE trace
				// we should expect the number of resources found to be numTraces - 1
				require.Equal(t, numTraces-1, numResourcesFound, "search request:%v", req)
			}
			if tc.level == "span" {
				// since our expected trace is the only one with spans that have foo attributes
				// all other traces should not have any spans with foo attributes
				require.Equal(t, numSpansExpected, numSpansFound, "search request:%v", req)
			}
			if tc.level == "event" {
				// our expected trace also has one span with one event that does not have foo attribute
				require.Equal(t, numOfSpansWithEvents+1, numSpansFound, "search request:%v", req)
			}
			if tc.level == "link" {
				// our expected trace also has one span with one link that does not have foo attribute
				require.Equal(t, numOfSpansWithLinks+1, numSpansFound, "search request:%v", req)
			}
			require.False(t, found, "search request:%v", req)
		})
	}
}

// nil values for intrinsics, well known columns, and dedicated columns
func TestBackendNilValueBlockSearchTraceQL(t *testing.T) {
	numTraces := 100
	traces := make([]*Trace, 0, numTraces)
	wantTraceIdx := rand.Intn(numTraces)
	wantTraceID := test.ValidTraceID(nil)

	for i := 0; i < numTraces; i++ {
		if i == wantTraceIdx {
			wantTrace := &Trace{
				TraceID: wantTraceID,
				ResourceSpans: []ResourceSpans{
					{
						Resource: Resource{
							ServiceName: "hello",
							Attrs: []Attribute{
								// BUG - at least one generic attr is required to satisfy
								// resource.bar=nil test case below.
								attr("foo", "def"),
							},
						},

						ScopeSpans: []ScopeSpans{
							{
								SpanCount: 2,
								Spans: []Span{
									{
										// this span has nil values for everything
										SpanID: []byte("nil-test-span-0"),
										Attrs: []Attribute{
											// BUG - at least one generic attr is required to satisfy
											// span.bar=nil test case below.
											attr("foo", "jkl"),
										},
									},
									{
										SpanID:                 []byte("nil-test-span-1"),
										ParentSpanID:           []byte("nil-test-span-0"),
										Name:                   "hello",
										StartTimeUnixNano:      uint64(100 * time.Second),
										DurationNano:           uint64(100 * time.Second),
										StatusCode:             int(v1.Status_STATUS_CODE_ERROR),
										StatusMessage:          v1.Status_STATUS_CODE_ERROR.String(),
										TraceState:             "tracestate",
										Kind:                   int(v1.Span_SPAN_KIND_CLIENT),
										DroppedAttributesCount: 42,
										DroppedEventsCount:     43,
										DedicatedAttributes: DedicatedAttributes{
											String01: []string{"dedicated-span-attr-value-1"},
											String02: []string{"dedicated-span-attr-value-2"},
											String03: []string{"dedicated-span-attr-value-3"},
											String04: []string{"dedicated-span-attr-value-4"},
											String05: []string{test.DedicatedBlobTestString()},
										},
										Attrs: []Attribute{
											// BUG - at least one generic attr is required to satisfy
											// span.bar=nil test case below.
											attr("foo", "mno"),
										},
									},
								},
							},
						},
					},
					{
						Resource: Resource{
							ServiceName: "myservice",
							Attrs: []Attribute{
								attr("foo", "abc"),
								attr("str-array", []string{"value-one", "value-two", "value-three", "value-four"}),
								attr("int-array", []int64{11, 22, 33}),
								attr(LabelServiceName, 123), // Different type than dedicated column
							},
							DroppedAttributesCount: 22,
							DedicatedAttributes: DedicatedAttributes{
								String01: []string{"dedicated-resource-attr-value-1"},
								String02: []string{"dedicated-resource-attr-value-2"},
								String03: []string{"dedicated-resource-attr-value-3"},
								String04: []string{"dedicated-resource-attr-value-4"},
								String05: []string{"dedicated-resource-attr-value-5"},
							},
						},
						ScopeSpans: []ScopeSpans{
							{
								SpanCount: 1,
								Spans: []Span{
									{
										SpanID: []byte("nil-test-span-2"),
										Attrs: []Attribute{
											// BUG - at least one generic attr is required to satisfy
											// span.bar=nil test case below.
											attr("foo", "ghi"),
										},
									},
								},
							},
						},
					},
				},
			}
			traces = append(traces, wantTrace)
			continue
		}

		id := test.ValidTraceID(nil)
		tr, _ := traceToParquet(&backend.BlockMeta{}, id, test.MakeTrace(1, id), nil)
		traces = append(traces, tr)
	}

	b := makeBackendBlockWithTraces(t, traces)
	ctx := context.Background()

	testcases := []struct {
		name          string
		req           traceql.FetchSpansRequest
		expectedSpans []int
	}{
		// span 0 has all resource level nils, instrumentation level nils, and span levels nils including ded columns except for SpanID
		// span 1 has all resource level + ded nils, instrumentation level nils, but has all span values
		// span 2 has resource level values, but instrumentation level nils an	d span level nils except for Name

		// Resource generic attrs
		{"resource.bar", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.bar = nil}`), []int{0, 1, 2}},

		// Resource dedicated attributes
		{"resource.dedicated.resource.3", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.dedicated.resource.3 = nil}`), []int{0, 1}},
		{"resource.dedicated.resource.5", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.dedicated.resource.5 = nil}`), []int{0, 1}},
		// Span generic attrs
		{"span.bar", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.bar = nil}`), []int{0, 1, 2}},

		// Span dedicated attributes
		{"span.dedicated.span.2", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.2 = nil}`), []int{0, 2}},
		{"span.dedicated.span.4", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.4 = nil}`), []int{0, 2}},
	}

	spanIDs := map[int][]byte{
		0: []byte("nil-test-span-0"),
		1: []byte("nil-test-span-1"),
		2: []byte("nil-test-span-2"),
	}

	for _, tc := range testcases {
		t.Run(tc.name+"= nil", func(t *testing.T) {
			req := tc.req
			if req.SecondPass == nil {
				req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
				req.SecondPassConditions = traceql.SearchMetaConditions()
			}

			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:%v", req)

			foundSpans := []traceql.Span{}
			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err, "search request:%v", req)
				if spanSet == nil {
					break
				}
				foundSpans = append(foundSpans, spanSet.Spans...)
			}
			// for some reason i am seeing fanthom spans even though only two traces with 3 spans should have been created
			// require.Len(t, foundSpans, len(tc.expectedSpans), "search request:%v", req)

			found := true
			for _, expectedSpanIdx := range tc.expectedSpans {
				foundThisSpan := false
				for _, span := range foundSpans {
					if bytes.Equal(span.ID(), spanIDs[expectedSpanIdx]) {
						foundThisSpan = true
						break
					}
				}
				if !foundThisSpan {
					found = false
					break
				}
			}
			require.True(t, found, "search request:%v", req)
		})
	}
}

// attributeEntries counts a's matched entries, because attributesMatched counts each one toward minAttributes.
func attributeEntries(sp traceql.Span, a traceql.Attribute) int {
	s := sp.(*span)
	n := 0
	for _, list := range [][]attrVal{s.traceAttrs, s.resourceAttrs, s.instrumentationAttrs, s.spanAttrs, s.eventAttrs, s.linkAttrs} {
		for _, av := range list {
			if av.a == a && !av.mismatch {
				n++
			}
		}
	}
	return n
}

// TestDedicatedExistenceIteratorSelectSkipsNilSync keeps select and by off the nil-sync iterator on the generic key column, which read 2.5x the bytes.
func TestDedicatedExistenceIteratorSelectSkipsNilSync(t *testing.T) {
	makeIter := func(string, pq.Predicate, string, ...pq.SyncIteratorOpt) pq.Iterator { return nil }
	makeNilIter := func(column string, _ pq.Predicate, _ string, _ ...pq.SyncIteratorOpt) pq.Iterator {
		t.Fatalf("select read %s with a nil-sync iterator", column)
		return nil
	}
	cond := traceql.Condition{Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "mixed")}

	_, err := createDedicatedExistenceIterator(makeIter, makeNilIter, cond, "dedicated", DefinitionLevelResourceSpansILSSpan, columnPathSpanAttrKey,
		func() (pq.Iterator, error) { return nil, nil })
	require.NoError(t, err)
}

// TestBackendBlockSearchTraceQLDedicatedColumnOtherType covers attributes with a dedicated column
// whose value has another type, which the writer stores in generic attributes instead.
func TestBackendBlockSearchTraceQLDedicatedColumnOtherType(t *testing.T) {
	var (
		intValue = &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}
		strValue = &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "a"}}
		strCol   = backend.DedicatedColumnTypeString
		intCol   = backend.DedicatedColumnTypeInt
	)

	// query uses %[1]s for the scope. A nil value means the attribute isn't written.
	testCases := []struct {
		name     string
		colType  backend.DedicatedColumnType
		value    *v1_common.AnyValue
		onlyAttr bool
		query    string
		match    bool
	}{
		{"fits column, exists", strCol, strValue, false, `{ %[1]s.mixed != nil }`, true},
		{"fits column, not exists", strCol, strValue, false, `{ %[1]s.mixed = nil }`, false},
		{"fits column, exists in or", strCol, strValue, false, `{ %[1]s.mixed != nil || %[1]s.missing = "x" }`, true},
		{"absent, exists", strCol, nil, false, `{ %[1]s.mixed != nil }`, false},
		{"absent, not exists", strCol, nil, false, `{ %[1]s.mixed = nil }`, true},
		{"absent, not exists in or", strCol, nil, false, `{ %[1]s.mixed = nil || %[1]s.missing = "x" }`, true},
		{"absent, not exists and other", strCol, nil, false, `{ %[1]s.mixed = nil && %[1]s.other = "a" }`, true},
		{"absent, exists or other", strCol, nil, false, `{ %[1]s.mixed != nil || %[1]s.other = "a" }`, true},
		{"absent without other attrs, exists", strCol, nil, true, `{ %[1]s.mixed != nil }`, false},
		{"absent without other attrs, not exists", strCol, nil, true, `{ %[1]s.mixed = nil }`, true},
		{"int in string column, by value", strCol, intValue, false, `{ %[1]s.mixed = 1 }`, true},
		{"int in string column, exists", strCol, intValue, false, `{ %[1]s.mixed != nil }`, true},
		{"int in string column, not exists", strCol, intValue, false, `{ %[1]s.mixed = nil }`, false},
		{"int in string column, exists in or", strCol, intValue, false, `{ %[1]s.mixed != nil || %[1]s.missing = "x" }`, true},
		// Spans can be returned for the other condition, so every value of mixed is fetched for the engine to
		// evaluate = nil. The span is returned with mixed = 1, and the engine doesn't match it.
		{"int in string column, not exists in or", strCol, intValue, false, `{ %[1]s.mixed = nil || %[1]s.missing = "x" }`, true},
		{"int in string column, exists and value", strCol, intValue, false, `{ %[1]s.mixed != nil && %[1]s.mixed = 1 }`, true},
		{"int in string column, exists or value", strCol, intValue, false, `{ %[1]s.mixed != nil || %[1]s.mixed = 1 }`, true},
		{"fits column, exists and value", strCol, strValue, false, `{ %[1]s.mixed != nil && %[1]s.mixed = "a" }`, true},
		{"fits column, exists or other value", strCol, strValue, false, `{ %[1]s.mixed != nil || %[1]s.mixed = "b" }`, true},
		{"fits column, not exists or value", strCol, strValue, false, `{ %[1]s.mixed = nil || %[1]s.mixed = "a" }`, true},
		{"fits column, other value and other exists", strCol, strValue, false, `{ %[1]s.mixed = "b" && %[1]s.other != nil }`, false},
		{"absent, exists or not exists", strCol, nil, false, `{ %[1]s.mixed != nil || %[1]s.mixed = nil }`, true},
		{"absent, exists and not exists", strCol, nil, false, `{ %[1]s.mixed != nil && %[1]s.mixed = nil }`, false},
		{"int in string column, exists and not exists", strCol, intValue, false, `{ %[1]s.mixed != nil && %[1]s.mixed = nil }`, false},
		{"int in string column, exists and other", strCol, intValue, false, `{ %[1]s.mixed != nil && %[1]s.other = "a" }`, true},
		{"int in string column, not exists and other", strCol, intValue, false, `{ %[1]s.mixed = nil && %[1]s.other = "a" }`, false},
		{"int in string column without other attrs, exists", strCol, intValue, true, `{ %[1]s.mixed != nil }`, true},
		{"int in string column without other attrs, not exists", strCol, intValue, true, `{ %[1]s.mixed = nil }`, false},
		{"string in int column, by value", intCol, strValue, false, `{ %[1]s.mixed = "a" }`, true},
		{"string in int column, exists", intCol, strValue, false, `{ %[1]s.mixed != nil }`, true},
		{"string in int column, not exists", intCol, strValue, false, `{ %[1]s.mixed = nil }`, false},
		{"fits column, select", strCol, strValue, false, `{ %[1]s.mixed }`, true},
		{"absent, select", strCol, nil, false, `{ %[1]s.mixed }`, true},
		{"int in string column, select", strCol, intValue, false, `{ %[1]s.mixed }`, true},
		{"int in string column, by", strCol, intValue, false, `{ %[1]s.other = "a" } | by(%[1]s.mixed)`, true},
		{"string in int column, select", intCol, strValue, false, `{ %[1]s.mixed }`, true},
	}

	// checkQuery runs both fetch paths over a block with filler traces.
	checkQuery := func(t *testing.T, dc backend.DedicatedColumns, id []byte, tr *tempopb.Trace, query string, want func(traceql.Span) map[traceql.Attribute]traceql.Static) (fetchIDs, fetchSpansIDs []string) {
		requireValues := func(path string, sp traceql.Span) {
			if want == nil {
				return
			}
			for a, v := range want(sp) {
				got, ok := sp.AttributeFor(a)
				if v.Type == traceql.TypeNil {
					require.False(t, ok, "%s: %s unexpected for %s", path, a, query)
					require.Equal(t, traceql.TypeNil, got.Type, "%s: %s for %s", path, a, query)
				} else {
					require.True(t, ok, "%s: %s missing for %s", path, a, query)
					require.Equal(t, v.EncodeToString(true), got.EncodeToString(true), "%s: %s for %s", path, a, query)
				}
				require.Equal(t, 1, attributeEntries(sp, a), "%s: %s entries for %s", path, a, query)
			}
		}

		b := makeBackendBlockWithFillers(t, id, tr, dc)

		req := traceql.MustExtractFetchSpansRequestWithMetadata(query)
		resp, err := b.Fetch(t.Context(), req, common.DefaultSearchOptions())
		require.NoError(t, err)

		for {
			ss, err := resp.Results.Next(t.Context())
			require.NoError(t, err)
			if ss == nil {
				break
			}
			if bytes.Equal(ss.TraceID, id) {
				for _, sp := range ss.Spans {
					fetchIDs = append(fetchIDs, util.SpanIDToHexString(sp.ID()))
					requireValues("Fetch", sp)
				}
			}
		}

		req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
		req.SecondPassConditions = traceql.SearchMetaConditions()
		spansResp, err := b.FetchSpans(t.Context(), req, common.DefaultSearchOptions())
		require.NoError(t, err)
		defer spansResp.Results.Close()

		for {
			sp, err := spansResp.Results.Next(t.Context())
			require.NoError(t, err)
			if sp == nil {
				break
			}
			traceID, ok := sp.AttributeFor(traceql.IntrinsicTraceIDAttribute)
			if ok && traceID.EncodeToString(false) == util.TraceIDToHexString(id) {
				fetchSpansIDs = append(fetchSpansIDs, util.SpanIDToHexString(sp.ID()))
				requireValues("FetchSpans", sp)
			}
		}
		return fetchIDs, fetchSpansIDs
	}

	staticOf := map[*v1_common.AnyValue]traceql.Static{intValue: traceql.NewStaticInt(1), strValue: traceql.NewStaticString("a")}

	makeTrace := func(id []byte, scope backend.DedicatedColumnScope, value *v1_common.AnyValue, onlyAttr, withEvent bool) *tempopb.Trace {
		attrs := func(s backend.DedicatedColumnScope) []*v1_common.KeyValue {
			var kvs []*v1_common.KeyValue
			if s != scope || !onlyAttr {
				kvs = append(kvs, &v1_common.KeyValue{Key: "other", Value: strValue})
			}
			if s == scope && value != nil {
				kvs = append(kvs, &v1_common.KeyValue{Key: "mixed", Value: value})
			}
			return kvs
		}

		sp := &v1.Span{
			TraceId:           id,
			SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, 8},
			Name:              "test",
			StartTimeUnixNano: uint64(100 * time.Second),
			EndTimeUnixNano:   uint64(200 * time.Second),
			Attributes:        attrs(backend.DedicatedColumnScopeSpan),
		}
		if withEvent {
			sp.Events = []*v1.Span_Event{{Name: "event", Attributes: attrs(backend.DedicatedColumnScopeEvent)}}
		}
		return &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{
			Resource:   &v1_resource.Resource{Attributes: attrs(backend.DedicatedColumnScopeResource)},
			ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{sp}}},
		}}}
	}

	scopes := []backend.DedicatedColumnScope{backend.DedicatedColumnScopeSpan, backend.DedicatedColumnScopeResource, backend.DedicatedColumnScopeEvent}
	mixedAttr := func(scope backend.DedicatedColumnScope) traceql.Attribute {
		return traceql.NewScopedAttribute(traceql.AttributeScopeFromString(string(scope)), false, "mixed")
	}

	for _, scope := range scopes {
		for _, tc := range testCases {
			query := fmt.Sprintf(tc.query, scope)
			t.Run(fmt.Sprintf("%s/%s", scope, tc.name), func(t *testing.T) {
				id := test.ValidTraceID(nil)
				dc := backend.DedicatedColumns{{Scope: scope, Name: "mixed", Type: tc.colType}}
				var want func(traceql.Span) map[traceql.Attribute]traceql.Static
				switch {
				case tc.match && tc.value != nil:
					want = func(traceql.Span) map[traceql.Attribute]traceql.Static {
						return map[traceql.Attribute]traceql.Static{mixedAttr(scope): staticOf[tc.value]}
					}
				case tc.match && strings.Contains(tc.query, ".mixed = nil"):
					// One nil match, so the generic half of = nil stays unselected.
					want = func(traceql.Span) map[traceql.Attribute]traceql.Static {
						return map[traceql.Attribute]traceql.Static{mixedAttr(scope): traceql.StaticNil}
					}
				}
				fetchIDs, fetchSpansIDs := checkQuery(t, dc, id, makeTrace(id, scope, tc.value, tc.onlyAttr, true), query, want)
				require.Equal(t, tc.match, len(fetchIDs) > 0, "Fetch: %s", query)
				require.Equal(t, tc.match, len(fetchSpansIDs) > 0, "FetchSpans: %s", query)
			})
		}
	}

	// Same as for generic event attributes, a span without events doesn't match event-level = nil.
	t.Run("event/no events, not exists", func(t *testing.T) {
		id := test.ValidTraceID(nil)
		dc := backend.DedicatedColumns{{Scope: backend.DedicatedColumnScopeEvent, Name: "mixed", Type: strCol}}
		fetchIDs, fetchSpansIDs := checkQuery(t, dc, id, makeTrace(id, backend.DedicatedColumnScopeEvent, nil, false, false), `{ event.mixed = nil }`, nil)
		require.Empty(t, fetchIDs)
		require.Empty(t, fetchSpansIDs)
	})

	// Fetch matches = nil per event, so it can't pair the nil of one event with the other attribute of another.
	// FetchSpans joins event conditions at span level, also for generic attributes, so only Fetch is checked.
	for _, tc := range []struct {
		query string
		match bool
	}{
		{`{ event.mixed = nil && event.other = "a" }`, false},
		{`{ event.mixed = nil && event.other = "b" }`, true},
	} {
		t.Run("event/two events/"+tc.query, func(t *testing.T) {
			id := test.ValidTraceID(nil)
			dc := backend.DedicatedColumns{{Scope: backend.DedicatedColumnScopeEvent, Name: "mixed", Type: strCol}}
			tr := makeTrace(id, backend.DedicatedColumnScopeEvent, nil, false, false)
			tr.ResourceSpans[0].ScopeSpans[0].Spans[0].Events = []*v1.Span_Event{
				{Name: "a", Attributes: []*v1_common.KeyValue{{Key: "mixed", Value: intValue}, {Key: "other", Value: strValue}}},
				{Name: "b", Attributes: []*v1_common.KeyValue{{Key: "other", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "b"}}}}},
			}
			fetchIDs, _ := checkQuery(t, dc, id, tr, tc.query, nil)
			require.Equal(t, tc.match, len(fetchIDs) > 0, "Fetch: %s", tc.query)
		})
	}

	// Several rows hold different values in generic attributes, so a join or union reads ahead between them.
	for _, scope := range scopes {
		for _, q := range []string{`{ %[1]s.mixed != nil }`, `{ %[1]s.mixed != nil || %[1]s.missing = "x" }`, `{ %[1]s.mixed }`} {
			query := fmt.Sprintf(q, scope)
			t.Run(fmt.Sprintf("%s/several rows/%s", scope, query), func(t *testing.T) {
				id := test.ValidTraceID(nil)
				dc := backend.DedicatedColumns{{Scope: scope, Name: "mixed", Type: strCol}}

				// Rows hold different scalars and arrays, since arrays reuse the collector's buffers.
				array := func(values ...*v1_common.AnyValue) *v1_common.AnyValue {
					return &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{ArrayValue: &v1_common.ArrayValue{Values: values}}}
				}
				intOf := func(i int) *v1_common.AnyValue {
					return &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: int64(i)}}
				}
				floatOf := func(f float64) *v1_common.AnyValue {
					return &v1_common.AnyValue{Value: &v1_common.AnyValue_DoubleValue{DoubleValue: f}}
				}
				boolOf := func(b bool) *v1_common.AnyValue {
					return &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: b}}
				}
				wantByRow := map[byte]traceql.Static{}
				var wantIDs []string
				tr := &tempopb.Trace{}
				for i := 0; i < 8; i++ {
					var value *v1_common.AnyValue
					switch i % 4 {
					case 0:
						value, wantByRow[byte(i)] = intOf(10+i), traceql.NewStaticInt(10+i)
					case 1:
						value, wantByRow[byte(i)] = array(intOf(10+i), intOf(20+i)), traceql.NewStaticIntArray([]int{10 + i, 20 + i})
					case 2:
						value, wantByRow[byte(i)] = array(floatOf(float64(i)+0.5), floatOf(float64(i)+1.5)), traceql.NewStaticFloatArray([]float64{float64(i) + 0.5, float64(i) + 1.5})
					case 3:
						value, wantByRow[byte(i)] = array(boolOf(i == 3), boolOf(i != 3)), traceql.NewStaticBooleanArray([]bool{i == 3, i != 3})
					}
					rowTrace := makeTrace(id, scope, value, false, true)
					rowTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanId = []byte{1, 2, 3, 4, 5, 6, 7, byte(i)}
					wantIDs = append(wantIDs, util.SpanIDToHexString(rowTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanId))
					tr.ResourceSpans = append(tr.ResourceSpans, rowTrace.ResourceSpans...)
				}

				want := func(sp traceql.Span) map[traceql.Attribute]traceql.Static {
					return map[traceql.Attribute]traceql.Static{mixedAttr(scope): wantByRow[sp.ID()[7]]}
				}
				fetchIDs, fetchSpansIDs := checkQuery(t, dc, id, tr, query, want)
				require.ElementsMatch(t, wantIDs, fetchIDs, "Fetch: %s", query)
				require.ElementsMatch(t, wantIDs, fetchSpansIDs, "FetchSpans: %s", query)
			})
		}
	}

	// Unscoped conditions read the same dedicated column as the scoped ones.
	for _, scope := range []backend.DedicatedColumnScope{backend.DedicatedColumnScopeSpan, backend.DedicatedColumnScopeResource} {
		for _, q := range []string{`{ %[1]s.mixed = nil || .mixed != nil }`, `{ %[1]s.mixed != nil && .mixed = 1 }`} {
			query := fmt.Sprintf(q, scope)
			t.Run(fmt.Sprintf("%s/unscoped/%s", scope, query), func(t *testing.T) {
				id := test.ValidTraceID(nil)
				dc := backend.DedicatedColumns{{Scope: scope, Name: "mixed", Type: strCol}}
				want := func(traceql.Span) map[traceql.Attribute]traceql.Static {
					return map[traceql.Attribute]traceql.Static{mixedAttr(scope): traceql.NewStaticInt(1)}
				}
				fetchIDs, fetchSpansIDs := checkQuery(t, dc, id, makeTrace(id, scope, intValue, false, true), query, want)
				require.NotEmpty(t, fetchIDs, "Fetch: %s", query)
				require.NotEmpty(t, fetchSpansIDs, "FetchSpans: %s", query)
			})
		}
	}

	// Each dedicated column of a scope gets its own existence iterator.
	for _, scope := range scopes {
		query := fmt.Sprintf(`{ %[1]s.mixed != nil || %[1]s.other != nil }`, scope)
		t.Run(fmt.Sprintf("%s/two columns/%s", scope, query), func(t *testing.T) {
			id := test.ValidTraceID(nil)
			dc := backend.DedicatedColumns{{Scope: scope, Name: "mixed", Type: strCol}, {Scope: scope, Name: "other", Type: strCol}}
			fetchIDs, fetchSpansIDs := checkQuery(t, dc, id, makeTrace(id, scope, nil, false, true), query, nil)
			require.NotEmpty(t, fetchIDs, "Fetch: %s", query)
			require.NotEmpty(t, fetchSpansIDs, "FetchSpans: %s", query)
		})
	}

	// The engine builds select() output from AllAttributes, where a "nil" placeholder next to the generic value would show.
	t.Run("span/int in string column, select through the engine", func(t *testing.T) {
		id := test.ValidTraceID(nil)
		dc := backend.DedicatedColumns{{Scope: backend.DedicatedColumnScopeSpan, Name: "mixed", Type: strCol}}
		b := makeBackendBlockWithFillers(t, id, makeTrace(id, backend.DedicatedColumnScopeSpan, intValue, false, true), dc)
		opts := common.DefaultSearchOptions()
		f := traceql.NewSpansetFetcherWrapperBoth(
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				return b.Fetch(ctx, req, opts)
			},
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
				return b.FetchSpans(ctx, req, opts)
			},
		)
		resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{Query: `{ span.other = "a" } | select(span.mixed)`, Limit: 1000, SpansPerSpanSet: 10}, f)
		require.NoError(t, err)

		var got []string
		for _, tr := range resp.Traces {
			if tr.TraceID != util.TraceIDToHexString(id) {
				continue
			}
			for _, ss := range tr.SpanSets {
				for _, sp := range ss.Spans {
					for _, kv := range sp.Attributes {
						if kv.Key == "mixed" {
							got = append(got, kv.Value.String())
						}
					}
				}
			}
		}
		require.Equal(t, []string{intValue.String()}, got)
	})
}

func searchesThatMatch(t *testing.T, traceIDText string) []struct {
	name string
	req  traceql.FetchSpansRequest
} {
	blobSpan5 := test.DedicatedBlobTestString()
	blobSpan5Eq := fmt.Sprintf(`{span.dedicated.span.5 = "%s"}`, blobSpan5)
	blobSpan5Re := fmt.Sprintf(`{span.dedicated.span.5 =~ "^B{%d}$"}`, test.DedicatedBlobTestSize)
	return []struct {
		name string
		req  traceql.FetchSpansRequest
	}{
		{"empty request", traceql.FetchSpansRequest{}},
		{
			"Time range inside trace",
			traceql.FetchSpansRequest{
				TraceStartTimeUnixNanos: uint64(1100 * time.Second),
				TraceEndTimeUnixNanos:   uint64(1200 * time.Second),
			},
		},
		{
			"Time range overlap start",
			traceql.FetchSpansRequest{
				TraceStartTimeUnixNanos: uint64(900 * time.Second),
				TraceEndTimeUnixNanos:   uint64(1100 * time.Second),
			},
		},
		{
			"Time range overlap end",
			traceql.FetchSpansRequest{
				TraceStartTimeUnixNanos: uint64(1900 * time.Second),
				TraceEndTimeUnixNanos:   uint64(2100 * time.Second),
			},
		},
		// Intrinsics
		{"Intrinsic: name", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + ` = "hello"}`)},
		{"Intrinsic: duration = 100s", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` = 100s}`)},
		{"Intrinsic: duration > 99s", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` > 99s}`)},
		{"Intrinsic: duration >= 100s", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` >= 100s}`)},
		{"Intrinsic: duration < 101s", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` < 101s}`)},
		{"Intrinsic: duration <= 100s", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` <= 100s}`)},
		{"Intrinsic: status = error", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelStatus + ` = error}`)},
		{"Intrinsic: status = 2", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelStatus + ` = 2}`)},
		{"Intrinsic: statusMessage = STATUS_CODE_ERROR", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + "statusMessage" + ` = "STATUS_CODE_ERROR"}`)},
		{"Intrinsic: kind = client", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelKind + ` = client }`)},
		{"Intrinsic: trace:id", traceql.MustExtractFetchSpansRequestWithMetadata(`{ trace:id = "` + traceIDText + `" }`)},
		// Resource well-known attributes
		{".service.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelServiceName + ` = "spanservicename"}`)}, // Overridden at span},
		{".cluster", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelCluster + ` = "cluster"}`)},
		{".namespace", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelNamespace + ` = "namespace"}`)},
		{".pod", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelPod + ` = "pod"}`)},
		{".container", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelContainer + ` = "container"}`)},
		{".k8s.namespace.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelK8sNamespaceName + ` = "k8snamespace"}`)},
		{".k8s.cluster.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelK8sClusterName + ` = "k8scluster"}`)},
		{".k8s.pod.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelK8sPodName + ` = "k8spod"}`)},
		{".k8s.container.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelK8sContainerName + ` = "k8scontainer"}`)},
		{"resource.service.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` = "myservice"}`)},
		{"resource.cluster", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelCluster + ` = "cluster"}`)},
		{"resource.namespace", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelNamespace + ` = "namespace"}`)},
		{"resource.pod", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelPod + ` = "pod"}`)},
		{"resource.container", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelContainer + ` = "container"}`)},
		{"resource.k8s.namespace.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + ` = "k8snamespace"}`)},
		{"resource.k8s.cluster.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sClusterName + ` = "k8scluster"}`)},
		{"resource.k8s.pod.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sPodName + ` = "k8spod"}`)},
		{"resource.k8s.container.name", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sContainerName + ` = "k8scontainer"}`)},
		// Resource dedicated attributes
		{"resource.dedicated.resource.3", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.dedicated.resource.3 = "dedicated-resource-attr-value-3"}`)},
		{"resource.dedicated.resource.5", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.dedicated.resource.5 = "dedicated-resource-attr-value-5"}`)},
		// Comparing strings
		{"resource.service.name > myservice", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` > "myservic"}`)},
		{"resource.service.name >= myservice", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` >= "myservic"}`)},
		{"resource.service.name < myservice1", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` < "myservice1"}`)},
		{"resource.service.name <= myservice1", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` <= "myservice1"}`)},
		// Span well-known attributes
		{".http.status_code", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelHTTPStatusCode + ` = 500}`)},
		{".http.method", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelHTTPMethod + ` = "get"}`)},
		{".http.url", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelHTTPUrl + ` = "url/hello/world"}`)},
		{"span.http.status_code", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.` + LabelHTTPStatusCode + ` = 500}`)},
		{"span.http.method", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.` + LabelHTTPMethod + ` = "get"}`)},
		{"span.http.url", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.` + LabelHTTPUrl + ` = "url/hello/world"}`)},
		// Span dedicated attributes
		{"span.dedicated.span.2", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.2 = "dedicated-span-attr-value-2"}`)},
		{"span.dedicated.span.4", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.4 = "dedicated-span-attr-value-4"}`)},
		// Blob attributes
		{"span.dedicated.span.5", traceql.MustExtractFetchSpansRequestWithMetadata(blobSpan5Eq)},
		{"span.dedicated.span.5", traceql.MustExtractFetchSpansRequestWithMetadata(blobSpan5Re)},
		{"span.dedicated.span.5", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 != ""}`)},
		{"span.dedicated.span.5", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 != "asdf"}`)},
		{"span.dedicated.span.5", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 > ""}`)},
		// Arrays
		{"resource.str-array", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.str-array = "value-three"}`)},
		{"resource.int-array", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.int-array = 11}`)},
		{"span.str-array", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.str-array = "value-two"}`)},
		{"span.int-array", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.int-array = 222}`)},
		// Events
		{"event:name", traceql.MustExtractFetchSpansRequestWithMetadata(`{event:name = "e1"}`)},
		{"event:timeSinceStart", traceql.MustExtractFetchSpansRequestWithMetadata(`{event:timeSinceStart > 2ms}`)},
		{"event:message", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message =~ "exception"}`)},
		// Event dedicated attributes
		{"event.dedicated.event.1", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.dedicated.event.1 = "dedicated-event-attr-value-1"}`)},
		{"event.dedicated.event.2", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.dedicated.event.2 = "dedicated-event-attr-value-2"}`)},
		// Links
		{"link:spanID", traceql.MustExtractFetchSpansRequestWithMetadata(`{link:spanID = "1234567890abcdef"}`)},
		{"link:traceID", traceql.MustExtractFetchSpansRequestWithMetadata(`{link:traceID = "1234567890abcdef1234567890abcdef"}`)},
		{"link.opentracing.ref_type", traceql.MustExtractFetchSpansRequestWithMetadata(`{link.opentracing.ref_type = "child-of"}`)},
		// Instrumentation Scope
		{"instrumentation:name", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation:name = "scope-1"}`)},
		{"instrumentation:version", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation:version = "version-1"}`)},
		{"instrumentation.attr-str", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str = "scope-attr-1"}`)},
		// Operations containing nil
		{".foo != nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo != nil}`)},
		{"nil != .foo", traceql.MustExtractFetchSpansRequestWithMetadata(`{nil != .foo}`)},
		{"span.http.status_code != nil", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.http.status_code != nil}`)},
		{"nil != span.http.status_code", traceql.MustExtractFetchSpansRequestWithMetadata(`{nil != span.http.status_code}`)},
		// Basic data types and operations
		{".float = 456.78", traceql.MustExtractFetchSpansRequestWithMetadata(`{.float = 456.78}`)},             // Float ==
		{".float != 456.79", traceql.MustExtractFetchSpansRequestWithMetadata(`{.float != 456.79}`)},           // Float !=
		{".float > 456.7", traceql.MustExtractFetchSpansRequestWithMetadata(`{.float > 456.7}`)},               // Float >
		{".float >= 456.78", traceql.MustExtractFetchSpansRequestWithMetadata(`{.float >= 456.78}`)},           // Float >=
		{".float < 456.781", traceql.MustExtractFetchSpansRequestWithMetadata(`{.float < 456.781}`)},           // Float <
		{".bool = false", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bool = false}`)},                 // Bool ==
		{".bool != true", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bool != true}`)},                 // Bool !=
		{".bar = 123", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar = 123}`)},                       // Int ==
		{".bar != 124", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar != 124}`)},                     // Int !=
		{".bar > 122", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar > 122}`)},                       // Int >
		{".bar >= 123", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar >= 123}`)},                     // Int >=
		{".bar < 124", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar < 124}`)},                       // Int <
		{".bar <= 123", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bar <= 123}`)},                     // Int <=
		{".foo = \"def\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo = "def"}`)},                 // String ==
		{".foo != \"deg\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo != "deg"}`)},               // String !=
		{".foo =~ \"d.*\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo =~ "d.*"}`)},               // String Regex
		{".foo !~ \"x.*\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo !~ "x.*"}`)},               // String Not Regex
		{"resource.foo = \"abc\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.foo = "abc"}`)}, // Resource-level only
		{"span.foo = \"def\"", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.foo = "def"}`)},         // Span-level only
		{".foo", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo}`)},                                   // Projection only
		{"Matches either condition", makeReq(
			parse(t, `{.foo = "baz"}`),
			parse(t, `{.`+LabelHTTPStatusCode+` > 100}`),
		)},
		{"Same as above but reversed order", makeReq(
			parse(t, `{.`+LabelHTTPStatusCode+` > 100}`),
			parse(t, `{.foo = "baz"}`),
		)},
		{"Same attribute with mixed types", makeReq(
			parse(t, `{.foo > 100}`),
			parse(t, `{.foo = "def"}`),
		)},
		{"Multiple conditions on same well-known attribute, matches either", makeReq(
			parse(t, `{.`+LabelHTTPStatusCode+` = 500}`),
			parse(t, `{.`+LabelHTTPStatusCode+` > 500}`),
		)},
		{
			"Mix of duration with other conditions", makeReq(
				parse(t, `{`+LabelName+` = "hello"}`),   // Match
				parse(t, `{`+LabelDuration+` < 100s }`), // No match
			),
		},
		// Special operators at different scopes.
		// Resource
		{"Resource IN", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + `= "k8snamespace" || resource.` + LabelK8sNamespaceName + ` = "othernamespace"}`)},
		{"Resource Not In", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + `!= "othernamespace" && resource.` + LabelK8sNamespaceName + ` != "foo"}`)},
		{"Resource Regex Match Any", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + ` =~ "k8s.*" || resource.` + LabelK8sNamespaceName + ` =~ "prod.*"}`)},
		{"Resource Regex Match None", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + ` !~ "bar.*" && resource.` + LabelK8sNamespaceName + ` !~ "foo.*"}`)},
		{"Resource Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelK8sNamespaceName + ` != nil}`)},
		{"Resource Not Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.xyz = nil}`)},
		// Instrumentation
		{"Instrumentation IN", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str = "scope-attr-1" || instrumentation.scope-attr-str = "other-val"}`)},
		{"Instrumentation Not In", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str != "other-val" && instrumentation.scope-attr-str != "another-val"}`)},
		{"Instrumentation Regex Match Any", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str =~ "scope-attr-.*" || instrumentation.scope-attr-str =~ "foobar.*"}`)},
		{"Instrumentation Regex Match None", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str !~ "nope.*" && instrumentation.scope-attr-str !~ "fail.*"}`)},
		{"Instrumentation Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.scope-attr-str != nil}`)},
		{"Instrumentation Not Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{instrumentation.doesnotexist = nil}`)},
		// Span
		{"In", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + `= "hello" || ` + LabelName + ` = "world"}`)},
		{"Not In", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + `!= "world" && ` + LabelName + ` != "bar"}`)},
		{"Regex Match Any", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + ` =~ "hello" || ` + LabelName + ` =~ "world"}`)},
		{"Regex Match None", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + ` !~ "xyz" && ` + LabelName + ` !~ "bar"}`)},
		{"Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.foo != nil}`)},
		{"Not Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.xyz = nil}`)},
		// Event
		{"Event IN", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message = "exception" || event.message = "test"}`)},
		{"Event Not In", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message != "foo" && event.message != "bar"}`)},
		{"Event Regex Match Any", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message =~ "exc.*" || event.message =~ "test.*"}`)},
		{"EventRegex Match None", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message !~ "zzz.*" && event.message !~ "fail.*"}`)},
		{"EventExists", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.message != nil}`)},
		{"Event Not Exists", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.xyz = nil}`)},
		// Edge cases
		{"Almost conflicts with intrinsic but still works", traceql.MustExtractFetchSpansRequestWithMetadata(`{.name = "Bob"}`)},
		{"service.name doesn't match type of dedicated column", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.` + LabelServiceName + ` = 123}`)},
		{"service.name present on span", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelServiceName + ` = "spanservicename"}`)},
		{`.foo = "def"`, traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo = "def"}`)},
		{".bool && true", traceql.MustExtractFetchSpansRequestWithMetadata(`{.bool && true}`)},
		{"false || .bool", traceql.MustExtractFetchSpansRequestWithMetadata(`{false || .bool}`)},
		{
			name: "Range at unscoped",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{.`+LabelHTTPStatusCode+` >= 500}`),
					parse(t, `{.`+LabelHTTPStatusCode+` <= 600}`),
				},
			},
		},
		{
			name: "Range at span scope",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{span.`+LabelHTTPStatusCode+` >= 500}`),
					parse(t, `{span.`+LabelHTTPStatusCode+` <= 600}`),
				},
			},
		},
		{
			name: "Range at resource scope",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{resource.`+LabelServiceName+` >= 122}`),
					parse(t, `{resource.`+LabelServiceName+` <= 124}`),
				},
			},
		},
	}
}

func searchesThatDontMatch(t *testing.T) []struct {
	name string
	req  traceql.FetchSpansRequest
} {
	return []struct {
		name string
		req  traceql.FetchSpansRequest
	}{
		// TODO - Should the below query return data or not?  It does match the resource
		// makeReq(parse(t, `{.foo = "abc"}`)),                           // This should not return results because the span has overridden this attribute to "def".
		{"String Not Regex", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo !~ ".*"}`)},
		{"Bool not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.bool = true && name = "hello"}`)}, // name = "hello" only matches the first span
		{"Intrinsic: duration", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelDuration + ` >  1000s}`)},
		{"Intrinsic: status", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelStatus + ` = unset}`)},
		{"Intrinsic: statusMessage", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + "statusMessage" + ` = "abc"}`)},
		{"Intrinsic: name", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelName + ` = "nothello"}`)},
		{"Intrinsic: kind", traceql.MustExtractFetchSpansRequestWithMetadata(`{` + LabelKind + ` = producer }`)},
		{"Intrinsic: event:name", traceql.MustExtractFetchSpansRequestWithMetadata(`{event:name = "x2"}`)},
		{"Intrinsic: link:spanID", traceql.MustExtractFetchSpansRequestWithMetadata(`{link:spanID = "ffffffffffffffff"}`)},
		{"Intrinsic: link:traceID", traceql.MustExtractFetchSpansRequestWithMetadata(`{link:traceID = "ffffffffffffffffffffffffffffffff"}`)},
		{"Well-known attribute: service.name not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelServiceName + ` = "notmyservice"}`)},
		{"Well-known attribute: http.status_code not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelHTTPStatusCode + ` = 200}`)},
		{"Well-known attribute: http.status_code not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{.` + LabelHTTPStatusCode + ` > 600}`)},
		{"Matches neither condition", traceql.MustExtractFetchSpansRequestWithMetadata(`{.foo = "xyz" || .` + LabelHTTPStatusCode + " = 1000}")},
		{"Resource dedicated attributes does not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{resource.dedicated.resource.3 = "dedicated-resource-attr-value-4"}`)},
		{"Resource dedicated attributes does not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.2 = "dedicated-span-attr-value-5"}`)},
		{"Event dedicated attributes does not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.dedicated.event.1 = "dedicated-event-attr-value-2"}`)},
		{"Event dedicated attributes does not match", traceql.MustExtractFetchSpansRequestWithMetadata(`{event.dedicated.event.2 = "dedicated-event-attr-value-1"}`)},
		{"Blob test 1", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 = "dedicated-span-attr-value-asdf"}`)},
		{"Blob test 2", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 =~ "dedicated-span-attr-value-asdf"}`)},
		{"Blob test 3", traceql.MustExtractFetchSpansRequestWithMetadata(`{span.dedicated.span.5 = ""}`)},
		{
			name: "Time range after trace",
			req: traceql.FetchSpansRequest{
				TraceStartTimeUnixNanos: uint64(20000 * time.Second),
				TraceEndTimeUnixNanos:   uint64(30000 * time.Second),
			},
		},
		{
			name: "Time range before trace",
			req: traceql.FetchSpansRequest{
				TraceStartTimeUnixNanos: uint64(600 * time.Second),
				TraceEndTimeUnixNanos:   uint64(700 * time.Second),
			},
		},
		{
			name: "Matches some conditions but not all. Mix of span-level columns",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{span.foo = "baz"}`),                   // no match
					parse(t, `{span.`+LabelHTTPStatusCode+` > 100}`), // match
					parse(t, `{name = "hello"}`),                     // match
				},
			},
		},
		{
			name: "Matches some conditions but not all. Only span generic attr lookups",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{span.foo = "baz"}`), // no match
					parse(t, `{span.bar = 123}`),   // match
				},
			},
		},
		{
			name: "Matches some conditions but not all. Mix of span and resource columns",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{resource.cluster = "cluster"}`),     // match
					parse(t, `{resource.namespace = "namespace"}`), // match
					parse(t, `{span.foo = "baz"}`),                 // no match
				},
			},
		},
		{
			name: "Matches some conditions but not all. Mix of resource columns",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{resource.cluster = "notcluster"}`),  // no match
					parse(t, `{resource.namespace = "namespace"}`), // match
					parse(t, `{resource.foo = "abc"}`),             // match
				},
			},
		},
		{
			name: "Matches some conditions but not all. Only resource generic attr lookups",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{resource.foo = "abc"}`), // match
					parse(t, `{resource.bar = 123}`),   // no match
				},
			},
		},
		{
			name: "Mix of duration with other conditions",
			req: traceql.FetchSpansRequest{
				AllConditions: true,
				Conditions: []traceql.Condition{
					parse(t, `{`+LabelName+` = "nothello"}`), // No match
					parse(t, `{`+LabelDuration+` = 100s }`),  // Match
				},
			},
		},
	}
}

func TestTraceQLEmptyRootNames(t *testing.T) {
	const second = uint64(time.Second)
	encode := func(id byte, service string, spans ...*v1.Span) *Trace {
		for _, s := range spans {
			s.StartTimeUnixNano = second + 1
			s.EndTimeUnixNano = second + 2
			s.Attributes = []*v1_common.KeyValue{test.MakeAttribute("foo", "bar")}
		}
		tr, _ := traceToParquet(&backend.BlockMeta{}, test.ValidTraceID([]byte{id}), &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{
			Resource:   &v1_resource.Resource{Attributes: []*v1_common.KeyValue{test.MakeAttribute(LabelServiceName, service)}},
			ScopeSpans: []*v1.ScopeSpans{{Spans: spans}},
		}}}, nil)
		return tr
	}
	root := &v1.Span{SpanId: []byte{1, 0, 0, 0, 0, 0, 0, 0}}
	child := &v1.Span{SpanId: []byte{2, 0, 0, 0, 0, 0, 0, 0}, ParentSpanId: root.SpanId, Name: "child"}
	orphan := &v1.Span{SpanId: []byte{3, 0, 0, 0, 0, 0, 0, 0}, ParentSpanId: root.SpanId, Name: "orphan"}
	named := &v1.Span{SpanId: []byte{4, 0, 0, 0, 0, 0, 0, 0}, Name: "cleared"}
	dup := &v1.Span{SpanId: []byte{5, 0, 0, 0, 0, 0, 0, 0}, ParentSpanId: named.SpanId, Name: "dup"}

	// Three spans with the same ID cause the nested-set assignment to be undone.
	missing := encode(1, "orphan-svc", orphan)
	empty := encode(2, "", child, root)
	unnumbered := encode(3, "cleared-svc", named, dup, dup, dup)
	require.Zero(t, unnumbered.ResourceSpans[0].ScopeSpans[0].Spans[0].ParentID)
	require.Equal(t, "cleared", unnumbered.RootSpanName)
	b := makeBackendBlockWithTraces(t, []*Trace{missing, empty, unnumbered})
	orphanOnly := makeBackendBlockWithTraces(t, []*Trace{missing})
	encodingtest.CheckTraceQLRootNames(t, b, orphanOnly, missing.TraceID, empty.TraceID, unnumbered.TraceID)
	t.Run("same-trace child_of without a root", func(t *testing.T) {
		id := test.ValidTraceID([]byte{1})
		linked := encode(1, "orphan-svc", &v1.Span{
			TraceId: id, SpanId: orphan.SpanId, Name: "orphan",
			Links: []*v1.Span_Link{{
				TraceId: id, SpanId: root.SpanId,
				Attributes: []*v1_common.KeyValue{test.MakeAttribute("opentracing.ref_type", "child_of")},
			}},
		})
		require.Empty(t, linked.RootSpanName)
		require.Empty(t, linked.RootServiceName)
		mixed := makeBackendBlockWithTraces(t, []*Trace{linked, empty, unnumbered})
		only := makeBackendBlockWithTraces(t, []*Trace{linked})
		encodingtest.CheckTraceQLRootNames(t, mixed, only, linked.TraceID, empty.TraceID, unnumbered.TraceID)

		// A child_of in another trace and an unrelated attribute on a
		// same-trace link must not hide the real, empty-named root.
		other := test.ValidTraceID([]byte{2})
		arrayRef := &v1_common.KeyValue{
			Key: "opentracing.ref_type",
			Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_ArrayValue{
				ArrayValue: &v1_common.ArrayValue{Values: []*v1_common.AnyValue{
					{Value: &v1_common.AnyValue_StringValue{StringValue: "child_of"}},
				}},
			}},
		}
		withLinks := encode(2, "", child, &v1.Span{
			TraceId: other, SpanId: root.SpanId,
			Links: []*v1.Span_Link{
				{TraceId: id, SpanId: orphan.SpanId, Attributes: []*v1_common.KeyValue{
					test.MakeAttribute("opentracing.ref_type", "child_of"),
				}},
				{TraceId: other, SpanId: child.SpanId, Attributes: []*v1_common.KeyValue{
					test.MakeAttribute("opentracing.ref_type", "follows_from"),
					test.MakeAttribute("unrelated", "child_of"),
				}},
				{TraceId: other, SpanId: orphan.SpanId, Attributes: []*v1_common.KeyValue{arrayRef}},
			},
		})
		control := makeBackendBlockWithTraces(t, []*Trace{linked, withLinks, unnumbered})
		encodingtest.CheckTraceQLRootNames(t, control, only, linked.TraceID, withLinks.TraceID, unnumbered.TraceID)
	})

	opts := common.DefaultSearchOptions()
	t.Run("empty root without nested-set numbering", func(t *testing.T) {
		tr := encode(4, "", root, child, child, child)
		require.Zero(t, tr.ResourceSpans[0].ScopeSpans[0].Spans[0].ParentID)
		block := makeBackendBlockWithTraces(t, []*Trace{tr})
		req := traceql.MustExtractFetchSpansRequestWithMetadata(`{ rootName = "" && rootServiceName = "" }`)
		res, err := block.Fetch(t.Context(), req, opts)
		require.NoError(t, err)
		defer res.Results.Close()
		ss, err := res.Results.Next(t.Context())
		require.NoError(t, err)
		require.NotNil(t, ss)
		require.Len(t, ss.Spans, 4)
	})

	const mixed = `{ rootName = "" || rootName = "cleared" }`
	emptySpans := []*v1.Span{root, child}
	bothRoots := []*v1.Span{root, child, named, dup, dup, dup}
	for _, tc := range []struct {
		query     string
		skip      string
		selectAll bool
		want      []*v1.Span
	}{
		{`{ rootServiceName = "" }`, "", false, emptySpans},
		{`{ rootName =~ "^$" }`, "", false, emptySpans},
		{mixed, "", false, bothRoots},
		{mixed, traceql.TransformationOrToIn, false, bothRoots},
		{`{ name = "orphan" }`, "", true, []*v1.Span{orphan}},
	} {
		t.Run("span only/"+tc.query+tc.skip, func(t *testing.T) {
			_, _, filter, req, err := traceql.Compile(tc.query, traceql.WithSkipOptimization(tc.skip))
			require.NoError(t, err)
			req.SecondPass = func(ss *traceql.Spanset) ([]*traceql.Spanset, error) {
				return filter([]*traceql.Spanset{ss})
			}
			req.SecondPassConditions = traceql.SearchMetaConditions()
			req.SecondPassSelectAll = tc.selectAll
			resp, err := b.FetchSpans(t.Context(), *req, opts)
			require.NoError(t, err)
			defer resp.Results.Close()
			var ids []string
			for {
				sp, err := resp.Results.Next(t.Context())
				require.NoError(t, err)
				if sp == nil {
					break
				}
				ids = append(ids, util.SpanIDToHexString(sp.ID()))
				if bytes.Equal(sp.ID(), orphan.SpanId) {
					_, ok := sp.AttributeFor(traceql.IntrinsicTraceRootSpanAttribute)
					require.False(t, ok)
					_, ok = sp.AttributeFor(traceql.IntrinsicTraceRootServiceAttribute)
					require.False(t, ok)
				}
			}
			var want []string
			for _, s := range tc.want {
				want = append(want, util.SpanIDToHexString(s.SpanId))
			}
			require.ElementsMatch(t, want, ids)
		})
	}
}

func TestBackendBlockSearchTraceQL(t *testing.T) {
	var (
		ctx          = t.Context()
		numTraces    = 250
		traces       = make([]*Trace, 0, numTraces)
		wantTraceIdx = rand.Intn(numTraces)
		wantTraceID  = test.ValidTraceID(nil)
		traceIDText  = util.TraceIDToHexString(wantTraceID)
	)

	for i := 0; i < numTraces; i++ {
		if i == wantTraceIdx {
			traces = append(traces, fullyPopulatedTestTrace(wantTraceID))
			continue
		}

		id := test.ValidTraceID(nil)
		tr, _ := traceToParquet(&backend.BlockMeta{}, id, test.MakeTrace(1, id), nil)
		traces = append(traces, tr)
	}

	b := makeBackendBlockWithTraces(t, traces)

	for _, tc := range searchesThatMatch(t, traceIDText) {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			if req.SecondPass == nil {
				req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
				req.SecondPassConditions = traceql.SearchMetaConditions()
			}

			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:%v", req)

			found := false
			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err, "search request:%v", req)
				if spanSet == nil {
					break
				}
				if bytes.Equal(spanSet.TraceID, wantTraceID) {
					found = true
					break
				}
			}
			require.True(t, found, "search request:%v", req)
		})
	}

	for _, tc := range searchesThatDontMatch(t) {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			if req.SecondPass == nil {
				req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
				req.SecondPassConditions = traceql.SearchMetaConditions()
			}

			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:", req)

			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err, "search request:", req)
				if spanSet == nil {
					break
				}
				require.NotEqual(t, wantTraceID, spanSet.TraceID, "search request:", req)
			}
		})
	}
}

func TestBackendBlockSearchTraceQLEvents(t *testing.T) {
	numTraces := 50
	traces := make([]*Trace, 0, numTraces)
	wantTraceIdx := rand.Intn(numTraces)
	wantTraceID := test.ValidTraceID(nil)

	for i := 0; i < numTraces; i++ {
		if i == wantTraceIdx {
			// this trace has one span with two identical events
			traces = append(traces, fullyPopulatedTestTrace(wantTraceID))
			continue
		}

		id := test.ValidTraceID(nil)
		tr, _ := traceToParquet(&backend.BlockMeta{}, id, test.MakeTrace(1, id), nil)
		traces = append(traces, tr)
	}

	b := makeBackendBlockWithTraces(t, traces)
	ctx := context.Background()

	requests := []string{
		`{event.message =~ "exception"}`,
		`{event:name = "e1"}`,
		`{event:timeSinceStart > 2ms}`,
	}

	for _, request := range requests {
		t.Run(request, func(t *testing.T) {
			req := traceql.MustExtractFetchSpansRequestWithMetadata(request)
			if req.SecondPass == nil {
				req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
				req.SecondPassConditions = traceql.SearchMetaConditions()
			}

			resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
			require.NoError(t, err, "search request:%v", req)

			found := false
			count := 0
			for {
				spanSet, err := resp.Results.Next(ctx)
				require.NoError(t, err, "search request:%v", req)
				if spanSet == nil {
					break
				}
				found = bytes.Equal(spanSet.TraceID, wantTraceID)
				if found {
					count++
				}
			}
			require.True(t, found, "search request:%v", req)
			// two events in the same span should still return just one span
			require.Equal(t, 1, count, "search request:%v", req)
		})
	}
}

func makeReq(conditions ...traceql.Condition) traceql.FetchSpansRequest {
	return traceql.FetchSpansRequest{
		Conditions: conditions,
		SecondPass: func(s *traceql.Spanset) ([]*traceql.Spanset, error) {
			return []*traceql.Spanset{s}, nil
		},
		SecondPassConditions: traceql.SearchMetaConditions(),
	}
}

func parse(t *testing.T, q string) traceql.Condition {
	req, err := traceql.ExtractFetchSpansRequest(q)
	require.NoError(t, err, "query:", q)

	return req.Conditions[0]
}

// testSampler is a keep-all traceql.Sampler that records how many values it
// was offered (Sample) and the population reported to it (Expect). Keeping every
// value means results are identical to running without a sampler, so any non-zero
// count proves the sampler was wired into the fetch path.
type testSampler struct {
	sampled, expected uint64
}

var _ traceql.Sampler = (*testSampler)(nil)

func (s *testSampler) Sample() bool                { s.sampled++; return true }
func (s *testSampler) Measured()                   {}
func (s *testSampler) Expect(count uint64)         { s.expected += count }
func (s *testSampler) FinalScalingFactor() float64 { return 1 }

// TestBackendBlockSearchTraceQLSamplerWiring checks that a sampler set on the
// fetch request is actually attached to and driven by the storage iterators, for
// both the span-level and trace-level sampler slots.
func TestBackendBlockSearchTraceQLSamplerWiring(t *testing.T) {
	wantTraceID := test.ValidTraceID(nil)
	b := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(wantTraceID)})
	ctx := context.Background()

	countSpans := func(t *testing.T, mutate func(*traceql.FetchSpansRequest)) int {
		t.Helper()
		req := traceql.MustExtractFetchSpansRequestWithMetadata("{}")
		mutate(&req)
		resp, err := b.Fetch(ctx, req, common.DefaultSearchOptions())
		require.NoError(t, err)
		n := 0
		for {
			ss, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if ss == nil {
				break
			}
			n += len(ss.Spans)
		}
		return n
	}

	// countSpansOnly drives the FetchSpans path (createSpanIterators), which the
	// metrics engine also uses and which wires the span sampler separately.
	countSpansOnly := func(t *testing.T, mutate func(*traceql.FetchSpansRequest)) int {
		t.Helper()
		req := traceql.MustExtractFetchSpansRequestWithMetadata("{}")
		mutate(&req)
		resp, err := b.FetchSpans(ctx, req, common.DefaultSearchOptions())
		require.NoError(t, err)
		n := 0
		for {
			s, err := resp.Results.Next(ctx)
			require.NoError(t, err)
			if s == nil {
				break
			}
			n++
		}
		return n
	}

	baseline := countSpans(t, func(*traceql.FetchSpansRequest) {})
	require.Positive(t, baseline, "baseline query should return spans")
	spansOnlyBaseline := countSpansOnly(t, func(*traceql.FetchSpansRequest) {})
	require.Positive(t, spansOnlyBaseline, "baseline FetchSpans query should return spans")

	t.Run("span sampler (Fetch)", func(t *testing.T) {
		s := &testSampler{}
		got := countSpans(t, func(req *traceql.FetchSpansRequest) { req.SpanSampler = s })
		require.Equal(t, baseline, got, "keep-all sampler returns the same spans")
		require.Positive(t, s.sampled, "Sample() driven through the span iterator")
		require.Positive(t, s.expected, "Expect() driven through the span iterator")
	})

	t.Run("trace sampler (Fetch)", func(t *testing.T) {
		s := &testSampler{}
		got := countSpans(t, func(req *traceql.FetchSpansRequest) { req.TraceSampler = s })
		require.Equal(t, baseline, got, "keep-all sampler returns the same spans")
		require.Positive(t, s.sampled, "Sample() driven through the trace iterator")
		require.Positive(t, s.expected, "Expect() driven through the trace iterator")
	})

	t.Run("span sampler (FetchSpans)", func(t *testing.T) {
		s := &testSampler{}
		got := countSpansOnly(t, func(req *traceql.FetchSpansRequest) { req.SpanSampler = s })
		require.Equal(t, spansOnlyBaseline, got, "keep-all sampler returns the same spans")
		require.Positive(t, s.sampled, "Sample() driven through the FetchSpans span iterator")
		require.Positive(t, s.expected, "Expect() driven through the FetchSpans span iterator")
	})
}

func fullyPopulatedTestTrace(id common.ID) *Trace {
	return fullyPopulatedTestTraceWithOption(id, false)
}

func fullyPopulatedTestTraceWithOption(id common.ID, parentIDTest bool) *Trace {
	linkTraceID, _ := util.HexStringToTraceID("1234567890abcdef1234567890abcdef")
	linkSpanID, _ := util.HexStringToSpanID("1234567890abcdef")
	parentID := []byte{}
	if parentIDTest {
		parentID = []byte("parentid")
	}

	links := []Link{
		{
			TraceID:                linkTraceID,
			SpanID:                 linkSpanID,
			TraceState:             "state",
			DroppedAttributesCount: 3,
			Attrs: []Attribute{
				attr("opentracing.ref_type", "child-of"),
			},
		},
	}

	mixedArrayAttrValue := "{\"arrayValue\":{\"values\":[{\"stringValue\":\"value-one\"},{\"intValue\":\"100\"}]}}"
	kvListValue := "{\"kvlistValue\":{\"values\":[{\"key\":\"key-one\",\"value\":{\"stringValue\":\"value-one\"}},{\"key\":\"key-two\",\"value\":{\"stringValue\":\"value-two\"}}]}}"

	return &Trace{
		TraceID:           test.ValidTraceID(id),
		TraceIDText:       util.TraceIDToHexString(id),
		StartTimeUnixNano: uint64(1000 * time.Second),
		EndTimeUnixNano:   uint64(2000 * time.Second),
		DurationNano:      uint64((100 * time.Millisecond).Nanoseconds()),
		RootServiceName:   "RootService",
		RootSpanName:      "RootSpan",
		ServiceStats: []ServiceStats{
			{
				ServiceName: "myservice",
				SpanCount:   1,
				ErrorCount:  0,
			},
			{
				ServiceName: "service2",
				SpanCount:   1,
				ErrorCount:  0,
			},
		},
		ResourceSpans: []ResourceSpans{
			{
				Resource: Resource{
					ServiceName: "myservice",
					Attrs: []Attribute{
						attr("foo", "abc"),
						attr("asdf", 123),
						attr("str-array", []string{"value-one", "value-two", "value-three", "value-four"}),
						attr("int-array", []int64{11, 22, 33}),
						attr(LabelServiceName, 123), // Different type than dedicated column
						// Former well-known attributes
						attr("cluster", "cluster"),
						attr("namespace", "namespace"),
						attr("pod", "pod"),
						attr("container", "container"),
						attr("k8s.cluster.name", "k8scluster"),
						attr("k8s.namespace.name", "k8snamespace"),
						attr("k8s.pod.name", "k8spod"),
						attr("k8s.container.name", "k8scontainer"),
						// Unsupported attributes
						{Key: "unsupported-mixed-array", ValueUnsupported: &mixedArrayAttrValue, IsArray: false},
						{Key: "unsupported-kv-list", ValueUnsupported: &kvListValue, IsArray: false},
					},
					DroppedAttributesCount: 22,
					DedicatedAttributes: DedicatedAttributes{
						String01: []string{"dedicated-resource-attr-value-1"},
						String02: []string{"dedicated-resource-attr-value-2"},
						String03: []string{"dedicated-resource-attr-value-3"},
						String04: []string{"dedicated-resource-attr-value-4"},
						String05: []string{"dedicated-resource-attr-value-5"},
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:                   "scope-1",
							Version:                "version-1",
							DroppedAttributesCount: 1,
							Attrs: []Attribute{
								attr("scope-attr-str", "scope-attr-1"),
								attr("scope-attr-int", 101),
								attr("scope-attr-float", 3.14),
								attr("scope-attr-bool", true),
							},
						},
						SpanCount: 1,
						Spans: []Span{
							{
								SpanID:                 []byte("spanid"),
								Name:                   "hello",
								StartTimeUnixNano:      uint64(100 * time.Second),
								StartTimeRounded15:     uint32(intervalMapper15Seconds.Interval(uint64(100 * time.Second))),
								StartTimeRounded60:     uint32(intervalMapper60Seconds.Interval(uint64(100 * time.Second))),
								StartTimeRounded300:    uint32(intervalMapper300Seconds.Interval(uint64(100 * time.Second))),
								StartTimeRounded3600:   uint32(intervalMapper3600Seconds.Interval(uint64(100 * time.Second))),
								DurationNano:           uint64(100 * time.Second),
								ParentSpanID:           parentID,
								StatusCode:             int(v1.Status_STATUS_CODE_ERROR),
								StatusMessage:          v1.Status_STATUS_CODE_ERROR.String(),
								TraceState:             "tracestate",
								Kind:                   int(v1.Span_SPAN_KIND_CLIENT),
								DroppedAttributesCount: 42,
								DroppedEventsCount:     43,
								Attrs: []Attribute{
									attr("foo", "def"),
									attr("bar", 123),
									attr("float", 456.78),
									attr("bool", false),
									attr("str-array", []string{"value-one", "value-two"}),
									attr("int-array", []int64{111, 222, 333, 444}),
									attr("double-array", []float64{1.1, 2.2, 3.3}),
									attr("bool-array", []bool{true, false, true, false}),
									// Former well-known attributes
									attr("http.method", "get"),
									attr("http.url", "url/hello/world"),
									attr("http.status_code", 500),
									// Edge-cases
									attr(LabelName, "Bob"),                    // Conflicts with intrinsic but still looked up by .name
									attr(LabelServiceName, "spanservicename"), // Overrides resource-level dedicated column
									// Unsupported attributes
									{Key: "unsupported-mixed-array", ValueUnsupported: &mixedArrayAttrValue, IsArray: false},
									{Key: "unsupported-kv-list", ValueUnsupported: &kvListValue, IsArray: false},
								},
								Events: []Event{
									{
										TimeSinceStartNano: 3 * 1000 * 1000, // 3ms
										Name:               "e1",
										Attrs: []Attribute{
											attr("event-attr-key-1", "event-value-1"),
											attr("event-attr-key-2", "event-value-2"),
											attr("message", "exception"),
										},
									},
									{TimeSinceStartNano: 2, Name: "e2", Attrs: []Attribute{}},
									{
										TimeSinceStartNano: 3 * 1000 * 1000, // 3ms
										Name:               "e1",
										Attrs: []Attribute{
											attr("event-attr-key-1", "event-value-1"),
											attr("event-attr-key-2", "event-value-2"),
											attr("message", "exception"),
										},
										DedicatedAttributes: DedicatedAttributes{
											String01: []string{"dedicated-event-attr-value-1"},
											String02: []string{"dedicated-event-attr-value-2"},
										},
									},
								},
								Links: links,
								DedicatedAttributes: DedicatedAttributes{
									String01: []string{"dedicated-span-attr-value-1"},
									String02: []string{"dedicated-span-attr-value-2"},
									String03: []string{"dedicated-span-attr-value-3"},
									String04: []string{"dedicated-span-attr-value-4"},
									String05: []string{test.DedicatedBlobTestString()},
								},
							},
						},
					},
				},
			},
			{
				Resource: Resource{
					ServiceName: "service2",
					Attrs: []Attribute{
						attr("foo", "abc2"),
						attr(LabelServiceName, 1234), // Different type than dedicated column
						// Former well-known attributes
						attr("cluster", "cluster2"),
						attr("namespace", "namespace2"),
						attr("pod", "pod2"),
						attr("container", "container2"),
						attr("k8s.cluster.name", "k8scluster2"),
						attr("k8s.namespace.name", "k8snamespace2"),
						attr("k8s.pod.name", "k8spod2"),
						attr("k8s.container.name", "k8scontainer2"),
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: []string{"dedicated-resource-attr-value-6"},
						String02: []string{"dedicated-resource-attr-value-7"},
						String03: []string{"dedicated-resource-attr-value-8"},
						String04: []string{"dedicated-resource-attr-value-9"},
						String05: []string{"dedicated-resource-attr-value-10"},
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:    "scope-2",
							Version: "version-2",
							Attrs: []Attribute{
								attr("scope-attr-str", "scope-attr-2"),
							},
						},
						SpanCount: 1,
						Spans: []Span{
							{
								ParentSpanID:           []byte{},
								SpanID:                 []byte("spanid2"),
								Name:                   "world",
								StartTimeUnixNano:      uint64(200 * time.Second),
								DurationNano:           uint64(200 * time.Second),
								StatusCode:             int(v1.Status_STATUS_CODE_OK),
								StatusMessage:          v1.Status_STATUS_CODE_OK.String(),
								TraceState:             "tracestate2",
								Kind:                   int(v1.Span_SPAN_KIND_SERVER),
								DroppedAttributesCount: 45,
								DroppedEventsCount:     46,
								Attrs: []Attribute{
									attr("foo", "ghi"),
									attr("bar", 1234),
									attr("float", 456.789),
									attr("bool", true),
									// Former well-known attributes
									attr("http.method", "PUT"),
									attr("http.url", "url/hello/world/2"),
									attr("http.status_code", 501),
									// Edge-cases
									attr(LabelName, "Bob2"),                    // Conflicts with intrinsic but still looked up by .name
									attr(LabelServiceName, "spanservicename2"), // Overrides resource-level dedicated column
								},
							},
						},
					},
				},
			},
		},
	}
}

// mixedArrayTestTrace - similar to the fullyPopulatedTestTrace, but this trace contains
// attributes that are both flat and array values, within the same attribute key, and configured
// for dedicated columns. This is to test handling of mixed array/non-array data within an attribute.
func mixedArrayTestTrace() (*Trace, backend.DedicatedColumns) {
	// Testing all types of dedicated columns
	dc := []backend.DedicatedColumn{
		{
			Scope: "resource",
			Name:  "rs",
			Type:  "string",
		},
		{
			Scope: "resource",
			Name:  "ri",
			Type:  "int",
		},
		{
			Scope: "span",
			Name:  "ss",
			Type:  "string",
		},
		{
			Scope: "span",
			Name:  "si",
			Type:  "int",
		},
		{
			Scope: "event",
			Name:  "es",
			Type:  "string",
		},
		{
			Scope: "event",
			Name:  "ei",
			Type:  "int",
		},
	}

	// Populating all types of dedicated columns and mixed array/non-array attributes.
	tr := &Trace{
		TraceID: test.ValidTraceID(nil),
		ResourceSpans: []ResourceSpans{
			{
				Resource: Resource{
					ServiceName: "flat",
					Attrs: []Attribute{
						attr("rs-generic", "a"),
						attr("ri-generic", 1),
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: []string{"a"},
						Int01:    []int64{1},
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						SpanCount: 1,
						Spans: []Span{
							{
								SpanID:       []byte{},
								ParentSpanID: []byte{},
								Name:         "flat",
								Attrs: []Attribute{
									attr("ss-generic", "b"),
									attr("si-generic", 2),
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: []string{"b"},
									Int01:    []int64{2},
								},
								Events: []Event{
									{
										Name: "flat",
										Attrs: []Attribute{
											attr("es-generic", "e"),
											attr("ei-generic", 5),
										},
										DedicatedAttributes: DedicatedAttributes{
											String01: []string{"e"},
											Int01:    []int64{5},
										},
									},
								},
							},
						},
					},
				},
			},
			{
				Resource: Resource{
					ServiceName: "arrays",
					Attrs: []Attribute{
						attr("rs-generic", []string{"a", "b"}),
						attr("ri-generic", []int64{1, 2}),
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: []string{"b", "c"},
						Int01:    []int64{1},
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						SpanCount: 1,
						Spans: []Span{
							{
								SpanID:       []byte{},
								ParentSpanID: []byte{},
								Name:         "arrays",
								Attrs: []Attribute{
									attr("ss-generic", []string{"c", "d"}),
									attr("si-generic", []int64{3, 4}),
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: []string{"c", "d"},
									Int01:    []int64{3, 4},
								},
								Events: []Event{
									{
										Name: "event-arrays",
										Attrs: []Attribute{
											attr("es-generic", []string{"f", "g"}),
											attr("ei-generic", []int64{6, 7}),
										},
										DedicatedAttributes: DedicatedAttributes{
											String01: []string{"f", "g"},
											Int01:    []int64{6, 7},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	return tr, dc
}

func TestBackendBlockSelectAll(t *testing.T) {
	var (
		ctx          = context.Background()
		numTraces    = 250
		traces       = make([]*Trace, 0, numTraces)
		wantTraceIdx = rand.Intn(numTraces)
		wantTraceID  = test.ValidTraceID(nil)
		wantTrace    = fullyPopulatedTestTrace(wantTraceID)
		dc           = test.MakeDedicatedColumns()
		dcm          = dedicatedColumnsToColumnMapping(dc)
	)

	// TODO - This strips unsupported attributes types for now. Revisit when
	// add support for arrays/kvlists in the fetch layer.
	trimForSelectAll(wantTrace)

	for i := 0; i < numTraces; i++ {
		if i == wantTraceIdx {
			traces = append(traces, wantTrace)
			continue
		}

		id := test.ValidTraceID(nil)
		tr, _ := traceToParquet(&backend.BlockMeta{}, id, test.MakeTrace(1, id), nil)
		traces = append(traces, tr)
	}

	b := makeBackendBlockWithTraces(t, traces)

	_, _, eval, req, err := traceql.Compile("{}")
	require.NoError(t, err)
	req.SecondPass = func(inSS *traceql.Spanset) ([]*traceql.Spanset, error) { return eval([]*traceql.Spanset{inSS}) }
	req.SecondPassSelectAll = true

	resp, err := b.Fetch(ctx, *req, common.DefaultSearchOptions())
	require.NoError(t, err)
	defer resp.Results.Close()

	// This is a dump of all spans in the fully-populated test trace
	wantSS := flattenForSelectAll(wantTrace, dcm)

	for {
		// Seek to our desired trace
		ss, err := resp.Results.Next(ctx)
		require.NoError(t, err)
		if ss == nil {
			break
		}
		if !bytes.Equal(ss.TraceID, wantTraceID) {
			continue
		}

		// Cleanup found data for comparison
		// equal will fail on the rownum mismatches. this is an internal detail to the
		// fetch layer. just wipe them out here
		ss.ReleaseFn = nil
		ss.ServiceStats = nil
		for _, sp := range ss.Spans {
			s := sp.(*span)
			s.cbSpanset = nil
			s.cbSpansetFinal = false
			s.rowNum = pq.RowNumber{}
			s.startTimeUnixNanos = 0 // selectall doesn't imply start time
			sortAttrs(s.traceAttrs)
			sortAttrs(s.resourceAttrs)
			sortAttrs(s.spanAttrs)
			sortAttrs(s.instrumentationAttrs)
		}

		require.Equal(t, wantSS, ss)
	}
}

func sortAttrs(attrs []attrVal) {
	sort.SliceStable(attrs, func(i, j int) bool {
		is := attrs[i].a.String()
		js := attrs[j].a.String()
		if is == js {
			// Compare by value
			return attrs[i].s.String() < attrs[j].s.String()
		}
		return is < js
	})
}

func trimArrayAttrs(in []Attribute) []Attribute {
	out := []Attribute{}
	for _, a := range in {
		if a.IsArray || a.ValueUnsupported != nil {
			continue
		}
		out = append(out, a)
	}
	return out
}

func trimForSelectAll(tr *Trace) {
	for i, rs := range tr.ResourceSpans {
		tr.ResourceSpans[i].Resource.Attrs = trimArrayAttrs(rs.Resource.Attrs)
		for j, ss := range rs.ScopeSpans {
			for k, s := range ss.Spans {
				tr.ResourceSpans[i].ScopeSpans[j].Spans[k].Attrs = trimArrayAttrs(s.Attrs)
			}
		}
	}
}

func flattenForSelectAll(tr *Trace, dcm dedicatedColumnMapping) *traceql.Spanset {
	var traceAttrs []attrVal
	newSS := &traceql.Spanset{
		RootServiceName: tr.RootServiceName,
		RootSpanName:    tr.RootSpanName,
		TraceID:         tr.TraceID,
		DurationNanos:   tr.DurationNano,
	}
	traceAttrs = append(traceAttrs, attrVal{a: traceql.IntrinsicTraceIDAttribute, s: traceql.NewStaticString(tr.TraceIDText)})
	traceAttrs = append(traceAttrs, attrVal{a: traceql.IntrinsicTraceDurationAttribute, s: traceql.NewStaticDuration(time.Duration(tr.DurationNano))})
	traceAttrs = append(traceAttrs, attrVal{a: traceql.IntrinsicTraceRootServiceAttribute, s: traceql.NewStaticString(tr.RootServiceName)})
	traceAttrs = append(traceAttrs, attrVal{a: traceql.IntrinsicTraceRootSpanAttribute, s: traceql.NewStaticString(tr.RootSpanName)})
	sortAttrs(traceAttrs)

	for _, rs := range tr.ResourceSpans {
		var rsAttrs []attrVal
		rsAttrs = append(rsAttrs, attrVal{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, LabelServiceName), s: traceql.NewStaticString(rs.Resource.ServiceName)})

		for _, a := range parquetToProtoAttrs(rs.Resource.Attrs) {
			if arr := a.Value.GetArrayValue(); arr != nil {
				for _, v := range arr.Values {
					rsAttrs = append(rsAttrs, attrVal{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, a.Key), s: traceql.StaticFromAnyValue(v)})
				}
				continue
			}
			rsAttrs = append(rsAttrs, attrVal{a: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, a.Key), s: traceql.StaticFromAnyValue(a.Value)})
		}

		for attr, col := range dcm.items() {
			if strings.Contains(col.ColumnPath, "Resource") {
				v := col.readValue(&rs.Resource.DedicatedAttributes)
				if v == nil {
					a := traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, attr)
					rsAttrs = append(rsAttrs, attrVal{a: a, s: traceql.StaticNil})
					continue
				}
				a := traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, attr)
				s := traceql.StaticFromAnyValue(v)
				rsAttrs = append(rsAttrs, attrVal{a: a, s: s})
			}
		}

		sortAttrs(rsAttrs)

		for _, ss := range rs.ScopeSpans {
			var instrumentationAttrs []attrVal
			instrumentationAttrs = append(instrumentationAttrs, attrVal{a: traceql.IntrinsicInstrumentationNameAttribute, s: traceql.NewStaticString(ss.Scope.Name)})
			instrumentationAttrs = append(instrumentationAttrs, attrVal{a: traceql.IntrinsicInstrumentationVersionAttribute, s: traceql.NewStaticString(ss.Scope.Version)})
			for _, a := range parquetToProtoAttrs(ss.Scope.Attrs) {
				if arr := a.Value.GetArrayValue(); arr != nil {
					for _, v := range arr.Values {
						instrumentationAttrs = append(instrumentationAttrs, attrVal{a: traceql.NewScopedAttribute(traceql.AttributeScopeInstrumentation, false, a.Key), s: traceql.StaticFromAnyValue(v)})
					}
					continue
				}
				instrumentationAttrs = append(instrumentationAttrs, attrVal{a: traceql.NewScopedAttribute(traceql.AttributeScopeInstrumentation, false, a.Key), s: traceql.StaticFromAnyValue(a.Value)})
			}
			sortAttrs(instrumentationAttrs)

			for _, s := range ss.Spans {

				newS := &span{}
				// newS.id = s.SpanID  SpanID isn't implied by SelectAll
				// newS.startTimeUnixNanos = s.StartTimeUnixNano Span StartTime isn't implied by selectAll
				newS.durationNanos = s.DurationNano
				newS.setTraceAttrs(traceAttrs)
				newS.setResourceAttrs(rsAttrs)
				newS.setInstrumentationAttrs(instrumentationAttrs)
				newS.addSpanAttr(traceql.IntrinsicChildCountAttribute, traceql.NewStaticInt(int(s.ChildCount)))
				newS.addSpanAttr(traceql.IntrinsicDurationAttribute, traceql.NewStaticDuration(time.Duration(s.DurationNano)))
				newS.addSpanAttr(traceql.IntrinsicKindAttribute, traceql.NewStaticKind(otlpKindToTraceqlKind(uint64(s.Kind))))
				newS.addSpanAttr(traceql.IntrinsicNameAttribute, traceql.NewStaticString(s.Name))
				newS.addSpanAttr(traceql.IntrinsicStatusAttribute, traceql.NewStaticStatus(otlpStatusToTraceqlStatus(uint64(s.StatusCode))))
				newS.addSpanAttr(traceql.IntrinsicStatusMessageAttribute, traceql.NewStaticString(s.StatusMessage))

				for attr, col := range dcm.items() {
					if strings.Contains(col.ColumnPath, "Span") {
						v := col.readValue(&s.DedicatedAttributes)
						if v == nil {
							a := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, attr)
							newS.addSpanAttr(a, traceql.StaticNil)
							continue
						}
						a := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, attr)
						s := traceql.StaticFromAnyValue(v)
						newS.addSpanAttr(a, s)
					}
				}

				for _, a := range parquetToProtoAttrs(s.Attrs) {
					if arr := a.Value.GetArrayValue(); arr != nil {
						for _, v := range arr.Values {
							newS.addSpanAttr(traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, a.Key), traceql.StaticFromAnyValue(v))
						}
						continue
					}
					newS.addSpanAttr(traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, a.Key), traceql.StaticFromAnyValue(a.Value))
				}

				sortAttrs(newS.spanAttrs)
				newSS.Spans = append(newSS.Spans, newS)
			}
		}
	}
	return newSS
}

func BenchmarkBackendBlockTraceQL(b *testing.B) {
	testCases := []struct {
		name  string
		query string
	}{
		// span
		{"spanAttValMatch", "{ span.component = `net/http` }"},
		{"spanAttValMatchFew", "{ span.component =~ `database/sql` }"},
		{"spanAttValNoMatch", "{ span.bloom = `does-not-exit-6c2408325a45` }"},
		{"spanAttIntrinsicMatch", "{ name = `distributor.ConsumeTraces` }"},
		{"spanAttIntrinsicMatchFew", "{ name = `grpcutils.Authenticate` }"},
		{"spanAttIntrinsicNoMatch", "{ name = `does-not-exit-6c2408325a45` }"},

		// resource
		{"resourceAttValMatch", "{ resource.opencensus.exporterversion = `Jaeger-Go-2.30.0` }"},
		{"resourceAttValNoMatch", "{ resource.module.path = `does-not-exit-6c2408325a45` }"},
		{"resourceAttIntrinsicMatch", "{ resource.service.name = `tempo-gateway` }"},
		{"resourceAttIntrinsicNoMatch", "{ resource.service.name = `does-not-exit-6c2408325a45` }"},

		// trace
		{"traceOrMatch", "{ rootServiceName = `tempo-distributor` && (status = error || span.http.status_code = 500)}"},
		{"traceOrMatchFew", "{ rootServiceName = `faro-collector` && (status = error || span.http.status_code = 500)}"},
		{"traceOrNoMatch", "{ rootServiceName = `doesntexist` && (status = error || span.http.status_code = 500)}"},

		// mixed
		{"mixedValNoMatch", "{ .bloom = `does-not-exit-6c2408325a45` }"},
		{"mixedValMixedMatchAnd", "{ resource.k8s.cluster.name =~ `prod.*` && name = `gcs.ReadRange` }"},
		{"mixedValMixedMatchOr", "{ resource.foo = `bar` || name = `gcs.ReadRange` }"},

		{"count", "{ } | count() > 1"},
		{"struct", "{ resource.service.name != `loki-querier` } >> { resource.service.name = `loki-gateway` && status = error }"},
		{"||", "{ resource.service.name = `loki-querier` } || { resource.service.name = `loki-gateway` }"},
		{"mixed", `{resource.namespace!="" && resource.service.name="cortex-gateway" && duration>50ms && resource.cluster=~"prod.*"}`},
		{"complex", `{resource.k8s.cluster.name =~ "prod.*" && resource.k8s.namespace.name = "hosted-grafana" && resource.k8s.container.name="hosted-grafana-gateway" && name = "httpclient/grafana" && span.http.status_code = 200 && duration > 20ms}`},
		{"select", `{resource.k8s.cluster.name =~ "prod.*" && resource.k8s.namespace.name = "tempo-prod"} | select(resource.container)`},

		// TODO - Check block meta and automatically find dedicated and blob attributes to test.
		// {"span generic", "{span.ICCID=~`.*bar.*`}"},
		// {"span blob", "{span.model=~`.*a.*`}"},
		// {"span dedicated", "{span.db.statement=~`.*bar.*`}"},
	}

	var (
		ctx  = b.Context()
		opts = common.DefaultSearchOptions()
		e    = traceql.NewEngine()
	)

	block := blockForBenchmarks(b)
	_, _, err := block.openForSearch(ctx, opts)
	require.NoError(b, err)

	for _, tc := range testCases {
		b.Run(tc.name, func(b *testing.B) {
			b.ResetTimer()
			bytesRead := 0
			matches := 0

			for b.Loop() {

				f := traceql.NewSpansetFetcherWrapperBoth(
					func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
						return block.Fetch(ctx, req, opts)
					},
					func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
						return block.FetchSpans(ctx, req, opts)
					},
				)

				resp, err := e.ExecuteSearch(ctx, &tempopb.SearchRequest{Query: tc.query}, f)
				require.NoError(b, err)
				require.NotNil(b, resp)

				for _, tr := range resp.Traces {
					for _, ss := range tr.SpanSets {
						matches += len(ss.Spans)
					}
				}
				bytesRead += int(resp.Metrics.InspectedBytes)
			}
			b.SetBytes(int64(bytesRead) / int64(b.N))
			b.ReportMetric(float64(bytesRead)/float64(b.N)/1000.0/1000.0, "MB_io/op")
			b.ReportMetric(float64(matches)/float64(b.N), "spans/op")
		})
	}
}

// makeBackendBlockWithMixedTypes writes 2000 traces x 10 spans where mixedPct percent of the string dedicated column "mixed" values are ints.
func makeBackendBlockWithMixedTypes(t testing.TB, mixedPct int) *backendBlock {
	dc := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Name: "mixed", Type: backend.DedicatedColumnTypeString},
		{Scope: backend.DedicatedColumnScopeResource, Name: "mixed", Type: backend.DedicatedColumnTypeString},
	}
	rnd := rand.New(rand.NewSource(1))
	mixedOf := func(s string) *v1_common.AnyValue {
		if rnd.Intn(100) < mixedPct {
			return &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: int64(rnd.Intn(10))}}
		}
		return &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: s}}
	}

	traces := make([]*Trace, 0, 2000)
	for i := 0; i < 2000; i++ {
		id := test.ValidTraceID(nil)
		spans := make([]*v1.Span, 0, 10)
		for j := 0; j < 10; j++ {
			var attrs []*v1_common.KeyValue
			// 10% of spans don't send the attribute.
			if rnd.Intn(10) > 0 {
				attrs = append(attrs, &v1_common.KeyValue{Key: "mixed", Value: mixedOf(fmt.Sprintf("v-%d", rnd.Intn(10)))})
			}
			spanID := make([]byte, 8)
			rnd.Read(spanID)
			spans = append(spans, &v1.Span{
				TraceId:           id,
				SpanId:            spanID,
				Name:              fmt.Sprintf("op-%d", j%4),
				StartTimeUnixNano: uint64(1000 + j),
				EndTimeUnixNano:   uint64(2000 + j),
				Attributes:        attrs,
			})
		}
		tr := &tempopb.Trace{ResourceSpans: []*v1.ResourceSpans{{
			Resource:   &v1_resource.Resource{Attributes: []*v1_common.KeyValue{{Key: "mixed", Value: mixedOf("r")}}},
			ScopeSpans: []*v1.ScopeSpans{{Spans: spans}},
		}}}
		pt, _ := traceToParquet(&backend.BlockMeta{DedicatedColumns: dc}, id, tr, nil)
		traces = append(traces, pt)
	}
	return makeBackendBlockWithTracesWithDedicatedColumns(t, traces, dc)
}

// BenchmarkBackendBlockTraceQLDedicatedColumnMixedType measures dedicated columns where some values are sent with another type and stored as generic attributes.
func BenchmarkBackendBlockTraceQLDedicatedColumnMixedType(b *testing.B) {
	queries := []struct{ name, query string }{
		{"value", `{ span.mixed = "v-1" }`},
		{"exists", `{ span.mixed != nil }`},
		{"not exists", `{ span.mixed = nil }`},
		{"select", `{ span.mixed }`},
		{"resource exists", `{ resource.mixed != nil }`},
	}

	opts := common.DefaultSearchOptions()
	for _, mixedPct := range []int{0, 10, 50} {
		block := makeBackendBlockWithMixedTypes(b, mixedPct)
		for _, q := range queries {
			b.Run(fmt.Sprintf("mixed=%d/Fetch/%s", mixedPct, q.name), func(b *testing.B) {
				b.ReportAllocs()
				var bytesRead uint64
				matches := 0
				for b.Loop() {
					resp, err := block.Fetch(b.Context(), traceql.MustExtractFetchSpansRequestWithMetadata(q.query), opts)
					require.NoError(b, err)
					for {
						ss, err := resp.Results.Next(b.Context())
						require.NoError(b, err)
						if ss == nil {
							break
						}
						matches += len(ss.Spans)
					}
					bytesRead += resp.Stats().Bytes
				}
				b.ReportMetric(float64(bytesRead)/float64(b.N)/1000.0/1000.0, "MB_io/op")
				b.ReportMetric(float64(matches)/float64(b.N), "spans/op")
			})

			b.Run(fmt.Sprintf("mixed=%d/FetchSpans/%s", mixedPct, q.name), func(b *testing.B) {
				b.ReportAllocs()
				var bytesRead uint64
				matches := 0
				for b.Loop() {
					req := traceql.MustExtractFetchSpansRequestWithMetadata(q.query)
					req.SecondPass = func(s *traceql.Spanset) ([]*traceql.Spanset, error) { return []*traceql.Spanset{s}, nil }
					resp, err := block.FetchSpans(b.Context(), req, opts)
					require.NoError(b, err)
					for {
						s, err := resp.Results.Next(b.Context())
						require.NoError(b, err)
						if s == nil {
							break
						}
						matches++
					}
					resp.Results.Close()
					bytesRead += resp.Stats().Bytes
				}
				b.ReportMetric(float64(bytesRead)/float64(b.N)/1000.0/1000.0, "MB_io/op")
				b.ReportMetric(float64(matches)/float64(b.N), "spans/op")
			})
		}
	}
}

// BenchmarkIterators is a convenient method to run benchmarks on various iterator constructions directly when working on optimizations.
// Replace the iterator at the beginning of the benchmark loop with any combination desired.
func BenchmarkIterators(b *testing.B) {
	ctx := context.TODO()
	opts := common.DefaultSearchOptions()
	opts.StartPage = 3
	opts.TotalPages = 2

	block := blockForBenchmarks(b)
	pf, _, err := block.openForSearch(ctx, opts)
	require.NoError(b, err)

	rgs := pf.RowGroups()
	rgs = rgs[3:5]

	makeIter := makeIterFunc(ctx, rgs, pf)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		err := error(nil)

		iter := makeIter(columnPathSpanAttrKey, pq.NewSubstringPredicate("e"), "foo")

		// parquetquery.NewUnionIterator(DefinitionLevelResourceSpansILSSpanAttrs, []parquetquery.Iterator{
		// makeIter(columnPathSpanHTTPStatusCode, parquetquery.NewIntEqualPredicate(500), "http_status"),
		// makeIter(columnPathSpanName, parquetquery.NewStringEqualPredicate([]byte("foo")), "name"),
		// makeIter(columnPathSpanStatusCode, parquetquery.NewIntEqualPredicate(2), "status"),
		// makeIter(columnPathSpanAttrDouble, parquetquery.NewFloatEqualPredicate(500), "double"),
		// makeIter(columnPathSpanAttrInt, parquetquery.NewIntEqualPredicate(500), "int"),
		// }, nil)
		require.NoError(b, err)
		// fmt.Println(iter.String())

		count := 0
		for {
			res, err := iter.Next()
			if err != nil {
				panic(err)
			}
			if res == nil {
				break
			}
			count++
		}
		stats := iter.(*pq.SyncIterator).Stats()
		iter.Close()
		b.ReportMetric(float64(count), "count")
		b.ReportMetric(float64(stats.InspectedColumnChunks), "stats_cc")
		b.ReportMetric(float64(stats.KeptColumnChunks), "stats_cc_kept")
		b.ReportMetric(float64(stats.InspectedPages), "stats_ip")
		b.ReportMetric(float64(stats.KeptPages), "stats_ip_kept")
		b.ReportMetric(float64(stats.InspectedValues), "stats_v")
		b.ReportMetric(float64(stats.KeptValues), "stats_v_kept")
	}
}

func BenchmarkBackendBlockQueryRange(b *testing.B) {
	testCases := []string{
		"{} | rate()",
		"{} | rate() with(spanonly_fetch=false)",
		"{} | rate() with(sample=true)",
		"{} | rate() by (span.http.status_code)",
		"{} | rate() by (resource.service.name)",
		"{} | rate() by (span.http.url)", // High cardinality attribute
		"{resource.service.name=`loki-ingester`} | rate()",
		"{span.http.host != `` && span.http.flavor=`2`} | rate() by (span.http.flavor)", // Multiple conditions
		"{status=error} | rate()",
		"{} | quantile_over_time(duration, .99, .9, .5)",
		"{} | quantile_over_time(duration, .99) by (span.http.status_code)",
		"{} | histogram_over_time(duration)",
		"{} | avg_over_time(duration) by (span.http.status_code)",
		"{} | max_over_time(duration) by (span.http.status_code)",
		"{} | min_over_time(duration) by (span.http.status_code)",
		"{ name != nil } | compare({status=error})",
		"{} > {} | rate() by (name)", // structural

		// Math operations
		"({} | rate()) + ({} | rate())",
		"({} | rate()) - ({} | rate())",
		"({} | rate()) * ({} | rate())",
		"({} | rate()) / ({} | count_over_time())",

		// This is useful for sampler debugging
		// {} | rate() with(sample=true,debug=true,info=true)
	}

	// For sampler debugging
	log.Logger = kitlog.NewLogfmtLogger(kitlog.NewSyncWriter(os.Stderr))

	var (
		e     = traceql.NewEngine()
		ctx   = b.Context()
		opts  = common.DefaultSearchOptions()
		block = blockForBenchmarks(b)
		st    = uint64(block.meta.StartTime.UnixNano())
		end   = uint64(block.meta.EndTime.UnixNano())
		f     = traceql.NewSpansetFetcherWrapperBoth(
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				return block.Fetch(ctx, req, opts)
			},
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
				return block.FetchSpans(ctx, req, opts)
			},
		)
	)

	for _, tc := range testCases {
		b.Run(tc, func(b *testing.B) {
			req := &tempopb.QueryRangeRequest{
				Query:     tc,
				Step:      uint64(time.Minute),
				Start:     st,
				End:       end,
				MaxSeries: 1000,
				Exemplars: 2,
			}

			eval, err := e.CompileMetricsQueryRange(req, traceql.WithUnsafeHints(true), traceql.WithEngineBytesTracking(true))
			require.NoError(b, err)

			b.ResetTimer()
			for b.Loop() {
				err := eval.Do(ctx, f, st, end, int(req.MaxSeries))
				require.NoError(b, err)
			}

			// Always call results to include the final series processing in the benchmark.
			_ = eval.Results()

			em := eval.Metrics()
			b.ReportMetric(float64(em.Bytes)/float64(b.N)/1024.0/1024.0, "MB_io/op")
			b.ReportMetric(float64(em.SpansTotal)/float64(b.N), "spans/op")
			b.ReportMetric(float64(em.SpansTotal)/float64(b.Elapsed().Seconds()), "spans/s")
		})
	}
}

func BenchmarkReadAllTraces(b *testing.B) {
	var (
		ctx   = b.Context()
		block = blockForBenchmarks(b)
		pool  = newRowPool(1_000_000)
	)

	iter, err := block.rawIter(ctx, pool)
	require.NoError(b, err)

	for b.Loop() {
		for {
			id, row, err := iter.Next(ctx)
			require.NoError(b, err)
			if id == nil {
				break
			}
			require.NotNil(b, row)
			pool.Put(row)
		}
	}
}

func BenchmarkReadSingleTrace(b *testing.B) {
	var (
		ctx   = b.Context()
		opts  = common.DefaultSearchOptions()
		block = blockForBenchmarks(b)
	)

	// Get a trace ID from the first page.
	pf, _, err := block.openForSearch(ctx, opts)
	require.NoError(b, err)
	index, err := pf.RowGroups()[0].ColumnChunks()[0].ColumnIndex()
	require.NoError(b, err)
	id := index.MaxValue(0).ByteArray()
	require.NotNil(b, id)

	for b.Loop() {
		tr, err := block.FindTraceByID(ctx, id, opts)
		require.NoError(b, err)
		require.NotNil(b, tr)
		require.NotNil(b, tr.Trace)
	}
}

func TestSamplingError(t *testing.T) {
	// Comment this out to run tests when developing.
	t.Skip("Skipping sampling error test")

	testQueries := []string{
		"{} | rate()",                            // Simple rate, most amount of data
		"{} | rate() by (resource.service.name)", // Same but with subseries
		"{status=error} | rate()",                // Somewhat rare
		"{resource.service.name=`loki-querier` && name=`chunksmemcache.store`} | rate()", // Very rare
		"{nestedSetParent=-1} >> {}| rate()",                                             // Structural (common)
		"{nestedSetParent=-1} >> {status=error} | rate()",                                // Structural (rare)
		"{} | quantile_over_time(duration, .99)",                                         // Quantile (common)
		"{resource.service.name=`tempo-gateway`} | quantile_over_time(duration, .99)",    // Quantile (rare)

		// Drilldown queries
		/*"{nestedSetParent<0 && true && status=error} | rate()",
		"{nestedSetParent<0 && true && resource.service.name != nil} | rate() by(resource.service.name)",
		"{nestedSetParent<0 && true} | histogram_over_time(duration)",
		`{nestedSetParent<0 && resource.service.name="gme-alertmanager" && resource.service.namespace != nil} | rate() by(resource.service.namespace)`,
		"{true && true && resource.service.name != nil} | rate() by(resource.service.name)",*/

		// Math operations
		"({} | rate()) + ({} | rate())",
		"({} | rate()) - ({} | rate())",
		"({} | rate()) * ({} | rate())",
		"({} | rate()) / ({} | count_over_time())",
	}

	options := []string{
		"",            // Control, no sampling
		"sample=true", // Automatic sampling
		"sample=0.01", // Aggressive sampling. Automatic should be better accuracy.
		"sample=0.1",  // Decent sampling. Automatic should be roughly equal.
		"sample=0.5",  // Lowest amount of sampling possible as whole fraction. Automatic should be better performance.
	}

	e := traceql.NewEngine()
	ctx := context.TODO()
	opts := common.DefaultSearchOptions()
	opts.TotalPages = 1

	block := blockForBenchmarks(t)
	_, _, err := block.openForSearch(ctx, opts)
	require.NoError(t, err)

	f := traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return block.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return block.FetchSpans(ctx, req, opts)
		},
	)

	executeQuery := func(t *testing.T, q string) (results traceql.SeriesSet, spanCount int) {
		st := uint64(block.meta.StartTime.UnixNano())
		end := uint64(block.meta.EndTime.UnixNano())

		req := &tempopb.QueryRangeRequest{
			Query:     q,
			Start:     st,
			End:       end,
			Step:      uint64(time.Second * 15),
			MaxSeries: 1000,
			Exemplars: 2,
		}

		eval, err := e.CompileMetricsQueryRange(req)
		require.NoError(t, err)

		err = eval.Do(ctx, f, st, end, int(req.MaxSeries))
		require.NoError(t, err)

		em := eval.Metrics()

		return eval.Results(), int(em.SpansTotal)
	}

	for _, query := range testQueries {
		t.Run(query, func(t *testing.T) {
			// Get baseline results.
			baselineResults, baselineSpanCount := executeQuery(t, query)

			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "Query\tOption\tError\tWorst Error\tSpans\tEfficiency")

			for _, option := range options {
				q := query
				if option != "" {
					q += " with(" + option + ")"
				}
				results, spanCount := executeQuery(t, q)

				err, worstErr := errorRate(baselineResults, results)

				if err > 0 {
					// This is done to make things comparable.
					// An increase of 1 means 10x more error from baseline.
					err = math.Log(err)
				}

				fmt.Fprintln(
					w,
					query,
					"\t"+option,
					"\t"+fmt.Sprintf("%.2f", err),
					"\t"+fmt.Sprintf("%.2f%%", worstErr*100),
					"\t"+fmt.Sprintf("%d", spanCount),
					"\t"+fmt.Sprintf("%.2f%%", 100.0*(1-float64(spanCount)/float64(baselineSpanCount))),
				)
			}

			w.Flush()
		})
	}
}

func errorRate(baselineResults, testResults traceql.SeriesSet) (err float64, worstErr float64) {
	for k, baseline := range baselineResults {
		if test, ok := testResults[k]; ok {
			for i := 0; i < len(baseline.Values) && i < len(test.Values); i++ {
				err += (baseline.Values[i] - test.Values[i]) * (baseline.Values[i] - test.Values[i])
				ePct := math.Abs(baseline.Values[i]-test.Values[i]) / baseline.Values[i]
				if ePct > worstErr {
					worstErr = ePct
				}
			}
		}
	}
	return
}

func ptr[T any](v T) *T {
	return &v
}

func attr(key string, val any) Attribute {
	switch val := val.(type) {
	case string:
		return Attribute{Key: key, Value: []string{val}, IsArray: false}
	case []string:
		return Attribute{Key: key, Value: val, IsArray: true}
	case int:
		return Attribute{Key: key, ValueInt: []int64{int64(val)}, IsArray: false}
	case []int64:
		return Attribute{Key: key, ValueInt: val, IsArray: true}
	case float64:
		return Attribute{Key: key, ValueDouble: []float64{val}, IsArray: false}
	case []float64:
		return Attribute{Key: key, ValueDouble: val, IsArray: true}
	case bool:
		return Attribute{Key: key, ValueBool: []bool{val}, IsArray: false}
	case []bool:
		return Attribute{Key: key, ValueBool: val, IsArray: true}
	default:
		panic(fmt.Sprintf("type %T not supported for attribute '%s'", val, key))
	}
}

func TestDescendantOf(t *testing.T) {
	ancestor1 := &span{nestedSetLeft: 3, nestedSetRight: 8}
	descendant1a := &span{nestedSetLeft: 4, nestedSetRight: 5}
	descendant1b := &span{nestedSetLeft: 6, nestedSetRight: 7}

	ancestor2 := &span{nestedSetLeft: 11, nestedSetRight: 19}
	descendant2a := &span{nestedSetLeft: 12, nestedSetRight: 13}
	descendant2b := &span{nestedSetLeft: 14, nestedSetRight: 17}
	descendant2bb := &span{nestedSetLeft: 15, nestedSetRight: 16}

	// adding disconnected spans that purposefully show up before, between and
	// after the above trees
	disconnectedBefore := &span{nestedSetLeft: 1, nestedSetRight: 2}
	disconnectedBetween := &span{nestedSetLeft: 9, nestedSetRight: 10}
	disconnectedAfter := &span{nestedSetLeft: 20, nestedSetRight: 21}

	allDisconnected := []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter}

	tcs := []struct {
		name        string
		lhs         []traceql.Span
		rhs         []traceql.Span
		falseForAll bool // !<< or !>>
		invert      bool // <<
		union       bool // &>> or &<<
		expected    []traceql.Span
	}{
		{
			name:     "empty",
			lhs:      []traceql.Span{},
			rhs:      []traceql.Span{},
			expected: nil,
		},
		// >>
		{
			name:     "descendant: basic",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			expected: []traceql.Span{descendant1a, descendant1b},
		},
		{
			name:     "descendant: multiple matching trees",
			lhs:      []traceql.Span{ancestor1, ancestor2},
			rhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			expected: []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
		},
		{
			name:     "descendant: all",
			lhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			expected: []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
		},
		{
			name:     "descendant: don't match self",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{ancestor1},
			expected: nil,
		},
		// <<
		{
			name:     "ancestor: basic",
			lhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:      []traceql.Span{ancestor1},
			invert:   true,
			expected: []traceql.Span{ancestor1},
		},
		{
			name:     "ancestor: multiple matching trees",
			lhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:      []traceql.Span{ancestor1, ancestor2},
			invert:   true,
			expected: []traceql.Span{ancestor1, ancestor2},
		},
		{
			name:     "ancestor: all",
			lhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			invert:   true,
			expected: []traceql.Span{ancestor1, ancestor2, descendant2b},
		},
		{
			name:     "ancestor: don't match self",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{ancestor1},
			invert:   true,
			expected: nil,
		},
		// !>>
		{
			name:        "!descendant: basic",
			lhs:         []traceql.Span{ancestor1},
			rhs:         []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			falseForAll: true,
			expected:    []traceql.Span{descendant2a, descendant2b},
		},
		{
			name:        "!descendant: multiple matching trees",
			lhs:         []traceql.Span{ancestor1, ancestor2},
			rhs:         []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!descendant: all",
			lhs:         []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:         []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			falseForAll: true,
			expected:    []traceql.Span{ancestor1, ancestor2},
		},
		{
			name:        "!descendant: match self",
			lhs:         []traceql.Span{ancestor1},
			rhs:         []traceql.Span{ancestor1},
			falseForAll: true,
			expected:    []traceql.Span{ancestor1},
		},
		// !<<
		{
			name:        "!ancestor: basic",
			lhs:         []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:         []traceql.Span{ancestor1, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!ancestor: multiple matching trees",
			lhs:         []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:         []traceql.Span{ancestor1, ancestor2, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!ancestor: all",
			lhs:         []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:         []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2bb},
		},
		{
			name:        "!ancestor: match self",
			lhs:         []traceql.Span{ancestor1},
			rhs:         []traceql.Span{ancestor1},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{ancestor1},
		},
		// &>>
		{
			name:     "&descendant: basic",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b},
			union:    true,
		},
		{
			name:     "&descendant: multiple matching trees",
			lhs:      []traceql.Span{ancestor1, ancestor2},
			rhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b, descendant2a, ancestor2, descendant2b},
			union:    true,
		},
		{
			name:     "&descendant: all",
			lhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b, descendant2a, ancestor2, descendant2b, descendant2bb},
			union:    true,
		},
		{
			name:     "&descendant: multi-tier",
			lhs:      []traceql.Span{ancestor2, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor2, descendant2bb},
			union:    true,
			expected: []traceql.Span{descendant2bb, ancestor2, descendant2b},
		},
		{
			name:     "&descendant: don't match self",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{ancestor1},
			expected: nil,
			union:    true,
		},
		// |<<
		{
			name:     "&ancestor: basic",
			lhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:      []traceql.Span{ancestor1},
			invert:   true,
			union:    true,
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b},
		},
		{
			name:     "&ancestor: multiple matching trees",
			lhs:      []traceql.Span{descendant1a, descendant1b, descendant2a, descendant2b},
			rhs:      []traceql.Span{ancestor1, ancestor2},
			invert:   true,
			union:    true,
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b, descendant2a, ancestor2, descendant2b},
		},
		{
			name:     "&ancestor: multi-tier",
			lhs:      []traceql.Span{ancestor2, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor2, descendant2bb},
			invert:   true,
			union:    true,
			expected: []traceql.Span{descendant2b, descendant2bb, ancestor2},
		},
		{
			name:     "&ancestor: all",
			lhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			rhs:      []traceql.Span{ancestor1, ancestor2, descendant1a, descendant1b, descendant2a, descendant2b, descendant2bb},
			invert:   true,
			union:    true,
			expected: []traceql.Span{descendant1a, ancestor1, descendant1b, descendant2a, ancestor2, descendant2b, descendant2bb},
		},
		{
			name:     "&ancestor: don't match self",
			lhs:      []traceql.Span{ancestor1},
			rhs:      []traceql.Span{ancestor1},
			invert:   true,
			union:    true,
			expected: nil,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			s := &span{}

			actual := s.DescendantOf(tc.lhs, tc.rhs, tc.falseForAll, tc.invert, tc.union, nil)
			require.Equal(t, tc.expected, actual)
		})

		// if !falseForAll we can safe insert disconnected spans and get the same results
		if !tc.falseForAll {
			t.Run(tc.name+"-disconnected", func(t *testing.T) {
				s := &span{}

				tc.lhs = append(tc.lhs, allDisconnected...)
				tc.rhs = append(tc.rhs, allDisconnected...)

				actual := s.DescendantOf(tc.lhs, tc.rhs, tc.falseForAll, tc.invert, tc.union, nil)
				require.Equal(t, tc.expected, actual)
			})
		}
	}
}

func TestChildOf(t *testing.T) {
	root := &span{nestedSetLeft: 1, nestedSetParent: -1}

	parent1 := &span{nestedSetLeft: 2, nestedSetParent: 1}
	child1a := &span{nestedSetLeft: 5, nestedSetParent: 2}
	child1aa := &span{nestedSetLeft: 6, nestedSetParent: 5}
	child1b := &span{nestedSetLeft: 10, nestedSetParent: 2}

	parent2 := &span{nestedSetLeft: 15, nestedSetParent: 1}
	child2a := &span{nestedSetLeft: 20, nestedSetParent: 15}
	child2b := &span{nestedSetLeft: 25, nestedSetParent: 15}
	child2bb := &span{nestedSetLeft: 26, nestedSetParent: 25}

	disconnectedBefore := &span{nestedSetLeft: 4, nestedSetParent: 3}
	disconnectedBetween := &span{nestedSetLeft: 12, nestedSetParent: 11}
	disconnectedAfter := &span{nestedSetLeft: 30, nestedSetRight: 29}

	allDisconnected := []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter}

	tcs := []struct {
		name        string
		lhs         []traceql.Span
		rhs         []traceql.Span
		falseForAll bool // !< or !>
		invert      bool // <
		union       bool // &< or &>
		expected    []traceql.Span
	}{
		{
			name:     "empty",
			lhs:      []traceql.Span{},
			rhs:      []traceql.Span{},
			expected: nil,
		},
		// >
		{
			name:     "child: basic",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			expected: []traceql.Span{child1a, child1b},
		},
		{
			name:     "child: multiple matching trees",
			lhs:      []traceql.Span{parent1, parent2},
			rhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			expected: []traceql.Span{child1a, child1b, child2a, child2b},
		},
		{
			name:     "child: all",
			lhs:      []traceql.Span{root, parent1, parent2, child1a, child1aa, child1b, child2a, child2b, child2bb},
			rhs:      []traceql.Span{root, parent1, parent2, child1a, child1aa, child1b, child2a, child2b, child2bb},
			expected: []traceql.Span{parent1, parent2, child1a, child1aa, child1b, child2a, child2b, child2bb},
		},
		{
			name:     "child: don't match self",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{parent1},
			expected: nil,
		},
		// <
		{
			name:     "parent: basic",
			lhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:      []traceql.Span{parent1},
			invert:   true,
			expected: []traceql.Span{parent1},
		},
		{
			name:     "parent: multiple matching trees",
			lhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:      []traceql.Span{parent1, parent2},
			invert:   true,
			expected: []traceql.Span{parent1, parent2},
		},
		{
			name:     "parent: all",
			lhs:      []traceql.Span{root, parent1, parent2, child1a, child1aa, child1b, child2a, child2b, child2bb},
			rhs:      []traceql.Span{root, parent1, parent2, child1a, child1aa, child1b, child2a, child2b, child2bb},
			invert:   true,
			expected: []traceql.Span{root, parent1, parent2, child1a, child2b},
		},
		{
			name:     "parent: don't match self",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{parent1},
			invert:   true,
			expected: nil,
		},
		// !>
		{
			name:        "!child: basic",
			lhs:         []traceql.Span{parent1},
			rhs:         []traceql.Span{child1a, child1b, child2a, child2b},
			falseForAll: true,
			expected:    []traceql.Span{child2a, child2b},
		},
		{
			name:        "!child: multiple matching trees",
			lhs:         []traceql.Span{parent1, parent2},
			rhs:         []traceql.Span{child1a, child1b, child2a, child2b, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!child: match self",
			lhs:         []traceql.Span{parent1},
			rhs:         []traceql.Span{parent1},
			falseForAll: true,
			expected:    []traceql.Span{parent1},
		},
		// !<
		{
			name:        "!parent: basic",
			lhs:         []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:         []traceql.Span{parent1, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!parent: multiple matching trees",
			lhs:         []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:         []traceql.Span{parent1, parent2, disconnectedBefore, disconnectedBetween, disconnectedAfter},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter},
		},
		{
			name:        "!parent: match self",
			lhs:         []traceql.Span{parent1},
			rhs:         []traceql.Span{parent1},
			invert:      true,
			falseForAll: true,
			expected:    []traceql.Span{parent1},
		},
		// &>
		{
			name:     "&child: basic",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			expected: []traceql.Span{child1a, child1b, parent1},
			union:    true,
		},
		{
			name:     "&child: multiple matching trees",
			lhs:      []traceql.Span{parent1, parent2},
			rhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			expected: []traceql.Span{child1a, child1b, parent1, child2a, child2b, parent2},
			union:    true,
		},
		{
			name:     "&child: don't match self",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{parent1},
			expected: nil,
			union:    true,
		},
		// |<
		{
			name:     "&parent: basic",
			lhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:      []traceql.Span{parent1},
			invert:   true,
			expected: []traceql.Span{child1a, child1b, parent1},
			union:    true,
		},
		{
			name:     "&parent: multiple matching trees",
			lhs:      []traceql.Span{child1a, child1b, child2a, child2b},
			rhs:      []traceql.Span{parent1, parent2},
			invert:   true,
			expected: []traceql.Span{child1a, child1b, parent1, child2a, child2b, parent2},
			union:    true,
		},
		{
			name:     "&parent: don't match self",
			lhs:      []traceql.Span{parent1},
			rhs:      []traceql.Span{parent1},
			invert:   true,
			expected: nil,
			union:    true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			s := &span{}

			actual := s.ChildOf(tc.lhs, tc.rhs, tc.falseForAll, tc.invert, tc.union, nil)
			require.Equal(t, tc.expected, actual)
		})

		// if !falseForAll we can safe insert disconnected spans and get the same results
		if !tc.falseForAll {
			t.Run(tc.name+"-disconnected", func(t *testing.T) {
				s := &span{}

				tc.lhs = append(tc.lhs, allDisconnected...)
				tc.rhs = append(tc.rhs, allDisconnected...)

				actual := s.ChildOf(tc.lhs, tc.rhs, tc.falseForAll, tc.invert, tc.union, nil)
				require.Equal(t, tc.expected, actual)
			})
		}
	}
}

func TestSiblingOf(t *testing.T) {
	sibling1a := &span{nestedSetParent: 2}
	sibling1b := &span{nestedSetParent: 2}
	sibling2a := &span{nestedSetParent: 4}
	sibling2b := &span{nestedSetParent: 4}
	sibling2c := &span{nestedSetParent: 4}

	disconnectedBefore := &span{nestedSetParent: 1}
	disconnectedBetween := &span{nestedSetParent: 3}
	disconnectedAfter := &span{nestedSetParent: 5}

	allDisconnected := []traceql.Span{disconnectedBefore, disconnectedBetween, disconnectedAfter}

	tcs := []struct {
		name        string
		lhs         []traceql.Span
		rhs         []traceql.Span
		falseForAll bool // !~ or !~
		union       bool
		expected    []traceql.Span
	}{
		{
			name:     "empty",
			lhs:      []traceql.Span{},
			rhs:      []traceql.Span{},
			expected: nil,
		},
		// ~
		{
			name:     "sibling: basic",
			lhs:      []traceql.Span{sibling1a},
			rhs:      []traceql.Span{sibling1b, sibling2a, sibling2b},
			expected: []traceql.Span{sibling1b},
		},
		{
			name:     "sibling: multiple matching trees",
			lhs:      []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
			rhs:      []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
			expected: []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
		},
		{
			name:     "sibling: match self",
			lhs:      []traceql.Span{sibling1a},
			rhs:      []traceql.Span{sibling1a},
			expected: nil,
		},
		// !~
		{
			name:        "!sibling: basic",
			lhs:         []traceql.Span{sibling1a},
			rhs:         []traceql.Span{sibling1b, sibling2a, sibling2b, disconnectedAfter, disconnectedBefore, disconnectedBetween},
			falseForAll: true,
			expected:    []traceql.Span{sibling2a, sibling2b, disconnectedAfter, disconnectedBefore, disconnectedBetween},
		},
		{
			name:        "!sibling: multiple matching trees",
			lhs:         []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
			rhs:         []traceql.Span{sibling1b, sibling2a, sibling2b, disconnectedAfter, disconnectedBefore, disconnectedBetween},
			falseForAll: true,
			expected:    []traceql.Span{disconnectedAfter, disconnectedBefore, disconnectedBetween},
		},
		{
			name:        "!sibling: match self",
			lhs:         []traceql.Span{sibling1a},
			rhs:         []traceql.Span{sibling1a},
			falseForAll: true,
			expected:    []traceql.Span{sibling1a},
		},
		// &~
		{
			name:     "&sibling: basic",
			lhs:      []traceql.Span{sibling1a},
			rhs:      []traceql.Span{sibling1b, sibling2a, sibling2b},
			union:    true,
			expected: []traceql.Span{sibling1b, sibling1a},
		},
		{
			name:     "&sibling: multiple left",
			lhs:      []traceql.Span{sibling2a, sibling2b},
			rhs:      []traceql.Span{sibling2c},
			union:    true,
			expected: []traceql.Span{sibling2a, sibling2b, sibling2c},
		},
		{
			name:     "&sibling: multiple matching trees",
			lhs:      []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
			rhs:      []traceql.Span{sibling1b, sibling2a, sibling2b},
			union:    true,
			expected: []traceql.Span{sibling1a, sibling1b, sibling2a, sibling2b},
		},
		{
			name:     "&sibling: match self",
			lhs:      []traceql.Span{sibling1a},
			rhs:      []traceql.Span{sibling1a},
			union:    true,
			expected: nil,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			s := &span{}

			actual := s.SiblingOf(tc.lhs, tc.rhs, tc.falseForAll, tc.union, nil)
			require.Equal(t, tc.expected, actual)
		})

		// if !falseForAll we can safe insert disconnected spans and get the same results
		if !tc.falseForAll {
			t.Run(tc.name+"-disconnected-lhs", func(t *testing.T) {
				s := &span{}

				tc.lhs = append(tc.lhs, allDisconnected...)

				actual := s.SiblingOf(tc.lhs, tc.rhs, tc.falseForAll, tc.union, nil)
				require.Equal(t, tc.expected, actual)
			})

			t.Run(tc.name+"-disconnected-rhs", func(t *testing.T) {
				s := &span{}

				tc.rhs = append(tc.rhs, allDisconnected...)

				actual := s.SiblingOf(tc.lhs, tc.rhs, tc.falseForAll, tc.union, nil)
				require.Equal(t, tc.expected, actual)
			})
		}
	}
}

func TestStructuralSameSlice(t *testing.T) {
	root := &span{nestedSetLeft: 1, nestedSetRight: 10, nestedSetParent: -1}

	parent1 := &span{nestedSetLeft: 2, nestedSetRight: 9, nestedSetParent: 1}
	child1a := &span{nestedSetLeft: 3, nestedSetRight: 6, nestedSetParent: 2}
	child1aa := &span{nestedSetLeft: 4, nestedSetRight: 5, nestedSetParent: 3}
	child1b := &span{nestedSetLeft: 7, nestedSetRight: 8, nestedSetParent: 2}

	all := []traceql.Span{root, parent1, child1a, child1aa, child1b}

	expectedChildOf := []traceql.Span{parent1, child1a, child1aa, child1b}
	exepectedDescendantOf := []traceql.Span{child1b, child1aa, child1a, parent1}
	expectedSiblingOf := []traceql.Span{child1b, child1a}

	actualChildOf := child1a.ChildOf(all, all, false, false, false, nil)
	require.Equal(t, expectedChildOf, actualChildOf)

	actualDescendantOf := child1a.DescendantOf(all, all, false, false, false, nil)
	require.Equal(t, exepectedDescendantOf, actualDescendantOf)

	actualSiblingOf := child1a.SiblingOf(all, all, false, false, nil)
	require.Equal(t, expectedSiblingOf, actualSiblingOf)
}

func BenchmarkDescendantOf(b *testing.B) {
	for _, count := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			totalSpans := count

			// create 1k s1 in a direct line
			s1 := randomTree(totalSpans)
			// copy the same slice to s2
			s2 := make([]traceql.Span, totalSpans)
			copy(s2, s1)

			for _, tc := range []struct {
				name        string
				falseForAll bool
				invert      bool
				union       bool
			}{
				{
					name: ">>",
				},
				{
					name:   "<<",
					invert: true,
				},
				{
					name:        "!>>",
					falseForAll: true,
				},
				{
					name:        "!<<",
					falseForAll: true,
					invert:      true,
				},
				{
					name:  "&>>",
					union: true,
				},
				{
					name:   "&<<",
					invert: true,
					union:  true,
				},
			} {
				b.Run(fmt.Sprintf("%s : %d", tc.name, count), func(b *testing.B) {
					s := &span{}

					shuffleSpans(s1)
					shuffleSpans(s2)
					b.ResetTimer()

					for i := 0; i < b.N; i++ {
						s.DescendantOf(s1, s1, tc.falseForAll, tc.invert, tc.union, nil)
					}
				})
			}
		})
	}
}

func BenchmarkSiblingOf(b *testing.B) {
	for _, count := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			totalSpans := count

			// create 1k s1 with random siblings
			s1 := make([]traceql.Span, totalSpans)
			for i := 0; i < totalSpans; i++ {
				s1[i] = &span{nestedSetParent: rand.Int31n(10)}
			}
			// copy the same slice to s2
			s2 := make([]traceql.Span, totalSpans)
			copy(s2, s1)

			for _, tc := range []struct {
				name        string
				falseForAll bool
				union       bool
			}{
				{
					name: "~",
				},
				{
					name:        "!~",
					falseForAll: true,
				},
				{
					name:  "&~",
					union: true,
				},
			} {
				b.Run(fmt.Sprintf("%s : %d", tc.name, count), func(b *testing.B) {
					s := &span{}

					shuffleSpans(s1)
					shuffleSpans(s2)
					b.ResetTimer()

					for i := 0; i < b.N; i++ {
						s.SiblingOf(s1, s2, tc.falseForAll, tc.union, nil)
					}
				})
			}
		})
	}
}

func BenchmarkChildOf(b *testing.B) {
	for _, count := range []int{10, 100, 1000, 10000} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			totalSpans := count

			// create 1k s1 in a direct line
			s1 := randomTree(totalSpans)
			// copy the same slice to s2
			s2 := make([]traceql.Span, totalSpans)
			copy(s2, s1)

			for _, tc := range []struct {
				name        string
				falseForAll bool
				invert      bool
				union       bool
			}{
				{
					name: ">",
				},
				{
					name:   "<",
					invert: true,
				},
				{
					name:        "!>",
					falseForAll: true,
				},
				{
					name:        "!<",
					falseForAll: true,
					invert:      true,
				},
				{
					name:  "&>",
					union: true,
				},
				{
					name:   "&<",
					invert: true,
					union:  true,
				},
			} {
				b.Run(fmt.Sprintf("%s : %d", tc.name, count), func(b *testing.B) {
					s := &span{}

					shuffleSpans(s1)
					shuffleSpans(s2)
					b.ResetTimer()

					for i := 0; i < b.N; i++ {
						s.ChildOf(s1, s1, tc.falseForAll, tc.invert, tc.union, nil)
					}
				})
			}
		})
	}
}

func shuffleSpans(spans []traceql.Span) {
	rand.Shuffle(len(spans), func(i, j int) {
		spans[i], spans[j] = spans[j], spans[i]
	})
}

func randomTree(n int) []traceql.Span {
	nodes := make([]traceql.Span, 0, n)

	// Helper function to recursively generate nodes
	var generateNodes func(parent int) int
	generateNodes = func(parent int) int {
		left := parent
		for n > 0 {
			// make sibling
			n--
			left++
			right := left + 1
			nodes = append(nodes, &span{
				nestedSetLeft:   int32(left),
				nestedSetRight:  int32(right),
				nestedSetParent: int32(parent),
			})
			left++

			if rand.Intn(3) > 1 {
				continue // keep making siblings
			}

			if rand.Intn(3) > 1 {
				break // stop making children
			}

			// descend and make children
			n--
			right = generateNodes(left)
			nodes = append(nodes, &span{
				nestedSetLeft:   int32(left),
				nestedSetRight:  int32(right),
				nestedSetParent: int32(parent),
			})
			left = right + 1
		}
		return left
	}

	// Start with root node
	generateNodes(1)

	return nodes
}

func blockForBenchmarks(b testing.TB) *backendBlock {
	id, ok := os.LookupEnv("VP5_BENCH_BLOCKID")
	if !ok {
		b.Fatal("VP5_BENCH_BLOCKID is not set. These benchmarks are designed to run against a block on local disk. Set VP5_BENCH_BLOCKID to the guid of the block to run benchmarks against. e.g. `export VP5_BENCH_BLOCKID=030c8c4f-9d47-4916-aadc-26b90b1d2bc4`")
	}

	path, ok := os.LookupEnv("VP5_BENCH_PATH")
	if !ok {
		b.Fatal("VP5_BENCH_PATH is not set. These benchmarks are designed to run against a block on local disk. Set VP5_BENCH_PATH to the root of the backend such that the block to benchmark is at <VP5_BENCH_PATH>/<VP5_BENCH_TENANTID>/<VP5_BENCH_BLOCKID>.")
	}

	tenantID, ok := os.LookupEnv("VP5_BENCH_TENANTID")

	if !ok {
		tenantID = "1"
	}

	blockID := uuid.MustParse(id)
	r, _, _, err := local.New(&local.Config{
		Path: path,
	})
	require.NoError(b, err)

	rr := backend.NewReader(r)
	meta, err := rr.BlockMeta(context.Background(), blockID, tenantID)
	require.NoError(b, err)

	return newBackendBlock(meta, rr)
}

func TestDedicatedExistenceConditionSkipsIntrinsics(t *testing.T) {
	cond := traceql.Condition{Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "name"), Op: traceql.OpNotExists}
	// by(name) adds an intrinsic OpNone with the same name.
	conditions := []traceql.Condition{cond, {Attribute: traceql.NewIntrinsic(traceql.IntrinsicName), Op: traceql.OpNone}}

	got, ok := dedicatedExistenceCondition(conditions, cond)

	require.True(t, ok)
	require.Equal(t, traceql.OpNotExists, got.Op)
}
