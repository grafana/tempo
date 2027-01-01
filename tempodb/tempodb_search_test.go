package tempodb

import (
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"math/rand"
	"path"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/collector"
	"github.com/grafana/tempo/v3/pkg/model"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1_common "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	v1_resource "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/math"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet4"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/grafana/tempo/v3/tempodb/wal"
)

type runnerFn func(*testing.T, *tempopb.Trace, *tempopb.TraceSearchMetadata, []*tempopb.SearchRequest, []*tempopb.SearchRequest, *backend.BlockMeta, Reader, common.BackendBlock)

const attributeWithTerminalChars = `{ } ( ) = ~ ! < > & | ^`

func TestSearchIncompleteTrace(t *testing.T) {
	for _, enc := range encoding.AllEncodingsForWrites() {
		t.Run(enc.Version(), func(t *testing.T) {
			id := test.ValidTraceID(nil)
			// C is missing between A and its two branches D -> E -> F and G.
			tr := test.WrapSpansAsTrace(
				test.MakeSpanPruningSpan(id, []byte("aaaaaaaa"), nil, "A", 1, 10),
				test.MakeSpanPruningSpan(id, []byte("dddddddd"), []byte("cccccccc"), "D", 2, 8),
				test.MakeSpanPruningSpan(id, []byte("eeeeeeee"), []byte("dddddddd"), "E", 3, 7),
				test.MakeSpanPruningSpan(id, []byte("ffffffff"), []byte("eeeeeeee"), "F", 4, 6),
				test.MakeSpanPruningSpan(id, []byte("gggggggg"), []byte("cccccccc"), "G", 2, 8),
			)
			checkSearchSpanNames(t, enc.Version(), testData{id: id, t: tr, end: 1}, []spanNameQuery{
				{`{nestedSetParent < 0}`, []string{"A"}},
				{`{nestedSetParent = 0}`, []string{"D", "G"}},
				{`{name = "D"} > {}`, []string{"E"}},
				{`{name = "D"} >> {}`, []string{"E", "F"}},
				{`{name = "A"} >> {}`, nil},
				{`{name = "D"} ~ {name = "G"}`, nil},
			})
		})
	}
}

func TestSearchChildCountWithCycle(t *testing.T) {
	id := test.ValidTraceID(nil)
	// D and G form a cycle. E still has a child even though the traversal never reaches it.
	tr := test.WrapSpansAsTrace(
		test.MakeSpanPruningSpan(id, []byte("aaaaaaaa"), nil, "A", 1, 10),
		test.MakeSpanPruningSpan(id, []byte("dddddddd"), []byte("gggggggg"), "D", 2, 8),
		test.MakeSpanPruningSpan(id, []byte("eeeeeeee"), []byte("dddddddd"), "E", 3, 7),
		test.MakeSpanPruningSpan(id, []byte("ffffffff"), []byte("eeeeeeee"), "F", 4, 6),
		test.MakeSpanPruningSpan(id, []byte("gggggggg"), []byte("dddddddd"), "G", 2, 8),
	)
	checkSearchSpanNames(t, vparquet5.VersionString, testData{id: id, t: tr, end: 1}, []spanNameQuery{
		{`{name = "E" && span:childCount = 0}`, nil},
		{`{span:childCount = 0}`, []string{"A", "F"}},
		{`{span:childCount = 1}`, []string{"E", "G"}},
		{`{span:childCount = 2}`, []string{"D"}},
	})
}

type spanNameQuery struct {
	query string
	want  []string
}

func checkSearchSpanNames(t *testing.T, version string, data testData, queries []spanNameQuery) {
	t.Helper()
	r, w, _, err := New(testingConfig(t.TempDir(), version, nil), nil, log.NewNopLogger())
	require.NoError(t, err)
	t.Cleanup(r.Shutdown)

	block := cutTestBlockWithTraces(t, w, []testData{data})
	fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
		return block.Fetch(ctx, req, common.DefaultSearchOptions())
	})
	for _, tc := range queries {
		req := &tempopb.SearchRequest{Query: tc.query + " | select(name)", SpansPerSpanSet: 20}
		res, err := traceql.NewEngine().ExecuteSearch(t.Context(), req, fetcher)
		require.NoError(t, err, tc.query)
		var names []string
		for _, tr := range res.Traces {
			for _, ss := range tr.SpanSets {
				for _, s := range ss.Spans {
					names = append(names, s.Name)
				}
			}
		}
		assert.ElementsMatch(t, tc.want, names, tc.query)
	}
}

func TestSearchCompleteBlock(t *testing.T) {
	t.Parallel()
	for _, v := range encoding.AllEncodingsForWrites() {
		vers := v.Version()
		t.Run(vers, func(t *testing.T) {
			t.Parallel()
			runCompleteBlockSearchTest(
				t, vers,
				searchRunner,
				traceQLRunner,
				traceQLNilRunner,
				traceQLNegationRunner,
				advancedTraceQLRunner,
				groupTraceQLRunner,
				traceQLStructural,
				traceQLExistence,
				nestedSet,
				tagValuesRunner,
				tagNamesRunner,
				traceQLDuration,
			)
		})
		if vers == vparquet4.VersionString || vers == vparquet5.VersionString {
			t.Run("event/link/instrumentation query", func(t *testing.T) {
				runEventLinkInstrumentationSearchTest(t, vers)
			})
		}
	}
}

func searchRunner(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, searchesThatMatch, searchesThatDontMatch []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()

	for _, req := range searchesThatMatch {
		res, err := r.Search(ctx, meta, req, common.DefaultSearchOptions())
		if errors.Is(err, util.ErrUnsupported) {
			return
		}
		require.NoError(t, err, "search request: %+v", req)
		require.Equal(t, wantMeta, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}

	for _, req := range searchesThatDontMatch {
		res, err := r.Search(ctx, meta, req, common.DefaultSearchOptions())
		require.NoError(t, err, "search request: %+v", req)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}
}

func traceQLRunner(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, searchesThatMatch, searchesThatDontMatch []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	quotedAttributesThatMatch := []*tempopb.SearchRequest{
		{Query: fmt.Sprintf("{ .%q = %q }", attributeWithTerminalChars, "foobaz")},
		{Query: fmt.Sprintf("{ .%q = %q }", attributeWithTerminalChars, "foobar")},
		{Query: `{ ."res-dedicated.02" = "res-2a" }`},
		{Query: `{ resource."k8s.namespace.name" = "k8sNamespace" }`},
	}
	optimizedSearchesThatMatch := []*tempopb.SearchRequest{
		{Query: `{ resource.service.name = "MyService" || resource.service.name = "does-not-exist" }`},
		{Query: `{ resource.service.name = "does-not-exist" || resource.service.name = "RootService" }`},
		{Query: `{ resource.res-dedicated.01 = "res-1a" || resource.res-dedicated.01 = "res-1b" }`},
		{Query: `{ resource.res-dedicated.01 != "res-2a" && resource.res-dedicated.01 != "res-2b" }`},
		{Query: `{ resource.res-dedicated.01 =~ "does-not-exist" || resource.res-dedicated.01 =~ "res-1.*" }`},
		{Query: `{ resource.res-dedicated.01 !~ "res-2.*" && resource.res-dedicated.01 !~ "res-3.*" }`},
		{Query: `{ span.foo="Bar" || span.foo="does-not-exist" }`},
		{Query: `{ span.foo!="does-not-exist-1" && span.foo!="does-not-exist-2" }`},
		{Query: `{ span.span-dedicated.01 = "span-1a" || span.span-dedicated.01 = "span-1b" }`},
		{Query: `{ span.span-dedicated.01 != "span-2a" && span.span-dedicated.01 != "span-2b" }`},
		{Query: `{ span.span-dedicated.01 =~ "does-not-exist" || span.span-dedicated.01 =~ "span-1.*" }`},
		{Query: `{ span.span-dedicated.01 !~ "span-2.*" && span.span-dedicated.01 !~ "span-3.*" }`},
	}
	parentID := util.SpanIDToHexString([]byte{4, 5, 6})
	parentIDQuery := &tempopb.SearchRequest{
		Query: fmt.Sprintf("{ span:parentID = %q }", parentID),
	}

	searchesThatMatch = append(searchesThatMatch, quotedAttributesThatMatch...)
	searchesThatMatch = append(searchesThatMatch, parentIDQuery)
	searchesThatMatch = append(searchesThatMatch, optimizedSearchesThatMatch...)

	for _, req := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", req)
		actual := actualForExpectedMeta(wantMeta, res)
		require.NotNil(t, actual, "search request: %v", req)
		actual.SpanSet = nil // todo: add the matching spansets to wantmeta
		actual.SpanSets = nil
		actual.ServiceStats = nil
		require.Equal(t, wantMeta, actual, "search request: %v", req)
	}

	quotedAttributesThatDontMatch := []*tempopb.SearchRequest{
		{Query: fmt.Sprintf("{ .%q = %q }", attributeWithTerminalChars, "value mismatch")},
		{Query: `{ ."unknow".attribute = "res-2a" }`},
		{Query: `{ resource."resource attribute" = "unknown" }`},
	}
	optimizedSearchesThatDontMatch := []*tempopb.SearchRequest{
		{Query: `{ resource.service.name = "does-not-exist-1" || resource.service.name = "does-not-exist-2" }`},
		{Query: `{ resource.res-dedicated.01 = "res-2a" || resource.res-dedicated.01 = "res-2b" }`},
		{Query: `{ span.foo!="Bar" && span.foo!="does-not-exist" }`},
		{Query: `{ span.span-dedicated.01 =~ "span-2.*" && span.span-dedicated.01 =~ "span-3.*" }`},
	}

	searchesThatDontMatch = append(searchesThatDontMatch, quotedAttributesThatDontMatch...)
	searchesThatDontMatch = append(searchesThatDontMatch, optimizedSearchesThatDontMatch...)
	for _, req := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		require.NoError(t, err, "search request: %+v", req)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}
}

