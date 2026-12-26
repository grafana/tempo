package tempodb

import (
	"context"
	"math"
	"path"
	"sort"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/google/go-cmp/cmp"
	"github.com/grafana/tempo/v3/pkg/model"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	common_v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resource_v1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/grafana/tempo/v3/tempodb/wal"
	"github.com/stretchr/testify/require"
)

// queryRangeTestCasesTraceIDHex is the trace ID for span 30 in TestTempoDBQueryRange and the rate_with_traceid_filter case in queryRangeTestCases.
const queryRangeTestCasesTraceIDHex = "0102030405060708090a0b0c0d0e0f10"

// rateOverIntervals returns the expected rate() series for the default range, from the number of spans in each
// interval. mult is the number of sources that were merged.
func rateOverIntervals(mult float64, counts ...float64) []*tempopb.TimeSeries {
	samples := make([]tempopb.Sample, 0, len(counts))
	for i, c := range counts {
		samples = append(samples, tempopb.Sample{TimestampMs: int64(15_000 * (i + 1)), Value: mult * c / 15.0})
	}
	return []*tempopb.TimeSeries{{
		Labels:  []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "rate")},
		Samples: samples,
	}}
}

// countOverFullRange returns the expected count_over_time() series for 50s intervals over 1..100s.
func countOverFullRange(mult float64, counts ...float64) []*tempopb.TimeSeries {
	samples := make([]tempopb.Sample, 0, len(counts))
	for i, c := range counts {
		samples = append(samples, tempopb.Sample{TimestampMs: int64(50_000 * (i + 1)), Value: mult * c})
	}
	return []*tempopb.TimeSeries{{
		Labels:  []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "count_over_time")},
		Samples: samples,
	}}
}

func requestWithFullRange(q string) *tempopb.QueryRangeRequest {
	return &tempopb.QueryRangeRequest{
		Start: 1,
		End:   100 * uint64(time.Second),
		Step:  50 * uint64(time.Second),
		Query: q,
	}
}

func requestWithDefaultRange(q string) *tempopb.QueryRangeRequest {
	return &tempopb.QueryRangeRequest{
		Start: 1,
		End:   50 * uint64(time.Second),
		Step:  15 * uint64(time.Second),
		Query: q,
	}
}

