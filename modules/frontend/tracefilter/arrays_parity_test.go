package tracefilter

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/model"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	commonv1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resourcev1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet4"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// arrayParityDivergence pins the result of a query on which vp5 and the Filter disagree. The values
// are the comma separated names of the matched spans, or "error: ..." for a failed query.
type arrayParityDivergence struct {
	search, filter string
}

// arrayParityDivergences lists the known divergences of TestArrayAttributeParity. vp5 fetches only
// the array elements that match a condition, so the engine never sees the whole array. The Filter
// evaluates the whole array: ANY semantics for =, =~ and ordering operators, ALL semantics for !=
// and !~. Remove an entry once vp5 returns the same result as the Filter.
var arrayParityDivergences = map[string]arrayParityDivergence{
	`{ span.tags != "a" }`:                                  {search: "A,C", filter: "C"},
	`{ span.tags !~ "a.*" }`:                                {search: "A,C", filter: "C"},
	`{ !(span.tags = "a") }`:                                {search: "A,C", filter: "C"},
	`{ span.tags = "a" && span.tags != "b" }`:               {search: "A,B,D", filter: "B,D"},
	`{ span.tags != "a" && span.tags != "b" }`:              {search: "A,C", filter: ""},
	`{ span.tags !~ "a" && span.tags !~ "z" }`:              {search: "A,C", filter: "C"},
	`{ span.tags != "a" || name = "nope" }`:                 {search: "A,C", filter: "C"},
	`{ !(span.tags = "a" || span.tags = "b") }`:             {search: "A,C", filter: ""},
	`{ !(span.tags = "a" || span.tags = "z") }`:             {search: "A,C", filter: "C"},
	`{ !(span.tags =~ "a.*") }`:                             {search: "A,C", filter: "C"},
	`{ !(span.tags = "a" && name = "A") }`:                  {search: "A,B,C,D,E", filter: "B,C,D,E"},
	`{ span.dtags != "a" }`:                                 {search: "A,C", filter: "C"},
	`{ span.dtags !~ "a.*" }`:                               {search: "A,C", filter: "C"},
	`{ !(span.dtags = "a") }`:                               {search: "A,C", filter: "C"},
	`{ span.dtags = "a" && span.dtags != "b" }`:             {search: "A,B,D", filter: "B,D"},
	`{ span.dtags != "a" && span.dtags != "b" }`:            {search: "A,C", filter: ""},
	`{ span.dtags !~ "a" && span.dtags !~ "z" }`:            {search: "A,C", filter: "C"},
	`{ span.dtags != "a" || name = "nope" }`:                {search: "A,C", filter: "C"},
	`{ !(span.dtags = "a" || span.dtags = "b") }`:           {search: "A,C", filter: ""},
	`{ !(span.dtags = "a" || span.dtags = "z") }`:           {search: "A,C", filter: "C"},
	`{ !(span.dtags =~ "a.*") }`:                            {search: "A,C", filter: "C"},
	`{ !(span.dtags = "a" || span.other = "x") }`:           {search: "A", filter: ""},
	`{ !(span.dtags = "a" && name = "A") }`:                 {search: "A,B,C,D,E", filter: "B,C,D,E"},
	`{ resource.rtags != "a" }`:                             {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rtags !~ "a.*" }`:                           {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rtags = "a") }`:                           {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rtags = "a" && resource.rtags != "b" }`:     {search: "A,B", filter: ""},
	`{ resource.rtags !~ "a" && resource.rtags !~ "z" }`:    {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rtags != "a" || name = "nope" }`:            {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rtags = "a" || resource.rtags = "z") }`:   {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rtags =~ "a.*") }`:                        {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rtags = "a" || span.other = "x") }`:       {search: "A", filter: ""},
	`{ !(resource.rtags = "a" && name = "A") }`:             {search: "A,B,C,D,E", filter: "B,C,D,E"},
	`{ resource.rdtags != "a" }`:                            {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rdtags !~ "a.*" }`:                          {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rdtags = "a") }`:                          {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rdtags = "a" && resource.rdtags != "b" }`:   {search: "A,B", filter: ""},
	`{ resource.rdtags !~ "a" && resource.rdtags !~ "z" }`:  {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rdtags != "a" || name = "nope" }`:           {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rdtags = "a" || resource.rdtags = "z") }`: {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rdtags =~ "a.*") }`:                       {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ !(resource.rdtags = "a" || span.other = "x") }`:      {search: "A", filter: ""},
	`{ !(resource.rdtags = "a" && name = "A") }`:            {search: "A,B,C,D,E", filter: "B,C,D,E"},
	`{ event.etags != "a" }`:                                {search: "A", filter: ""},
	`{ event.etags !~ "a.*" }`:                              {search: "A", filter: ""},
	`{ event.etags = "a" && event.etags != "b" }`:           {search: "A", filter: ""},
	`{ event.etags !~ "a" && event.etags !~ "z" }`:          {search: "A", filter: ""},
	`{ event.etags != "a" || name = "nope" }`:               {search: "A", filter: ""},
	`{ event.etags = nil }`:                                 {search: "", filter: "B,C,D,E"},
	`{ .tags != "a" }`:                                      {search: "A,C", filter: "C"},
	`{ .tags !~ "a.*" }`:                                    {search: "A,C", filter: "C"},
	`{ !(.tags = "a") }`:                                    {search: "A,C", filter: "C"},
	`{ .tags = "a" && .tags != "b" }`:                       {search: "A,B,D", filter: "B,D"},
	`{ .tags != "a" && .tags != "b" }`:                      {search: "A,C", filter: ""},
	`{ .tags !~ "a" && .tags !~ "z" }`:                      {search: "A,C", filter: "C"},
	`{ .tags != "a" || name = "nope" }`:                     {search: "A,C", filter: "C"},
	`{ !(.tags = "a" || .tags = "b") }`:                     {search: "A,C", filter: ""},
	`{ !(.tags = "a" || .tags = "z") }`:                     {search: "A,C", filter: "C"},
	`{ !(.tags =~ "a.*") }`:                                 {search: "A,C", filter: "C"},
	`{ !(.tags = "a" && name = "A") }`:                      {search: "A,B,C,D,E", filter: "B,C,D,E"},
	`{ span.ports != 80 }`:                                  {search: "A,C", filter: "C"},
	`{ !(span.ports = 80) }`:                                {search: "A,C", filter: "C"},
	`{ span.dports != 80 }`:                                 {search: "A,C", filter: "C"},
	`{ !(span.dports = 80) }`:                               {search: "A,C", filter: "C"},
}