func advancedTraceQLRunner(t *testing.T, wantTr *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	// collect some info about wantTr to use below
	trueConditionsBySpan := [][]string{}
	durationBySpan := []uint64{}
	falseConditions := []string{
		fmt.Sprintf("name=`%v`", test.RandomString()),
		fmt.Sprintf("duration>%dh", rand.Intn(10)+1),
		fmt.Sprintf("rootServiceName=`%v`", test.RandomString()),
		// status? can't really construct a status condition that's false for all spans
	}
	trueTraceC := []string{
		fmt.Sprintf("traceDuration=%dms", wantMeta.DurationMs),
		fmt.Sprintf("rootServiceName=`%s`", wantMeta.RootServiceName),
		fmt.Sprintf("rootName=`%s`", wantMeta.RootTraceName),
	}
	totalSpans := 0
	for _, b := range wantTr.ResourceSpans {
		trueResourceC, falseResourceC := conditionsForAttributes(b.Resource.Attributes, "resource")
		falseConditions = append(falseConditions, falseResourceC...)

		for _, ss := range b.ScopeSpans {
			totalSpans += len(ss.Spans)
			for _, s := range ss.Spans {
				trueC, falseC := conditionsForAttributes(s.Attributes, "span")

				status := trace.StatusToString(s.Status.Code)
				kind := trace.KindToString(s.Kind)
				trueC = append(trueC, fmt.Sprintf("name=`%v`", s.Name))
				trueC = append(trueC, fmt.Sprintf("duration=%dns", s.EndTimeUnixNano-s.StartTimeUnixNano))
				trueC = append(trueC, fmt.Sprintf("status=%s", status))
				trueC = append(trueC, fmt.Sprintf("kind=%s", kind))
				trueC = append(trueC, trueResourceC...)
				trueC = append(trueC, trueTraceC...)

				trueConditionsBySpan = append(trueConditionsBySpan, trueC)
				falseConditions = append(falseConditions, falseC...)
				durationBySpan = append(durationBySpan, s.EndTimeUnixNano-s.StartTimeUnixNano)
			}
		}
	}

	rando := func(s []string) string {
		return s[rand.Intn(len(s))]
	}

	searchesThatMatch := []*tempopb.SearchRequest{
		{Query: "{}"},
		// conditions
		{Query: fmt.Sprintf("{%s && %s && %s && %s && %s}", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]))},
		{Query: fmt.Sprintf("{%s || %s || %s || %s || %s}", rando(falseConditions), rando(falseConditions), rando(falseConditions), rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{(%s && %s) || %s}", rando(falseConditions), rando(falseConditions), rando(trueConditionsBySpan[0]))},
		// spansets
		{Query: fmt.Sprintf("{%s} && {%s}", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[1]))},
		{Query: fmt.Sprintf("{%s} || {%s}", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s} && {%s} && {%s} && {%s} && {%s}", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]))},
		{Query: fmt.Sprintf("{%s} || {%s} || {%s} || {%s} || {%s}", rando(falseConditions), rando(falseConditions), rando(falseConditions), rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s && %s} || {%s}", rando(falseConditions), rando(falseConditions), rando(trueConditionsBySpan[0]))},
		// pipelines
		{Query: fmt.Sprintf("{%s} | {%s}", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]))},
		{Query: fmt.Sprintf("{%s || %s} | {%s}", rando(falseConditions), rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]))},
		// pipeline expressions
		{Query: fmt.Sprintf("({%s} | count() > 0) && ({%s} | count() > 0)", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[1]))},
		{Query: fmt.Sprintf("({%s} | count() > 0) || ({%s} | count() > 0)", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		// counts
		{Query: "{} | count() > -1"},
		{Query: fmt.Sprintf("{} | count() = %d", totalSpans)},
		{Query: fmt.Sprintf("{} | count() != %d", totalSpans+1)},
		{Query: fmt.Sprintf("{ true } && { true } | count() = %d", totalSpans)},
		{Query: fmt.Sprintf("{ true } || { true } | count() = %d", totalSpans)},
		{Query: fmt.Sprintf("{ %s && %s && name=`MySpan` } | count() = 1", rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]))},
		// avgs/min/max/sum
		// These tests are tricky because asserting avg/sum/min/max only work if exactly the
		// expected spans are selected.  However there are random conditions such as traceDuration > 0
		// that always match multiple spans. The only way to keep these tests from being brittle
		// is to ensure that all spans are selected.  It's ok if a span still shows up in multiple
		// filters (because of traceDuration > 0 for example) because the && operator ensures final uniqueness.
		{Query: fmt.Sprintf("{ %s && %s } && { %s && %s } && { %s && %s } && { %s && %s } | avg(duration) = %dns",
			rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]),
			rando(trueConditionsBySpan[1]), rando(trueConditionsBySpan[1]),
			rando(trueConditionsBySpan[2]), rando(trueConditionsBySpan[2]),
			rando(trueConditionsBySpan[3]), rando(trueConditionsBySpan[3]),
			(durationBySpan[0]+durationBySpan[1]+durationBySpan[2]+durationBySpan[3])/4)},
		{Query: fmt.Sprintf("{ %s && %s } && { %s && %s } && { %s && %s } && { %s && %s } | min(duration) = %dns",
			rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]),
			rando(trueConditionsBySpan[1]), rando(trueConditionsBySpan[1]),
			rando(trueConditionsBySpan[2]), rando(trueConditionsBySpan[2]),
			rando(trueConditionsBySpan[3]), rando(trueConditionsBySpan[3]),
			math.Min64(durationBySpan[0], durationBySpan[1], durationBySpan[2], durationBySpan[3]))},
		{Query: fmt.Sprintf("{ %s && %s } && { %s && %s }  && { %s && %s } && { %s && %s } | max(duration) = %dns",
			rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]),
			rando(trueConditionsBySpan[1]), rando(trueConditionsBySpan[1]),
			rando(trueConditionsBySpan[2]), rando(trueConditionsBySpan[2]),
			rando(trueConditionsBySpan[3]), rando(trueConditionsBySpan[3]),
			math.Max64(durationBySpan[0], durationBySpan[1], durationBySpan[2], durationBySpan[3]))},
		{Query: fmt.Sprintf("{ %s && %s } && { %s && %s } && { %s && %s }  && { %s && %s }| sum(duration) = %dns",
			rando(trueConditionsBySpan[0]), rando(trueConditionsBySpan[0]),
			rando(trueConditionsBySpan[1]), rando(trueConditionsBySpan[1]),
			rando(trueConditionsBySpan[2]), rando(trueConditionsBySpan[2]),
			rando(trueConditionsBySpan[3]), rando(trueConditionsBySpan[3]),
			durationBySpan[0]+durationBySpan[1]+durationBySpan[2]+durationBySpan[3])},
		// groupin' (.foo is a known attribute that is the same on both spans)
		{Query: "{} | by(span.foo) | count() = 2"},
		{Query: "{} | by(resource.service.name) | count() = 1"},
		// search by traceID
		{Query: fmt.Sprintf(`{trace:id="%s"}`, wantMeta.TraceID)},
		{Query: "{ .numericString > ``}"}, // String comparison that was previously broken
	}
	searchesThatDontMatch := []*tempopb.SearchRequest{
		// conditions
		{Query: fmt.Sprintf("{%s && %s}", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s || %s}", rando(falseConditions), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s && (%s || %s)}", rando(falseConditions), rando(falseConditions), rando(trueConditionsBySpan[0]))},
		// spansets
		{Query: fmt.Sprintf("{%s} && {%s}", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s} || {%s}", rando(falseConditions), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s && %s} || {%s}", rando(falseConditions), rando(falseConditions), rando(falseConditions))},
		// pipelines
		{Query: fmt.Sprintf("{%s} | {%s}", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("{%s} | {%s}", rando(falseConditions), rando(trueConditionsBySpan[0]))},
		{Query: fmt.Sprintf("{%s || %s} | {%s}", rando(falseConditions), rando(trueConditionsBySpan[0]), rando(falseConditions))},
		// pipeline expressions
		{Query: fmt.Sprintf("({%s} | count() > 0) && ({%s} | count() > 0)", rando(trueConditionsBySpan[0]), rando(falseConditions))},
		{Query: fmt.Sprintf("({%s} | count() > 0) || ({%s} | count() > 0)", rando(falseConditions), rando(falseConditions))},
		// counts
		{Query: fmt.Sprintf("{} | count() = %d", totalSpans+1)},
		{Query: fmt.Sprintf("{} | count() != %d", totalSpans)},
		{Query: fmt.Sprintf("{} | count() < %d", totalSpans)},
		{Query: fmt.Sprintf("{} | count() > %d", totalSpans)},
		// avgs
		{Query: "{ } | avg(.dne) != 0"},
		{Query: "{ } | avg(duration) < 0"},
		{Query: "{ } | min(.dne) != 0"},
		{Query: "{ } | min(duration) < 0"},
		{Query: "{ } | max(.dne) != 0"},
		{Query: "{ } | max(duration) < 0"},
		{Query: "{ } | sum(.dne) != 0"},
		{Query: "{ } | sum(duration) < 0"},
		// groupin' (.foo is a known attribute that is the same on both spans)
		{Query: "{} | by(span.foo) | count() = 1"},
		{Query: "{} | by(resource.service.name) | count() = 3"},
		// search by traceID
		{Query: fmt.Sprintf(`{trace:id!="%s"}`, wantMeta.TraceID)},
	}

	for _, req := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		require.NoError(t, err, "search request: %+v", req)
		actual := actualForExpectedMeta(wantMeta, res)
		require.NotNil(t, actual, "search request: %v", req)
		actual.SpanSet = nil // todo: add the matching spansets to wantmeta
		actual.SpanSets = nil
		actual.ServiceStats = nil
		require.Equal(t, wantMeta, actual, "search request: %v", req)
	}

	for _, req := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		require.NoError(t, err, "search request: %+v", req)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}
}

func traceQLNilRunner(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	var (
		ctx     = context.Background()
		e       = traceql.NewEngine()
		fetcher = traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})
	)

	searchesThatMatch := []*tempopb.SearchRequest{
		// Test cases of matching nil with some generic attributes.
		{Query: "{ resource.service.name = `MyService` && resource.asdf=nil }"},
		{Query: "{ span:name = `RootSpan` && span.foobar=nil }"},

		// Test cases of matching nil when no generic attributes.
		// The resource for RootService matches this condition, and the addition of resource.foobar=nil should still match it.
		{Query: "{ resource.service.name = `RootService` && resource.foobar=nil}"},
	}

	searchesThatMatch = append(searchesThatMatch, []*tempopb.SearchRequest{
		{Query: "{ resource.service.name = `MyService` && instrumentation.foobar=nil }"},
		{Query: "{ event:name = `event name` && event.foobar=nil }"},
		{Query: "{ event:name = `event name` && (event.exception.message != `random error` || event.foobar=nil) }"},
		{Query: "{ link.relation = `child-of` && link.foobar=nil }"},
		{Query: "{ link.relation = `child-of` && (link.relation != `child-of` || link.foobar=nil) }"},
	}...)

	searchesThatDontMatch := []*tempopb.SearchRequest{
		{Query: "{ resource.service.name = `MyService` && resource.bat=nil }"},
		{Query: "{ span:name = `RootSpan` && span.foo=nil }"},
		{Query: "{ event:name = `event name` && event.exception.message=nil }"},
		{Query: "{ event:name = `event name` && event.event-dedicated.01=nil }"},
		{Query: "{ event:name = `event name` && (event.exception.message != `random error` || event.exception.message=nil) }"},
		{Query: "{ link.relation = `child-of` && link.relation=nil }"},
		{Query: "{ link.relation = `child-of` && (link.relation != `child-of` || link.relation=nil) }"},
	}

	for _, req := range searchesThatMatch {
		res, err := e.ExecuteSearch(ctx, req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", req)
		require.NotNil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}

	for _, req := range searchesThatDontMatch {
		res, err := e.ExecuteSearch(ctx, req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}
		require.NoError(t, err, "search request: %+v", req)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}
}

