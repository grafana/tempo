package vparquet4

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/grafana/tempo/v3/pkg/collector"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestFetchTagNames(t *testing.T) {
	testCases := []struct {
		name                          string
		query                         string
		expectedSpanValues            []string
		expectedResourceValues        []string
		expectedEventValues           []string
		expectedLinkValues            []string
		expectedInstrumentationValues []string
	}{
		{
			name:  "no query - fall back to old search",
			query: "{}",
			expectedSpanValues: []string{
				"generic-01-01",
				"generic-01-02",
				"generic-02-01",
				"span-same",
			},
			expectedResourceValues:        []string{"generic-01", "generic-02", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "matches nothing",
			query:                         "{span.generic-01-01=`bar`}",
			expectedSpanValues:            []string{},
			expectedResourceValues:        []string{},
			expectedEventValues:           []string{},
			expectedLinkValues:            []string{},
			expectedInstrumentationValues: []string{},
		},
		// span
		{
			name:                          "intrinsic span",
			query:                         "{statusMessage=`msg-01-01`}",
			expectedSpanValues:            []string{"generic-01-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "well known span",
			query:                         "{span.http.method=`method-01-01`}",
			expectedSpanValues:            []string{"generic-01-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "generic span",
			query:                         "{span.generic-01-01=`foo`}",
			expectedSpanValues:            []string{"generic-01-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "match two spans",
			query:                         "{span.span-same=`foo`}",
			expectedSpanValues:            []string{"generic-01-01", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		// resource
		{
			name:                          "well known resource",
			query:                         "{resource.cluster=`cluster-01`}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "generic resource",
			query:                         "{resource.generic-01=`bar`}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "match two resources",
			query:                         "{resource.resource-same=`foo`}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		// trace level match
		{
			name:                          "trace",
			query:                         "{rootName=`root` }",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		// span level nil attr
		{
			name:                          "span attr = nil",
			query:                         "{span.generic-01-01=nil }",
			expectedSpanValues:            []string{"generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		// resource level nil attr
		{
			name:                          "resource attr = nil",
			query:                         "{resource.generic-01=nil }",
			expectedSpanValues:            []string{"span-same", "generic-02-01"},
			expectedResourceValues:        []string{"resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-2"},
		},
		// well-known column != nil - regression test for panic caused by mixed types in OtherEntries
		{
			name:                          "well known span op none",
			query:                         "{span.http.method}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "well known span != nil",
			query:                         "{span.http.method != nil}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "well known span = nil",
			query:                         "{span.http.method = nil}",
			expectedSpanValues:            []string{},
			expectedResourceValues:        []string{},
			expectedEventValues:           []string{},
			expectedLinkValues:            []string{},
			expectedInstrumentationValues: []string{},
		},
		{
			name:                          "well known resource op none",
			query:                         "{resource.cluster}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "well known resource",
			query:                         "{resource.cluster != nil}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "well known resource = nil",
			query:                         "{resource.cluster = nil}",
			expectedSpanValues:            []string{},
			expectedResourceValues:        []string{},
			expectedEventValues:           []string{},
			expectedLinkValues:            []string{},
			expectedInstrumentationValues: []string{},
		},

		// dedicated columns
		{
			name:                          "dedicated span op none",
			query:                         "{span.dedicated.span.1}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "dedicated span != nil",
			query:                         "{span.dedicated.span.1 != nil}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "dedicated span = nil",
			query:                         "{span.dedicated.span.1 = nil}",
			expectedSpanValues:            []string{},
			expectedResourceValues:        []string{},
			expectedEventValues:           []string{},
			expectedLinkValues:            []string{},
			expectedInstrumentationValues: []string{},
		},
		{
			name:                          "dedicated resource != nil",
			query:                         "{resource.dedicated.resource.1 != nil}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "dedicated resource = nil",
			query:                         "{resource.dedicated.resource.1 = nil}",
			expectedSpanValues:            []string{},
			expectedResourceValues:        []string{},
			expectedEventValues:           []string{},
			expectedLinkValues:            []string{},
			expectedInstrumentationValues: []string{},
		},
		{
			name:                          "dedicated resource op none",
			query:                         "{resource.dedicated.resource.1}",
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "span-same", "generic-02-01"},
			expectedResourceValues:        []string{"generic-01", "resource-same", "generic-02"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
	}

	strPtr := func(s string) *string { return &s }
	tr := &Trace{
		TraceID:         test.ValidTraceID(nil),
		RootServiceName: "tr",
		RootSpanName:    "root",
		ResourceSpans: []ResourceSpans{
			{
				Resource: Resource{
					ServiceName: "svc-01",
					Cluster:     strPtr("cluster-01"), // well known
					Attrs: []Attribute{
						{Key: "generic-01", Value: []string{"bar"}}, // generic
						{Key: "resource-same", Value: []string{"foo"}},
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: strPtr("dedicated-01"),
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:                   "scope-1",
							Version:                "version-1",
							DroppedAttributesCount: 1,
							Attrs: []Attribute{
								attr("scope-attr-str-1", "scope-attr-1"),
							},
						},
						Spans: []Span{
							{
								SpanID:        []byte("0101"),
								Name:          "span-01-01",
								HttpMethod:    strPtr("method-01-01"), // well known
								StatusMessage: "msg-01-01",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-01-01", Value: []string{"foo"}}, // generic
									{Key: "span-same", Value: []string{"foo"}},     // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-01-01"),
								},
								Events: []Event{
									{
										Name: "event-01-01",
										Attrs: []Attribute{
											{Key: "event-generic-01-01", Value: []string{"foo"}},
										},
									},
								},
								Links: []Link{
									{
										SpanID: []byte("0101"),
										Attrs: []Attribute{
											{Key: "link-generic-01-01", Value: []string{"foo"}},
										},
									},
								},
							},
							{
								SpanID:        []byte("0102"),
								Name:          "span-01-02",
								HttpMethod:    strPtr("method-01-02"), // well known
								StatusMessage: "msg-01-02",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-01-02", Value: []string{"foo"}}, // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-01-02"),
								},
							},
						},
					},
				},
			},
			{
				Resource: Resource{
					ServiceName: "svc-02",
					Cluster:     strPtr("cluster-02"), // well known
					Attrs: []Attribute{
						{Key: "generic-02", Value: []string{"bar"}}, // generic
						{Key: "resource-same", Value: []string{"foo"}},
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: strPtr("dedicated-02"),
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:                   "scope-2",
							Version:                "version-2",
							DroppedAttributesCount: 1,
							Attrs: []Attribute{
								attr("scope-attr-str-2", "scope-attr-2"),
							},
						},
						Spans: []Span{
							{
								SpanID:        []byte("0201"),
								Name:          "span-02-01",
								HttpMethod:    strPtr("method-02-01"), // well known
								StatusMessage: "msg-02-01",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-02-01", Value: []string{"foo"}}, // generic
									{Key: "span-same", Value: []string{"foo"}},     // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-02-01"),
								},
								Events: []Event{
									{
										Name: "event-02-01",
										Attrs: []Attribute{
											{Key: "event-generic-02-01", Value: []string{"foo"}},
										},
									},
								},
								Links: []Link{
									{
										SpanID: []byte("0102"),
										Attrs: []Attribute{
											{Key: "link-generic-02-01", Value: []string{"foo"}},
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

	ctx := context.TODO()
	block := makeBackendBlockWithTraces(t, []*Trace{tr})

	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		for _, scope := range []traceql.AttributeScope{
			traceql.AttributeScopeSpan,
			traceql.AttributeScopeResource,
			traceql.AttributeScopeNone,
			traceql.AttributeScopeEvent,
			traceql.AttributeScopeLink,
			traceql.AttributeScopeInstrumentation,
		} {
			expectedSpanValues := tc.expectedSpanValues
			expectedResourceValues := tc.expectedResourceValues
			expectedEventValues := tc.expectedEventValues
			expectedLinkValues := tc.expectedLinkValues
			expectedInstrumentationValues := tc.expectedInstrumentationValues

			// add dedicated and well known columns to expected values. the code currently does not
			// attempt to perfectly filter these, but instead adds them to the return if any values are present
			dedicatedSpanValues := []string{"dedicated.span.1"}
			dedicatedResourceValues := []string{"dedicated.resource.1"}

			wellKnownSpanValues := []string{"http.method"}
			wellKnownResourceValues := []string{"cluster", "service.name"}

			expectedValues := map[string][]string{}
			if scope == traceql.AttributeScopeSpan || scope == traceql.AttributeScopeNone {
				expectedValues["span"] = append(expectedValues["span"], expectedSpanValues...)
				expectedValues["span"] = append(expectedValues["span"], wellKnownSpanValues...)
				expectedValues["span"] = append(expectedValues["span"], dedicatedSpanValues...)
			}
			if scope == traceql.AttributeScopeResource || scope == traceql.AttributeScopeNone {
				expectedValues["resource"] = append(expectedValues["resource"], expectedResourceValues...)
				expectedValues["resource"] = append(expectedValues["resource"], wellKnownResourceValues...)
				expectedValues["resource"] = append(expectedValues["resource"], dedicatedResourceValues...)
			}
			if scope == traceql.AttributeScopeEvent || scope == traceql.AttributeScopeNone {
				if len(expectedEventValues) > 0 {
					expectedValues["event"] = append(expectedValues["event"], expectedEventValues...)
				}
			}
			if scope == traceql.AttributeScopeLink || scope == traceql.AttributeScopeNone {
				if len(expectedLinkValues) > 0 {
					expectedValues["link"] = append(expectedValues["link"], expectedLinkValues...)
				}
			}

			if scope == traceql.AttributeScopeInstrumentation || scope == traceql.AttributeScopeNone {
				if len(expectedInstrumentationValues) > 0 {
					expectedValues["instrumentation"] = append(expectedValues["instrumentation"], expectedInstrumentationValues...)
				}
			}

			t.Run(fmt.Sprintf("query: %s %s-%s", tc.name, tc.query, scope), func(t *testing.T) {
				distinctAttrNames := collector.NewScopedDistinctString(0, 0, 0)
				req, err := traceql.ExtractFetchSpansRequest(tc.query)
				require.NoError(t, err)

				// Build autocomplete request
				autocompleteReq := traceql.FetchTagsRequest{
					ConditionGroups: [][]traceql.Condition{req.Conditions},
					Scope:           scope,
				}
				mc := collector.NewMetricsCollector()

				err = block.FetchTagNames(ctx, autocompleteReq, func(t string, scope traceql.AttributeScope) bool {
					distinctAttrNames.Collect(scope.String(), t)
					return false
				}, mc.Add, opts)
				require.NoError(t, err)
				// test that callback is recording bytes read
				require.Greater(t, mc.TotalValue(), uint64(100))

				actualValues := distinctAttrNames.Strings()

				require.Equal(t, len(expectedValues), len(actualValues))
				for k := range expectedValues {
					actual := actualValues[k]
					sort.Strings(actual)
					expected := expectedValues[k]
					sort.Strings(expected)

					require.Equal(t, expected, actual, "scope: %s", k)
				}
			})
		}
	}
}

func TestFetchTagValues(t *testing.T) {
	testCases := []struct {
		name           string
		tag, query     string
		expectedValues []tempopb.TagValue
	}{
		{
			name:  "intrinsic with no query - match",
			tag:   "name",
			query: "{}",
			expectedValues: []tempopb.TagValue{
				stringTagValue("hello"),
				stringTagValue("world"),
			},
		},
		{
			name:           "intrinsic with resource attribute - match",
			tag:            "name",
			query:          `{resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "intrinsic with span attribute - match",
			tag:            "name",
			query:          `{span.foo="def"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "intrinsic with span attribute and resource attribute - match",
			tag:            "name",
			query:          `{span.foo="def" && resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "intrinsic with intrinsic attribute - match",
			tag:            "name",
			query:          `{kind=client}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "intrinsic with resource attribute - no match",
			tag:            "name",
			query:          `{resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "intrinsic with span attribute - no match",
			tag:            "name",
			query:          `{span.foo="jkl"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "intrinsic with span attribute and resource attribute - no match",
			tag:            "name",
			query:          `{span.foo="jkl" && resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "intrinsic with intrinsic attribute - no match",
			tag:            "name",
			query:          `{kind=internal}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "resource attribute with no query - match",
			tag:            "resource.service.name",
			query:          `{}`,
			expectedValues: []tempopb.TagValue{stringTagValue("myservice"), stringTagValue("service2")},
		},
		{
			name:           "resource attribute with resource attribute - match",
			tag:            "resource.service.name",
			query:          `{resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("myservice")},
		},
		{
			name:           "resource attribute with span attribute - match",
			tag:            "resource.service.name",
			query:          `{span.foo="def"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("myservice")},
		},
		{
			name:           "resource attribute with span attribute and resource attribute - match",
			tag:            "resource.service.name",
			query:          `{span.foo="def" && resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("myservice")},
		},
		{
			name:           "resource attribute with intrinsic attribute - match",
			tag:            "resource.service.name",
			query:          `{kind=client}`,
			expectedValues: []tempopb.TagValue{stringTagValue("myservice")},
		},
		{
			name:           "resource attribute with resource attribute - no match",
			tag:            "resource.service.name",
			query:          `{resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "resource attribute with span attribute - no match",
			tag:            "resource.service.name",
			query:          `{span.foo="jkl"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "resource attribute with span attribute and resource attribute - no match",
			tag:            "resource.service.name",
			query:          `{span.foo="jkl" && resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "resource attribute with intrinsic attribute - no match",
			tag:            "resource.service.name",
			query:          `{kind=internal}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "span attribute with no query - match",
			tag:            "span.foo",
			query:          `{}`,
			expectedValues: []tempopb.TagValue{stringTagValue("def"), stringTagValue("ghi")},
		},
		{
			name:           "span attribute with resource attribute - match",
			tag:            "span.foo",
			query:          `{resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("def")},
		},
		{
			name:           "span attribute with span attribute - match",
			tag:            "span.foo",
			query:          `{span.bar=123}`,
			expectedValues: []tempopb.TagValue{stringTagValue("def")},
		},
		{
			name:           "span attribute with span attribute and resource attribute - match",
			tag:            "span.foo",
			query:          `{span.bool=false && resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("def")},
		},
		{
			name:           "span attribute with intrinsic attribute - match",
			tag:            "span.foo",
			query:          `{kind=client}`,
			expectedValues: []tempopb.TagValue{stringTagValue("def")},
		},
		{
			name:           "span attribute with resource attribute - no match",
			tag:            "span.foo",
			query:          `{resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "span attribute with span attribute - no match",
			tag:            "span.foo",
			query:          `{span.foo="jkl"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "span attribute with span attribute and resource attribute - no match",
			tag:            "span.foo",
			query:          `{span.foo="jkl" && resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "span attribute with intrinsic attribute - no match",
			tag:            "span.foo",
			query:          `{kind=internal}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "trace intrinsic attribute with no query - match",
			tag:            "rootName",
			query:          `{}`,
			expectedValues: []tempopb.TagValue{stringTagValue("RootSpan")},
		},
		{
			name:           "trace intrinsic attribute with resource attribute - match",
			tag:            "rootName",
			query:          `{resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("RootSpan")},
		},
		{
			name:           "trace intrinsic attribute with span attribute - match",
			tag:            "rootName",
			query:          `{span.foo="def"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("RootSpan")},
		},
		{
			name:           "trace intrinsic attribute with span attribute and resource attribute - match",
			tag:            "rootName",
			query:          `{span.foo="def" && resource.namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("RootSpan")},
		},
		{
			name:           "trace intrinsic attribute with intrinsic attribute - match",
			tag:            "rootName",
			query:          `{kind=client}`,
			expectedValues: []tempopb.TagValue{stringTagValue("RootSpan")},
		},
		{
			name:           "trace intrinsic attribute with resource attribute - no match",
			tag:            "rootName",
			query:          `{resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "trace intrinsic attribute with span attribute - no match",
			tag:            "rootName",
			query:          `{span.foo="jkl"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "trace intrinsic attribute with span attribute and resource attribute - no match",
			tag:            "rootName",
			query:          `{span.foo="jkl" && resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "trace intrinsic attribute with intrinsic attribute - no match",
			tag:            "rootName",
			query:          `{kind=internal}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "unscoped attribute - not supported",
			tag:            ".service.name",
			query:          `{ .namespace="namespace"}`,
			expectedValues: []tempopb.TagValue{intTagValue(123), intTagValue(1234), stringTagValue("myservice"), stringTagValue("service2"), stringTagValue("spanservicename"), stringTagValue("spanservicename2")},
		},
		{
			name:  "query with wrong op types - conditions are ignored",
			tag:   "status",
			query: `{resource.service.name="myservice" && span.http.status_code=server && resource.namespace=server}`,
			expectedValues: []tempopb.TagValue{
				{Type: "keyword", Value: "error"},
			},
		},
		{
			name:  "event attribute - match",
			tag:   "event.message",
			query: `{resource.service.name="myservice"}`,
			expectedValues: []tempopb.TagValue{
				stringTagValue("exception"),
			},
		},
		{
			name:  "link attribute - match",
			tag:   "link.opentracing.ref_type",
			query: `{span.bar=123}`,
			expectedValues: []tempopb.TagValue{
				stringTagValue("child-of"),
			},
		},
		{
			name:           "span attr nil with zero match",
			tag:            "span.bar",
			query:          "{span.foo=nil}",
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "resource attr nil with one match",
			tag:            "resource.foo",
			query:          "{resource.asdf=nil}",
			expectedValues: []tempopb.TagValue{stringTagValue("abc2")},
		},
		{
			name:  "span array with filter on other attribute",
			tag:   "span.str-array",
			query: `{name="hello"}`,
			expectedValues: []tempopb.TagValue{
				stringTagValue("value-one"),
				stringTagValue("value-two"),
			},
		},
		{
			name:  "span array with filter on one of its elements",
			tag:   "span.str-array",
			query: `{span.str-array="value-one"}`,
			expectedValues: []tempopb.TagValue{
				stringTagValue("value-one"),
				stringTagValue("value-two"),
			},
		},
		{
			name:           "resource int array with filter on other attribute",
			tag:            "resource.int-array",
			query:          `{name="hello"}`,
			expectedValues: []tempopb.TagValue{intTagValue(11), intTagValue(22), intTagValue(33)},
		},
		{
			name:  "resource array with filter on other attribute",
			tag:   "resource.str-array",
			query: `{name="hello"}`,
			expectedValues: []tempopb.TagValue{
				stringTagValue("value-four"),
				stringTagValue("value-one"),
				stringTagValue("value-three"),
				stringTagValue("value-two"),
			},
		},
	}

	ctx := context.TODO()
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{0})})

	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("tag: %s, query: %s", tc.tag, tc.query), func(t *testing.T) {
			distinctValues := collector.NewDistinctValue[tempopb.TagValue](1_000_000, 0, 0, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
			req, err := traceql.ExtractFetchSpansRequest(tc.query)
			require.NoError(t, err)

			tag, err := traceql.ParseIdentifier(tc.tag)
			require.NoError(t, err)

			// Build autocomplete request
			autocompleteReq := traceql.FetchTagValuesRequest{
				ConditionGroups: [][]traceql.Condition{req.Conditions},
				TagName:         tag,
			}

			tagAtrr, err := traceql.ParseIdentifier(tc.tag)
			require.NoError(t, err)

			autocompleteReq.ConditionGroups[0] = append(autocompleteReq.ConditionGroups[0], traceql.Condition{
				Attribute: tagAtrr,
				Op:        traceql.OpNone,
			})
			mc := collector.NewMetricsCollector()

			err = block.FetchTagValues(ctx, autocompleteReq, traceql.MakeCollectTagValueFunc(distinctValues.Collect), mc.Add, opts)
			require.NoError(t, err)
			// test that callback is recording bytes read
			require.Greater(t, mc.TotalValue(), uint64(100))

			expectedValues := tc.expectedValues
			actualValues := distinctValues.Values()
			sort.Slice(expectedValues, func(i, j int) bool { return tc.expectedValues[i].Value < tc.expectedValues[j].Value })
			sort.Slice(actualValues, func(i, j int) bool { return actualValues[i].Value < actualValues[j].Value })
			require.Equal(t, expectedValues, actualValues)
		})
	}
}

func TestFetchTagNamesWithOrConditions(t *testing.T) {
	testCases := []struct {
		name                          string
		query                         string
		expectedSpanValues            []string
		expectedResourceValues        []string
		expectedEventValues           []string
		expectedLinkValues            []string
		expectedInstrumentationValues []string
	}{
		// span
		{
			name:                          "both sides match same values",
			query:                         `{statusMessage="msg-01-01" || span.generic-01-01="foo"}`,
			expectedSpanValues:            []string{"generic-01-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01"},
			expectedLinkValues:            []string{"link-generic-01-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1"},
		},
		{
			name:                          "both sides match different values",
			query:                         `{span.http.method="method-01-01" || span.generic-02-01="foo"}`,
			expectedSpanValues:            []string{"generic-01-01", "generic-02-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "generic-02", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "three conditions match different values",
			query:                         `{span.http.method="method-01-01" || span.http.method="method-01-02" || span.generic-02-01="foo"}`,
			expectedSpanValues:            []string{"generic-01-01", "generic-01-02", "generic-02-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "generic-02", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "both sides with multiple conditions match different values",
			query:                         `{(resource.generic-01 = "bar" && span.http.method="method-01-01" ) || (resource.resource-same = "foo" && span.generic-02-01="foo")}`,
			expectedSpanValues:            []string{"generic-01-01", "generic-02-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "generic-02", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
		{
			name:                          "both sides with double conditions match different values",
			query:                         `{(resource.generic-01 = "bar" || resource.resource-same = "foo" ) && (span.generic-02-01="foo" || span.generic-01-01="foo")}`,
			expectedSpanValues:            []string{"generic-01-01", "generic-02-01", "span-same"},
			expectedResourceValues:        []string{"generic-01", "generic-02", "resource-same"},
			expectedEventValues:           []string{"event-generic-01-01", "event-generic-02-01"},
			expectedLinkValues:            []string{"link-generic-01-01", "link-generic-02-01"},
			expectedInstrumentationValues: []string{"scope-attr-str-1", "scope-attr-str-2"},
		},
	}

	strPtr := func(s string) *string { return &s }
	tr := &Trace{
		TraceID:         test.ValidTraceID(nil),
		RootServiceName: "tr",
		RootSpanName:    "root",
		ResourceSpans: []ResourceSpans{
			{
				Resource: Resource{
					ServiceName: "svc-01",
					Cluster:     strPtr("cluster-01"), // well known
					Attrs: []Attribute{
						{Key: "generic-01", Value: []string{"bar"}}, // generic
						{Key: "resource-same", Value: []string{"foo"}},
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: strPtr("dedicated-01"),
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:                   "scope-1",
							Version:                "version-1",
							DroppedAttributesCount: 1,
							Attrs: []Attribute{
								attr("scope-attr-str-1", "scope-attr-1"),
							},
						},
						Spans: []Span{
							{
								SpanID:        []byte("0101"),
								Name:          "span-01-01",
								HttpMethod:    strPtr("method-01-01"), // well known
								StatusMessage: "msg-01-01",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-01-01", Value: []string{"foo"}}, // generic
									{Key: "span-same", Value: []string{"foo"}},     // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-01-01"),
								},
								Events: []Event{
									{
										Name: "event-01-01",
										Attrs: []Attribute{
											{Key: "event-generic-01-01", Value: []string{"foo"}},
										},
									},
								},
								Links: []Link{
									{
										SpanID: []byte("0101"),
										Attrs: []Attribute{
											{Key: "link-generic-01-01", Value: []string{"foo"}},
										},
									},
								},
							},
							{
								SpanID:        []byte("0102"),
								Name:          "span-01-02",
								HttpMethod:    strPtr("method-01-02"), // well known
								StatusMessage: "msg-01-02",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-01-02", Value: []string{"foo"}}, // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-01-02"),
								},
							},
						},
					},
				},
			},
			{
				Resource: Resource{
					ServiceName: "svc-02",
					Cluster:     strPtr("cluster-02"), // well known
					Attrs: []Attribute{
						{Key: "generic-02", Value: []string{"bar"}}, // generic
						{Key: "resource-same", Value: []string{"foo"}},
					},
					DedicatedAttributes: DedicatedAttributes{
						String01: strPtr("dedicated-02"),
					},
				},
				ScopeSpans: []ScopeSpans{
					{
						Scope: InstrumentationScope{
							Name:                   "scope-2",
							Version:                "version-2",
							DroppedAttributesCount: 1,
							Attrs: []Attribute{
								attr("scope-attr-str-2", "scope-attr-2"),
							},
						},
						Spans: []Span{
							{
								SpanID:        []byte("0201"),
								Name:          "span-02-01",
								HttpMethod:    strPtr("method-02-01"), // well known
								StatusMessage: "msg-02-01",            // intrinsic
								Attrs: []Attribute{
									{Key: "generic-02-01", Value: []string{"foo"}}, // generic
									{Key: "span-same", Value: []string{"foo"}},     // generic
								},
								DedicatedAttributes: DedicatedAttributes{
									String01: strPtr("dedicated-02-01"),
								},
								Events: []Event{
									{
										Name: "event-02-01",
										Attrs: []Attribute{
											{Key: "event-generic-02-01", Value: []string{"foo"}},
										},
									},
								},
								Links: []Link{
									{
										SpanID: []byte("0102"),
										Attrs: []Attribute{
											{Key: "link-generic-02-01", Value: []string{"foo"}},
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

	ctx := context.TODO()
	block := makeBackendBlockWithTraces(t, []*Trace{tr})

	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		for _, scope := range []traceql.AttributeScope{
			traceql.AttributeScopeSpan,
			traceql.AttributeScopeResource,
			traceql.AttributeScopeNone,
			traceql.AttributeScopeEvent,
			traceql.AttributeScopeLink,
			traceql.AttributeScopeInstrumentation,
		} {
			expectedSpanValues := tc.expectedSpanValues
			expectedResourceValues := tc.expectedResourceValues
			expectedEventValues := tc.expectedEventValues
			expectedLinkValues := tc.expectedLinkValues
			expectedInstrumentationValues := tc.expectedInstrumentationValues

			// add dedicated and well known columns to expected values. the code currently does not
			// attempt to perfectly filter these, but instead adds them to the return if any values are present
			dedicatedSpanValues := []string{"dedicated.span.1"}
			dedicatedResourceValues := []string{"dedicated.resource.1"}

			wellKnownSpanValues := []string{"http.method"}
			wellKnownResourceValues := []string{"cluster", "service.name"}

			expectedValues := map[string][]string{}
			if scope == traceql.AttributeScopeSpan || scope == traceql.AttributeScopeNone {
				expectedValues["span"] = append(expectedValues["span"], expectedSpanValues...)
				expectedValues["span"] = append(expectedValues["span"], wellKnownSpanValues...)
				expectedValues["span"] = append(expectedValues["span"], dedicatedSpanValues...)
			}
			if scope == traceql.AttributeScopeResource || scope == traceql.AttributeScopeNone {
				expectedValues["resource"] = append(expectedValues["resource"], expectedResourceValues...)
				expectedValues["resource"] = append(expectedValues["resource"], wellKnownResourceValues...)
				expectedValues["resource"] = append(expectedValues["resource"], dedicatedResourceValues...)
			}
			if scope == traceql.AttributeScopeEvent || scope == traceql.AttributeScopeNone {
				if len(expectedEventValues) > 0 {
					expectedValues["event"] = append(expectedValues["event"], expectedEventValues...)
				}
			}
			if scope == traceql.AttributeScopeLink || scope == traceql.AttributeScopeNone {
				if len(expectedLinkValues) > 0 {
					expectedValues["link"] = append(expectedValues["link"], expectedLinkValues...)
				}
			}

			if scope == traceql.AttributeScopeInstrumentation || scope == traceql.AttributeScopeNone {
				if len(expectedInstrumentationValues) > 0 {
					expectedValues["instrumentation"] = append(expectedValues["instrumentation"], expectedInstrumentationValues...)
				}
			}

			t.Run(fmt.Sprintf("query: %s-%s", tc.name, scope), func(t *testing.T) {
				distinctAttrNames := collector.NewScopedDistinctString(0, 0, 0)
				conditions, _ := traceql.ExtractConditionGroups(tc.query, traceql.DefaultMaxConditionGroupsPerTagQuery)

				// Build autocomplete request
				autocompleteReq := traceql.FetchTagsRequest{
					ConditionGroups: conditions,
					Scope:           scope,
				}
				mc := collector.NewMetricsCollector()

				err := block.FetchTagNames(ctx, autocompleteReq, func(t string, scope traceql.AttributeScope) bool {
					distinctAttrNames.Collect(scope.String(), t)
					return false
				}, mc.Add, opts)
				require.NoError(t, err)
				// test that callback is recording bytes read
				require.Greater(t, mc.TotalValue(), uint64(100))

				actualValues := distinctAttrNames.Strings()

				require.Equal(t, len(expectedValues), len(actualValues))
				for k := range expectedValues {
					actual := actualValues[k]
					sort.Strings(actual)
					expected := expectedValues[k]
					sort.Strings(expected)

					require.Equal(t, expected, actual, "scope: %s", k)
				}
			})
		}
	}
}

func TestFetchTagValuesWithOrConditions(t *testing.T) {
	testCases := []struct {
		name           string
		tag, query     string
		expectedValues []tempopb.TagValue
	}{
		{
			name:           "both matches same value",
			tag:            "name",
			query:          `{resource.namespace="namespace" || span.foo="def"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "left side matches",
			tag:            "name",
			query:          `{kind=client || resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "neither matches",
			tag:            "name",
			query:          `{span.foo="jkl" || resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "left side with two attributes matches",
			tag:            "name",
			query:          `{ (span.foo="def" && resource.namespace="namespace") || resource.namespace="namespace3"}`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello")},
		},
		{
			name:           "right side with two attributes matches",
			tag:            "span.foo",
			query:          `{ resource.namespace="namespace3" || (resource.foo = "abc" && resource.asdf = 123) }`,
			expectedValues: []tempopb.TagValue{stringTagValue("def")},
		},
		{
			name:           "both sides with different ops match",
			tag:            "span.foo",
			query:          `{ (resource.foo = "abc" && resource.asdf = 123) || resource.foo = "abc2" }`,
			expectedValues: []tempopb.TagValue{stringTagValue("def"), stringTagValue("ghi")},
		},
		{
			name:           "all three conditions match",
			tag:            "span.foo",
			query:          `{ resource.foo = "abc" || resource.asdf = 123 || resource.foo = "abc2" }`,
			expectedValues: []tempopb.TagValue{stringTagValue("def"), stringTagValue("ghi")},
		},
		{
			name:           "all sides with double conditions match",
			tag:            "span.foo",
			query:          `{ (resource.foo = "abc" || resource.service.name = 1234) && ( resource.asdf = 123 || resource.foo = "abc2" ) }`,
			expectedValues: []tempopb.TagValue{stringTagValue("def"), stringTagValue("ghi")},
		},
	}

	ctx := context.TODO()
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{0})})

	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("tag: %s, query: %s", tc.tag, tc.query), func(t *testing.T) {
			distinctValues := collector.NewDistinctValue[tempopb.TagValue](1_000_000, 0, 0, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
			conditions, _ := traceql.ExtractConditionGroups(tc.query, traceql.DefaultMaxConditionGroupsPerTagQuery)

			tag, err := traceql.ParseIdentifier(tc.tag)
			require.NoError(t, err)

			for i := range conditions {
				conditions[i] = append(conditions[i], traceql.Condition{
					Attribute: tag,
					Op:        traceql.OpNone,
				})
			}

			// Build autocomplete request
			autocompleteReq := traceql.FetchTagValuesRequest{
				ConditionGroups: conditions,
				TagName:         tag,
			}

			mc := collector.NewMetricsCollector()
			err = block.FetchTagValues(ctx, autocompleteReq, traceql.MakeCollectTagValueFunc(distinctValues.Collect), mc.Add, opts)
			require.NoError(t, err)
			// test that callback is recording bytes read
			require.Greater(t, mc.TotalValue(), uint64(100))

			expectedValues := tc.expectedValues
			actualValues := distinctValues.Values()
			sort.Slice(expectedValues, func(i, j int) bool { return tc.expectedValues[i].Value < tc.expectedValues[j].Value })
			sort.Slice(actualValues, func(i, j int) bool { return actualValues[i].Value < actualValues[j].Value })
			require.Equal(t, expectedValues, actualValues)
		})
	}
}

// TestFetchTagsDedicatedColumnOtherType covers dedicated attributes whose value has another type,
// which the writer stores in generic attributes instead.
func TestFetchTagsDedicatedColumnOtherType(t *testing.T) {
	strOf := func(s string) *v1_common.AnyValue {
		return &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: s}}
	}
	intOf := func(i int64) *v1_common.AnyValue {
		return &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: i}}
	}
	tagValues := func(t *testing.T, block *backendBlock, tag traceql.Attribute, cond traceql.Condition) []tempopb.TagValue {
		distinctValues := collector.NewDistinctValue(1_000_000, 0, 0, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
		req := traceql.FetchTagValuesRequest{
			TagName:         tag,
			ConditionGroups: [][]traceql.Condition{{cond, {Attribute: tag, Op: traceql.OpNone}}},
		}
		require.NoError(t, block.FetchTagValues(t.Context(), req, traceql.MakeCollectTagValueFunc(distinctValues.Collect), func(uint64) {}, common.DefaultSearchOptions()))
		return distinctValues.Values()
	}

	for _, scope := range []backend.DedicatedColumnScope{backend.DedicatedColumnScopeSpan, backend.DedicatedColumnScopeResource} {
		t.Run(string(scope), func(t *testing.T) {
			// Rows hold "a" in the dedicated column, 1 in generic attributes, and no value.
			rows := [][]*v1_common.KeyValue{
				{{Key: "mixed", Value: strOf("a")}, {Key: "peer", Value: strOf("x")}},
				{{Key: "mixed", Value: intOf(1)}, {Key: "peer", Value: strOf("y")}, {Key: "only-int", Value: strOf("q")}},
				{{Key: "peer", Value: strOf("z")}},
			}
			id := test.ValidTraceID(nil)
			tr := &tempopb.Trace{}
			for i, kvs := range rows {
				sp := &v1.Span{
					TraceId:           id,
					SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
					Name:              "test",
					StartTimeUnixNano: uint64(100 * time.Second),
					EndTimeUnixNano:   uint64(200 * time.Second),
				}
				rs := &v1.ResourceSpans{Resource: &v1_resource.Resource{}, ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{sp}}}}
				switch scope {
				case backend.DedicatedColumnScopeSpan:
					sp.Attributes = kvs
				case backend.DedicatedColumnScopeResource:
					rs.Resource.Attributes = kvs
				}
				tr.ResourceSpans = append(tr.ResourceSpans, rs)
			}

			dc := backend.DedicatedColumns{{Scope: scope, Name: "mixed", Type: backend.DedicatedColumnTypeString}}
			block := makeBackendBlockWithFillers(t, id, tr, dc)

			attrScope := traceql.AttributeScopeFromString(string(scope))
			mixed := traceql.NewScopedAttribute(attrScope, false, "mixed")
			peer := traceql.NewScopedAttribute(attrScope, false, "peer")
			unscoped := traceql.NewAttribute("mixed")

			testCases := []struct {
				name     string
				tag      traceql.Attribute
				cond     traceql.Condition
				expected []tempopb.TagValue
			}{
				{"values of mixed", mixed, traceql.Condition{Attribute: peer, Op: traceql.OpExists}, []tempopb.TagValue{stringTagValue("a"), intTagValue(1)}},
				{"values of unscoped mixed", unscoped, traceql.Condition{Attribute: peer, Op: traceql.OpExists}, []tempopb.TagValue{stringTagValue("a"), intTagValue(1)}},
				{"values of mixed where mixed exists", mixed, traceql.Condition{Attribute: mixed, Op: traceql.OpExists}, []tempopb.TagValue{stringTagValue("a"), intTagValue(1)}},
				{"values of peer where mixed exists", peer, traceql.Condition{Attribute: mixed, Op: traceql.OpExists}, []tempopb.TagValue{stringTagValue("x"), stringTagValue("y")}},
				{"values of peer where mixed doesn't exist", peer, traceql.Condition{Attribute: mixed, Op: traceql.OpNotExists}, []tempopb.TagValue{stringTagValue("z")}},
			}
			for _, tc := range testCases {
				t.Run(tc.name, func(t *testing.T) {
					require.ElementsMatch(t, tc.expected, tagValues(t, block, tc.tag, tc.cond))
				})
			}

			t.Run("names where mixed exists", func(t *testing.T) {
				var names []string
				req := traceql.FetchTagsRequest{Scope: attrScope, ConditionGroups: [][]traceql.Condition{{{Attribute: mixed, Op: traceql.OpExists}}}}
				require.NoError(t, block.FetchTagNames(t.Context(), req, func(name string, _ traceql.AttributeScope) bool {
					names = append(names, name)
					return false
				}, func(uint64) {}, common.DefaultSearchOptions()))
				require.Contains(t, names, "only-int")
			})
		})
	}

	// A resource condition on the same name doesn't select the span tag's values.
	t.Run("span mixed where resource mixed exists", func(t *testing.T) {
		id := test.ValidTraceID(nil)
		tr := &tempopb.Trace{}
		for i, kv := range []struct{ span, res *v1_common.KeyValue }{
			{span: &v1_common.KeyValue{Key: "mixed", Value: strOf("a")}, res: &v1_common.KeyValue{Key: "mixed", Value: strOf("r")}},
			{span: &v1_common.KeyValue{Key: "mixed", Value: intOf(1)}},
		} {
			rs := &v1.ResourceSpans{Resource: &v1_resource.Resource{}, ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{{
				TraceId:           id,
				SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
				Name:              "test",
				StartTimeUnixNano: uint64(100 * time.Second),
				EndTimeUnixNano:   uint64(200 * time.Second),
				Attributes:        []*v1_common.KeyValue{kv.span},
			}}}}}
			if kv.res != nil {
				rs.Resource.Attributes = []*v1_common.KeyValue{kv.res}
			}
			tr.ResourceSpans = append(tr.ResourceSpans, rs)
		}
		dc := backend.DedicatedColumns{
			{Scope: backend.DedicatedColumnScopeSpan, Name: "mixed", Type: backend.DedicatedColumnTypeString},
			{Scope: backend.DedicatedColumnScopeResource, Name: "mixed", Type: backend.DedicatedColumnTypeString},
		}
		block := makeBackendBlockWithFillers(t, id, tr, dc)

		spanMixed := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "mixed")
		resMixed := traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "mixed")
		require.ElementsMatch(t, []tempopb.TagValue{stringTagValue("a")}, tagValues(t, block, spanMixed, traceql.Condition{Attribute: resMixed, Op: traceql.OpExists}))
	})

	// Well-known columns also store values of another type in generic attributes.
	t.Run("values of well-known http.method", func(t *testing.T) {
		id := test.ValidTraceID(nil)
		tr := &tempopb.Trace{}
		for i, method := range []*v1_common.AnyValue{strOf("GET"), intOf(1)} {
			tr.ResourceSpans = append(tr.ResourceSpans, &v1.ResourceSpans{Resource: &v1_resource.Resource{}, ScopeSpans: []*v1.ScopeSpans{{Spans: []*v1.Span{{
				TraceId:           id,
				SpanId:            []byte{1, 2, 3, 4, 5, 6, 7, byte(i)},
				Name:              "test",
				StartTimeUnixNano: uint64(100 * time.Second),
				EndTimeUnixNano:   uint64(200 * time.Second),
				Attributes:        []*v1_common.KeyValue{{Key: LabelHTTPMethod, Value: method}, {Key: "peer", Value: strOf("x")}},
			}}}}})
		}
		block := makeBackendBlockWithFillers(t, id, tr, nil)

		method := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, LabelHTTPMethod)
		peer := traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "peer")
		require.ElementsMatch(t, []tempopb.TagValue{stringTagValue("GET"), intTagValue(1)}, tagValues(t, block, method, traceql.Condition{Attribute: peer, Op: traceql.OpExists}))
	})
}

func TestFetchTagValuesWithIDIntrinsics(t *testing.T) {
	const (
		traceA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		traceB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		spanA1 = "aaaaaaaaaaaaaa01"
		spanA2 = "aaaaaaaaaaaaaa02"
		spanB1 = "bbbbbbbbbbbbbb01"
		spanB2 = "bbbbbbbbbbbbbb02"
	)

	makeTrace := func(traceID, span1, span2, suffix string) *Trace {
		id, err := util.HexStringToTraceID(traceID)
		require.NoError(t, err)
		tr := fullyPopulatedTestTrace(id)
		tr.TraceID = id
		tr.TraceIDText = traceID

		s1, err := util.HexStringToSpanID(span1)
		require.NoError(t, err)
		s2, err := util.HexStringToSpanID(span2)
		require.NoError(t, err)
		tr.ResourceSpans[0].ScopeSpans[0].Spans[0].SpanID = s1
		tr.ResourceSpans[0].ScopeSpans[0].Spans[0].Name = "hello" + suffix
		tr.ResourceSpans[1].ScopeSpans[0].Spans[0].SpanID = s2
		tr.ResourceSpans[1].ScopeSpans[0].Spans[0].Name = "world" + suffix
		return tr
	}

	block := makeBackendBlockWithTraces(t, []*Trace{
		makeTrace(traceA, spanA1, spanA2, ""),
		makeTrace(traceB, spanB1, spanB2, "-b"),
	})

	testCases := []struct {
		name           string
		tag, query     string
		expectedValues []tempopb.TagValue
	}{
		{
			// Partial query from the Grafana query builder that crashed queriers
			name:           "span:id with empty trace:id and incomplete span:id",
			tag:            "span:id",
			query:          `{ trace:id = "" && span:id = }`,
			expectedValues: []tempopb.TagValue{},
		},
		{
			name:           "span:id filtered by trace:id",
			tag:            "span:id",
			query:          `{ trace:id = "` + traceA + `" }`,
			expectedValues: []tempopb.TagValue{stringTagValue(spanA1), stringTagValue(spanA2)},
		},
		{
			name:           "name filtered by trace:id",
			tag:            "name",
			query:          `{ trace:id = "` + traceB + `" }`,
			expectedValues: []tempopb.TagValue{stringTagValue("hello-b"), stringTagValue("world-b")},
		},
		{
			name:           "name filtered by span:id",
			tag:            "name",
			query:          `{ span:id = "` + spanB2 + `" }`,
			expectedValues: []tempopb.TagValue{stringTagValue("world-b")},
		},
		{
			name:           "span:id filtered by name",
			tag:            "span:id",
			query:          `{ name = "hello-b" }`,
			expectedValues: []tempopb.TagValue{stringTagValue(spanB1)},
		},
		{
			name:           "trace:id filtered by name",
			tag:            "trace:id",
			query:          `{ name = "world" }`,
			expectedValues: []tempopb.TagValue{stringTagValue(traceA)},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			conditionGroups, err := traceql.ExtractConditionGroups(tc.query, traceql.DefaultMaxConditionGroupsPerTagQuery)
			require.NoError(t, err)

			tag, err := traceql.ParseIdentifier(tc.tag)
			require.NoError(t, err)

			var (
				distinctValues = collector.NewDistinctValue(1_000_000, 0, 0, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
				fetcher        = traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
					return block.FetchTagValues(ctx, req, cb, func(uint64) {}, common.DefaultSearchOptions())
				})
			)

			err = traceql.NewEngine().ExecuteTagValues(t.Context(), tag, conditionGroups, traceql.MakeCollectTagValueFunc(distinctValues.Collect), fetcher, 0)
			require.NoError(t, err)

			actualValues := distinctValues.Values()
			sort.Slice(actualValues, func(i, j int) bool { return actualValues[i].Value < actualValues[j].Value })
			require.Equal(t, tc.expectedValues, actualValues)
		})
	}
}

func TestFetchTagValuesAllConditionsUnsupported(t *testing.T) {
	// A group of only start time conditions has no iterator.
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{0})})

	for _, intrinsic := range []traceql.Intrinsic{traceql.IntrinsicTraceStartTime, traceql.IntrinsicSpanStartTime} {
		t.Run(intrinsic.String(), func(t *testing.T) {
			attr := traceql.NewIntrinsic(intrinsic)
			req := traceql.FetchTagValuesRequest{
				TagName: attr,
				ConditionGroups: [][]traceql.Condition{{
					{Attribute: attr, Op: traceql.OpGreater, Operands: traceql.Operands{traceql.NewStaticDuration(0)}},
					{Attribute: attr, Op: traceql.OpNone},
				}},
			}

			err := block.FetchTagValues(t.Context(), req, func(traceql.Static) bool { return false }, func(uint64) {}, common.DefaultSearchOptions())
			require.NoError(t, err)
		})
	}

	t.Run("tag names", func(t *testing.T) {
		req := traceql.FetchTagsRequest{
			Scope: traceql.AttributeScopeTrace,
			ConditionGroups: [][]traceql.Condition{{
				{Attribute: traceql.NewIntrinsic(traceql.IntrinsicTraceStartTime), Op: traceql.OpGreater, Operands: traceql.Operands{traceql.NewStaticDuration(0)}},
			}},
		}

		err := block.FetchTagNames(t.Context(), req, func(string, traceql.AttributeScope) bool { return false }, func(uint64) {}, common.DefaultSearchOptions())
		require.NoError(t, err)
	})
}

func TestFetchTagsUnfilteredGroupFallsBackBeforeAnyGroupRuns(t *testing.T) {
	// No group runs before falling back to the unfiltered search, so an extra group reads nothing.
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{0})})

	var (
		startTime   = traceql.NewIntrinsic(traceql.IntrinsicSpanStartTime)
		unsupported = traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicTraceStartTime), Op: traceql.OpGreater, Operands: traceql.Operands{traceql.NewStaticDuration(0)}}
	)

	type readStats struct{ calls, bytes uint64 }
	measure := func(fetch func(common.MetricsCallback) error) readStats {
		var st readStats
		require.NoError(t, fetch(func(bytes uint64) {
			st.calls++
			st.bytes += bytes
		}))
		return st
	}

	t.Run("tag values", func(t *testing.T) {
		var (
			tagCond  = traceql.Condition{Attribute: startTime, Op: traceql.OpNone}
			filtered = traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicName), Op: traceql.OpEqual, Operands: traceql.Operands{traceql.NewStaticString("hello")}}
		)
		fetch := func(groups [][]traceql.Condition) func(common.MetricsCallback) error {
			return func(mcb common.MetricsCallback) error {
				req := traceql.FetchTagValuesRequest{TagName: startTime, ConditionGroups: groups}
				return block.FetchTagValues(t.Context(), req, func(traceql.Static) bool { return false }, mcb, common.DefaultSearchOptions())
			}
		}

		alone := measure(fetch([][]traceql.Condition{{unsupported, tagCond}}))
		withGroup := measure(fetch([][]traceql.Condition{{filtered, tagCond}, {unsupported, tagCond}}))

		require.Equal(t, readStats{calls: 1, bytes: alone.bytes}, withGroup)
	})

	t.Run("tag names", func(t *testing.T) {
		filtered := traceql.Condition{Attribute: traceql.NewIntrinsic(traceql.IntrinsicTraceDuration), Op: traceql.OpGreater, Operands: traceql.Operands{traceql.NewStaticDuration(1000 * time.Hour)}}
		fetch := func(groups [][]traceql.Condition) func(common.MetricsCallback) error {
			return func(mcb common.MetricsCallback) error {
				req := traceql.FetchTagsRequest{Scope: traceql.AttributeScopeTrace, ConditionGroups: groups}
				return block.FetchTagNames(t.Context(), req, func(string, traceql.AttributeScope) bool { return false }, mcb, common.DefaultSearchOptions())
			}
		}

		alone := measure(fetch([][]traceql.Condition{{unsupported}}))
		withGroup := measure(fetch([][]traceql.Condition{{filtered}, {unsupported}}))

		require.Equal(t, readStats{calls: 1, bytes: alone.bytes}, withGroup)
	})
}

func TestFetchTagValuesClosesGroupBeforeNextRuns(t *testing.T) {
	exporter := testSpans(t)
	block := makeBackendBlockWithTraces(t, []*Trace{fullyPopulatedTestTrace(common.ID{0})})

	ended := runTwoGroups(t, exporter, "myservice", "service2", "world", func(req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
		return block.FetchTagValues(t.Context(), req, cb, func(uint64) {}, common.DefaultSearchOptions())
	})
	require.Positive(t, ended)
}

// runTwoGroups returns how many iterators were closed when the second group's first value arrived.
func runTwoGroups(t *testing.T, exporter *tracetest.InMemoryExporter, first, second, secondValue string, fetch func(traceql.FetchTagValuesRequest, traceql.FetchTagValuesCallback) error) int {
	name := traceql.NewIntrinsic(traceql.IntrinsicName)
	group := func(service string) []traceql.Condition {
		return []traceql.Condition{
			{Attribute: traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"), Op: traceql.OpEqual, Operands: traceql.Operands{traceql.NewStaticString(service)}},
			{Attribute: name, Op: traceql.OpNone},
		}
	}
	req := traceql.FetchTagValuesRequest{TagName: name, ConditionGroups: [][]traceql.Condition{group(first), group(second)}}

	ended := -1
	require.NoError(t, fetch(req, func(v traceql.Static) bool {
		if ended < 0 && v.EncodeToString(false) == secondValue {
			ended = 0
			for _, s := range exporter.GetSpans() {
				if s.Name == "syncIterator" {
					ended++
				}
			}
		}
		return false
	}))
	require.NotEqual(t, -1, ended, "second group returned no value")
	return ended
}

// OTel only delegates to the first provider set, so share one per test binary.
var (
	testTraceExporter = tracetest.NewInMemoryExporter()
	testTraceOnce     sync.Once
)

func testSpans(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	testTraceOnce.Do(func() {
		otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(testTraceExporter)))
	})
	testTraceExporter.Reset()
	return testTraceExporter
}

func stringTagValue(v string) tempopb.TagValue { return tempopb.TagValue{Type: "string", Value: v} }
func intTagValue(v int64) tempopb.TagValue {
	return tempopb.TagValue{Type: "int", Value: fmt.Sprintf("%d", v)}
}

func BenchmarkFetchTagValues(b *testing.B) {
	testCases := []struct {
		tag   string
		query string
	}{
		{
			tag:   "span.http.url", // well known column
			query: `{resource.namespace="tempo-ops"}`,
		},
		{
			tag:   "span.component", // normal column
			query: `{resource.namespace="tempo-ops"}`,
		},
		{
			tag:   "span.http.url",
			query: `{resource.namespace="tempo-ops" && span.http.status_code=200}`,
		},
		{
			tag:   "resource.namespace",
			query: `{span.http.status_code=200}`,
		},
		// pathologic cases
		/*
			{
				tag:   "resource.k8s.node.name",
				query: `{span.http.method="GET"}`,
			},
			{
				tag:   "span.sampler.type",
				query: `{span.http.method="GET"}`,
			},
			{
				tag:   "span.sampler.type",
				query: `{resource.k8s.node.name>"aaa"}`,
			},
			{
				tag:   "resource.k8s.node.name",
				query: `{span.sampler.type>"aaa"}`,
			},
		*/
	}

	ctx := context.TODO()
	block := blockForBenchmarks(b)
	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		b.Run(fmt.Sprintf("tag: %s, query: %s", tc.tag, tc.query), func(b *testing.B) {
			distinctValues := collector.NewDistinctValue[tempopb.TagValue](1_000_000, 0, 0, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
			req, err := traceql.ExtractFetchSpansRequest(tc.query)
			require.NoError(b, err)

			tag, err := traceql.ParseIdentifier(tc.tag)
			require.NoError(b, err)

			// FetchTagValues expects the tag to be in the conditions with OpNone otherwise it will
			// fall back to the old tag search
			req.Conditions = append(req.Conditions, traceql.Condition{
				Attribute: tag,
			})

			autocompleteReq := traceql.FetchTagValuesRequest{
				ConditionGroups: [][]traceql.Condition{req.Conditions},
				TagName:         tag,
			}
			mc := collector.NewMetricsCollector()
			b.ResetTimer()

			for i := 0; i < b.N; i++ {
				err := block.FetchTagValues(ctx, autocompleteReq, traceql.MakeCollectTagValueFunc(distinctValues.Collect), mc.Add, opts)
				require.NoError(b, err)
			}
		})
	}
}

func BenchmarkFetchTags(b *testing.B) {
	testCases := []struct {
		query string
	}{
		{
			query: `{resource.namespace="tempo-ops"}`, // well known/dedicated column
		},
		{
			query: `{resource.k8s.node.name>"h"}`, // generic attribute
		},
		{
			query: `{span.http.status_code=200}`, // well known/dedicated column
		},
		{
			query: `{nestedSetParent=-1}`, // generic attribute
		},
		{
			query: `{rootName="Memcache.Put"}`, // trace level
		},
		// pathological cases
		/*
			{
				query: `{resource.k8s.node.name>"aaa"}`, // generic attribute
			},
			{
				query: `{span.http.method="GET"}`, // well known/dedicated column
			},
			{
				query: `{span.sampler.type>"aaa"}`, // generic attribute
			},
		*/
	}

	ctx := context.TODO()
	block := blockForBenchmarks(b)
	opts := common.DefaultSearchOptions()

	for _, tc := range testCases {
		for _, scope := range []traceql.AttributeScope{traceql.AttributeScopeSpan, traceql.AttributeScopeResource, traceql.AttributeScopeNone} {
			b.Run(fmt.Sprintf("query: %s %s", tc.query, scope), func(b *testing.B) {
				distinctStrings := collector.NewScopedDistinctString(1_000_000, 0, 0)
				req, err := traceql.ExtractFetchSpansRequest(tc.query)
				require.NoError(b, err)

				autocompleteReq := traceql.FetchTagsRequest{
					ConditionGroups: [][]traceql.Condition{req.Conditions},
					Scope:           scope,
				}
				mc := collector.NewMetricsCollector()
				b.ResetTimer()

				for i := 0; i < b.N; i++ {
					err := block.FetchTagNames(ctx, autocompleteReq, func(t string, scope traceql.AttributeScope) bool {
						distinctStrings.Collect(scope.String(), t)
						return false
					}, mc.Add, opts)
					require.NoError(b, err)
				}
			})
		}
	}
}