// arrayParityUnsupported lists the queries that TraceQL rejects for now. Both sides must fail.
var arrayParityUnsupported = map[string]bool{
	`{ !(event.etags = "a") }`:                      true,
	`{ !(event.etags != "a") }`:                     true,
	`{ !(event.etags = "a" || event.etags = "b") }`: true,
	`{ !(event.etags = "a" || event.etags = "z") }`: true,
	`{ !(event.etags =~ "a.*") }`:                   true,
	`{ !(event.etags > "b") }`:                      true,
	`{ !(event.etags = "a" || span.other = "x") }`:  true,
	`{ !(event.etags = "a" && name = "A") }`:        true,
	`{ .tags = nil }`:                               true,
}

// arrayParityArrayFetchDivergences lists the divergences that array_fetch doesn't remove, because they
// aren't caused by partial arrays. vp5 doesn't match spans without events for event attribute nil checks.
var arrayParityArrayFetchDivergences = map[string]bool{
	`{ event.etags = nil }`: true,
}

// TestArrayAttributeParity runs queries on array attributes of every scope, generic and dedicated,
// against a real search and the in-memory Filter. Both must agree, except for the pinned divergences of
// vp5, and neither may fail, except for the unsupported queries. With array_fetch vp4 and vp5 fetch
// whole arrays, so only the divergences in arrayParityArrayFetchDivergences remain.
func TestArrayAttributeParity(t *testing.T) {
	trace, names := makeArrayParityTrace()
	blocks := map[string]common.BackendBlock{
		"block": buildVp5Block(t, trace, arrayParityDedicatedColumns()...),
		"wal":   buildVp5WALBlock(t, trace, arrayParityDedicatedColumns()...),
		// vp4 dedicated columns are scalar, so its blocks store every array in generic columns.
		"vp4-block": buildBlock(t, vparquet4.VersionString, trace),
		"vp4-wal":   buildWALBlock(t, vparquet4.VersionString, trace),
	}

	for _, query := range arrayParityQueries() {
		for _, kind := range []string{"block", "wal", "vp4-block", "vp4-wal"} {
			for _, arrayFetch := range []bool{false, true} {
				// vp4 is only checked with array_fetch, the pins describe vp5 without it.
				if strings.HasPrefix(kind, "vp4") && !arrayFetch {
					continue
				}
				t.Run(fmt.Sprintf("%s/array_fetch=%t/%s", kind, arrayFetch, query), func(t *testing.T) {
					search := arrayParitySearch(t, blocks[kind], names, query, arrayFetch)
					filter := arrayParityFilter(t, trace, names, query)

					if arrayParityUnsupported[query] {
						require.Contains(t, search, "error", "vp5 search accepts unsupported query %q", query)
						require.Contains(t, filter, "error", "filter accepts unsupported query %q", query)
						return
					}

					if pin, ok := arrayParityDivergences[query]; ok && (!arrayFetch || arrayParityArrayFetchDivergences[query]) {
						require.Equal(t, pin.search, search, "vp5 search output changed for %q", query)
						require.Equal(t, pin.filter, filter, "filter output changed for %q", query)
						require.NotEqual(t, pin.search, pin.filter, "%q is pinned as divergent but both sides agree", query)
						return
					}

					require.NotContains(t, search, "error", "vp5 search failed for %q", query)
					require.NotContains(t, filter, "error", "filter failed for %q", query)
					require.Equal(t, filter, search, "vp5 search and filter disagree for %q", query)
				})
			}
		}
	}
}