// traceQLNegationRunner checks that negated expressions return the right traces from storage. The expected
// trace has 4 spans: MySpan and RootSpan have span.foo = "Bar", and all spans last 1s except RootSpan which
// lasts 2s. Like NULL in SQL, a comparison with a missing attribute doesn't match, and neither does its
// negation, except for nil checks.
//
// The demorgan rewrite is an optimization, so every search runs with and without it and must return the same.
func traceQLNegationRunner(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	var (
		ctx     = context.Background()
		e       = traceql.NewEngine()
		opts    = common.DefaultSearchOptions()
		fetcher = traceql.NewSpansetFetcherWrapperBoth(
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				return r.Fetch(ctx, meta, req, opts)
			},
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
				return r.FetchSpans(ctx, meta, req, opts)
			},
		)
	)

	searchesThatMatch := []*tempopb.SearchRequest{
		// negations of intrinsics
		{Query: `{ !(name = "MySpan") }`},
		{Query: `{ !(name = "MySpan" || name = "RootSpan") }`},
		{Query: `{ !(name =~ "My.*" || name =~ "Root.*") }`},
		{Query: `{ !(duration > 1s) }`},
		{Query: `{ !(resource.service.name = "MyService") }`},
		{Query: `{ resource.service.name = "RootService" && !(name = "MySpan") }`},
		// the negation and its flipped comparison are equal
		{Query: `{ name = "MySpan" && !(name != "MySpan") }`},
		{Query: `{ name = "MySpan" && !(name = "RootSpan") }`},
		// negations of attributes. Spans without span.foo don't match, as for the comparison
		{Query: `{ !(span.foo = "x") }`},
		{Query: `{ !(span.foo != "Bar") }`},
		{Query: `{ span.foo != "x" }`},
		{Query: `{ !(span.foo > "x") }`},
		{Query: `{ !(span.foo =~ "x.*") }`},
		{Query: `{ !(span.foo = "x" && span.missing = "y") }`}, // false && unknown is false
		{Query: `{ span.foo = "Bar" && !(span.foo = "x") }`},
		// dedicated columns
		{Query: `{ !(span.span-dedicated.01 = "does-not-exist") }`},
		{Query: `{ !(resource.res-dedicated.01 = "does-not-exist") }`},
		// or: true || unknown is true, so the other spans match too
		{Query: `{ span.foo = "Bar" || !(span.foo = "Bar") }`},
		{Query: `{ !(span.foo = "x") || span.missing = "y" }`},
		{Query: `{ !(span.foo = "x") || !(span.foo = "y") }`},
		{Query: `{ !(span.foo = "x" || span.foo = "y") }`},
		{Query: `{ !(name = "MySpan") || !(name = "RootSpan") }`},
		{Query: `{ !(span.foo = "Bar") || span.foo = nil }`},
		// nil checks match missing attributes
		{Query: `{ !(span.foo != nil) }`},
		{Query: `{ !(span.foo = nil) }`},
		{Query: `{ !(span.missing != nil) }`},
		{Query: `{ !(!(span.foo = nil)) }`},
		{Query: `{ span.foo = nil || span.foo != "x" }`},
		// the nil check isn't lost when the same attribute is also fetched unfiltered
		{Query: `{ span.foo = nil || span.foo = span.bar }`},
		// not flippable, and neither attribute needs to exist for the negation to be true
		{Query: `{ !(span.http.status_code > 1000 && span.missing != nil) }`},

		{Query: `{ !(span.foo = nil || span.foo = "x") && span.foo != nil }`},

		// negations that are equivalent to a comparison that matches
		{Query: `{ !(span.http.status_code != 500) }`},
		{Query: `{ !(span.foo = "x" || span.foo != "Bar") }`},
		{Query: `{ !(kind = unspecified && kind != unspecified) }`},
		{Query: `{ !(!(span.foo = "Bar") || !(span.foo = "Bar")) }`},

		// every operator that is flipped
		{Query: `{ !(span.http.status_code = 400) }`},
		{Query: `{ !(span.foo !~ "Ba.*") }`},
		{Query: `{ !(span.foo =~ "x.*" || span.foo =~ "y.*") }`},
		{Query: `{ !(span.foo != "x" && span.foo != "Bar") }`},
		// ordering operators of intrinsics that are flipped
		{Query: `{ !(duration >= 2s) }`},
		{Query: `{ !(duration > 2s) }`},
		{Query: `{ !(duration < 1s) }`},
		{Query: `{ !(duration <= 999ms) }`},
		{Query: `{ !(duration != 1s) }`},
		{Query: `{ !(kind = client) }`},
		{Query: `{ !(status = error) }`},
		{Query: `{ !(statusMessage = "x") }`},
		{Query: `{ !(rootName = "x") }`},
		{Query: `{ !(rootServiceName =~ "x.*") }`},
		{Query: `{ !(traceDuration < 1s) }`},
		{Query: `{ !(instrumentation:name = "scope-1") }`},
		{Query: `{ !(instrumentation:name != "scope-1") }`},
		// ordering operators of attributes, which may be arrays and aren't flipped
		{Query: `{ !(span.http.status_code > 600) }`},
		{Query: `{ !(span.http.status_code >= 501) }`},
		{Query: `{ !(span.http.status_code < 500) }`},
		{Query: `{ !(span.http.status_code <= 499) }`},
		{Query: `{ !(span.foo > "Z") }`},
		// the other types
		{Query: `{ !(span.child = false) }`},
		{Query: `{ !(resource.cluster = "x") }`},
		{Query: `{ !(.foo = "x") }`},
		{Query: `{ !(.cluster = "x") }`},
		// not flippable: two attributes and expressions
		{Query: `{ !(span.foo = span.http.method) }`},
		{Query: `{ !(span.http.status_code * 2 > 5000) }`},
		// double negation
		{Query: `{ !(!(span.foo = "Bar")) }`},
		{Query: `{ !(!(span.foo != "x")) }`},
		{Query: `{ !(!(span.foo = "x") && !(span.foo = "Bar")) }`},
		{Query: `{ !(!(span.http.status_code > 400 || span.missing > 1)) }`},
		// nested, with some of the comparisons not flippable
		{Query: `{ !(span.foo = "x" && (span.http.status_code > 1000 || name = "MySpan")) }`},
		{Query: `{ !(name = "MySpan" || span.foo > "Z") }`},
		{Query: `{ !(name = "MySpan" && span.http.status_code > 1000) }`},
		{Query: `{ !(span.foo != nil && span.foo = "x") }`},
		{Query: `{ !(span.foo != nil || span.http.status_code != nil) }`},
		{Query: `{ !(span.foo = nil && span.http.status_code = nil) }`},
		// the engine evaluates what is not pushed down, for a span that matches another condition
		{Query: `{ (span.foo != "x" || span.http.status_code = 500) && name = "RootSpan" }`},
		{Query: `{ (!(span.foo = "x") || span.http.status_code = 500) && name = "RootSpan" }`},
		// aggregates
		{Query: `{ !(span.foo = "x") } | count() = 2`},
		{Query: `{ !(name = "MySpan") } | count() = 3`},
		{Query: `{ !(span.http.status_code > 600) } | count() = 1`},
		// complementary event/link intrinsic conditions must only match spans with events/links
		{Query: `{ event:name > "a" || event:name <= "a" } | count() = 1`},
		{Query: `{ event:name = "event name" || event:name != "event name" } | count() = 1`},
		{Query: `{ event:name > "a" || event:name <= "a" || name = "RootSpan" } | count() = 2`},
		{Query: `{ trace:duration > 0s && (event:name > "a" || event:name <= "a") } | count() = 1`},
		{Query: `{ event:timeSinceStart > 1ms || event:timeSinceStart <= 1ms } | count() = 1`},
		{Query: `{ event:timeSinceStart + 1ms > 0ms } | count() = 1`},
		{Query: `{ link:spanID = "0000000000040506" || link:spanID != "0000000000040506" } | count() = 1`},
		{Query: `{ link:spanID = "0000000000040506" || link:spanID != "0000000000040506" || name = "RootSpan" } | count() = 2`},
		{Query: `{ link:traceID = "a" || link:traceID != "a" } | count() = 1`},
		// MySpan has span.foo and is fetched for the duration, which doesn't match
		{Query: `{ span.foo = nil || duration * 2 > 3s } | count() = 3`},
		{Query: `{ !(span.foo != nil) || duration * 2 > 3s } | count() = 3`},
		// the attribute has a different type than the value it's compared to
		{Query: `{ !(span.foo = 5) || span.foo = "Bar" }`},
	}
	searchesThatDontMatch := []*tempopb.SearchRequest{
		// a span can't both match and not match
		{Query: `{ name = "MySpan" && !(name = "MySpan") }`},
		{Query: `{ resource.service.name = "RootService" && !(name = "RootSpan") }`},
		// spans without the attribute match neither the comparison nor its negation
		{Query: `{ !(span.foo = "Bar") }`},
		{Query: `{ !(span.foo != "x") }`},
		{Query: `{ !(span.foo < "x") }`},
		{Query: `{ !(span.foo =~ "Ba.*") }`},
		{Query: `{ !(span.span-dedicated.01 =~ ".*") }`},
		{Query: `{ !(resource.res-dedicated.01 =~ ".*") }`},
		{Query: `{ !(span.missing = "x") }`},
		{Query: `{ !(span.missing != "x") }`},
		{Query: `{ !(span.foo = "x" || span.missing = "y") }`}, // unknown || false is unknown
		{Query: `{ !(span.foo = "Bar" || span.missing = "y") }`},
		{Query: `{ span.foo != nil && !(span.foo != nil) }`},
		// or: unknown || false is unknown, and unknown || unknown too
		{Query: `{ span.missing = "x" || !(span.missing = "x") }`},
		{Query: `{ span.foo != "Bar" || !(span.foo = "Bar") }`},
		{Query: `{ !(span.foo = "Bar" || span.foo = "x") }`},
		{Query: `{ !(span.foo != "Bar" || span.missing = "y") }`},
		{Query: `{ !(span.foo = "Bar" || span.foo = nil) }`},

		// every operator that is flipped
		{Query: `{ !(span.http.status_code = 500) }`},
		{Query: `{ !(span.foo !~ "x.*") }`},
		{Query: `{ !(span.foo !~ "x.*" && span.foo !~ "y.*") }`},
		{Query: `{ !(duration <= 2s) }`},
		{Query: `{ !(duration >= 1s) }`},
		{Query: `{ !(traceDuration > 1s) }`},
		{Query: `{ !(rootName = "RootSpan") }`},
		{Query: `{ !(instrumentation:name = "scope-1") && instrumentation:name = "scope-1" }`},
		// ordering operators of attributes
		{Query: `{ !(span.http.status_code > 400) }`},
		{Query: `{ !(span.http.status_code <= 500) }`},
		{Query: `{ !(span.foo >= "Bar") }`},
		// the other types
		{Query: `{ !(span.child = true) }`},
		{Query: `{ !(span.child != false) }`},
		{Query: `{ !(resource.cluster = "MyCluster") }`},
		{Query: `{ !(.foo = "Bar") }`},
		// not flippable: two attributes and expressions
		{Query: `{ !(span.foo = span.foo) }`},
		{Query: `{ !(span.http.status_code + 1 > 100) }`},
		// double negation
		{Query: `{ !(!(span.foo = "x")) }`},
		{Query: `{ !(!(span.foo != "Bar")) }`},
		// nested, with some of the comparisons not flippable
		{Query: `{ !(name = "MySpan" || span.http.status_code > 1000) }`},
		{Query: `{ !(span.foo = "Bar" && span.http.status_code > 400) }`},
		{Query: `{ !(span.foo != nil && span.http.status_code != nil) && span.foo = "Bar" && span.http.status_code != nil }`},
		// the engine evaluates what is not pushed down, for a span that matches another condition
		{Query: `{ (span.foo != "x" || span.http.status_code = 500) && name = "BrokenSpan" }`},
		{Query: `{ (!(span.foo = "x") || span.http.status_code = 500) && name = "BrokenSpan" }`},
		{Query: `{ (span.foo != "x" || span.bar = "x") && name = "BrokenSpan" }`},
		// aggregates
		{Query: `{ !(span.foo = "x") } | count() = 3`},
		{Query: `{ !(name = "MySpan") } | count() = 2`},
		{Query: `{ !(span.http.status_code > 400) } | count() > 0`},
		{Query: `{ event:name = "" }`},
		{Query: `{ event:name > "a" || event:name <= "a" } | count() > 1`},
		{Query: `{ event:timeSinceStart > 1ms || event:timeSinceStart <= 1ms } | count() > 1`},
		{Query: `{ link:spanID = "0000000000040506" || link:spanID != "0000000000040506" } | count() > 1`},
		{Query: `{ link:traceID = "a" || link:traceID != "a" } | count() > 1`},
		// the attribute has a different type than the value it's compared to. The comparison is unknown,
		// and so is its negation.
		{Query: `{ !(span.foo = 5) }`},
		{Query: `{ !(span.foo != 5) }`},
		{Query: `{ !(span.http.status_code = "500") }`},
		{Query: `{ !(span.http.status_code != "500") }`},
		{Query: `{ !(span.foo = "Bar" && span.foo = 5) }`},
		{Query: `{ !(span.foo = 5 && span.foo = "Bar") }`},
		{Query: `{ !(span.foo = 5 || span.foo = "x") }`},
	}

	modes := []struct {
		name  string
		copts []traceql.CompileOption
	}{
		{"demorgan", nil},
		{"no demorgan", []traceql.CompileOption{traceql.WithSkipOptimization(traceql.TransformationDeMorgan)}},
	}

	// search returns the matching spans of every trace, so that the modes can be compared exactly. It
	// returns nil if the query isn't supported.
	search := func(req *tempopb.SearchRequest, copts []traceql.CompileOption) (spans []string, wantFound, ok bool) {
		all := &tempopb.SearchRequest{Query: req.Query, Limit: 10_000, SpansPerSpanSet: 100}
		res, err := e.ExecuteSearch(ctx, all, fetcher, copts...)
		if errors.Is(err, util.ErrUnsupported) {
			return nil, false, false
		}
		require.NoError(t, err, "search request: %+v", req)

		for _, tr := range res.Traces {
			for _, ss := range tr.SpanSets {
				for _, sp := range ss.Spans {
					spans = append(spans, tr.TraceID+"/"+sp.SpanID)
				}
			}
		}
		sort.Strings(spans)
		return spans, actualForExpectedMeta(wantMeta, res) != nil, true
	}

	// the spans per mode and query
	got := make(map[string]map[string][]string, len(modes))
	for _, mode := range modes {
		got[mode.name] = map[string][]string{}

		t.Run(mode.name, func(t *testing.T) {
			for _, req := range searchesThatMatch {
				spans, found, ok := search(req, mode.copts)
				if !ok {
					continue
				}
				assert.True(t, found, "search request: %v", req)
				got[mode.name][req.Query] = spans
			}

			for _, req := range searchesThatDontMatch {
				spans, found, ok := search(req, mode.copts)
				if !ok {
					continue
				}
				assert.False(t, found, "search request: %v", req)
				got[mode.name][req.Query] = spans
			}
		})
	}

	// The rewrite is an optimization, so it can't change the spans that are returned.
	t.Run("same results", func(t *testing.T) {
		base := modes[0].name
		for _, mode := range modes[1:] {
			for query, want := range got[base] {
				require.Equal(t, want, got[mode.name][query], "%s and %s differ for %s", base, mode.name, query)
			}
		}
	})
}

func sortSearchResultsForTesting(traces []*tempopb.TraceSearchMetadata) {
	for _, tr := range traces {
		for _, ss := range tr.SpanSets {
			sort.Slice(ss.Spans, func(i, j int) bool {
				return ss.Spans[i].SpanID < ss.Spans[j].SpanID
			})
		}
		sort.Slice(tr.SpanSets, func(i, j int) bool {
			left := tr.SpanSets[i].Spans
			right := tr.SpanSets[j].Spans
			if len(left) == 0 {
				return len(right) > 0
			}
			if len(right) == 0 {
				return false
			}
			return left[0].SpanID < right[0].SpanID
		})
	}
}

func groupTraceQLRunner(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	type test struct {
		req      *tempopb.SearchRequest
		expected []*tempopb.TraceSearchMetadata
	}

	searchesThatMatch := []*test{
		{
			req: &tempopb.SearchRequest{Query: "{} | by(span.foo) | count() = 2"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						// Spanset for value
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "foo", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Bar"}}},
									},
								},
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "foo", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Bar"}}},
									},
								},
							},
							Matched: 2,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(span.foo)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Bar"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 2}}},
							},
						},
						// Spanset for nil
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes:        nil,
								},
								{
									SpanID:            "0000000000000000",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes:        nil,
								},
							},
							Matched: 2,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(span.foo)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "nil"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 2}}},
							},
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{} | by(resource.service.name) | count() = 1"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "service.name", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "MyService"}}},
									},
								},
							},
							Matched: 1,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(resource.service.name)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "MyService"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
							},
						},
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "service.name", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "RootService"}}},
									},
								},
							},
							Matched: 1,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(resource.service.name)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "RootService"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
							},
						},
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "service.name", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Service3"}}},
									},
								},
							},
							Matched: 1,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(resource.service.name)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Service3"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
							},
						},
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000000000",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "service.name", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "BrokenService"}}},
									},
								},
							},
							Matched: 1,
							Attributes: []*v1_common.KeyValue{
								{Key: "by(resource.service.name)", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "BrokenService"}}},
								{Key: "count()", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
							},
						},
					},
				},
			},
		},
	}
	searchesThatDontMatch := []*tempopb.SearchRequest{
		{Query: "{} | by(span.foo) | count() = 1"}, // Both spansets (foo!=nil, and foo=nil) have 2 spans
		{Query: "{} | by(resource.service.name) | count() = 3"},
	}

	for _, tc := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc.req, fetcher)
		require.NoError(t, err, "search request: %+v", tc)

		// copy the root stuff in directly, spansets defined in test cases above.
		for _, ss := range tc.expected {
			ss.DurationMs = wantMeta.DurationMs
			ss.RootServiceName = wantMeta.RootServiceName
			ss.RootTraceName = wantMeta.RootTraceName
			ss.StartTimeUnixNano = wantMeta.StartTimeUnixNano
			ss.TraceID = wantMeta.TraceID
		}

		// the actual spanset is impossible to predict since it's chosen randomly from the Spansets slice
		// so set it to nil here and just test the slice using the testcases above
		for _, tr := range res.Traces {
			tr.SpanSet = nil
			tr.ServiceStats = nil
		}

		require.NotNil(t, res, "search request: %v", tc)
		sortSearchResultsForTesting(tc.expected)
		sortSearchResultsForTesting(res.Traces)
		require.Equal(t, tc.expected, res.Traces, "search request", tc.req)
	}

	for _, tc := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc, fetcher)
		require.NoError(t, err, "search request: %+v", tc)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", tc)
	}
}