var queryRangeTestCases = []struct {
	name string
	req  *tempopb.QueryRangeRequest
	// expectedL1 is the expected result of the first level of aggregation
	expectedL1 []*tempopb.TimeSeries
	// expectedL2 is the expected result of the second level of aggregation
	// if nil, the data is not changed and expected results are from previous step
	expectedL2 []*tempopb.TimeSeries
	// expectedL3 is the expected result of the third level of aggregation
	// if nil, the data is not changed and expected results are from previous step
	expectedL3 []*tempopb.TimeSeries
}{
	{
		name: "rate",
		req:  requestWithDefaultRange("{ } | rate()"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},        // Interval (0, 15], 15 spans at 1-15
					{TimestampMs: 30_000, Value: 1.0},        // Interval (15, 30], 15 spans
					{TimestampMs: 45_000, Value: 1.0},        // Interval (30, 45], 15 spans
					{TimestampMs: 60_000, Value: 5.0 / 15.0}, // Interval (45, 50], 5 spans
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// with two sources rate will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate_with_filter",
		req:  requestWithDefaultRange(`{ .service.name="even" } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7.0 / 15.0}, // Interval (0, 15], 7 spans at 2, 4, 6, 8, 10, 12, 14
					{TimestampMs: 30_000, Value: 8.0 / 15.0}, // Interval (15, 30], 8 spans at 16, 18, 20, 22, 24, 26, 28, 30
					{TimestampMs: 45_000, Value: 7.0 / 15.0}, // Interval (30, 45], 7 spans at 32, 34, 36, 38, 40, 42, 44
					{TimestampMs: 60_000, Value: 3.0 / 15.0}, // Interval (45, 50], 3 spans at 46, 48, 50
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// with two sources rate will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 8.0 / 15.0},
					{TimestampMs: 45_000, Value: 2 * 7.0 / 15.0},
					{TimestampMs: 60_000, Value: 2 * 3.0 / 15.0},
				},
			},
		},
	},
	// Negations return the complement of the comparison, and never the spans without the attribute.
	// The odd spans are at 1-49 in the intervals: 8 in (0, 15], 7 in (15, 30], 8 in (30, 45], 2 in (45, 50].
	{
		name:       "rate_with_negation",
		req:        requestWithDefaultRange(`{ !(.service.name="even") } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_scoped_negation",
		req:        requestWithDefaultRange(`{ !(resource.service.name="even") } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_negated_duration",
		req:        requestWithDefaultRange(`{ !(duration > 25s) } | rate()`), // spans of at most 25s: 15 in (0, 15], 10 in (15, 30]
		expectedL1: rateOverIntervals(1, 15, 10, 0, 0),
		expectedL2: rateOverIntervals(2, 15, 10, 0, 0),
	},
	{
		name: "count_over_time_with_negated_duration",
		req:  requestWithDefaultRange(`{ !(duration > 25s) } | count_over_time()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 10},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 10},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
	},
	{
		name:       "rate_with_flipped_negation",
		req:        requestWithDefaultRange(`{ .service.name!="even" } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_negated_regex",
		req:        requestWithDefaultRange(`{ !(.service.name=~"ev.*") } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_negated_regexes",
		req:        requestWithDefaultRange(`{ !(.service.name=~"ev.*" || .service.name=~"nomatch.*") } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_negated_and_duration",
		req:        requestWithDefaultRange(`{ .service.name="odd" && !(duration > 25s) } | rate()`), // odd spans of at most 25s: 8 in (0, 15], 5 in (15, 30]
		expectedL1: rateOverIntervals(1, 8, 5, 0, 0),
		expectedL2: rateOverIntervals(2, 8, 5, 0, 0),
	},
	{
		name:       "rate_with_negated_nil_check", // every span has a service name
		req:        requestWithDefaultRange(`{ !(.service.name = nil) } | rate()`),
		expectedL1: rateOverIntervals(1, 15, 15, 15, 5),
		expectedL2: rateOverIntervals(2, 15, 15, 15, 5),
	},
	{
		name:       "rate_with_negated_missing_nil_check", // no span has the attribute
		req:        requestWithDefaultRange(`{ !(span.missing != nil) } | rate()`),
		expectedL1: rateOverIntervals(1, 15, 15, 15, 5),
		expectedL2: rateOverIntervals(2, 15, 15, 15, 5),
	},
	{
		name:       "rate_with_negated_all_values", // no span matches the comparison or its negation
		req:        requestWithDefaultRange(`{ !(.service.name="even" || .service.name="odd") } | rate()`),
		expectedL1: rateOverIntervals(1, 0, 0, 0, 0),
		expectedL2: rateOverIntervals(2, 0, 0, 0, 0),
	},
	{
		name:       "rate_with_negated_missing_dedicated_attribute", // no span has the attribute
		req:        requestWithDefaultRange(`{ !(span.span-dedicated.01="x") } | rate()`),
		expectedL1: rateOverIntervals(1, 0, 0, 0, 0),
		expectedL2: rateOverIntervals(2, 0, 0, 0, 0),
	},
	{
		name:       "rate_with_negation_or_nil_check", // unknown || true is true
		req:        requestWithDefaultRange(`{ !(span.span-dedicated.01="x") || span.span-dedicated.01 = nil } | rate()`),
		expectedL1: rateOverIntervals(1, 15, 15, 15, 5),
		expectedL2: rateOverIntervals(2, 15, 15, 15, 5),
	},
	{
		name:       "rate_with_negation_or_filter", // odd spans: true || false, even spans: false || true
		req:        requestWithDefaultRange(`{ !(.service.name="even") || .service.name="even" } | rate()`),
		expectedL1: rateOverIntervals(1, 15, 15, 15, 5),
		expectedL2: rateOverIntervals(2, 15, 15, 15, 5),
	},
	{
		name:       "rate_with_negated_or_filter", // not (true || unknown) is false for even spans, not (false || unknown) is unknown for odd spans
		req:        requestWithDefaultRange(`{ !(.service.name="even" || .missing="x") } | rate()`),
		expectedL1: rateOverIntervals(1, 0, 0, 0, 0),
		expectedL2: rateOverIntervals(2, 0, 0, 0, 0),
	},
	{
		name:       "rate_with_negated_missing_attribute", // the attribute is unknown
		req:        requestWithDefaultRange(`{ !(.missing="x") } | rate()`),
		expectedL1: rateOverIntervals(1, 0, 0, 0, 0),
		expectedL2: rateOverIntervals(2, 0, 0, 0, 0),
	},
	{
		name:       "rate_with_event_nil_check", // only odd spans omit event.attr_b
		req:        requestWithDefaultRange(`{ event.attr_b = nil } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_event_and_nil_check",
		req:        requestWithDefaultRange(`{ event:name = "event_a" && event.attr_b = nil } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_event_or_nil_check",
		req:        requestWithDefaultRange(`{ event:name = "event_a" && (event.attr_a != "A" || event.attr_b = nil || event.attr_b = false) } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_link_nil_check", // only odd spans omit link.attr_b
		req:        requestWithDefaultRange(`{ link.attr_b = nil } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_link_and_nil_check",
		req:        requestWithDefaultRange(`{ link.attr_a = "A" && link.attr_b = nil } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	{
		name:       "rate_with_link_or_nil_check",
		req:        requestWithDefaultRange(`{ link.attr_a = "A" && (link.attr_a != "A" || link.attr_b = nil || link.attr_b = "other") } | rate()`),
		expectedL1: rateOverIntervals(1, 8, 7, 8, 2),
		expectedL2: rateOverIntervals(2, 8, 7, 8, 2),
	},
	// Spans 1..50 have a normal event/link, span 51 has an empty event/link, and spans 52..100 have none.
	{
		name:       "count_over_time_event_name_complementary",
		req:        requestWithFullRange(`{ event:name > "a" || event:name <= "a" } | count_over_time()`),
		expectedL1: countOverFullRange(1, 50, 1),
		expectedL2: countOverFullRange(2, 50, 1),
	},
	{
		name:       "count_over_time_event_name_empty",
		req:        requestWithFullRange(`{ event:name = "" } | count_over_time()`),
		expectedL1: countOverFullRange(1, 0, 1),
		expectedL2: countOverFullRange(2, 0, 1),
	},
	{
		name:       "count_over_time_event_time_complementary",
		req:        requestWithFullRange(`{ event:timeSinceStart > 1ms || event:timeSinceStart <= 1ms } | count_over_time()`),
		expectedL1: countOverFullRange(1, 50, 1),
		expectedL2: countOverFullRange(2, 50, 1),
	},
	{
		name:       "count_over_time_event_time_arithmetic",
		req:        requestWithFullRange(`{ event:timeSinceStart + 1ms > 0ms } | count_over_time()`),
		expectedL1: countOverFullRange(1, 50, 1),
		expectedL2: countOverFullRange(2, 50, 1),
	},
	{
		name:       "count_over_time_link_span_id_complementary",
		req:        requestWithFullRange(`{ link:spanID = "a" || link:spanID != "a" } | count_over_time()`),
		expectedL1: countOverFullRange(1, 50, 1),
		expectedL2: countOverFullRange(2, 50, 1),
	},
	{
		name:       "count_over_time_link_trace_id_complementary",
		req:        requestWithFullRange(`{ link:traceID = "a" || link:traceID != "a" } | count_over_time()`),
		expectedL1: countOverFullRange(1, 50, 1),
		expectedL2: countOverFullRange(2, 50, 1),
	},
	{
		name: "rate_with_rootservice_filter",
		req:  requestWithDefaultRange(`{ rootServiceName="even" } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7.0 / 15.0}, // Interval (0, 15], 7 spans at 2, 4, 6, 8, 10, 12, 14
					{TimestampMs: 30_000, Value: 8.0 / 15.0}, // Interval (15, 30], 8 spans at 16, 18, 20, 22, 24, 26, 28, 30
					{TimestampMs: 45_000, Value: 7.0 / 15.0}, // Interval (30, 45], 7 spans at 32, 34, 36, 38, 40, 42, 44
					{TimestampMs: 60_000, Value: 3.0 / 15.0}, // Interval (45, 50], 3 spans at 46, 48, 50
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// with two sources rate will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 8.0 / 15.0},
					{TimestampMs: 45_000, Value: 2 * 7.0 / 15.0},
					{TimestampMs: 60_000, Value: 2 * 3.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate_with_rootname_filter",
		req:  requestWithDefaultRange(`{ rootName="test" } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},        // Interval (0, 15], 15 spans at 1-15
					{TimestampMs: 30_000, Value: 1.0},        // Interval (15, 30], 15 spans
					{TimestampMs: 45_000, Value: 1.0},        // Interval (30, 45], 15 spans
					{TimestampMs: 60_000, Value: 5.0 / 15.0}, // Interval (45, 50], 5 spans
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// with two sources rate will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate_with_traceduration_filter",
		req:  requestWithDefaultRange(`{ traceDuration > 25s } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},          // Interval (0, 15], no spans with duration > 25s
					{TimestampMs: 30_000, Value: 5.0 / 15.0}, // Interval (15, 30], spans 26-30
					{TimestampMs: 45_000, Value: 1.0},        // Interval (30, 45], spans 31-45
					{TimestampMs: 60_000, Value: 5.0 / 15.0}, // Interval (45, 50], spans 46-50
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 2 * 5.0 / 15.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate_with_traceid_filter",
		req:  requestWithDefaultRange(`{ trace:id="` + queryRangeTestCasesTraceIDHex + `" } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 1.0 / 15.0}, // span 30 starts at 30s
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 2.0 / 15.0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
	},
	{
		name: "rate_with_childcount_filter",
		req:  requestWithDefaultRange(`{ span:childCount = 0 } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},        // Interval (0, 15], 15 spans at 1-15
					{TimestampMs: 30_000, Value: 1.0},        // Interval (15, 30], 15 spans
					{TimestampMs: 45_000, Value: 1.0},        // Interval (30, 45], 15 spans
					{TimestampMs: 60_000, Value: 5.0 / 15.0}, // Interval (45, 50], 5 spans
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate with sampling",
		req:  requestWithDefaultRange("{ } | rate() with (sample=0.75)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},        // Interval (0, 15], 15 spans at 1-15
					{TimestampMs: 30_000, Value: 1.0},        // Interval (15, 30], 15 spans
					{TimestampMs: 45_000, Value: 1.0},        // Interval (30, 45], 15 spans
					{TimestampMs: 60_000, Value: 5.0 / 15.0}, // Interval (45, 50], 5 spans
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// with two sources rate will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15.0 / 15.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "rate_no_spans",
		req:  requestWithDefaultRange(`{ .service.name="does_not_exist" } | rate()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
	},
	{
		name: "count_over_time",
		req:  requestWithDefaultRange(`{ } | count_over_time()`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15}, // Interval (0, 15], 15 spans
					{TimestampMs: 30_000, Value: 15}, // Interval (15, 30], 15 spans
					{TimestampMs: 45_000, Value: 15}, // Interval (30, 45], 15 spans
					{TimestampMs: 60_000, Value: 5},  // Interval (45, 50], 5 spans
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				// with two sources count will be doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
	},
	{
		name: "count_over_time_by",
		req:  requestWithDefaultRange(`{ } | count_over_time() by (.service.name)`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7}, // (0, 15]: [2, 4, 6, 8, 10, 12, 14] - total: 7
					{TimestampMs: 30_000, Value: 8}, // (15, 30]: [16, 18, 20, 22, 24, 26, 28, 30] - total: 8
					{TimestampMs: 45_000, Value: 7}, // (30, 45]: [32, 34, 36, 38, 40, 42, 44] - total: 7 (30 is now excluded)
					{TimestampMs: 60_000, Value: 3}, // (45, 50]: [46, 48, 50] - total: 3
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8}, // (0, 15]: [1, 3, 5, 7, 9, 11, 13, 15] - total: 8
					{TimestampMs: 30_000, Value: 7}, // (15, 30]: [17, 19, 21, 23, 25, 27, 29] - total: 7
					{TimestampMs: 45_000, Value: 8}, // (30, 45]: [31, 33, 35, 37, 39, 41, 43, 45] - total: 8
					{TimestampMs: 60_000, Value: 2}, // (45, 50]: [47, 49] - total: 2
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 8},
					{TimestampMs: 45_000, Value: 2 * 7},
					{TimestampMs: 60_000, Value: 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
		},
	},
	{
		name: "min_over_time",
		req:  requestWithDefaultRange("{ } | min_over_time(duration)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "min_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1},  // Interval (0, 15], min is 1
					{TimestampMs: 30_000, Value: 16}, // Interval (15, 30], min is 16
					{TimestampMs: 45_000, Value: 31}, // Interval (30, 45], min is 31
					{TimestampMs: 60_000, Value: 46}, // Interval (45, 50], min is 46
				},
			},
		},
		expectedL2: nil, // results should be the same: min(a, a) = a
	},
	{
		name: "max_over_time",
		req:  requestWithDefaultRange("{ } | max_over_time(duration)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15}, // Interval (0, 15], max is 15
					{TimestampMs: 30_000, Value: 30}, // Interval (15, 30], max is 30
					{TimestampMs: 45_000, Value: 45}, // Interval (30, 45], max is 45
					{TimestampMs: 60_000, Value: 50}, // Interval (45, 50], max is 50
				},
			},
		},
		expectedL2: nil, // results should be the same: max(a, a) = a
	},
	{
		name: "avg_over_time",
		req:  requestWithDefaultRange("{ } | avg_over_time(duration)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "avg_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 120 / 15.0}, // sum from 1 to 15 is 120
					{TimestampMs: 30_000, Value: 345 / 15.0}, // sum from 16 to 30 is 345
					{TimestampMs: 45_000, Value: 570 / 15.0}, // sum from 31 to 45 is 570
					{TimestampMs: 60_000, Value: 240 / 5.0},  // sum from 46 to 50 is 240
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "avg_over_time"),
					tempopb.MakeKeyValueString("__meta_type", "__count"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			// Sort order: fewer labels first, so avg series (2 labels) before __count (3 labels)
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "avg_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 120 / 15.0}, // sum from 1 to 15 is 120
					{TimestampMs: 30_000, Value: 345 / 15.0}, // sum from 16 to 30 is 345
					{TimestampMs: 45_000, Value: 570 / 15.0}, // sum from 31 to 45 is 570
					{TimestampMs: 60_000, Value: 240 / 5.0},  // sum from 46 to 50 is 240
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "avg_over_time"),
					tempopb.MakeKeyValueString("__meta_type", "__count"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "avg_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 120 / 15.0},
					{TimestampMs: 30_000, Value: 345 / 15.0},
					{TimestampMs: 45_000, Value: 570 / 15.0},
					{TimestampMs: 60_000, Value: 240 / 5.0},
				},
			},
		},
	},
	{
		name: "sum_over_time",
		req:  requestWithDefaultRange("{ } | sum_over_time(duration)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "sum_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 120}, // sum from 1 to 15 is 120
					{TimestampMs: 30_000, Value: 345}, // sum from 16 to 30 is 345 (including 30)
					{TimestampMs: 45_000, Value: 570}, // sum from 31 to 45 is 570
					{TimestampMs: 60_000, Value: 240}, // sum from 46 to 50 is 240
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "sum_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 120},
					{TimestampMs: 30_000, Value: 2 * 345},
					{TimestampMs: 45_000, Value: 2 * 570},
					{TimestampMs: 60_000, Value: 2 * 240},
				},
			},
		},
	},
	{
		name: "quantile_over_time",
		req:  requestWithDefaultRange("{ } | quantile_over_time(duration, .5)"),
		// first two levels for quantile are buckets and count, then on level 3 we can compute the quantile
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 1.073741824),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1}, // 1 number (1) is less than 1.07
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 2.147483648),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1}, // 1 number (2) is between 1.07 and 2.15
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 4.294967296),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2}, // 2 numbers (3, 4) are between 2.15 and 4.29
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 8.589934592),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 4}, // 5, 6, 7, 8
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 17.179869184),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7}, // 9, 10, 11, 12, 13, 14, 15 from interval (0,15]
					{TimestampMs: 30_000, Value: 2}, // 16, 17 from interval (15,30]
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 34.359738368),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 13}, // 18,19,20,21,22,23,24,25,26,27,28,29,30 from interval (15,30]
					{TimestampMs: 45_000, Value: 4},  // 31, 32, 33, 34 from interval (30,45]
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 68.719476736),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 11}, // 35,36,37,38,39,40,41,42,43,44,45 from interval (30,45]
					{TimestampMs: 60_000, Value: 5},  // 46,47,48,49,50 from interval (45,50]
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 1.073741824),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 2.147483648),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 4.294967296),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 2},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 8.589934592),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 4},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 17.179869184),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 2},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 34.359738368),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 2 * 13},
					{TimestampMs: 45_000, Value: 2 * 4},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 68.719476736),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 2 * 11},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueDouble("p", 0.5)},
				Samples: []tempopb.Sample{
					// 1 2 3 4 5 6 7 || 8 || 9 10 11 12 13 14 15
					{TimestampMs: 15_000, Value: 7.877004751727669},
					// 16 17 18 19 20 21 22 || 23 || 24 25 26 27 28 29 30
					{TimestampMs: 30_000, Value: 23.03449508051292},
					// Actual q50 is 38. On low number of samples, the quantile can be inaccurate
					// 31 32 33 34 35 36 37 || 38 || 39 40 41 42 43 44 45
					{TimestampMs: 45_000, Value: 42.83828931515888},
					// Actual q50 is 48
					// 46 47 || 48 || 49 50
					{TimestampMs: 60_000, Value: 48.592007999616804},
				},
			},
		},
	},
	{
		name: "histogram_over_time",
		req:  requestWithDefaultRange("{ } | histogram_over_time(duration)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 1.073741824),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1}, // 1 number (1) is less than 1.07
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 2.147483648),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1}, // 1 number (2) is between 1.07 and 2.15
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 4.294967296),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2}, // 2 numbers (3, 4) are between 2.15 and 4.29
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 8.589934592),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 4}, // 5, 6, 7, 8
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 17.179869184),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7}, // 9, 10, 11, 12, 13, 14, 15 from interval (0,15]
					{TimestampMs: 30_000, Value: 2}, // 16, 17 from interval (15,30]
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 34.359738368),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 13}, // 18,19,20,21,22,23,24,25,26,27,28,29,30 from interval (15,30]
					{TimestampMs: 45_000, Value: 4},  // 31, 32, 33, 34 from interval (30,45]
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 68.719476736),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 11}, // 35,36,37,38,39,40,41,42,43,44,45 from interval (30,45]
					{TimestampMs: 60_000, Value: 5},  // 46,47,48,49,50 from interval (45,50]
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 1.073741824),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 2.147483648),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 4.294967296),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 2},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 8.589934592),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 4},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 17.179869184),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 2},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 34.359738368),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 2 * 13},
					{TimestampMs: 45_000, Value: 2 * 4},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueDouble("__bucket", 68.719476736),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 2 * 11},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
	},
	{
		name:       "compare_no_spans",
		req:        requestWithDefaultRange(`{ .service.name="does_not_exist" } | compare({ })`),
		expectedL1: []*tempopb.TimeSeries{},
	},
	{
		name:       "compare_no_spans",
		req:        requestWithDefaultRange(`{ .service.name="does_not_exist" } | compare({ .service.name="does_not_exist_for_sure" })`),
		expectedL1: []*tempopb.TimeSeries{},
	},
	// --- Compare functions ---
	{
		name: "max_over_time_gt_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) > 30"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	{
		name: "max_over_time_gte_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) >= 30"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	{
		name: "max_over_time_lt_filter_seconds",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) < 30s"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
				},
			},
		},
	},
	{
		name: "max_over_time_lte_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) <= 30s"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
				},
			},
		},
	},
	{
		name: "max_over_time_eq_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) = 30"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 30},
				},
			},
		},
	},
	{
		name: "max_over_time_topk_gt_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) | topk(1) > 30"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	{
		name: "max_over_time_topk_gt_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) > 30 | topk(1)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	{
		name: "max_over_time_gt_filter",
		req:  requestWithDefaultRange("{ } | max_over_time(duration) > 30 with (sample=0.75)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	{
		name: "wrapped_max_over_time_gt_filter",
		req:  requestWithDefaultRange("({ } | max_over_time(duration)) > 30"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "max_over_time")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
	},
	// --- Non-standard range queries ---
	{
		name: "end<step",
		req: &tempopb.QueryRangeRequest{
			Start: 1,
			End:   3 * uint64(time.Second),
			Step:  5 * uint64(time.Second),
			Query: `{ } | count_over_time()`,
		},
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 5_000, Value: 3}, // 1, 2, 3
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 5_000, Value: 3 * 2},
				},
			},
		},
	},
	{
		name: "end=step",
		req: &tempopb.QueryRangeRequest{
			Start: 1,
			End:   5 * uint64(time.Second),
			Step:  5 * uint64(time.Second),
			Query: `{ } | count_over_time()`,
		},
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 5_000, Value: 5}, // 1, 2, 3, 4, 5
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 5_000, Value: 5 * 2},
				},
			},
		},
	},
	{
		name: "small step",
		req: &tempopb.QueryRangeRequest{
			Start: 1,
			End:   3 * uint64(time.Second),
			Step:  500 * uint64(time.Millisecond),
			Query: `{ } | count_over_time()`,
		},
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 500, Value: 0},
					{TimestampMs: 1000, Value: 1},
					{TimestampMs: 1500, Value: 0},
					{TimestampMs: 2000, Value: 1},
					{TimestampMs: 2500, Value: 0},
					{TimestampMs: 3000, Value: 1},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 500, Value: 0},
					{TimestampMs: 1000, Value: 2 * 1},
					{TimestampMs: 1500, Value: 0},
					{TimestampMs: 2000, Value: 2 * 1},
					{TimestampMs: 2500, Value: 0},
					{TimestampMs: 3000, Value: 2 * 1},
				},
			},
		},
	},
	{
		name: "aligned start is not zero",
		req: &tempopb.QueryRangeRequest{
			Start: 20 * uint64(time.Second),
			End:   50 * uint64(time.Second),
			Step:  10 * uint64(time.Second),
			Query: `{ } | count_over_time()`,
		},
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 10},
					{TimestampMs: 40_000, Value: 10},
					{TimestampMs: 50_000, Value: 10},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 2 * 10},
					{TimestampMs: 40_000, Value: 2 * 10},
					{TimestampMs: 50_000, Value: 2 * 10},
				},
			},
		},
	},
	{
		name: "not aligned start is not zero",
		req: &tempopb.QueryRangeRequest{
			Start: 21 * uint64(time.Second),
			End:   50 * uint64(time.Second),
			Step:  10 * uint64(time.Second),
			Query: `{ } | count_over_time()`,
		},
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 9},
					{TimestampMs: 40_000, Value: 10},
					{TimestampMs: 50_000, Value: 10},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 30_000, Value: 2 * 9},
					{TimestampMs: 40_000, Value: 2 * 10},
					{TimestampMs: 50_000, Value: 2 * 10},
				},
			},
		},
	},
	// --- Math operations ---
	{
		name: "math_max_over_time_gt_filter",
		req:  requestWithDefaultRange("({ } | max_over_time(duration)) + ({ } | max_over_time(duration)) > 60"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{tempopb.MakeKeyValueString("__name__", "(max_over_time + max_over_time)")},
				Samples: []tempopb.Sample{
					{TimestampMs: 45_000, Value: 90},  // 45+45
					{TimestampMs: 60_000, Value: 100}, // 50+50
				},
			},
		},
	},
	{
		// L1/L2 show the single deduplicated sub-expression (rate); L3 applies rate+rate = 2*accumulated.
		// With two sources (L2), accumulated rate = 2x. So L3 = 2*(2x) = 4x single-source rate.
		name: "math_rate_plus_rate",
		req:  requestWithDefaultRange("({} | rate()) + ({} | rate())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// Two sources: rate is summed, so doubled
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				// L3 applies rate+rate on the L2 accumulated value (2x), giving 4x single-source rate.
				// This is 2x the plain "{ } | rate()" L3 result from two sources.
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate + rate)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 4 * 1.0},
					{TimestampMs: 30_000, Value: 4 * 1.0},
					{TimestampMs: 45_000, Value: 4 * 1.0},
					{TimestampMs: 60_000, Value: 4 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "math_rate_minus_rate",
		req:  requestWithDefaultRange("({} | rate()) - ({} | rate())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate - rate)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
	},
	{
		name: "math_rate_plus_count_over_time",
		req:  requestWithDefaultRange("({} | rate()) + ({} | count_over_time())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				// Labels come from LHS (rate sub-expression)
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate + count_over_time)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2*1.0 + 2*15},
					{TimestampMs: 30_000, Value: 2*1.0 + 2*15},
					{TimestampMs: 45_000, Value: 2*1.0 + 2*15},
					{TimestampMs: 60_000, Value: 2*5.0/15.0 + 2*5},
				},
			},
		},
	},
	{
		// Order matters: LHS labels determine the result label. Here count_over_time is LHS.
		name: "math_count_over_time_minus_rate",
		req:  requestWithDefaultRange("({} | count_over_time()) - ({} | rate())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				// Labels come from LHS (count_over_time sub-expression)
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(count_over_time - rate)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2*15 - 2*1.0},
					{TimestampMs: 30_000, Value: 2*15 - 2*1.0},
					{TimestampMs: 45_000, Value: 2*15 - 2*1.0},
					{TimestampMs: 60_000, Value: 2*5 - 2*5.0/15.0},
				},
			},
		},
	},
	{
		// ({} | rate()) + ({resource.no_data = "no such spans"} | rate())
		// The no-data sub-expression produces all-zero rate. Adding zero = same as {} | rate().
		name: "math_rate_plus_no_data_rate",
		req:  requestWithDefaultRange(`({} | rate()) + ({resource.no_data = "no such spans"} | rate())`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate + rate)"),
				},
				// rate + 0 = rate (same as plain {} | rate() L3 from two sources)
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		// ({} | rate()) * ({resource.no_data = "no such spans"} | rate())
		// Multiplying by zero rate = zero everywhere.
		name: "math_rate_mul_no_data_rate",
		req:  requestWithDefaultRange(`({} | rate()) * ({resource.no_data = "no such spans"} | rate())`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate * rate)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
		},
	},
	{
		// ({} | rate()) / ({resource.no_data = "no such spans"} | rate())
		// Dividing by zero rate = NaN everywhere. NaN samples are dropped, so no data at all.
		name: "math_rate_div_no_data_rate",
		req:  requestWithDefaultRange(`({} | rate()) / ({resource.no_data = "no such spans"} | rate())`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		// rate/0 = NaN; NaN samples are dropped; empty series is not included → no data at all
		expectedL3: []*tempopb.TimeSeries{},
	},
	{
		// ({} | rate()) - ({resource.no_data = "no such spans"} | rate())
		// Subtracting zero rate = same as {} | rate().
		name: "math_rate_minus_no_data_rate",
		req:  requestWithDefaultRange(`({} | rate()) - ({resource.no_data = "no such spans"} | rate())`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.no_data = `no such spans` } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0},
					{TimestampMs: 30_000, Value: 0},
					{TimestampMs: 45_000, Value: 0},
					{TimestampMs: 60_000, Value: 0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate - rate)"),
				},
				// rate - 0 = rate (same as plain {} | rate() L3 from two sources)
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "math_max_plus_max_gt20",
		req:  requestWithDefaultRange("({ } | max_over_time(duration)) + ({ } | max_over_time(duration) > 20)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil, // max is idempotent: max(a, a) = a
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(max_over_time + max_over_time)"),
				},
				Samples: []tempopb.Sample{
					// t=15s: 15 + NaN = NaN (15 is not > 20)
					{TimestampMs: 30_000, Value: 60},  // 30 + 30
					{TimestampMs: 45_000, Value: 90},  // 45 + 45
					{TimestampMs: 60_000, Value: 100}, // 50 + 50
				},
			},
		},
	},
	{
		// ({ } | max_over_time(duration)) + ({ } | max_over_time(duration) > 20) < 100
		// Same math as above, but the outer < 100 filter drops t=60s (value=100 is not < 100).
		name: "math_max_plus_max_gt20_lt100",
		req:  requestWithDefaultRange("({ } | max_over_time(duration)) + ({ } | max_over_time(duration) > 20) < 100"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil, // max is idempotent
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(max_over_time + max_over_time)"),
				},
				Samples: []tempopb.Sample{
					// t=15s: 15 + Nan = Nan < 100 -> filtered out
					{TimestampMs: 30_000, Value: 60}, // 30 + 30 = 60 < 100 ✓
					{TimestampMs: 45_000, Value: 90}, // 45 + 45 = 90 < 100 ✓
					// t=60s: 50+50=100, not < 100 → filtered out
				},
			},
		},
	},
	{
		name: "math_max_gt30_plus_max_gt20",
		req:  requestWithDefaultRange("({ } | max_over_time(duration) > 30) + ({ } | max_over_time(duration) > 20)"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "max_over_time"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 30},
					{TimestampMs: 45_000, Value: 45},
					{TimestampMs: 60_000, Value: 50},
				},
			},
		},
		expectedL2: nil,
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(max_over_time + max_over_time)"),
				},
				// NOTE: NaN + NaN is converted to 0+0=0 by applyArithmeticOp (NaN inputs become 0).
				// This means t=15s appears with value 0 even though both sub-expressions were filtered out.
				Samples: []tempopb.Sample{
					// t=15s: NaN + NaN = NaN
					// t=30s: NaN + 30 = NaN
					{TimestampMs: 45_000, Value: 90},  // 45 + 45
					{TimestampMs: 60_000, Value: 100}, // 50 + 50
				},
			},
		},
	},
	{
		// ({ } | count_over_time() by (resource.service.name)) / ({ } | count_over_time())
		// Each per-service series is divided by the total count, giving the fraction of spans per service.
		name: "math_count_by_service_div_total_count",
		req:  requestWithDefaultRange("({ } | count_over_time() by (resource.service.name)) / ({ } | count_over_time())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7},
					{TimestampMs: 30_000, Value: 8},
					{TimestampMs: 45_000, Value: 7},
					{TimestampMs: 60_000, Value: 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8},
					{TimestampMs: 30_000, Value: 7},
					{TimestampMs: 45_000, Value: 8},
					{TimestampMs: 60_000, Value: 2},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 8},
					{TimestampMs: 45_000, Value: 2 * 7},
					{TimestampMs: 60_000, Value: 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				// even / total (fan-out: each service series divided by the single total series)
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 14.0 / 30.0}, // 2*7 / 2*15
					{TimestampMs: 30_000, Value: 16.0 / 30.0}, // 2*8 / 2*15
					{TimestampMs: 45_000, Value: 14.0 / 30.0},
					{TimestampMs: 60_000, Value: 6.0 / 10.0}, // 2*3 / 2*5
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 16.0 / 30.0}, // 2*8 / 2*15
					{TimestampMs: 30_000, Value: 14.0 / 30.0}, // 2*7 / 2*15
					{TimestampMs: 45_000, Value: 16.0 / 30.0},
					{TimestampMs: 60_000, Value: 4.0 / 10.0}, // 2*2 / 2*5
				},
			},
		},
	},
	{
		// Total count divided by each per-service count (fan-out: ungrouped LHS applied to each grouped RHS entry).
		name: "math_total_count_div_count_by_service",
		req:  requestWithDefaultRange("({ } | count_over_time()) / ({ } | count_over_time() by (resource.service.name))"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7},
					{TimestampMs: 30_000, Value: 8},
					{TimestampMs: 45_000, Value: 7},
					{TimestampMs: 60_000, Value: 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8},
					{TimestampMs: 30_000, Value: 7},
					{TimestampMs: 45_000, Value: 8},
					{TimestampMs: 60_000, Value: 2},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 8},
					{TimestampMs: 45_000, Value: 2 * 7},
					{TimestampMs: 60_000, Value: 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()by(resource.service.name)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				// total / even (fan-out: ungrouped LHS divided by each grouped RHS entry)
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 30.0 / 14.0}, // 2*15 / 2*7
					{TimestampMs: 30_000, Value: 30.0 / 16.0}, // 2*15 / 2*8
					{TimestampMs: 45_000, Value: 30.0 / 14.0}, // 2*15 / 2*7
					{TimestampMs: 60_000, Value: 10.0 / 6.0},  // 2*5 / 2*3
				},
			},
			{
				// total / odd
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("resource.service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 30.0 / 16.0}, // 2*15 / 2*8
					{TimestampMs: 30_000, Value: 30.0 / 14.0}, // 2*15 / 2*7
					{TimestampMs: 45_000, Value: 30.0 / 16.0}, // 2*15 / 2*8
					{TimestampMs: 60_000, Value: 10.0 / 4.0},  // 2*5 / 2*2
				},
			},
		},
	},
	{
		name: "math_count_by_service_plus_count_by_service",
		req:  requestWithDefaultRange("({} | count_over_time() by (.service.name)) + ({} | count_over_time() by (.service.name))"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7},
					{TimestampMs: 30_000, Value: 8},
					{TimestampMs: 45_000, Value: 7},
					{TimestampMs: 60_000, Value: 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8},
					{TimestampMs: 30_000, Value: 7},
					{TimestampMs: 45_000, Value: 8},
					{TimestampMs: 60_000, Value: 2},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 8},
					{TimestampMs: 45_000, Value: 2 * 7},
					{TimestampMs: 60_000, Value: 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 2 * 7},   // (2*7)+(2*7)
					{TimestampMs: 30_000, Value: 2 * 2 * 8},   // (2*8)+(2*8)
					{TimestampMs: 45_000, Value: 2 * 2 * 7},   // (2*7)+(2*7)
					{TimestampMs: 60_000, Value: 2 * 2 * 3.0}, // (2*3)+(2*3)
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 2 * 8},   // (2*8)+(2*8)
					{TimestampMs: 30_000, Value: 2 * 2 * 7},   // (2*7)+(2*7)
					{TimestampMs: 45_000, Value: 2 * 2 * 8},   // (2*8)+(2*8)
					{TimestampMs: 60_000, Value: 2 * 2 * 2.0}, // (2*2)+(2*2)
				},
			},
		},
	},
	{
		// ({resource.service.name="odd"} | count_over_time()) / ({ } | count_over_time())
		// Fraction of spans from "odd" service vs total.
		name: "math_odd_count_div_total_count",
		req:  requestWithDefaultRange(`({resource.service.name="odd"} | count_over_time()) / ({ } | count_over_time())`),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.service.name = `odd` } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8},
					{TimestampMs: 30_000, Value: 7},
					{TimestampMs: 45_000, Value: 8},
					{TimestampMs: 60_000, Value: 2},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ resource.service.name = `odd` } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(count_over_time / count_over_time)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 16.0 / 30.0}, // 2*8 / 2*15
					{TimestampMs: 30_000, Value: 14.0 / 30.0}, // 2*7 / 2*15
					{TimestampMs: 45_000, Value: 16.0 / 30.0},
					{TimestampMs: 60_000, Value: 4.0 / 10.0}, // 2*2 / 2*5
				},
			},
		},
	},
	// scalar operations
	{
		name: "math_scalar_mul_rate",
		req:  requestWithDefaultRange("({} | rate()) * 100"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 100 * 2 * 1.0},
					{TimestampMs: 30_000, Value: 100 * 2 * 1.0},
					{TimestampMs: 45_000, Value: 100 * 2 * 1.0},
					{TimestampMs: 60_000, Value: 100 * 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "math_scalar_rate_div_count",
		req:  requestWithDefaultRange("(60 * ({} | rate())) / ({} | count_over_time())"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 15},
					{TimestampMs: 30_000, Value: 15},
					{TimestampMs: 45_000, Value: 15},
					{TimestampMs: 60_000, Value: 5},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | rate()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "count_over_time"),
					tempopb.MakeKeyValueString("__query_fragment", "{ true } | count_over_time()"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 15},
					{TimestampMs: 30_000, Value: 2 * 15},
					{TimestampMs: 45_000, Value: 2 * 15},
					{TimestampMs: 60_000, Value: 2 * 5},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "(rate / count_over_time)"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: (60 * 2 * 1.0) / (2 * 15)},
					{TimestampMs: 30_000, Value: (60 * 2 * 1.0) / (2 * 15)},
					{TimestampMs: 45_000, Value: (60 * 2 * 1.0) / (2 * 15)},
					{TimestampMs: 60_000, Value: (60 * 2 * 5.0 / 15.0) / (2 * 5)},
				},
			},
		},
	},
	{
		name: "math_scalar_float_mul_rate",
		req:  requestWithDefaultRange("({} | rate()) * 0.5"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 0.5 * 2 * 1.0},
					{TimestampMs: 30_000, Value: 0.5 * 2 * 1.0},
					{TimestampMs: 45_000, Value: 0.5 * 2 * 1.0},
					{TimestampMs: 60_000, Value: 0.5 * 2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "math_scalar_count_by_service",
		req:  requestWithDefaultRange("({ } | count_over_time() by (.service.name)) * 100"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 7},
					{TimestampMs: 30_000, Value: 8},
					{TimestampMs: 45_000, Value: 7},
					{TimestampMs: 60_000, Value: 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 8},
					{TimestampMs: 30_000, Value: 7},
					{TimestampMs: 45_000, Value: 8},
					{TimestampMs: 60_000, Value: 2},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 7},
					{TimestampMs: 30_000, Value: 2 * 8},
					{TimestampMs: 45_000, Value: 2 * 7},
					{TimestampMs: 60_000, Value: 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 8},
					{TimestampMs: 30_000, Value: 2 * 7},
					{TimestampMs: 45_000, Value: 2 * 8},
					{TimestampMs: 60_000, Value: 2 * 2},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "even"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 100 * 2 * 7},
					{TimestampMs: 30_000, Value: 100 * 2 * 8},
					{TimestampMs: 45_000, Value: 100 * 2 * 7},
					{TimestampMs: 60_000, Value: 100 * 2 * 3},
				},
			},
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString(".service.name", "odd"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 100 * 2 * 8},
					{TimestampMs: 30_000, Value: 100 * 2 * 7},
					{TimestampMs: 45_000, Value: 100 * 2 * 8},
					{TimestampMs: 60_000, Value: 100 * 2 * 2},
				},
			},
		},
	},
	{
		name: "math_scalar_mul_then_filter",
		req:  requestWithDefaultRange("({} | rate()) * 100 > 150"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				// rate*100 = (200, 200, 200, 66.7). Only the first three are > 150 → they pass
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 100 * 2 * 1.0},
					{TimestampMs: 30_000, Value: 100 * 2 * 1.0},
					{TimestampMs: 45_000, Value: 100 * 2 * 1.0},
					// 100 * 2 * 5 / 15 is filtered out
				},
			},
		},
	},
	{
		// Multiply by negative: rate * (-1)
		name: "math_scalar_mul_negative",
		req:  requestWithDefaultRange("({} | rate()) * -1"),
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: -2 * 1.0},
					{TimestampMs: 30_000, Value: -2 * 1.0},
					{TimestampMs: 45_000, Value: -2 * 1.0},
					{TimestampMs: 60_000, Value: -2 * 5.0 / 15.0},
				},
			},
		},
	},
	{
		name: "math_operation_order",
		req:  requestWithDefaultRange("({} | rate()) * (6 / 2 * (1+2))"), // is unterpreted as (6÷2)×(1+2)
		expectedL1: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 1.0},
					{TimestampMs: 30_000, Value: 1.0},
					{TimestampMs: 45_000, Value: 1.0},
					{TimestampMs: 60_000, Value: 5.0 / 15.0},
				},
			},
		},
		expectedL2: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0},
					{TimestampMs: 30_000, Value: 2 * 1.0},
					{TimestampMs: 45_000, Value: 2 * 1.0},
					{TimestampMs: 60_000, Value: 2 * 5.0 / 15.0},
				},
			},
		},
		expectedL3: []*tempopb.TimeSeries{
			{
				Labels: []common_v1.KeyValue{
					tempopb.MakeKeyValueString("__name__", "rate"),
				},
				Samples: []tempopb.Sample{
					{TimestampMs: 15_000, Value: 2 * 1.0 * 9},
					{TimestampMs: 30_000, Value: 2 * 1.0 * 9},
					{TimestampMs: 45_000, Value: 2 * 1.0 * 9},
					{TimestampMs: 60_000, Value: 2 * 5.0 * 9 / 15.0},
				},
			},
		},
	},
}