// TestArrayAttributeMetricsArrayFetch checks that metrics queries on array attributes return the same
// results through FetchSpans as through Fetch with array_fetch. Some queries also check the expected
// result: by() groups by the whole array, and numeric aggregates skip arrays.
func TestArrayAttributeMetricsArrayFetch(t *testing.T) {
	trace, _ := makeArrayParityTrace()
	block := buildVp5Block(t, trace, arrayParityDedicatedColumns()...)
	start := uint64(999 * time.Second)
	end := uint64(1001 * time.Second)

	for _, tc := range []struct {
		query string
		want  map[string]float64
	}{
		{query: `{ span.tags = "a" } | count_over_time() by (span.tags)`, want: map[string]float64{"{\"span.tags\"=\"[`a`, `b`, `c`]\"}": 1, `{"span.tags"="a"}`: 2}},
		{query: `{ span.dtags = "a" } | count_over_time() by (span.dtags)`, want: map[string]float64{"{\"span.dtags\"=\"[`a`, `b`, `c`]\"}": 1, `{"span.dtags"="a"}`: 2}},
		{query: `{ span.tags != "a" } | count_over_time()`, want: map[string]float64{`{__name__="count_over_time"}`: 1}},
		{query: `{ span.dtags != "a" } | count_over_time()`, want: map[string]float64{`{__name__="count_over_time"}`: 1}},
		{query: `{ span.ports > 100 } | sum_over_time(span.ports)`, want: map[string]float64{`{__name__="sum_over_time"}`: 0}},
		{query: `{ span.dports > 100 } | sum_over_time(span.dports)`, want: map[string]float64{`{__name__="sum_over_time"}`: 0}},
		{query: `{ .tags = "b" } | count_over_time() by (.tags)`},
		{query: `{ resource.rtags = "b" } | count_over_time() by (resource.rtags)`},
		{query: `{ resource.rdtags = "b" } | count_over_time() by (resource.rdtags)`},
		{query: `{ event.etags = "b" } | count_over_time() by (event.etags)`},
		{query: `{ span.ports > 100 } | avg_over_time(duration) by (span.ports)`},
		{query: `{ span.dports > 100 } | quantile_over_time(duration, .5) by (span.dports)`},
		{query: `{ span.tags = "b" || name = "D" } | count_over_time() by (span.tags)`},
		{query: `{ span.tags !~ "a" && span.dtags != "c" } | count_over_time() by (resource.service.name)`},
		{query: `{ span.tags = "a" } | compare({ span.dtags = "b" })`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			results := map[bool]map[string]float64{}
			for _, spanOnly := range []bool{true, false} {
				req := &tempopb.QueryRangeRequest{Query: tc.query, Step: uint64(2 * time.Second), Start: start, End: end, MaxSeries: 100}
				eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, traceql.WithArrayFetch(true), traceql.WithSpanOnlyFetch(spanOnly))
				require.NoError(t, err)
				require.NoError(t, eval.Do(t.Context(), arrayParityFetcher(block), start, end, int(req.MaxSeries)))

				got := map[string]float64{}
				for _, s := range eval.Results() {
					var total float64
					for _, v := range s.Values {
						if !math.IsNaN(v) {
							total += v
						}
					}
					got[s.Labels.String()] = total
				}
				results[spanOnly] = got
			}
			require.Equal(t, results[false], results[true], "FetchSpans and Fetch disagree")
			if tc.want != nil {
				require.Equal(t, tc.want, results[false])
			}
		})
	}
}