func traceQLStructural(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	type test struct {
		req      *tempopb.SearchRequest
		expected []*tempopb.TraceSearchMetadata
	}

	searchesThatMatch := []*test{
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } >> { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } << { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } > { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } < { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } !> { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } !>> { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } !~ { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } &>> { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } &<< { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } &> { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } &< { .parent }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{  } !~ {  }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Attributes:        nil,
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } !< { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } !<< { .child }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } ~ { .child2 }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child2", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .child } &~ { .child2 }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Attributes: []*v1_common.KeyValue{
										{Key: "child2", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } >> {}"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
								},
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{} >> { span.foo != `baz` }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "foo", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: "Bar"}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ name = `does-not-exist` } !< { name = `MySpan` }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "MySpan",
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ name = `does-not-exist` } !> { name = `MySpan` }"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "MySpan",
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
	}

	searchesThatDontMatch := []*tempopb.SearchRequest{
		{Query: "{ .child } >> { .parent }"},
		{Query: "{ .child } > { .parent }"},
		{Query: "{ .child } ~ { .parent }"},
		{Query: "{ .child } ~ { .child }"},
		{Query: "{ .broken} >> {}"},
		{Query: "{ .broken} > {}"},
		{Query: "{ .broken} ~ {}"},
		{Query: "{} >> {.broken}"},
		{Query: "{} > {.broken}"},
		{Query: "{} ~ {.broken}"},
		{Query: "{ .child } !< { .parent }"},
		{Query: "{ .parent } !> { .child }"},
		{Query: "{ .child } !~ { .child2 }"},
		{Query: "{ .child } &>> { .parent }"},
		{Query: "{ .child } &> { .parent }"},
		{Query: "{ .child } &~ { .parent }"},
		{Query: "{ .child } &~ { .child }"},
		{Query: "{ .broken} &>> {}"},
		{Query: "{ .broken} &> {}"},
		{Query: "{ .broken} &~ {}"},
		{Query: "{} &>> {.broken}"},
		{Query: "{} &> {.broken}"},
		{Query: "{} &~ {.broken}"},
		{Query: "{} >> { span.does-not-exist != `bar`}"},
	}

	for _, tc := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc.req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", tc)

		// copy the root stuff in directly, spansets defined in test cases above.
		for _, ss := range tc.expected {
			ss.DurationMs = wantMeta.DurationMs
			ss.RootServiceName = wantMeta.RootServiceName
			ss.RootTraceName = wantMeta.RootTraceName
			ss.StartTimeUnixNano = wantMeta.StartTimeUnixNano
			ss.TraceID = wantMeta.TraceID
		}

		// the actual spanset is impossible to predict since it's chosen randomly from the Spansets slice
		// so set it to nil here and just test the slice using the testcases above
		for _, tr := range res.Traces {
			tr.SpanSet = nil
			tr.ServiceStats = nil
		}

		require.NotNil(t, res, "search request: %v", tc)
		require.Equal(t, tc.expected, res.Traces, "search request:", tc.req)
	}

	for _, tc := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}
		require.NoError(t, err, "search request: %+v", tc)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", tc)
	}
}

func nestedSet(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	type test struct {
		req      *tempopb.SearchRequest
		expected []*tempopb.TraceSearchMetadata
	}

	searchesThatMatch := []*test{
		{
			req: &tempopb.SearchRequest{Query: "{ .parent } | select(nestedSetLeft)"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetLeft", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
										{Key: "parent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ name = `BrokenSpan` } | select(nestedSetRight, nestedSetLeft, nestedSetParent)"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000000000",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "BrokenSpan",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetLeft", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 0}}},
										{Key: "nestedSetParent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 0}}},
										{Key: "nestedSetRight", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 0}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		// fun way to get the root span
		{
			req: &tempopb.SearchRequest{Query: "{ nestedSetParent = -1 } | select(name)"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000040506",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     2000000000,
									Name:              "RootSpan",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetParent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: -1}}},
									},
								},
							},
							Matched: 1,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{nestedSetParent = -1} > {} | select(name)"}, // should select every span except root and disconnected spans
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "MySpan",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetParent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
									},
								},
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetParent", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 1}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{nestedSetLeft = 1} >> {} | select(name, nestedSetRight)"},
			expected: []*tempopb.TraceSearchMetadata{
				{
					SpanSets: []*tempopb.SpanSet{
						{
							Spans: []*tempopb.Span{
								{
									SpanID:            "0000000000010203",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "MySpan",
									Attributes: []*v1_common.KeyValue{
										// including the nestedSetLeft value may be a bug, but this occurs for all attributes and not just nested set attributes
										{Key: "nestedSetLeft", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 2}}},
										{Key: "nestedSetRight", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 3}}},
									},
								},
								{
									SpanID:            "0000000000070809",
									StartTimeUnixNano: 1000000000000,
									DurationNanos:     1000000000,
									Name:              "",
									Attributes: []*v1_common.KeyValue{
										{Key: "nestedSetLeft", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 4}}},
										{Key: "nestedSetRight", Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: 5}}},
									},
								},
							},
							Matched: 2,
						},
					},
				},
			},
		},
	}

	for _, tc := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc.req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", tc)

		// copy the root stuff in directly, spansets defined in test cases above.
		for _, ss := range tc.expected {
			ss.DurationMs = wantMeta.DurationMs
			ss.RootServiceName = wantMeta.RootServiceName
			ss.RootTraceName = wantMeta.RootTraceName
			ss.StartTimeUnixNano = wantMeta.StartTimeUnixNano
			ss.TraceID = wantMeta.TraceID
		}

		// the actual spanset is impossible to predict since it's chosen randomly from the Spansets slice
		// so set it to nil here and just test the slice using the testcases above
		for _, tr := range res.Traces {
			tr.SpanSet = nil
			tr.ServiceStats = nil

			for _, ss := range tr.SpanSets {
				for _, span := range ss.Spans {
					sort.Slice(span.Attributes, func(i, j int) bool {
						return span.Attributes[i].Key < span.Attributes[j].Key
					})
				}
			}
		}

		require.NotNil(t, res, "search request: %v", tc)
		require.Equal(t, tc.expected, res.Traces, "search request:", tc.req)
	}
}

// existence
func traceQLExistence(t *testing.T, _ *tempopb.Trace, _ *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()
	const intrinsicName = "name"

	type expected struct {
		key string
	}

	type test struct {
		req      *tempopb.SearchRequest
		expected expected
	}

	searchesThatMatch := []*test{
		{
			req: &tempopb.SearchRequest{Query: "{ span.foo != nil }", Limit: 10},
			expected: expected{
				key: "foo",
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ nil != span.foo }", Limit: 10},
			expected: expected{
				key: "foo",
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ name != nil }", Limit: 10},
			expected: expected{
				key: intrinsicName,
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ duration != nil }", Limit: 10},
			expected: expected{
				key: "duration",
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ nil != duration }", Limit: 10},
			expected: expected{
				key: "duration",
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ resource.service.name != nil }", Limit: 10},
			expected: expected{
				key: "service.name",
			},
		},
		{
			req: &tempopb.SearchRequest{Query: "{ nil != resource.service.name }", Limit: 10},
			expected: expected{
				key: "service.name",
			},
		},
	}

	searchesThatDontMatch := []*tempopb.SearchRequest{
		{Query: "{ .not_an_attribute != nil }"},
	}

	for _, tc := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc.req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", tc)
		require.GreaterOrEqual(t, len(res.Traces), 1, "search request: %+v", tc)

		// the actual spanset is impossible to predict since it's chosen randomly from the Spansets slice
		// so set it to nil here and just test the slice using the testcases above
		for _, tr := range res.Traces {
			tr.SpanSet = nil
			tr.ServiceStats = nil
		}

		// make sure every spanset returned has the attribute we searched for
		for _, tr := range res.Traces {
			spanSet := tr.SpanSets[0]
			for _, span := range spanSet.Spans {
				switch tc.expected.key {
				case intrinsicName:
					require.NotNil(t, span.Name)
				case "duration":
					require.NotNil(t, span.DurationNanos)
				default:
					found := false
					for _, attribute := range span.Attributes {
						if attribute.Key == tc.expected.key {
							require.NotNil(t, attribute.Value)
							found = true
							break
						}
					}

					require.True(t, found, "attribute %s not found", tc.expected.key)
				}
			}
		}
	}

	for _, tc := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, tc, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}
		require.NoError(t, err, "search request: %+v", tc)
		require.Equal(t, 0, len(res.Traces), "search request: %+v", tc)
	}

	// these tests confirm that nil comparisons are handled consistently at the fetch and engine levels. it does this by running conditions in two different ways:
	// { <condition> }
	// { .child } < { <condition> }
	// the first is asserted by the fetch layer. the second is asserted by the engine layer. we need these to always return or fail to return the same result.
	conditions := []struct {
		condition        string
		containsRootSpan bool
	}{
		{condition: " .foo != nil ", containsRootSpan: true},
		{condition: " .foo != .bar ", containsRootSpan: false},
		{condition: " .dne != .bar ", containsRootSpan: false},
		{condition: " .foo != `` ", containsRootSpan: true},
		{condition: " .dne != `` ", containsRootSpan: false},
		{condition: " nil = nil ", containsRootSpan: false},
		{condition: " nil != nil ", containsRootSpan: false},
	}

	for _, tc := range conditions {
		t.Run(tc.condition, func(t *testing.T) {
			engineQuery := fmt.Sprintf("{ .child } < { %s }", tc.condition)
			fetchQuery := fmt.Sprintf("{ %s }", tc.condition)

			fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
			})

			engineRes, err := e.ExecuteSearch(ctx, &tempopb.SearchRequest{Query: engineQuery}, fetcher)
			require.NoError(t, err)

			fetchRes, err := e.ExecuteSearch(ctx, &tempopb.SearchRequest{Query: fetchQuery}, fetcher)
			require.NoError(t, err)

			containsRootSpan := func(res *tempopb.SearchResponse) bool {
				for _, trace := range res.Traces {
					for _, span := range trace.SpanSet.Spans {
						if span.SpanID == "0000000000040506" { // root span
							return true
						}
					}
				}
				return false
			}

			require.Equal(t, containsRootSpan(engineRes), tc.containsRootSpan)
			require.Equal(t, containsRootSpan(engineRes), containsRootSpan(fetchRes)) // they either need to both contain the root span or both not contain it
		})
	}
}

// tagValuesRunner!
func tagValuesRunner(t *testing.T, _ *tempopb.Trace, _ *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, _ *backend.BlockMeta, _ Reader, bb common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	tcs := []struct {
		name     string
		tag      traceql.Attribute
		query    string
		expected []tempopb.TagValue
	}{
		{
			name:     "no matches",
			tag:      traceql.NewAttribute("resource.service.name"),
			query:    "{ span.foo = `bar` }",
			expected: []tempopb.TagValue{},
		},
		{
			name:  "no filtering all service.names",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
			query: "{}",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "RootService"},
				{Type: "string", Value: "Service3"},
				{Type: "string", Value: "BrokenService"},
				{Type: "string", Value: "MyService"},
				{Type: "string", Value: "test-service"},
			},
		},
		{
			name:  "resource filtered by resource",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
			query: "{ resource.cluster = `MyCluster` }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "MyService"},
			},
		},
		{
			name:  "span filtered by resource",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "span-dedicated.01"),
			query: "{ resource.cluster = `MyCluster` }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "span-1a"},
			},
		},
		{
			name:  "span filtered by span",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "span-dedicated.01"),
			query: "{ span.http.url = `url/Hello/World` }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "span-1a"},
			},
		},
		{
			name:  "resource filtered by span",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
			query: "{ span.foo = `Bar` }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "MyService"},
				{Type: "string", Value: "RootService"},
			},
		},
		{
			name:  "multiple conditions",
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "res-dedicated.01"),
			query: "{ resource.res-dedicated.02 = `res-2a` && span.http.status_code = 500 }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "res-1a"},
			},
		},
		{
			name:  "unscoped not supported", // todo: add support for unscoped. currently it falls back to old logic and returns everything
			tag:   traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
			query: "{ .foo = `Bar` }",
			expected: []tempopb.TagValue{
				{Type: "string", Value: "RootService"},
				{Type: "string", Value: "Service3"},
				{Type: "string", Value: "BrokenService"},
				{Type: "string", Value: "MyService"},
				{Type: "string", Value: "test-service"},
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			valueCollector := collector.NewDistinctValue[tempopb.TagValue](0, 0, 0, func(_ tempopb.TagValue) int { return 0 })
			mc := collector.NewMetricsCollector()
			fetcher := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
				return bb.FetchTagValues(ctx, req, cb, mc.Add, common.DefaultSearchOptions())
			})

			conditionGroups, _ := traceql.ExtractConditionGroups(tc.query, traceql.DefaultMaxConditionGroupsPerTagQuery)
			err := e.ExecuteTagValues(ctx, tc.tag, conditionGroups, traceql.MakeCollectTagValueFunc(valueCollector.Collect), fetcher, traceql.DefaultMaxConditionGroupsPerTagQuery)
			if errors.Is(err, util.ErrUnsupported) {
				return
			}
			require.NoError(t, err, "autocomplete request: %+v", tc)

			expected := tc.expected
			sort.Slice(expected, func(i, j int) bool {
				return expected[i].Value < expected[j].Value
			})
			actual := valueCollector.Values()
			sort.Slice(actual, func(i, j int) bool {
				return actual[i].Value < actual[j].Value
			})

			require.Equal(t, expected, actual)
			// test that callback is recording bytes read
			require.Greater(t, mc.TotalValue(), uint64(100))
		})
	}
}

