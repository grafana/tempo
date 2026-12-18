package tracefilter

import (
	"context"
	"encoding/binary"
	"fmt"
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
	`{ span.dtags = "a" && span.dtags = "b" }`:              {search: "", filter: "A"},
	`{ span.dtags = "a" && span.dtags != "b" }`:             {search: "A,B,D", filter: "B,D"},
	`{ span.dtags != "a" && span.dtags != "b" }`:            {search: "A,C", filter: ""},
	`{ span.dtags !~ "a" && span.dtags !~ "z" }`:            {search: "A,C", filter: "C"},
	`{ span.dtags != "a" || name = "nope" }`:                {search: "A,C", filter: "C"},
	`{ span.dtags = span.other }`:                           {search: "", filter: "A"},
	`{ !(span.dtags = "a" || span.dtags = "b") }`:           {search: "A,C", filter: ""},
	`{ !(span.dtags = "a" || span.dtags = "z") }`:           {search: "A,C", filter: "C"},
	`{ !(span.dtags =~ "a.*") }`:                            {search: "A,C", filter: "C"},
	`{ !(span.dtags > "b") }`:                               {search: "A,B,C,D", filter: "B,D"},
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
	`{ resource.rdtags = "a" && resource.rdtags = "b" }`:    {search: "", filter: "A,B"},
	`{ resource.rdtags = "a" && resource.rdtags != "b" }`:   {search: "A,B", filter: ""},
	`{ resource.rdtags !~ "a" && resource.rdtags !~ "z" }`:  {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rdtags != "a" || name = "nope" }`:           {search: "A,B,C,D,E", filter: "C,D,E"},
	`{ resource.rdtags = span.other }`:                      {search: "", filter: "A"},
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
	`{ span.dports > 100 && span.dports < 100 }`:            {search: "", filter: "A"},
	`{ span.dports = 80 && span.dports = 443 }`:             {search: "", filter: "A"},
	`{ !(span.dports = 80) }`:                               {search: "A,C", filter: "C"},
	`{ !(span.dports > 100) }`:                              {search: "A,B,D", filter: "B,D"},
	`{ span.dports + 1 > 100 }`:                             {search: "C", filter: ""},
	`{ span.ports < span.dports }`:                          {search: "", filter: "A,C"},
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

// TestArrayAttributeParity runs queries on array attributes of every scope, generic and dedicated,
// against a real vp5 search and the in-memory Filter. Both must agree, except for the pinned
// divergences, and neither may fail, except for the unsupported queries.
func TestArrayAttributeParity(t *testing.T) {
	trace, names := makeArrayParityTrace()
	blocks := map[string]common.BackendBlock{
		"block": buildVp5Block(t, trace, arrayParityDedicatedColumns()...),
		"wal":   buildVp5WALBlock(t, trace, arrayParityDedicatedColumns()...),
	}

	for _, query := range arrayParityQueries() {
		for _, kind := range []string{"block", "wal"} {
			t.Run(kind+"/"+query, func(t *testing.T) {
				search := arrayParitySearch(t, blocks[kind], names, query)
				filter := arrayParityFilter(t, trace, names, query)

				if arrayParityUnsupported[query] {
					require.Contains(t, search, "error", "vp5 search accepts unsupported query %q", query)
					require.Contains(t, filter, "error", "filter accepts unsupported query %q", query)
					return
				}

				if pin, ok := arrayParityDivergences[query]; ok {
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

// TestArrayAttributeParityPinsAreUsed fails if a pinned divergence or an unsupported query is no
// longer part of the queries.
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
}

// TestArrayAttributeParitySelect checks the values returned by select() on array attributes. The
// Filter doesn't support pipelines, so the expected values are written by hand. search pins the
// current vp5 result where it differs. vp5 returns a one-element array as a scalar.
func TestArrayAttributeParitySelect(t *testing.T) {
	trace, names := makeArrayParityTrace()
	block := buildVp5Block(t, trace, arrayParityDedicatedColumns()...)

	cases := []struct {
		query, want, search string
	}{
		{query: `{ span.tags = "b" } | select(span.tags)`, want: "A{tags=[a,b,c]} C{tags=[b,c]}"},
		{query: `{ span.tags != "a" } | select(span.tags)`, want: "C{tags=[b,c]}", search: "A{tags=[a,b,c]} C{tags=[b,c]}"},
		{query: `{ span.dtags = "b" } | select(span.dtags)`, want: "A{dtags=[a,b,c]} C{dtags=[b,c]}", search: "A{dtags=c} C{dtags=c}"},
		{query: `{ span.dtags != "a" } | select(span.dtags)`, want: "C{dtags=[b,c]}", search: "A{dtags=c} C{dtags=c}"},
		{query: `{ resource.rtags = "b" } | select(resource.rtags)`, want: "A{rtags=[a,b]} B{rtags=[a,b]}"},
		{query: `{ resource.rtags != "a" } | select(resource.rtags)`, want: "C{rtags=c} D{rtags=c} E{rtags=c}", search: "A{rtags=[a,b]} B{rtags=[a,b]} C{rtags=c} D{rtags=c} E{rtags=c}"},
		{query: `{ resource.rdtags = "b" } | select(resource.rdtags)`, want: "A{rdtags=[a,b]} B{rdtags=[a,b]}", search: "A{rdtags=b} B{rdtags=b}"},
		{query: `{ resource.rdtags != "a" } | select(resource.rdtags)`, want: "C{rdtags=c} D{rdtags=c} E{rdtags=c}", search: "A{rdtags=b} B{rdtags=b} C{rdtags=c} D{rdtags=c} E{rdtags=c}"},
		{query: `{ event.etags = "b" } | select(event.etags)`, want: "A{etags=[a,b]}"},
		{query: `{ event.etags != "a" } | select(event.etags)`, want: "", search: "A{etags=[a,b]}"},
		{query: `{ .tags = "b" } | select(.tags)`, want: "A{tags=[a,b,c]} C{tags=[b,c]}"},
		{query: `{ .tags != "a" } | select(.tags)`, want: "C{tags=[b,c]}", search: "A{tags=[a,b,c]} C{tags=[b,c]}"},
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{
				Query:           tc.query,
				Limit:           blockFilterMaxResults,
				SpansPerSpanSet: blockFilterMaxResults,
			}, arrayParityFetcher(block))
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
			got := strings.Join(spans, " ")

			if tc.search != "" {
				require.Equal(t, tc.search, got, "vp5 search output changed for %q", tc.query)
				require.NotEqual(t, tc.want, tc.search, "%q is pinned as divergent but matches the expected values", tc.query)
				return
			}
			require.Equal(t, tc.want, got)
		})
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

func arrayParityDedicatedColumns() []backend.DedicatedColumn {
	array := backend.DedicatedColumnOptions{backend.DedicatedColumnOptionArray}
	return []backend.DedicatedColumn{
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dtags", Type: backend.DedicatedColumnTypeString, Options: array},
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dports", Type: backend.DedicatedColumnTypeInt, Options: array},
		{Scope: backend.DedicatedColumnScopeResource, Name: "rdtags", Type: backend.DedicatedColumnTypeString, Options: array},
	}
}

// arrayParitySearch runs query as a vp5 search and returns the names of the matched spans.
func arrayParitySearch(t *testing.T, block common.BackendBlock, names map[string]string, query string) string {
	t.Helper()
	resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{
		Query:           query,
		Limit:           blockFilterMaxResults,
		SpansPerSpanSet: blockFilterMaxResults,
	}, arrayParityFetcher(block))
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
	meta := backend.NewBlockMeta("single-tenant", uuid.New(), vparquet5.VersionString)
	meta.DedicatedColumns = dedicatedColumns

	enc, err := encoding.FromVersionForWrites(vparquet5.VersionString)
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