// TestArrayAttributeParityMultipleEvents checks that with array_fetch a condition matches if any event or link
// of the span passes it, no matter in which order they are.
func TestArrayAttributeParityMultipleEvents(t *testing.T) {
	trace, names := makeMultiEventArrayTrace(
		[][]string{{"a", "b"}, {"c", "d"}},
		[][]string{{"c", "d"}, {"a", "b"}},
		[][]string{{"a", "b"}},
		[][]string{{"a", "b"}, {"a", "c"}},
		[][]string{{"a", "b"}, {"c"}},
		[][]string{{"a"}, {"a", "b"}},
		[][]string{{"a", "b"}, {}, {"a", "d"}, {"b", "d"}},
		nil,
	)
	dedicated := []backend.DedicatedColumn{{
		Scope: backend.DedicatedColumnScopeEvent, Name: "dtags", Type: backend.DedicatedColumnTypeString,
		Options: backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray},
	}}
	blocks := map[string]common.BackendBlock{
		"block":     buildVp5Block(t, trace, dedicated...),
		"wal":       buildVp5WALBlock(t, trace, dedicated...),
		"vp4-block": buildBlock(t, vparquet4.VersionString, trace),
		"vp4-wal":   buildWALBlock(t, vparquet4.VersionString, trace),
	}

	var queries []string
	for _, attr := range []string{"event.tags", "event.dtags", "link.tags"} {
		for _, tpl := range []string{
			`{ %s = "b" }`,
			`{ %s != "a" }`,
			`{ "a" != %s }`,
			`{ %s !~ "a.*" }`,
			`{ %s > "c" }`,
			`{ %[1]s != "a" && %[1]s != "c" }`,
			`{ %[1]s !~ "a" && %[1]s !~ "c" }`,
			`{ %[1]s = "a" || %[1]s = "d" }`,
			`{ %[1]s = "e" || %[1]s != "a" }`,
			`{ %[1]s = 1 || %[1]s != "a" }`,
			`{ %[1]s != "a" && name != "nope" }`,
			`{ %[1]s != "a" || name = "nope" }`,
		} {
			queries = append(queries, fmt.Sprintf(tpl, attr))
		}
	}

	for _, query := range queries {
		want := arrayParityFilter(t, trace, names, query)
		require.NotContains(t, want, "error")
		for kind, block := range blocks {
			for _, hint := range []string{"", ` with(skip_ast_transformations="all")`} {
				// without the rewrite to NOT IN, each condition can match on a different event
				if hint != "" && (strings.Contains(query, "&& event") || strings.Contains(query, "&& link")) {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s%s", kind, query, hint), func(t *testing.T) {
					require.Equal(t, want, arrayParitySearch(t, block, names, query+hint, true))
				})
			}
		}

		for _, spanOnly := range []bool{true, false} {
			t.Run(fmt.Sprintf("metrics/spanonly=%t/%s", spanOnly, query), func(t *testing.T) {
				require.Equal(t, want, arrayParityMetrics(t, blocks["block"], query, spanOnly))
			})
		}
	}
}