// tagNamesRunner!
func tagNamesRunner(t *testing.T, _ *tempopb.Trace, _ *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, bm *backend.BlockMeta, _ Reader, bb common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	tcs := []struct {
		name     string
		scope    string
		query    string
		expected map[string][]string
	}{
		{
			name:  "no matches",
			scope: "none",
			query: "{ span.dne = `123456`}",
			expected: map[string][]string{
				// even with no matches, we still return dedicated and intrinsic attributes that have values
				"span":     {"http.method", "http.status_code", "http.url", "span-dedicated.01", "span-dedicated.02"},
				"resource": {"cluster", "container", "k8s.cluster.name", "k8s.container.name", "k8s.namespace.name", "k8s.pod.name", "namespace", "pod", "res-dedicated.01", "res-dedicated.02", "service.name"},
			},
		},
		{
			name:  "resource match",
			scope: "none",
			query: "{ resource.cluster = `MyCluster` }",
			expected: map[string][]string{
				"span":     {"child", "foo", "http.method", "http.status_code", "http.url", "numericString", "span-dedicated.01", "span-dedicated.02"},
				"resource": {"bat", "{ } ( ) = ~ ! < > & | ^", "cluster", "container", "k8s.cluster.name", "k8s.container.name", "k8s.namespace.name", "k8s.pod.name", "namespace", "pod", "res-dedicated.01", "res-dedicated.02", "service.name"},
			},
		},
		{
			name:  "span match",
			scope: "none",
			query: "{ span.foo = `Bar` }",
			expected: map[string][]string{
				"span":     {"child", "parent", "{ } ( ) = ~ ! < > & | ^", "foo", "http.method", "http.status_code", "http.url", "numericString", "span-dedicated.01", "span-dedicated.02"},
				"resource": {"bat", "{ } ( ) = ~ ! < > & | ^", "cluster", "container", "k8s.cluster.name", "k8s.container.name", "k8s.namespace.name", "k8s.pod.name", "namespace", "pod", "res-dedicated.01", "res-dedicated.02", "service.name"},
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			mc := collector.NewMetricsCollector()
			fetcher := traceql.NewTagNamesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagsRequest, cb traceql.FetchTagsCallback) error {
				return bb.FetchTagNames(ctx, req, cb, mc.Add, common.DefaultSearchOptions())
			})

			valueCollector := collector.NewScopedDistinctString(0, 0, 0)
			conditionGroups, _ := traceql.ExtractConditionGroups(tc.query, traceql.DefaultMaxConditionGroupsPerTagQuery)
			err := e.ExecuteTagNames(ctx, traceql.AttributeScopeFromString(tc.scope), conditionGroups, func(tag string, scope traceql.AttributeScope) bool {
				return valueCollector.Collect(scope.String(), tag)
			}, fetcher)
			if errors.Is(err, util.ErrUnsupported) {
				return
			}
			require.NoError(t, err, "autocomplete request: %+v", tc)

			actualMap := valueCollector.Strings()

			if (bm.Version == vparquet4.VersionString || bm.Version == vparquet5.VersionString) && (tc.name == "resource match" || tc.name == "span match") {
				// v4 has scope, events, and links
				tc.expected["instrumentation"] = []string{"scope-attr-str"}
				tc.expected["event"] = []string{"event-dedicated.01", "exception.message"}
				tc.expected["link"] = []string{"relation"}
			}
			if bm.Version == vparquet5.VersionString && tc.name == "no matches" {
				// vp5 does not have well-known attribute columns
				// Include all expected dedicated attribute names
				tc.expected["resource"] = []string{"res-dedicated.01", "res-dedicated.02", "service.name"}
				tc.expected["span"] = []string{"span-dedicated.01", "span-dedicated.02"}
				tc.expected["event"] = []string{"event-dedicated.01"}
			}
			require.Equal(t, len(tc.expected), len(actualMap))

			for k, expected := range tc.expected {
				actual := actualMap[k]

				slices.Sort(actual)
				slices.Sort(expected)
				require.Equal(t, expected, actual, "key: %s", k)
			}
			// test that callback is recording bytes read
			require.Greater(t, mc.TotalValue(), uint64(100))
		})
	}
}

func traceQLDuration(t *testing.T, _ *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, searchesThatMatch, searchesThatDontMatch []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader, _ common.BackendBlock) {
	ctx := context.Background()
	e := traceql.NewEngine()

	// We've got two `span:duration`: 1000000000ns && 2000000000ns
	// We've got one `trace:duration`: 2000000000ns

	quotedAttributesThatMatch := []*tempopb.SearchRequest{
		{Query: `{ span:duration >= 999999999 && span:duration <= 1000000001 }`},
		{Query: `{ span:duration > 999999999 && span:duration < 1000000001 }`},
		{Query: `{ span:duration >= 1000000000 && span:duration <= 1000000000 }`},
		{Query: `{ span:duration = 1000000000 }`},

		{Query: `{ span:duration >= 999999999.9 && span:duration <= 1000000000.1 }`},
		{Query: `{ span:duration > 999999999.9 && span:duration < 1000000000.1 }`},
		{Query: `{ span:duration >= 1000000000.0 && span:duration <= 1000000000.0 }`},
		{Query: `{ span:duration = 1000000000.0 }`},

		{Query: `{ span:duration >= 2999999999ns / 3 && span:duration <= 3000000001ns / 3 }`},
		{Query: `{ span:duration > 2999999999ns / 3 && span:duration < 3000000001ns / 3 }`},
		{Query: `{ span:duration >= 3000000000ns / 3 && span:duration <= 3000000000ns / 3 }`},
		{Query: `{ span:duration = 3000000000ns / 3 }`},

		{Query: `{ span:duration >= 4999999999 * .2 && span:duration <= 5000000001 * .2 }`},
		{Query: `{ span:duration > 4999999999 * .2 && span:duration < 5000000001 * .2 }`},
		{Query: `{ span:duration >= 5000000000 * .2 && span:duration <= 5000000000 * .2 }`},
		{Query: `{ span:duration = 5000000000 * .2 }`},

		{Query: `{ span:duration >= 3333333333ns * .3 && span:duration <= 3333333334ns * .3 }`},
		{Query: `{ span:duration > 3333333333ns * .3 && span:duration < 3333333334ns * .3 }`},
		{Query: `{ span:duration >= 5000000000ns * .2 && span:duration <= 5000000000ns * .2 }`},
		{Query: `{ span:duration = 5000000000ns * .2 }`},

		{Query: `{ span:duration >= 333333333ns * 3 && span:duration <= 333333334ns * 3 }`},
		{Query: `{ span:duration > 333333333ns * 3 && span:duration < 333333334ns * 3 }`},
		{Query: `{ span:duration >= 500000000 * 2 && span:duration <= 500000000 * 2 }`},
		{Query: `{ span:duration = 500000000 * 2 }`},

		{Query: `{ trace:duration >= 1999999999 && trace:duration <= 2000000001 }`},
		{Query: `{ trace:duration > 1999999999 && trace:duration < 2000000001 }`},
		{Query: `{ trace:duration >= 2000000000 && trace:duration <= 2000000000 }`},
		{Query: `{ trace:duration = 2000000000 }`},

		{Query: `{ trace:duration >= 1999999999.9 && trace:duration <= 2000000000.1 }`},
		{Query: `{ trace:duration > 1999999999.9 && trace:duration < 2000000000.1 }`},
		{Query: `{ trace:duration >= 2000000000.0 && trace:duration <= 2000000000.0 }`},
		{Query: `{ trace:duration = 2000000000.0 }`},

		{Query: `{ trace:duration >= 5999999999ns / 3 && trace:duration <= 6000000001ns / 3 }`},
		{Query: `{ trace:duration > 5999999999ns / 3 && trace:duration < 6000000001ns / 3 }`},
		{Query: `{ trace:duration >= 6000000000ns / 3 && trace:duration <= 6000000000ns / 3 }`},
		{Query: `{ trace:duration = 6000000000ns / 3 }`},

		{Query: `{ trace:duration >= 9999999999 * .2 && trace:duration <= 10000000001 * .2 }`},
		{Query: `{ trace:duration > 9999999999 * .2 && trace:duration < 10000000001 * .2 }`},
		{Query: `{ trace:duration >= 10000000000 * .2 && trace:duration <= 10000000000 * .2 }`},
		{Query: `{ trace:duration = 10000000000 * .2 }`},

		{Query: `{ trace:duration >= 6666666666ns * .3 && trace:duration <= 6666666667ns * .3 }`},
		{Query: `{ trace:duration > 6666666666ns * .3 && trace:duration < 6666666667ns * .3 }`},
		{Query: `{ trace:duration >= 10000000000ns * .2 && trace:duration <= 10000000000ns * .2 }`},
		{Query: `{ trace:duration = 10000000000ns * .2 }`},

		{Query: `{ trace:duration >= 666666666ns * 3 && trace:duration <= 666666667ns * 3 }`},
		{Query: `{ trace:duration > 666666666ns * 3 && trace:duration < 666666667ns * 3 }`},
		{Query: `{ trace:duration >= 1000000000 * 2 && trace:duration <= 1000000000 * 2 }`},
		{Query: `{ trace:duration = 1000000000 * 2 }`},
	}

	searchesThatMatch = append(searchesThatMatch, quotedAttributesThatMatch...)
	for _, req := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", req)
		actual := actualForExpectedMeta(wantMeta, res)
		require.NotNil(t, actual, "search request: %v", req)
		actual.SpanSet = nil // todo: add the matching spansets to wantmeta
		actual.SpanSets = nil
		actual.ServiceStats = nil
		require.Equal(t, wantMeta, actual, "search request: %v", req)
	}

	quotedAttributesThaDonttMatch := []*tempopb.SearchRequest{
		{Query: `{ span:duration < 1000000000 || span:duration > 2000000000 }`},
		{Query: `{ span:duration > 1000000000 && span:duration < 2000000000 }`},

		{Query: `{ span:duration < 1000000000.0 || span:duration > 2000000000.0 }`},
		{Query: `{ span:duration > 1000000000.0 && span:duration < 2000000000.0 }`},

		{Query: `{ span:duration < 3000000000ns / 3 || span:duration > 6000000000ns / 3 }`},
		{Query: `{ span:duration > 3000000000ns / 3 && span:duration < 6000000000ns / 3 }`},

		{Query: `{ span:duration < 5000000000 * .2 || span:duration > 10000000000 * .2 }`},
		{Query: `{ span:duration > 5000000000 * .2 && span:duration < 10000000000 * .2 }`},

		{Query: `{ span:duration < 5000000000ns * .2 || span:duration > 10000000000ns * .2 }`},
		{Query: `{ span:duration > 5000000000ns * .2 && span:duration < 10000000000ns * .2 }`},

		{Query: `{ span:duration < 500000000ns * 2 || span:duration > 1000000000ns * 2 }`},
		{Query: `{ span:duration > 500000000ns * 2 && span:duration < 1000000000ns * 2 }`},

		{Query: `{ trace:duration < 2000000000 || trace:duration > 2000000000 }`},
		{Query: `{ trace:duration < 2000000000.0 || trace:duration > 2000000000.0 }`},
		{Query: `{ trace:duration < 6000000000ns / 3 || trace:duration > 6000000000ns / 3 }`},
		{Query: `{ trace:duration < 10000000000 * .2 || trace:duration > 10000000000 * .2 }`},
		{Query: `{ trace:duration < 10000000000ns * .2 || trace:duration > 10000000000ns * .2 }`},
		{Query: `{ trace:duration < 1000000000ns * 2 || trace:duration > 1000000000ns * 2 }`},
	}

	searchesThatDontMatch = append(searchesThatDontMatch, quotedAttributesThaDonttMatch...)
	for _, req := range searchesThatDontMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		require.NoError(t, err, "search request: %+v", req)
		require.Nil(t, actualForExpectedMeta(wantMeta, res), "search request: %v", req)
	}
}

// oneQueryRunner is a good place to place a single query for debugging
// func oneQueryRunner(t *testing.T, wantTr *tempopb.Trace, wantMeta *tempopb.TraceSearchMetadata, _, _ []*tempopb.SearchRequest, meta *backend.BlockMeta, r Reader) {
// 	ctx := context.Background()
// 	e := traceql.NewEngine()

// 	searchesThatMatch := []*tempopb.SearchRequest{
// 		// conditions
// 		{Query: "{rootServiceName=`fotlVYVqts`} || {.k8s.container.name=`k8sContainer`}"},
// 	}