var expectedCompareTs = []*tempopb.TimeSeries{
	{
		Labels: []common_v1.KeyValue{
			tempopb.MakeKeyValueString("__meta_type", "baseline"),
			tempopb.MakeKeyValueString("resource.service.name", "odd"),
		},
		Samples: []tempopb.Sample{
			{TimestampMs: 15_000, Value: 8},
			{TimestampMs: 30_000, Value: 7},
			{TimestampMs: 45_000, Value: 8},
			{TimestampMs: 60_000, Value: 2},
		},
	},
	{
		Labels: []common_v1.KeyValue{
			tempopb.MakeKeyValueString("__meta_type", "baseline_total"),
			tempopb.MakeKeyValueString("resource.service.name", "nil"),
		},
		Samples: []tempopb.Sample{
			{TimestampMs: 15_000, Value: 8},
			{TimestampMs: 30_000, Value: 7},
			{TimestampMs: 45_000, Value: 8},
			{TimestampMs: 60_000, Value: 2},
		},
	},
	{
		Labels: []common_v1.KeyValue{
			tempopb.MakeKeyValueString("__meta_type", "selection"),
			tempopb.MakeKeyValueString("resource.service.name", "even"),
		},
		Samples: []tempopb.Sample{
			{TimestampMs: 15_000, Value: 7},
			{TimestampMs: 30_000, Value: 8},
			{TimestampMs: 45_000, Value: 7},
			{TimestampMs: 60_000, Value: 3},
		},
	},
	{
		Labels: []common_v1.KeyValue{
			tempopb.MakeKeyValueString("__meta_type", "selection_total"),
			tempopb.MakeKeyValueString("resource.service.name", "nil"),
		},
		Samples: []tempopb.Sample{
			{TimestampMs: 15_000, Value: 7},
			{TimestampMs: 30_000, Value: 8},
			{TimestampMs: 45_000, Value: 7},
			{TimestampMs: 60_000, Value: 3},
		},
	},
}