// TestArrayAttributeConditionsOnDifferentEvents checks that with array_fetch each condition can match on a
// different event or link of a span with arrays, in any order, and that search and metrics agree. The Filter
// is bound to one event and can't be compared.
func TestArrayAttributeConditionsOnDifferentEvents(t *testing.T) {
	trace, names := makeMultiEventArrayTrace(
		[][]string{{"a", "b"}, {"c", "d"}}, // A
		[][]string{{"b"}, {"c", "d"}},      // B
		[][]string{{"c", "d"}, {"b"}},      // C
		[][]string{{"b", "d"}},             // D
		[][]string{{"b"}, {"d"}},           // E, only scalars
		[][]string{{"d"}, {"b"}},           // F, only scalars
		[][]string{{"a", "b"}, {"c"}},      // G
	)
	dedicated := []backend.DedicatedColumn{{
		Scope: backend.DedicatedColumnScopeEvent, Name: "dtags", Type: backend.DedicatedColumnTypeString,
		Options: backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray},
	}}
	blocks := map[string]common.BackendBlock{
		"block":     buildVp5Block(t, trace, dedicated...),
		"wal":       buildVp5WALBlock(t, trace, dedicated...),
		"vp4-block": buildBlock(t, vparquet4.VersionString, trace),
		"vp4-wal":   buildWALBlock(t, vparquet4.VersionString, trace),
	}

	for _, tc := range []struct {
		query string
		want  string
	}{
		{`{ %[1]s = "b" && %[1]s = "d" }`, "A,B,C,D"},
		{`{ %[1]s = "a" && %[1]s = "b" && %[1]s = "c" }`, "A,G"},
		{`{ "b" = %[1]s && "d" = %[1]s }`, "A,B,C,D"},
		{`{ %[1]s =~ "b.*" && %[1]s =~ "d.*" }`, "A,B,C,D"},
		// with only scalars, the first value that passes one of the conditions counts
		{`{ %[1]s != "x" && %[1]s = "d" }`, "A,B,C,D,F"},
		{`{ (%[1]s = "b" && name = "nope") || %[1]s = "d" }`, "A,B,C,D,F"},
	} {
		for _, attr := range []string{"event.tags", "event.dtags", "link.tags"} {
			query := fmt.Sprintf(tc.query, attr)
			for kind, block := range blocks {
				t.Run(fmt.Sprintf("%s/%s", kind, query), func(t *testing.T) {
					require.Equal(t, tc.want, arrayParitySearch(t, block, names, query, true))
					for _, spanOnly := range []bool{true, false} {
						require.Equal(t, tc.want, arrayParityMetrics(t, block, query, spanOnly), "spanonly=%t", spanOnly)
					}
				})
			}
		}
	}
}

// TestArrayAttributeParityPinsAreUsed fails if a pinned divergence or an unsupported query is no
// longer part of the queries, or if an array_fetch divergence isn't pinned.
func TestArrayAttributeParityPinsAreUsed(t *testing.T) {
	queries := map[string]bool{}
	for _, q := range arrayParityQueries() {
		queries[q] = true
	}
	for q := range arrayParityDivergences {
		require.True(t, queries[q], "pinned query %q is not tested", q)
	}
	for q := range arrayParityUnsupported {
		require.True(t, queries[q], "unsupported query %q is not tested", q)
	}
	for q := range arrayParityArrayFetchDivergences {
		_, ok := arrayParityDivergences[q]
		require.True(t, ok, "array_fetch divergence %q is not pinned", q)
	}
}

// TestArrayAttributeParitySelect checks the values returned by select() on array attributes. The
// Filter doesn't support pipelines, so the expected values are written by hand.
func TestArrayAttributeParitySelect(t *testing.T) {
	trace, names := makeArrayParityTrace()
	block := buildVp5Block(t, trace, arrayParityDedicatedColumns()...)

	cases := []struct {
		query, want string
	}{
		{query: `{ span.tags = "b" } | select(span.tags)`, want: "A{tags=[a,b,c]} C{tags=[b,c]}"},
		{query: `{ span.dtags = "b" } | select(span.dtags)`, want: "A{dtags=[a,b,c]} C{dtags=[b,c]}"},
		{query: `{ resource.rtags = "b" } | select(resource.rtags)`, want: "A{rtags=[a,b]} B{rtags=[a,b]}"},
		{query: `{ resource.rdtags = "b" } | select(resource.rdtags)`, want: "A{rdtags=[a,b]} B{rdtags=[a,b]}"},
		{query: `{ event.etags = "b" } | select(event.etags)`, want: "A{etags=[a,b]}"},
		{query: `{ .tags = "b" } | select(.tags)`, want: "A{tags=[a,b,c]} C{tags=[b,c]}"},
	}
	for _, tc := range cases {
		for _, arrayFetch := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/array_fetch=%t", tc.query, arrayFetch), func(t *testing.T) {
				resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{
					Query:           tc.query,
					Limit:           blockFilterMaxResults,
					SpansPerSpanSet: blockFilterMaxResults,
				}, arrayParityFetcher(block), traceql.WithArrayFetch(arrayFetch))
				require.NoError(t, err)

				var spans []string
				for _, tr := range resp.Traces {
					for _, ss := range tr.SpanSets {
						for _, sp := range ss.Spans {
							var attrs []string
							for _, kv := range sp.Attributes {
								attrs = append(attrs, kv.Key+"="+anyValueString(kv.Value))
							}
							sort.Strings(attrs)
							spans = append(spans, names[sp.SpanID]+"{"+strings.Join(attrs, " ")+"}")
						}
					}
				}
				sort.Strings(spans)
				require.Equal(t, tc.want, strings.Join(spans, " "))
			})
		}
	}
}