// 	for _, req := range searchesThatMatch {
// 		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
// 			return r.Fetch(ctx, meta, req, common.DefaultSearchOptions())
// 		})

// 		res, err := e.ExecuteSearch(ctx, req, fetcher)
// 		require.NoError(t, err, "search request: %+v", req)
// 		actual := actualForExpectedMeta(wantMeta, res)
// 		require.NotNil(t, actual, "search request: %v", req)
// 		actual.SpanSet = nil // todo: add the matching spansets to wantmeta
// 		actual.SpanSets = nil
// 		require.Equal(t, wantMeta, actual, "search request: %v", req)
// 	}
// }

func conditionsForAttributes(atts []*v1_common.KeyValue, scope string) ([]string, []string) {
	trueConditions := []string{}
	falseConditions := []string{}

	for _, a := range atts {
		// surround attribute with quote if contains terminal char
		if a.Key == attributeWithTerminalChars {
			a.Key = fmt.Sprintf("%q", a.Key)
		}
		switch v := a.GetValue().Value.(type) {
		case *v1_common.AnyValue_StringValue:
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v=`%v`", scope, a.Key, v.StringValue))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v=`%v`", a.Key, v.StringValue))
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v!=`%v`", scope, a.Key, test.RandomString()))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v!=`%v`", a.Key, test.RandomString()))
			falseConditions = append(falseConditions, fmt.Sprintf("%s.%v=`%v`", scope, a.Key, test.RandomString()))
			falseConditions = append(falseConditions, fmt.Sprintf(".%v=`%v`", a.Key, test.RandomString()))
		case *v1_common.AnyValue_BoolValue:
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v=%t", scope, a.Key, v.BoolValue))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v=%t", a.Key, v.BoolValue))
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v!=%t", scope, a.Key, !v.BoolValue))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v!=%t", a.Key, !v.BoolValue))
			// tough to add an always false condition here
		case *v1_common.AnyValue_IntValue:
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v=%d", scope, a.Key, v.IntValue))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v=%d", a.Key, v.IntValue))
			falseConditions = append(falseConditions, fmt.Sprintf("%s.%v=%d", scope, a.Key, rand.Intn(1000)+20000))
			falseConditions = append(falseConditions, fmt.Sprintf(".%v=%d", a.Key, rand.Intn(1000)+20000))
		case *v1_common.AnyValue_DoubleValue:
			trueConditions = append(trueConditions, fmt.Sprintf("%s.%v=%f", scope, a.Key, v.DoubleValue))
			trueConditions = append(trueConditions, fmt.Sprintf(".%v=%f", a.Key, v.DoubleValue))
			falseConditions = append(falseConditions, fmt.Sprintf("%s.%v=%f", scope, a.Key, rand.Float64()))
			falseConditions = append(falseConditions, fmt.Sprintf(".%v=%f", a.Key, rand.Float64()))
		}
	}

	return trueConditions, falseConditions
}

func actualForExpectedMeta(wantMeta *tempopb.TraceSearchMetadata, res *tempopb.SearchResponse) *tempopb.TraceSearchMetadata {
	// find wantMeta in res
	for _, tr := range res.Traces {
		if tr.TraceID == wantMeta.TraceID {
			return tr
		}
	}

	return nil
}

func testingConfig(dir string, version string, dc backend.DedicatedColumns) *Config {
	return &Config{
		Backend: backend.Local,
		Local: &local.Config{
			Path: path.Join(dir, "traces"),
		},
		Block: &common.BlockConfig{
			BloomFP:             .01,
			BloomShardSizeBytes: 100_000,
			Version:             version,
			RowGroupSizeBytes:   10000,
			DedicatedColumns:    dc,
		},
		WAL: &wal.Config{
			Filepath:       path.Join(dir, "wal"),
			IngestionSlack: time.Since(time.Time{}),
		},
		Search: &SearchConfig{
			ChunkSizeBytes:  1_000_000,
			ReadBufferCount: 8, ReadBufferSizeBytes: 4 * 1024 * 1024,
		},
		BlocklistPoll: 0,
	}
}

var testingCompactorConfig = &CompactorConfig{
	MaxCompactionRange:      time.Hour,
	BlockRetention:          0,
	CompactedBlockRetention: 0,
}

func runCompleteBlockSearchTest(t *testing.T, blockVersion string, runners ...runnerFn) {
	tempDir := t.TempDir()

	dc := backend.DedicatedColumns{
		{Scope: "resource", Name: "res-dedicated.01", Type: "string"},
		{Scope: "resource", Name: "res-dedicated.02", Type: "string"},
		{Scope: "span", Name: "span-dedicated.01", Type: "string"},
		{Scope: "span", Name: "span-dedicated.02", Type: "string"},
		{Scope: "event", Name: "event-dedicated.01", Type: "string"},
	}
	r, w, c, err := New(testingConfig(tempDir, blockVersion, dc), nil, log.NewNopLogger())
	require.NoError(t, err)

	err = c.EnableCompaction(context.Background(), testingCompactorConfig, &mockSharder{}, &mockOverrides{})
	require.NoError(t, err)

	ctx := context.Background()
	r.EnablePolling(ctx, &mockJobSharder{})
	rw := r.(*readerWriter)

	wantID, wantTr, start, end, wantMeta := makeExpectedTrace(nil)
	searchesThatMatch, searchesThatDontMatch := searchTestSuite()

	// Write to wal
	wal := w.WAL()

	meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: testTenantID, DedicatedColumns: dc}
	head, err := wal.NewBlock(meta, model.CurrentEncoding)
	require.NoError(t, err)
	dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

	totalTraces := 50
	wantTrIdx := rand.Intn(totalTraces)
	for i := 0; i < totalTraces; i++ {
		var tr *tempopb.Trace
		var id []byte
		if i == wantTrIdx {
			tr = wantTr
			id = wantID
		} else {
			id = test.ValidTraceID(nil)
			tr = test.MakeTrace(10, id)
		}
		b1, err := dec.PrepareForWrite(tr, start, end)
		require.NoError(t, err)

		b2, err := dec.ToObject([][]byte{b1})
		require.NoError(t, err)
		err = head.Append(id, b2, start, end, true)
		require.NoError(t, err)
	}

	// Complete block
	block, err := w.CompleteBlock(context.Background(), head)
	require.NoError(t, err)
	blockMeta := block.BlockMeta()

	for _, r := range runners {
		r(t, wantTr, wantMeta, searchesThatMatch, searchesThatDontMatch, blockMeta, rw, block)
	}

	// todo: do some compaction and then call runner again
}

func runEventLinkInstrumentationSearchTest(t *testing.T, blockVersion string) {
	// only run this test for vparquet4
	if blockVersion != vparquet4.VersionString && blockVersion != vparquet5.VersionString {
		return
	}

	tempDir := t.TempDir()

	dc := backend.DedicatedColumns{
		{Scope: "resource", Name: "res-dedicated.01", Type: "string"},
		{Scope: "resource", Name: "res-dedicated.02", Type: "string"},
		{Scope: "span", Name: "span-dedicated.01", Type: "string"},
		{Scope: "span", Name: "span-dedicated.02", Type: "string"},
		{Scope: "event", Name: "event-dedicated.01", Type: "string"},
	}

	r, w, c, err := New(testingConfig(tempDir, blockVersion, dc), nil, log.NewNopLogger())
	require.NoError(t, err)

	err = c.EnableCompaction(context.Background(), testingCompactorConfig, &mockSharder{}, &mockOverrides{})
	require.NoError(t, err)

	ctx := context.Background()
	r.EnablePolling(ctx, &mockJobSharder{})
	rw := r.(*readerWriter)

	wantID, wantTr, start, end, wantMeta := makeExpectedTrace(nil)
	wantIDText := util.TraceIDToHexString(wantID)

	searchesThatMatch := []*tempopb.SearchRequest{
		{
			// Event generic attribute
			Query: "{ event.exception.message = `random error` }",
		},
		{
			// Dedicated column
			Query: "{ event.event-dedicated.01 = `event-1a` }",
		},
		{
			Query: "{ event:name = `event name` }",
		},
		{
			Query: "{ event:timeSinceStart > 10ms }",
		},
		{
			Query: "{ link.relation = `child-of` }",
		},
		{
			Query: "{ link:traceID = `" + wantIDText + "` }",
		},
		{
			Query: "{ instrumentation:name = `scope-1` }",
		},
		{
			Query: "{ instrumentation:version = `version-1` }",
		},
		{
			Query: "{ instrumentation.scope-attr-str = `scope-attr-1` }",
		},
	}

	// Write to wal
	wal := w.WAL()

	meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: testTenantID, DedicatedColumns: dc}
	head, err := wal.NewBlock(meta, model.CurrentEncoding)
	require.NoError(t, err)
	dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

	totalTraces := 50
	wantTrIdx := rand.Intn(totalTraces)
	for i := 0; i < totalTraces; i++ {
		var tr *tempopb.Trace
		var id []byte
		if i == wantTrIdx {
			tr = wantTr
			id = wantID
		} else {
			id = test.ValidTraceID(nil)
			tr = test.MakeTrace(10, id)
		}
		b1, err := dec.PrepareForWrite(tr, start, end)
		require.NoError(t, err)

		b2, err := dec.ToObject([][]byte{b1})
		require.NoError(t, err)
		err = head.Append(id, b2, start, end, true)
		require.NoError(t, err)
	}

	// Complete block
	block, err := w.CompleteBlock(context.Background(), head)
	require.NoError(t, err)
	blockMeta := block.BlockMeta()

	e := traceql.NewEngine()

	for _, req := range searchesThatMatch {
		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return rw.Fetch(ctx, blockMeta, req, common.DefaultSearchOptions())
		})

		res, err := e.ExecuteSearch(ctx, req, fetcher)
		if errors.Is(err, util.ErrUnsupported) {
			continue
		}

		require.NoError(t, err, "search request: %+v", req)
		actual := actualForExpectedMeta(wantMeta, res)
		require.NotNil(t, actual, "search request: %v", req)
		actual.SpanSet = nil // todo: add the matching spansets to wantmeta
		actual.SpanSets = nil
		actual.ServiceStats = nil
		require.Equal(t, wantMeta, actual, "search request: %v", req)
	}
}

func stringKV(k, v string) *v1_common.KeyValue {
	return &v1_common.KeyValue{
		Key:   k,
		Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_StringValue{StringValue: v}},
	}
}

func intKV(k string, v int) *v1_common.KeyValue {
	return &v1_common.KeyValue{
		Key:   k,
		Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_IntValue{IntValue: int64(v)}},
	}
}

func boolKV(k string) *v1_common.KeyValue {
	return &v1_common.KeyValue{
		Key:   k,
		Value: &v1_common.AnyValue{Value: &v1_common.AnyValue_BoolValue{BoolValue: true}},
	}
}

// Helper function to make a tag search
func makeReq(k, v string) *tempopb.SearchRequest {
	return &tempopb.SearchRequest{
		Tags: map[string]string{
			k: v,
		},
	}
}

func addTraceQL(req *tempopb.SearchRequest) {
	// todo: traceql concepts are different than search concepts. this code maps key/value pairs
	// from search to traceql. we can clean this up after we drop old search and move these tests into
	// the tempodb package.
	traceqlConditions := []string{}
	for k, v := range req.Tags {
		traceqlKey := k
		switch traceqlKey {
		case "root.service.name":
			traceqlKey = ".service.name"
		case "root.name":
			traceqlKey = "name"
		case "name":
		case "status.code":
			traceqlKey = "status"
		default:
			traceqlKey = "." + traceqlKey
		}

		traceqlVal := v
		switch traceqlKey {
		case ".http.status_code":
			break
		case "status":
			break
		default:
			traceqlVal = fmt.Sprintf(`"%s"`, v)
		}
		traceqlConditions = append(traceqlConditions, fmt.Sprintf("%s=%s", traceqlKey, traceqlVal))
	}
	if req.MaxDurationMs != 0 {
		traceqlConditions = append(traceqlConditions, fmt.Sprintf("duration < %dms", req.MaxDurationMs))
	}
	if req.MinDurationMs != 0 {
		traceqlConditions = append(traceqlConditions, fmt.Sprintf("duration > %dms", req.MinDurationMs))
	}

	req.Query = "{" + strings.Join(traceqlConditions, "&&") + "}"
}