// TestTempoDBQueryRange tests the metrics query functionality of TempoDB by verifying various types of
// time-series queries on trace data. The test:
//
// 1. Sets up a test environment
//
// 2. Generates test data:
//   - 100 test spans distributed across 1-100 seconds
//   - Each span's duration equals its start time (e.g. span at 2s has duration 2s)
//   - Spans are tagged with service names "even" or "odd" based on their start time
//
// 3. Tests various query types:
//   - Rate queries (rate(), rate() with filters)
//   - Count queries (count_over_time(), count_over_time() by service)
//   - Statistical queries (min, max, avg, sum, quantile, histogram)
//   - Edge cases with different time ranges and step sizes
//
// 4. Validates results at three processing levels covering the whole query pipeline:
//   - Level 1: Initial query results
//   - Level 2: Results after first aggregation simulating multiple sources
//   - Level 3: Final aggregation results
func TestTempoDBQueryRange(t *testing.T) {
	for _, blockVersion := range []string{vparquet5.VersionString, vcg1.VersionString} {
		t.Run(blockVersion, func(t *testing.T) {
			testTempoDBQueryRange(t, blockVersion)
		})
	}
}

func testTempoDBQueryRange(t *testing.T, blockVersion string) {
	var (
		ctx     = t.Context()
		tempDir = t.TempDir()
		e       = traceql.NewEngine()
	)

	dc := backend.DedicatedColumns{
		{Scope: "resource", Name: "res-dedicated.01", Type: "string"},
		{Scope: "resource", Name: "res-dedicated.02", Type: "string"},
		{Scope: "span", Name: "span-dedicated.01", Type: "string"},
		{Scope: "span", Name: "span-dedicated.02", Type: "string"},
	}
	r, w, c, err := New(&Config{
		Backend: backend.Local,
		Local: &local.Config{
			Path: path.Join(tempDir, "traces"),
		},
		Block: &common.BlockConfig{
			BloomFP:             .01,
			BloomShardSizeBytes: 100_000,
			Version:             blockVersion,
			RowGroupSizeBytes:   10000,
			DedicatedColumns:    dc,
		},
		WAL: &wal.Config{
			Filepath:       path.Join(tempDir, "wal"),
			IngestionSlack: time.Since(time.Time{}),
		},
		Search: &SearchConfig{
			ChunkSizeBytes:  1_000_000,
			ReadBufferCount: 8, ReadBufferSizeBytes: 4 * 1024 * 1024,
		},
		BlocklistPoll: 0,
	}, nil, log.NewNopLogger())
	require.NoError(t, err)

	err = c.EnableCompaction(ctx, &CompactorConfig{
		MaxCompactionRange:      time.Hour,
		BlockRetention:          0,
		CompactedBlockRetention: 0,
	}, &mockSharder{}, &mockOverrides{})
	require.NoError(t, err)

	r.EnablePolling(ctx, &mockJobSharder{})

	// Write to wal
	wal := w.WAL()

	meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: testTenantID, DedicatedColumns: dc}
	head, err := wal.NewBlock(meta, model.CurrentEncoding)
	require.NoError(t, err)
	dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

	knownTraceID, err := util.HexStringToTraceID(queryRangeTestCasesTraceIDHex)
	require.NoError(t, err)

	totalSpans := 100
	for i := 1; i <= totalSpans; i++ {
		tid := test.ValidTraceID(nil)
		if i == 30 {
			tid = knownTraceID
		}

		sp := test.MakeSpan(tid)
		sp.ParentSpanId = nil // ensure root span/service names are populated

		// Start time is i seconds
		sp.StartTimeUnixNano = uint64(i * int(time.Second))

		// Duration is i seconds
		sp.EndTimeUnixNano = sp.StartTimeUnixNano + uint64(i*int(time.Second))

		// Deterministic events and links: spans 1..50 have normal events/links (even spans set attr_b,
		// odd spans omit it), span 51 has an empty event/link, and spans 52..100 have neither.
		var svcName string
		if i%2 == 0 {
			svcName = "even"
		} else {
			svcName = "odd"
		}
		switch {
		case i <= 50:
			sp.Events = []*v1.Span_Event{{
				Name:         "event_a",
				TimeUnixNano: sp.StartTimeUnixNano,
				Attributes: []*common_v1.KeyValue{
					tempopb.MakeKeyValueStringPtr("attr_a", "A"),
				},
			}}
			sp.Links = []*v1.Span_Link{{
				TraceId: tid,
				SpanId:  sp.SpanId,
				Attributes: []*common_v1.KeyValue{
					tempopb.MakeKeyValueStringPtr("attr_a", "A"),
				},
			}}
			if i%2 == 0 {
				sp.Events[0].Attributes = append(sp.Events[0].Attributes, boolKV("attr_b"))
				sp.Links[0].Attributes = append(sp.Links[0].Attributes, tempopb.MakeKeyValueStringPtr("attr_b", "B"))
			}
		case i == 51:
			sp.Events = []*v1.Span_Event{{
				Name:         "",
				TimeUnixNano: sp.StartTimeUnixNano,
			}}
			sp.Links = []*v1.Span_Link{{}}
		default:
			sp.Events = nil
			sp.Links = nil
		}

		tr := &tempopb.Trace{
			ResourceSpans: []*v1.ResourceSpans{
				{
					Resource: &resource_v1.Resource{
						Attributes: []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("service.name", svcName)},
					},
					ScopeSpans: []*v1.ScopeSpans{
						{
							Spans: []*v1.Span{
								sp,
							},
						},
					},
				},
			},
		}

		b1, err := dec.PrepareForWrite(tr, 0, 0)
		require.NoError(t, err)

		b2, err := dec.ToObject([][]byte{b1})
		require.NoError(t, err)
		err = head.Append(tid, b2, 0, 0, true)
		require.NoError(t, err)
	}

	// Complete block
	block, err := w.CompleteBlock(ctx, head)
	require.NoError(t, err)

	f := traceql.NewSpansetFetcherWrapperBoth(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
		return block.Fetch(ctx, req, common.DefaultSearchOptions())
	}, func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
		return block.FetchSpans(ctx, req, common.DefaultSearchOptions())
	})

	for _, tc := range queryRangeTestCases {
		runTestWithHint := func(t *testing.T, opts ...traceql.CompileOption) {
			eval, err := e.CompileMetricsQueryRange(tc.req, opts...)
			require.NoError(t, err)

			err = eval.Do(ctx, f, 0, 0, 0)
			require.NoError(t, err)

			actual := eval.Results().ToProto(tc.req)
			expected := tc.expectedL1

			// Slice order is not deterministic, so we sort the slices before comparing
			sortTimeSeries(actual)
			sortTimeSeries(expected)

			if diff := cmp.Diff(expected, actual, floatComparer); diff != "" {
				t.Errorf("Unexpected results for Level 1 processing. Query: %v\n Diff: %v", tc.req.Query, diff)
			}

			evalLevel2, err := e.CompileMetricsQueryRangeNonRaw(tc.req, traceql.AggregateModeSum)
			require.NoError(t, err)
			evalLevel2.ObserveSeries(actual)
			evalLevel2.ObserveSeries(actual) // emulate merging from two sources
			actual = evalLevel2.Results().ToProto(tc.req)
			sortTimeSeries(actual)

			if tc.expectedL2 != nil {
				expected = tc.expectedL2
				sortTimeSeries(expected)
			}

			if diff := cmp.Diff(expected, actual, floatComparer); diff != "" {
				t.Errorf("Unexpected results for Level 2 processing. Query: %v\n Diff: %v", tc.req.Query, diff)
			}

			evalLevel3, err := e.CompileMetricsQueryRangeNonRaw(tc.req, traceql.AggregateModeFinal)
			require.NoError(t, err)
			evalLevel3.ObserveSeries(actual)
			actual = evalLevel3.Results().ToProto(tc.req)
			sortTimeSeries(actual)

			if tc.expectedL3 != nil {
				expected = tc.expectedL3
			} else {
				// Final aggregation strips __query_fragment; expected is still L2, so strip it for comparison.
				expected = stripQueryFragmentLabel(expected)
			}
			sortTimeSeries(expected)

			if diff := cmp.Diff(expected, actual, floatComparer); diff != "" {
				t.Errorf("Unexpected results for Level 3 processing. Query: %v\n Diff: %v", tc.req.Query, diff)
			}
		}

		t.Run(tc.name, func(t *testing.T) {
			runTestWithHint(t, traceql.WithSpanOnlyFetch(false))
		})

		t.Run(tc.name+"/new", func(t *testing.T) {
			runTestWithHint(t, traceql.WithSpanOnlyFetch(true))
		})

		// The demorgan rewrite is an optimization, so the results are the same without it.
		t.Run(tc.name+"/no demorgan", func(t *testing.T) {
			runTestWithHint(t, traceql.WithSpanOnlyFetch(false), traceql.WithSkipOptimization(traceql.TransformationDeMorgan))
		})

		t.Run(tc.name+"/new/no demorgan", func(t *testing.T) {
			runTestWithHint(t, traceql.WithSpanOnlyFetch(true), traceql.WithSkipOptimization(traceql.TransformationDeMorgan))
		})
	}

	t.Run("compare", func(t *testing.T) {
		// compare operation generates enormous amount of time series,
		// so we filter by service.name to test at least part of the results
		req := requestWithDefaultRange(`{} | compare({ .service.name="even" })`)

		// Level 1
		eval, err := e.CompileMetricsQueryRange(req)
		require.NoError(t, err)

		err = eval.Do(ctx, f, 0, 0, 0)
		require.NoError(t, err)

		actual := eval.Results().ToProto(req)

		const labelName = `resource.service.name`
		targetTs := filterTimeSeriesByLabel(actual, labelName)
		sortTimeSeries(targetTs)
		require.Equal(t, expectedCompareTs, targetTs)

		// Level 2
		evalLevel2, err := e.CompileMetricsQueryRangeNonRaw(req, traceql.AggregateModeSum)
		require.NoError(t, err)
		evalLevel2.ObserveSeries(actual)
		actual = evalLevel2.Results().ToProto(req)

		targetTs = filterTimeSeriesByLabel(actual, labelName)
		sortTimeSeries(targetTs)
		require.Equal(t, expectedCompareTs, targetTs)

		// Level 3
		evalLevel3, err := e.CompileMetricsQueryRangeNonRaw(req, traceql.AggregateModeFinal)
		require.NoError(t, err)
		evalLevel3.ObserveSeries(actual)
		actual = evalLevel3.Results().ToProto(req)

		targetTs = filterTimeSeriesByLabel(actual, labelName)
		sortTimeSeries(targetTs)
		// Final aggregation strips __query_fragment from labels
		expectedCompareL3 := stripQueryFragmentLabel(expectedCompareTs)
		sortTimeSeries(expectedCompareL3)
		require.Equal(t, expectedCompareL3, targetTs)
	})
}