func arrayParityQueries() []string {
	stringTemplates := []string{
		`{ %s = "a" }`,
		`{ %s = "b" }`,
		`{ %s != "a" }`,
		`{ %s != "z" }`,
		`{ %s =~ "a.*" }`,
		`{ %s !~ "a.*" }`,
		`{ !(%[1]s = "a") }`,
		`{ !(%[1]s != "a") }`,
		`{ %[1]s = "a" && %[1]s = "b" }`,
		`{ %[1]s = "a" && %[1]s != "b" }`,
		`{ %[1]s = "a" || %[1]s = "b" }`,
		`{ %[1]s = "a" || %[1]s = "z" }`,
		`{ %[1]s != "a" && %[1]s != "b" }`,
		`{ %[1]s =~ "a" || %[1]s =~ "b" }`,
		`{ %[1]s !~ "a" && %[1]s !~ "z" }`,
		`{ %[1]s = "a" || name = "nope" }`,
		`{ %[1]s != "a" || name = "nope" }`,
		`{ %s > "b" }`,
		`{ %s = nil }`,
		`{ %s != nil }`,
		`{ %s }`,
		`{ %s = span.other }`,
		`{ !(%[1]s = "a" || %[1]s = "b") }`,
		`{ !(%[1]s = "a" || %[1]s = "z") }`,
		`{ !(%[1]s =~ "a.*") }`,
		`{ !(%[1]s > "b") }`,
		`{ !(%[1]s = "a" || span.other = "x") }`,
		`{ !(%[1]s = "a" && name = "A") }`,
	}
	intTemplates := []string{
		`{ %s = 80 }`,
		`{ %s != 80 }`,
		`{ %s > 100 }`,
		`{ %s < 100 }`,
		`{ %[1]s > 100 && %[1]s < 100 }`,
		`{ %[1]s = 80 && %[1]s = 443 }`,
		`{ !(%[1]s = 80) }`,
		`{ !(%[1]s > 100) }`,
		`{ %[1]s = 80 || %[1]s = 443 }`,
		`{ %s + 1 > 100 }`,
	}

	var queries []string
	for _, attr := range []string{"span.tags", "span.dtags", "resource.rtags", "resource.rdtags", "event.etags", ".tags"} {
		for _, tpl := range stringTemplates {
			queries = append(queries, fmt.Sprintf(tpl, attr))
		}
	}
	for _, attr := range []string{"span.ports", "span.dports"} {
		for _, tpl := range intTemplates {
			queries = append(queries, fmt.Sprintf(tpl, attr))
		}
	}
	// two array attributes
	queries = append(queries,
		`{ span.tags = span.dtags }`,
		`{ span.tags != span.dtags }`,
		`{ span.tags = resource.rtags }`,
		`{ span.tags != resource.rtags }`,
		`{ span.ports < span.dports }`,
	)
	return queries
}