// searchTestSuite returns a set of search test cases that ensure
// search behavior is consistent across block types and modules.
// The return parameters are:
//   - trace ID
//   - trace - a fully-populated trace that is searched for every condition. If testing a
//     block format, then write this trace to the block.
//   - start, end - the unix second start/end times for the trace, i.e. slack-adjusted timestamps
//   - expected - The exact search result that should be returned for every matching request
//   - searchesThatMatch - List of search requests that are expected to match the trace
//   - searchesThatDontMatch - List of requests that don't match the trace
func makeExpectedTrace(traceID []byte) (
	id []byte,
	tr *tempopb.Trace,
	start, end uint32,
	expected *tempopb.TraceSearchMetadata,
) {
	if traceID == nil {
		id = test.ValidTraceID(nil)
	} else {
		id = traceID
	}

	start = 1000
	end = 1001

	tr = &tempopb.Trace{
		ResourceSpans: []*v1.ResourceSpans{
			{
				Resource: &v1_resource.Resource{
					Attributes: []*v1_common.KeyValue{
						stringKV("service.name", "MyService"),
						stringKV("cluster", "MyCluster"),
						stringKV("namespace", "MyNamespace"),
						stringKV("pod", "MyPod"),
						stringKV("container", "MyContainer"),
						stringKV("k8s.cluster.name", "k8sCluster"),
						stringKV("k8s.namespace.name", "k8sNamespace"),
						stringKV("k8s.pod.name", "k8sPod"),
						stringKV("k8s.container.name", "k8sContainer"),
						stringKV("bat", "Baz"),
						stringKV("res-dedicated.01", "res-1a"),
						stringKV("res-dedicated.02", "res-2a"),
						stringKV(attributeWithTerminalChars, "foobar"),
					},
				},
				ScopeSpans: []*v1.ScopeSpans{
					{
						Scope: &v1_common.InstrumentationScope{
							Name:                   "scope-1",
							Version:                "version-1",
							DroppedAttributesCount: 1,
							Attributes: []*v1_common.KeyValue{
								stringKV("scope-attr-str", "scope-attr-1"),
							},
						},
						Spans: []*v1.Span{
							{
								TraceId:           id,
								Name:              "MySpan",
								SpanId:            []byte{1, 2, 3},
								ParentSpanId:      []byte{4, 5, 6},
								StartTimeUnixNano: uint64(1000 * time.Second),
								EndTimeUnixNano:   uint64(1001 * time.Second),
								Status: &v1.Status{
									Code: v1.Status_STATUS_CODE_ERROR,
								},
								Attributes: []*v1_common.KeyValue{
									stringKV("http.method", "Get"),
									stringKV("http.url", "url/Hello/World"),
									intKV("http.status_code", 500),
									stringKV("foo", "Bar"),
									boolKV("child"),
									stringKV("span-dedicated.01", "span-1a"),
									stringKV("span-dedicated.02", "span-2a"),
									stringKV("numericString", "123"),
								},
								Events: []*v1.Span_Event{
									{
										TimeUnixNano: uint64(1000*time.Second) + uint64(500*time.Millisecond),
										Name:         "event name",
										Attributes: []*v1_common.KeyValue{
											stringKV("exception.message", "random error"),
											stringKV("event-dedicated.01", "event-1a"),
										},
									},
								},
								Links: []*v1.Span_Link{
									{
										TraceId: id,
										SpanId:  []byte{4, 5, 6},
										Attributes: []*v1_common.KeyValue{
											stringKV("relation", "child-of"),
										},
									},
								},
							},
						},
					},
				},
			},
			{
				Resource: &v1_resource.Resource{
					Attributes: []*v1_common.KeyValue{
						stringKV("service.name", "RootService"),
						stringKV("res-dedicated.01", "res-1b"),
						stringKV("res-dedicated.02", "res-2b"),
					},
				},
				ScopeSpans: []*v1.ScopeSpans{
					{
						Spans: []*v1.Span{
							{
								TraceId:           id,
								Name:              "RootSpan",
								SpanId:            []byte{4, 5, 6},
								StartTimeUnixNano: uint64(1000 * time.Second),
								EndTimeUnixNano:   uint64(1002 * time.Second),
								Status:            &v1.Status{},
								Kind:              v1.Span_SPAN_KIND_CLIENT,
								Attributes: []*v1_common.KeyValue{
									stringKV("foo", "Bar"),
									boolKV("parent"),
									stringKV("span-dedicated.01", "span-1b"),
									stringKV("span-dedicated.02", "span-2b"),
									stringKV(attributeWithTerminalChars, "foobaz"),
								},
							},
						},
					},
				},
			},
			{
				Resource: &v1_resource.Resource{
					Attributes: []*v1_common.KeyValue{
						stringKV("service.name", "Service3"),
					},
				},
				ScopeSpans: []*v1.ScopeSpans{
					{
						Spans: []*v1.Span{
							{
								TraceId:           id,
								SpanId:            []byte{7, 8, 9},
								ParentSpanId:      []byte{4, 5, 6},
								StartTimeUnixNano: uint64(1000 * time.Second),
								EndTimeUnixNano:   uint64(1001 * time.Second),
								Kind:              v1.Span_SPAN_KIND_PRODUCER,
								Status:            &v1.Status{Code: v1.Status_STATUS_CODE_OK},
								Attributes: []*v1_common.KeyValue{
									boolKV("child2"),
								},
							},
						},
					},
				},
			},
			{
				Resource: &v1_resource.Resource{
					Attributes: []*v1_common.KeyValue{
						stringKV("service.name", "BrokenService"),
					},
				},
				ScopeSpans: []*v1.ScopeSpans{
					{
						Spans: []*v1.Span{
							{
								Name:              "BrokenSpan",
								TraceId:           id,
								SpanId:            []byte{0, 0, 0},
								ParentSpanId:      []byte{0, 0, 0},
								StartTimeUnixNano: uint64(1000 * time.Second),
								EndTimeUnixNano:   uint64(1001 * time.Second),
								Status:            &v1.Status{Code: v1.Status_STATUS_CODE_OK},
								Attributes: []*v1_common.KeyValue{
									boolKV("broken"),
								},
							},
						},
					},
				},
			},
		},
	}

	expected = &tempopb.TraceSearchMetadata{
		TraceID:           util.TraceIDToHexString(id),
		StartTimeUnixNano: uint64(1000 * time.Second),
		DurationMs:        2000,
		RootServiceName:   "RootService",
		RootTraceName:     "RootSpan",
	}
	return
}

func searchTestSuite() (
	searchesThatMatch []*tempopb.SearchRequest,
	searchesThatDontMatch []*tempopb.SearchRequest,
) {
	// Matches
	searchesThatMatch = []*tempopb.SearchRequest{
		{
			// Empty request
		},
		{
			MinDurationMs: 999,
			MaxDurationMs: 2001,
		},
		{
			Start: 1000,
			End:   2000,
		},
		{
			// Overlaps start
			Start: 999,
			End:   1001,
		},
		{
			// Overlaps end
			Start: 1001,
			End:   1002,
		},

		// Well-known resource attributes
		makeReq("service.name", "MyService"),
		makeReq("cluster", "MyCluster"),
		makeReq("namespace", "MyNamespace"),
		makeReq("pod", "MyPod"),
		makeReq("container", "MyContainer"),
		makeReq("k8s.cluster.name", "k8sCluster"),
		makeReq("k8s.namespace.name", "k8sNamespace"),
		makeReq("k8s.pod.name", "k8sPod"),
		makeReq("k8s.container.name", "k8sContainer"),
		makeReq("root.service.name", "RootService"),
		makeReq("root.name", "RootSpan"),

		// Well-known span attributes
		makeReq("name", "MySpan"),
		makeReq("http.method", "Get"),
		makeReq("http.url", "url/Hello/World"),
		makeReq("status.code", "error"),

		// Dedicated attributes
		makeReq("res-dedicated.01", "res-1a"),
		makeReq("res-dedicated.02", "res-2b"),
		makeReq("span-dedicated.01", "span-1a"),
		makeReq("span-dedicated.02", "span-2b"),

		// Span attributes
		makeReq("foo", "Bar"),
		// Resource attributes
		makeReq("bat", "Baz"),

		// Multiple
		{
			Tags: map[string]string{
				"service.name": "MyService",
				"http.method":  "Get",
				"foo":          "Bar",
			},
		},
	}

	// Excludes
	searchesThatDontMatch = []*tempopb.SearchRequest{
		{
			MinDurationMs: 2001,
		},
		{
			MaxDurationMs: 999,
		},
		{
			Start: 100,
			End:   200,
		},

		// Well-known resource attributes
		makeReq("service.name", "service"), // wrong case
		makeReq("cluster", "cluster"),      // wrong case
		makeReq("namespace", "namespace"),  // wrong case
		makeReq("pod", "pod"),              // wrong case
		makeReq("container", "container"),  // wrong case

		// Well-known span attributes
		makeReq("http.method", "post"),
		makeReq("http.url", "asdf"),
		makeReq("http.status_code", "200"),
		// makeReq("status.code", "ok"),
		makeReq("root.service.name", "NotRootService"),
		makeReq("root.name", "NotRootSpan"),

		// Dedicated span and resource attributes
		makeReq("res-dedicated.01", "res-2a"),
		makeReq("res-dedicated.02", "does-not-exist"),
		makeReq("span-dedicated.01", "span-2a"),
		makeReq("span-dedicated.02", "does-not-exist"),

		// Span attributes
		makeReq("foo", "baz"), // wrong case
	}

	// add traceql to all searches
	for _, req := range searchesThatDontMatch {
		addTraceQL(req)
	}
	for _, req := range searchesThatMatch {
		addTraceQL(req)
	}

	return
}

func TestSearchForTagsAndTagValues(t *testing.T) {
	r, w, c, _ := testConfig(t, 0)

	err := c.EnableCompaction(context.Background(), testingCompactorConfig, &mockSharder{}, &mockOverrides{})
	require.NoError(t, err)

	r.EnablePolling(context.Background(), &mockJobSharder{})

	blockID := backend.NewUUID()

	wal := w.WAL()

	meta := &backend.BlockMeta{BlockID: blockID, TenantID: testTenantID}
	head, err := wal.NewBlock(meta, model.CurrentEncoding)
	require.NoError(t, err)

	dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

	// write
	reqs := make([]*tempopb.Trace, 2)
	ids := make([]common.ID, 2)
	ids[0] = test.ValidTraceID(nil)
	reqs[0] = test.MakeTraceWithTags(ids[0], "test-service", 2)
	writeTraceToWal(t, head, dec, ids[0], reqs[0], 0, 0)

	ids[1] = test.ValidTraceID(nil)
	reqs[1] = test.MakeTraceWithTags(ids[0], "test-service-2", 3)
	writeTraceToWal(t, head, dec, ids[1], reqs[1], 0, 0)

	block, err := w.CompleteBlock(context.Background(), head)
	require.NoError(t, err)

	reqBlocks := &tempopb.SearchTagsBlockRequest{
		SearchReq: &tempopb.SearchTagsRequest{
			Scope: "",
		},
	}

	resp, err := r.SearchTags(context.Background(), block.BlockMeta(), reqBlocks, common.DefaultSearchOptions())
	require.NoError(t, err)
	expectedTags := []string{"stringTag", "intTag", "service.name", "other"}
	var actualTags []string
	for _, scopeTags := range resp.Scopes {
		actualTags = append(actualTags, scopeTags.Tags...)
	}
	sort.Strings(expectedTags)
	sort.Strings(actualTags)
	assert.Equal(t, expectedTags, actualTags)

	req := &tempopb.SearchTagValuesBlockRequest{
		SearchReq: &tempopb.SearchTagValuesRequest{
			TagName: "service.name",
		},
	}

	respValues, err := r.SearchTagValues(context.Background(), block.BlockMeta(), req, common.DefaultSearchOptions())
	require.NotZero(t, respValues.Metrics.InspectedBytes)
	require.NoError(t, err)

	expectedTagsValues := []string{"test-service", "test-service-2"}
	sort.Strings(expectedTagsValues)
	sort.Strings(respValues.TagValues)
	assert.Equal(t, expectedTagsValues, respValues.TagValues)

	req = &tempopb.SearchTagValuesBlockRequest{
		SearchReq: &tempopb.SearchTagValuesRequest{
			TagName: "intTag",
		},
	}

	respValues, err = r.SearchTagValues(context.Background(), block.BlockMeta(), req, common.DefaultSearchOptions())
	require.NotZero(t, respValues.Metrics.InspectedBytes)
	require.NoError(t, err)

	expectedTagsValues = []string{"2", "3"}
	sort.Strings(expectedTagsValues)
	sort.Strings(respValues.TagValues)
	assert.Equal(t, expectedTagsValues, respValues.TagValues)

	tagValues, err := r.SearchTagValuesV2(context.Background(), block.BlockMeta(), &tempopb.SearchTagValuesRequest{
		TagName: ".service.name",
	}, common.DefaultSearchOptions())
	require.NoError(t, err)

	expected := []*tempopb.TagValue{
		{
			Type:  "string",
			Value: "test-service",
		},
		{
			Type:  "string",
			Value: "test-service-2",
		},
	}

	sort.SliceStable(expected, func(i, j int) bool {
		return expected[i].Value < expected[j].Value
	})
	sort.SliceStable(tagValues.TagValues, func(i, j int) bool {
		return tagValues.TagValues[i].Value < tagValues.TagValues[j].Value
	})

	assert.Equal(t, expected, tagValues.TagValues)

	tagValues, err = r.SearchTagValuesV2(context.Background(), block.BlockMeta(), &tempopb.SearchTagValuesRequest{
		TagName: "span.intTag",
	}, common.DefaultSearchOptions())
	require.NoError(t, err)

	expected = []*tempopb.TagValue{
		{
			Type:  "int",
			Value: "2",
		},
		{
			Type:  "int",
			Value: "3",
		},
	}
	sort.SliceStable(expected, func(i, j int) bool {
		return expected[i].Value < expected[j].Value
	})

	sort.SliceStable(tagValues.TagValues, func(i, j int) bool {
		return tagValues.TagValues[i].Value < tagValues.TagValues[j].Value
	})
	require.Equal(t, expected, tagValues.TagValues)
	require.NotZero(t, tagValues.Metrics.InspectedBytes)

	valueCollector := collector.NewDistinctValue[tempopb.TagValue](0, 0, 0, func(_ tempopb.TagValue) int { return 0 })
	mc := collector.NewMetricsCollector()
	f := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
		return r.FetchTagValues(ctx, block.BlockMeta(), req, cb, mc.Add, common.DefaultSearchOptions())
	})

	tag, err := traceql.ParseIdentifier("span.intTag")
	require.NoError(t, err)

	conditionGroups, _ := traceql.ExtractConditionGroups(`{resource.service.name="test-service-2"}`, traceql.DefaultMaxConditionGroupsPerTagQuery)
	require.NotNil(t, conditionGroups)
	err = traceql.NewEngine().ExecuteTagValues(context.Background(), tag, conditionGroups, traceql.MakeCollectTagValueFunc(valueCollector.Collect), f, traceql.DefaultMaxConditionGroupsPerTagQuery)
	require.NoError(t, err)

	actual := valueCollector.Values()
	require.Equal(t, []tempopb.TagValue{{Type: "int", Value: "3"}}, actual)
	// test that callback is recording bytes read
	require.Greater(t, mc.TotalValue(), uint64(100))
}