func sortTimeSeries(ts []*tempopb.TimeSeries) {
	sort.Slice(ts, func(i, j int) bool {
		if len(ts[i].Labels) != len(ts[j].Labels) {
			return len(ts[i].Labels) < len(ts[j].Labels)
		}

		for l := range ts[i].Labels {
			if ts[i].Labels[l].Key != ts[j].Labels[l].Key {
				return ts[i].Labels[l].Key < ts[j].Labels[l].Key
			}
			si := ts[i].Labels[l].Value.String()
			sj := ts[j].Labels[l].Value.String()
			if si != sj {
				return si < sj
			}
		}

		// All equal
		return false
	})
}

var floatComparer = cmp.Comparer(func(x, y float64) bool {
	return math.Abs(x-y) < 1e-6
})

// stripQueryFragmentLabel returns a copy of the time series slice with the __query_fragment label removed from each series.
// The Final aggregation stage strips this label, so expected L2 results need it removed when comparing to L3 actual.
func stripQueryFragmentLabel(ts []*tempopb.TimeSeries) []*tempopb.TimeSeries {
	if ts == nil {
		return nil
	}
	const queryFragmentLabel = "__query_fragment"
	out := make([]*tempopb.TimeSeries, len(ts))
	for i, s := range ts {
		labels := make([]common_v1.KeyValue, 0, len(s.Labels))
		for _, l := range s.Labels {
			if l.Key != queryFragmentLabel {
				labels = append(labels, l)
			}
		}
		out[i] = &tempopb.TimeSeries{Labels: labels, Samples: s.Samples, Exemplars: s.Exemplars}
	}
	return out
}

// filterTimeSeriesByLabel filters the time series to the ones including the given label name.
func filterTimeSeriesByLabel(ts []*tempopb.TimeSeries, labelName string) []*tempopb.TimeSeries {
	var targetTs []*tempopb.TimeSeries
	for _, ts := range ts {
		for _, l := range ts.Labels {
			if l.Key == labelName {
				targetTs = append(targetTs, ts)
				break
			}
		}
	}
	return targetTs
}