// makeArrayParityTrace returns a trace with array attributes in every scope, and a map from hex span
// ID to span name. The attributes starting with "d" are dedicated columns. Span D holds scalars where
// the others hold arrays, span E has none of the attributes.
func makeArrayParityTrace() (*tempopb.Trace, map[string]string) {
	traceID := make([]byte, 16)
	binary.BigEndian.PutUint64(traceID[8:], 0xAB)
	base := uint64(1000 * time.Second)
	names := map[string]string{}

	span := func(n uint64, name string, attrs ...*commonv1.KeyValue) *tracev1.Span {
		id := spanID(n)
		names[util.SpanIDToHexString(id)] = name
		return &tracev1.Span{TraceId: traceID, SpanId: id, Name: name, StartTimeUnixNano: base, EndTimeUnixNano: base + 1000, Attributes: attrs}
	}
	a := span(1, "A", strArrayAttr("tags", "a", "b", "c"), strArrayAttr("dtags", "a", "b", "c"), intArrayAttr("ports", 80, 443), intArrayAttr("dports", 80, 443), strAttr("other", "b"))
	a.Events = []*tracev1.Span_Event{{Name: "ev", TimeUnixNano: base + 1, Attributes: []*commonv1.KeyValue{strArrayAttr("etags", "a", "b")}}}
	b := span(2, "B", strArrayAttr("tags", "a"), strArrayAttr("dtags", "a"), intArrayAttr("ports", 80), intArrayAttr("dports", 80))
	c := span(3, "C", strArrayAttr("tags", "b", "c"), strArrayAttr("dtags", "b", "c"), intArrayAttr("ports", 443, 8080), intArrayAttr("dports", 443, 8080))
	d := span(4, "D", strAttr("tags", "a"), strAttr("dtags", "a"), intAttr("ports", 80), intAttr("dports", 80))
	e := span(5, "E")

	return &tempopb.Trace{ResourceSpans: []*tracev1.ResourceSpans{
		{
			Resource:   &resourcev1.Resource{Attributes: []*commonv1.KeyValue{strAttr("service.name", "s1"), strArrayAttr("rtags", "a", "b"), strArrayAttr("rdtags", "a", "b")}},
			ScopeSpans: []*tracev1.ScopeSpans{{Scope: &commonv1.InstrumentationScope{Name: "x"}, Spans: []*tracev1.Span{a, b}}},
		},
		{
			Resource:   &resourcev1.Resource{Attributes: []*commonv1.KeyValue{strAttr("service.name", "s2"), strArrayAttr("rtags", "c"), strArrayAttr("rdtags", "c")}},
			ScopeSpans: []*tracev1.ScopeSpans{{Scope: &commonv1.InstrumentationScope{Name: "x"}, Spans: []*tracev1.Span{c, d, e}}},
		},
	}}, names
}

// makeMultiEventArrayTrace returns a trace with one span per element of events. The spans are named A, B and
// so on, and have the given array attributes on their events and links.
func makeMultiEventArrayTrace(events ...[][]string) (*tempopb.Trace, map[string]string) {
	traceID := make([]byte, 16)
	binary.BigEndian.PutUint64(traceID[8:], 0xAC)
	base := uint64(1000 * time.Second)
	names := map[string]string{}

	var spans []*tracev1.Span
	for i, values := range events {
		id := spanID(uint64(i + 1))
		name := string(rune('A' + i))
		names[util.SpanIDToHexString(id)] = name
		span := &tracev1.Span{TraceId: traceID, SpanId: id, Name: name, StartTimeUnixNano: base, EndTimeUnixNano: base + 1000}
		for _, v := range values {
			span.Events = append(span.Events, &tracev1.Span_Event{Name: "ev", TimeUnixNano: base + 1, Attributes: []*commonv1.KeyValue{strArrayAttr("tags", v...), strArrayAttr("dtags", v...)}})
			span.Links = append(span.Links, &tracev1.Span_Link{TraceId: traceID, SpanId: id, Attributes: []*commonv1.KeyValue{strArrayAttr("tags", v...)}})
		}
		spans = append(spans, span)
	}
	return &tempopb.Trace{ResourceSpans: []*tracev1.ResourceSpans{{
		Resource:   &resourcev1.Resource{Attributes: []*commonv1.KeyValue{strAttr("service.name", "s1")}},
		ScopeSpans: []*tracev1.ScopeSpans{{Scope: &commonv1.InstrumentationScope{Name: "x"}, Spans: spans}},
	}}}, names
}

func arrayParityDedicatedColumns() []backend.DedicatedColumn {
	array := backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray}
	return []backend.DedicatedColumn{
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dtags", Type: backend.DedicatedColumnTypeString, Options: array},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dports", Type: backend.DedicatedColumnTypeInt, Options: array},
		{Scope: backend.DedicatedColumnScopeResource, Name: "rdtags", Type: backend.DedicatedColumnTypeString, Options: array},
	}
}