func TestSearchByShortTraceID(t *testing.T) {
	for _, v := range encoding.AllEncodingsForWrites() {
		blockVersion := v.Version()

		tempDir := t.TempDir()
		traceID := make([]byte, 8) // short trace ID
		_, err := crand.Read(traceID)
		require.NoError(t, err)
		traceID = append(make([]byte, 8), traceID...) // adding leading zeros to make it 16 bytes

		r, w, c, err := New(testingConfig(tempDir, blockVersion, nil), nil, log.NewNopLogger())
		require.NoError(t, err)

		err = c.EnableCompaction(context.Background(), testingCompactorConfig, &mockSharder{}, &mockOverrides{})
		require.NoError(t, err)

		ctx := t.Context()
		r.EnablePolling(ctx, &mockJobSharder{})
		wantID, wantTr, start, end, wantMeta := makeExpectedTrace(traceID)

		// Write to wal
		wal := w.WAL()

		meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: testTenantID}
		head, err := wal.NewBlock(meta, model.CurrentEncoding)
		require.NoError(t, err)
		dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

		totalTraces := 50
		wantTrIdx := rand.Intn(totalTraces) // nolint:gosec // G404: Use of weak random number generator
		for i := 0; i < totalTraces; i++ {
			var tr *tempopb.Trace
			var id []byte
			if i == wantTrIdx {
				tr = wantTr
				id = wantID
			} else {
				id = test.ValidTraceID(nil)
				tr = test.MakeTrace(10, id)
			}
			b1, err := dec.PrepareForWrite(tr, start, end)
			require.NoError(t, err)

			b2, err := dec.ToObject([][]byte{b1})
			require.NoError(t, err)
			err = head.Append(id, b2, start, end, true)
			require.NoError(t, err)
		}

		// Complete block
		block, err := w.CompleteBlock(context.Background(), head)
		require.NoError(t, err)

		fetcher := traceql.NewSpansetFetcherWrapper(func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return block.Fetch(ctx, req, common.DefaultSearchOptions())
		})

		for name, traceID := range map[string]string{
			"short trace id":                    wantMeta.TraceID,
			"short trace id with leading zeros": strings.Repeat("0", 32-len(wantMeta.TraceID)) + wantMeta.TraceID,
		} {
			t.Run(fmt.Sprintf("%s: include trace id %s", v.Version(), name), func(t *testing.T) {
				req := &tempopb.SearchRequest{Query: fmt.Sprintf(`{trace:id="%s"}`, traceID)}
				res, err := traceql.NewEngine().ExecuteSearch(ctx, req, fetcher)
				require.NoError(t, err, "search request: %+v", req)
				require.NotEmpty(t, res.Traces)

				actual := actualForExpectedMeta(wantMeta, res)
				require.NotNil(t, actual, "search request: %v", req)

				actual.SpanSet = nil // todo: add the matching spansets to wantmeta
				actual.SpanSets = nil
				actual.ServiceStats = nil
				require.Equal(t, wantMeta, actual, "search request: %v", req)
			})
		}

		t.Run(fmt.Sprintf("%s: include span id", v.Version()), func(t *testing.T) {
			spanID := "0000000000010203"
			req := &tempopb.SearchRequest{Query: fmt.Sprintf(`{span:id="%s"}`, spanID)}

			res, err := traceql.NewEngine().ExecuteSearch(ctx, req, fetcher)
			require.NoError(t, err, "search request: %+v", req)
			require.NotEmpty(t, res.Traces)

			actual := actualForExpectedMeta(wantMeta, res)
			require.NotNil(t, actual, "search request: %v", req)

			var found bool
			require.NotNil(t, actual.SpanSets)
			for _, spanSet := range actual.SpanSets {
				for _, span := range spanSet.Spans {
					if span.SpanID == spanID {
						found = true
						break
					}
				}
			}
			require.True(t, found, "span id %s not found", spanID)

			actual.SpanSet = nil
			actual.SpanSets = nil
			actual.ServiceStats = nil
			require.Equal(t, wantMeta, actual, "search request: %v", req)
		})

		for name, traceID := range map[string]string{
			"short trace id":                    wantMeta.TraceID,
			"short trace id with leading zeros": strings.Repeat("0", 32-len(wantMeta.TraceID)) + wantMeta.TraceID,
		} {
			t.Run(fmt.Sprintf("%s: exclude trace id %s", v.Version(), name), func(t *testing.T) {
				req := &tempopb.SearchRequest{Query: fmt.Sprintf(`{trace:id!="%s"}`, traceID)}
				res, err := traceql.NewEngine().ExecuteSearch(ctx, req, fetcher)
				require.NoError(t, err, "search request: %+v", req)
				require.NotEmpty(t, res.Traces)
				actual := actualForExpectedMeta(wantMeta, res)
				require.Nil(t, actual, "search request: %v", req)
			})
		}

		t.Run(fmt.Sprintf("%s: exclude span id", v.Version()), func(t *testing.T) {
			spanID := "0000000000010203"
			req := &tempopb.SearchRequest{Query: fmt.Sprintf(`{span:id!="%s"}`, spanID)}

			res, err := traceql.NewEngine().ExecuteSearch(ctx, req, fetcher)
			require.NoError(t, err, "search request: %+v", req)
			require.NotEmpty(t, res.Traces)

			actual := actualForExpectedMeta(wantMeta, res)
			require.NotNil(t, actual, "search request: %v", req) // should find the target trace
			require.NotNil(t, actual.SpanSets)                   // but should not find the target span

			for _, spanSet := range actual.SpanSets {
				for _, span := range spanSet.Spans {
					require.NotEqual(t, spanID, span.SpanID)
				}
			}
		})
	}
}

func TestSearchLiteralNilStringValues(t *testing.T) {
	dc := backend.DedicatedColumns{
		{Scope: backend.DedicatedColumnScopeSpan, Name: "dedicated", Type: backend.DedicatedColumnTypeString},
	}

	const (
		spanNilID     = "0000000000000001"
		spanOtherID   = "0000000000000002"
		spanMissingID = "0000000000000003"
	)

	traceID := test.ValidTraceID(nil)
	tr := &tempopb.Trace{
		ResourceSpans: []*v1.ResourceSpans{
			{
				Resource: &v1_resource.Resource{
					Attributes: []*v1_common.KeyValue{
						tempopb.MakeKeyValueStringPtr("service.name", "svc"),
						tempopb.MakeKeyValueStringPtr("shadow", "aaa"),
					},
				},
				ScopeSpans: []*v1.ScopeSpans{
					{
						Spans: []*v1.Span{
							{
								TraceId:           traceID,
								SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, 1},
								Name:              "nil",
								StartTimeUnixNano: uint64(10 * time.Second),
								EndTimeUnixNano:   uint64(11 * time.Second),
								Attributes: []*v1_common.KeyValue{
									tempopb.MakeKeyValueStringPtr("foo", "nil"),
									tempopb.MakeKeyValueStringPtr("dedicated", "nil"),
									tempopb.MakeKeyValueStringPtr("shadow", "ccc"),
								},
							},
							{
								TraceId:           traceID,
								SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, 2},
								Name:              "other",
								StartTimeUnixNano: uint64(10 * time.Second),
								EndTimeUnixNano:   uint64(11 * time.Second),
								Attributes: []*v1_common.KeyValue{
									tempopb.MakeKeyValueStringPtr("foo", "other"),
									tempopb.MakeKeyValueStringPtr("dedicated", "other"),
									tempopb.MakeKeyValueStringPtr("shadow", "ccc"),
								},
							},
							{
								TraceId:           traceID,
								SpanId:            []byte{0, 0, 0, 0, 0, 0, 0, 3},
								Name:              "missing",
								StartTimeUnixNano: uint64(10 * time.Second),
								EndTimeUnixNano:   uint64(11 * time.Second),
							},
						},
					},
				},
			},
		},
	}

	testCases := []struct {
		query string
		want  []string
	}{
		{`{ name = "nil" }`, []string{spanNilID}},
		{`{ span:name = "nil" }`, []string{spanNilID}},
		{`{ name != "nil" }`, []string{spanOtherID, spanMissingID}},
		{`{ !(name = "nil") }`, []string{spanOtherID, spanMissingID}},
		{`{ span.foo = "nil" }`, []string{spanNilID}},
		{`{ span.foo != "nil" }`, []string{spanOtherID}},
		{`{ !(span.foo = "nil") }`, []string{spanOtherID}},
		{`{ span.foo = nil }`, []string{spanMissingID}},
		{`{ span.foo != nil }`, []string{spanNilID, spanOtherID}},
		{`{ .foo = "nil" }`, []string{spanNilID}},
		{`{ span.dedicated = "nil" }`, []string{spanNilID}},
		{`{ span.dedicated != "nil" }`, []string{spanOtherID}},
		{`{ !(span.dedicated = "nil") }`, []string{spanOtherID}},
		{`{ span.dedicated = nil }`, []string{spanMissingID}},
		{`{ span.dedicated != nil }`, []string{spanNilID, spanOtherID}},
		// mismatch tombstone must prevent fallback to resource.shadow="aaa" when span.shadow="ccc"
		{`{ .shadow = "aaa" }`, []string{spanMissingID}},
		{`{ .shadow = "aaa" || resource.shadow = "bbb" }`, []string{spanMissingID}},
		// OpNotExists StaticNil on span must NOT prevent fallback to resource.shadow="aaa"
		{`{ span.shadow = nil && .shadow = "aaa" }`, []string{spanMissingID}},
	}

	for _, v := range encoding.AllEncodingsForWrites() {
		blockVersion := v.Version()
		t.Run(blockVersion, func(t *testing.T) {
			tempDir := t.TempDir()
			r, w, c, err := New(testingConfig(tempDir, blockVersion, dc), nil, log.NewNopLogger())
			require.NoError(t, err)

			err = c.EnableCompaction(t.Context(), testingCompactorConfig, &mockSharder{}, &mockOverrides{})
			require.NoError(t, err)
			r.EnablePolling(t.Context(), &mockJobSharder{})

			wal := w.WAL()
			meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: testTenantID, DedicatedColumns: dc}
			head, err := wal.NewBlock(meta, model.CurrentEncoding)
			require.NoError(t, err)

			dec := model.MustNewSegmentDecoder(model.CurrentEncoding)
			b1, err := dec.PrepareForWrite(tr, 10, 11)
			require.NoError(t, err)
			b2, err := dec.ToObject([][]byte{b1})
			require.NoError(t, err)
			require.NoError(t, head.Append(traceID, b2, 10, 11, true))

			block, err := w.CompleteBlock(t.Context(), head)
			require.NoError(t, err)

			fetcher := traceql.NewSpansetFetcherWrapperBoth(
				func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
					return block.Fetch(ctx, req, common.DefaultSearchOptions())
				},
				func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
					return block.FetchSpans(ctx, req, common.DefaultSearchOptions())
				},
			)

			for _, tc := range testCases {
				for _, skipDeMorgan := range []bool{false, true} {
					name := tc.query
					var opts []traceql.CompileOption
					if skipDeMorgan {
						name += "/no demorgan"
						opts = append(opts, traceql.WithSkipOptimization(traceql.TransformationDeMorgan))
					}
					t.Run(name, func(t *testing.T) {
						res, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{Query: tc.query, Limit: 20, SpansPerSpanSet: 20}, fetcher, opts...)
						require.NoError(t, err)

						var got []string
						for _, trace := range res.Traces {
							for _, ss := range trace.SpanSets {
								for _, sp := range ss.Spans {
									got = append(got, sp.SpanID)
								}
							}
						}
						require.ElementsMatch(t, tc.want, got)

						if blockVersion == vparquet5.VersionString {
							req := &tempopb.QueryRangeRequest{
								Query: tc.query + " | count_over_time()",
								Start: uint64(1 * time.Second),
								End:   uint64(16 * time.Second),
								Step:  uint64(15 * time.Second),
							}
							eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, append([]traceql.CompileOption{traceql.WithSpanOnlyFetch(true)}, opts...)...)
							require.NoError(t, err)
							require.NoError(t, eval.Do(t.Context(), fetcher, 0, 0, 0))
							series := eval.Results().ToProto(req)
							if len(tc.want) == 0 {
								require.Empty(t, series)
							} else {
								require.Len(t, series, 1)
								require.Len(t, series[0].Samples, 1)
								require.Equal(t, float64(len(tc.want)), series[0].Samples[0].Value)
							}
						}
					})
				}
			}
		})
	}
}