// arrayParitySearch runs query as a vp5 search and returns the names of the matched spans.
func arrayParitySearch(t *testing.T, block common.BackendBlock, names map[string]string, query string, arrayFetch bool) string {
	t.Helper()
	resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{
		Query:           query,
		Limit:           blockFilterMaxResults,
		SpansPerSpanSet: blockFilterMaxResults,
	}, arrayParityFetcher(block), traceql.WithArrayFetch(arrayFetch), traceql.WithUnsafeHints(true))
	if err != nil {
		return "error: " + err.Error()
	}

	var ids []string
	for _, tr := range resp.Traces {
		for _, ss := range tr.SpanSets {
			for _, sp := range ss.Spans {
				ids = append(ids, sp.SpanID)
			}
		}
	}
	return spanNames(names, ids)
}

// arrayParityMetrics runs query as a metrics query with array_fetch and returns the names of the counted spans.
func arrayParityMetrics(t *testing.T, block common.BackendBlock, query string, spanOnly bool) string {
	t.Helper()
	start, end := uint64(999*time.Second), uint64(1001*time.Second)
	req := &tempopb.QueryRangeRequest{Query: query + " | count_over_time() by (name)", Step: uint64(2 * time.Second), Start: start, End: end, MaxSeries: 100}
	eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, traceql.WithArrayFetch(true), traceql.WithSpanOnlyFetch(spanOnly))
	require.NoError(t, err)
	require.NoError(t, eval.Do(t.Context(), arrayParityFetcher(block), start, end, int(req.MaxSeries)))

	var names []string
	for _, s := range eval.Results() {
		names = append(names, s.Labels[0].Value.EncodeToString(false))
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// arrayParityFilter runs query with the Filter and returns the names of the matched spans.
func arrayParityFilter(t *testing.T, trace *tempopb.Trace, names map[string]string, query string) string {
	t.Helper()
	f, err := Options{Query: query}.Compile()
	if err != nil {
		return "error: " + err.Error()
	}
	out, err := f.Process(trace)
	if err != nil {
		return "error: " + err.Error()
	}
	return spanNames(names, matchedHexIDs(out))
}

// buildVp5WALBlock writes trace to a vp5 WAL block, which is searched by its own code path.
func buildVp5WALBlock(tb testing.TB, trace *tempopb.Trace, dedicatedColumns ...backend.DedicatedColumn) common.BackendBlock {
	tb.Helper()
	return buildWALBlock(tb, vparquet5.VersionString, trace, dedicatedColumns...)
}

// buildWALBlock writes trace to a WAL block of the given encoding version.
func buildWALBlock(tb testing.TB, version string, trace *tempopb.Trace, dedicatedColumns ...backend.DedicatedColumn) common.BackendBlock {
	tb.Helper()
	meta := backend.NewBlockMeta("single-tenant", uuid.New(), version)
	meta.DedicatedColumns = dedicatedColumns

	enc, err := encoding.FromVersionForWrites(version)
	require.NoError(tb, err)
	block, err := enc.CreateWALBlock(meta, tb.TempDir(), model.CurrentEncoding, 0)
	require.NoError(tb, err)

	start, end := traceTimeRange(trace)
	require.NoError(tb, block.AppendTrace(firstTraceID(trace), trace, uint32(start.Unix()), uint32(end.Unix()), false))
	require.NoError(tb, block.Flush())
	return block
}

func arrayParityFetcher(block common.BackendBlock) traceql.SpansetFetcher {
	return traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return block.Fetch(ctx, req, common.DefaultSearchOptions())
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return block.FetchSpans(ctx, req, common.DefaultSearchOptions())
		},
	)
}

// anyValueString formats string, int and array values as a, 1 and [a,b].
func anyValueString(v *commonv1.AnyValue) string {
	switch x := v.GetValue().(type) {
	case *commonv1.AnyValue_StringValue:
		return x.StringValue
	case *commonv1.AnyValue_IntValue:
		return strconv.FormatInt(x.IntValue, 10)
	case *commonv1.AnyValue_ArrayValue:
		elems := make([]string, 0, len(x.ArrayValue.Values))
		for _, e := range x.ArrayValue.Values {
			elems = append(elems, anyValueString(e))
		}
		return "[" + strings.Join(elems, ",") + "]"
	}
	return v.String()
}

func spanNames(names map[string]string, ids []string) string {
	res := make([]string, 0, len(ids))
	for _, id := range ids {
		res = append(res, names[id])
	}
	sort.Strings(res)
	return strings.Join(res, ",")
}
