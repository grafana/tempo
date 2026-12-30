// Package encodingtest holds checks shared by Parquet block implementations.
package encodingtest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// CheckTraceQLRootNames exercises a block containing a rootless trace, an
// empty-named root with a child, and a named root with three duplicate children.
func CheckTraceQLRootNames(t *testing.T, b, orphanOnly common.Searcher, missingID, rootedID, clearedID []byte) {
	t.Helper()
	const second = uint64(time.Second)
	opts := common.DefaultSearchOptions()
	fetcher := traceql.NewSpansetFetcherWrapperBoth(
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
			return b.Fetch(ctx, req, opts)
		},
		func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
			return b.FetchSpans(ctx, req, opts)
		},
	)
	rooted, cleared := util.TraceIDToHexString(rootedID), util.TraceIDToHexString(clearedID)
	const count = " | count_over_time()"
	const mixed = `{ rootName = "" || rootName = "cleared" }`
	const both = `{ rootName = "" } && { rootName != "foo" }`
	for _, tc := range []struct {
		query string
		skip  string
		want  []string
	}{
		{`{ rootName = "" }`, "", []string{rooted}},
		{`{ rootServiceName = "" }`, "", []string{rooted}},
		{`{ rootName = "" && name = "child" }`, "", []string{rooted}},
		{`{ rootServiceName = "" || name = "absent" }`, "", []string{rooted}},
		{`{ rootServiceName = "" || name = "orphan" }`, "", []string{rooted, util.TraceIDToHexString(missingID)}},
		{`{ rootName = "" } | by(rootName)`, "", []string{rooted}},
		{`{ rootServiceName = "" } | by(rootServiceName)`, "", []string{rooted}},
		{both, "", []string{rooted}},
		{`{ !(rootName != "") }`, "", []string{rooted}},
		{`{ trace:rootName = "" && trace:rootService = "" }`, "", []string{rooted}},
		{`{ rootName = "" } >> { name = "child" }`, "", []string{rooted}},
		{`{ (rootName != "foo" || name = "orphan") && rootName = "" }`, "", []string{rooted}},
		{`{ rootName = "" && !(rootName = "bar" && name = "foo") }`, "", []string{rooted}},
		{`{ rootName = "" && rootName != "baz" && .foo = "bar" }`, "", []string{rooted}},
		{`{ (rootName = "" && rootName = rootServiceName) || name = "absent" }`, "", []string{rooted}},
		{`{ !(rootName != "") }`, traceql.TransformationDeMorgan, []string{rooted}},
		{`{ !!(rootName = "") }`, traceql.TransformationDeMorgan, []string{rooted}},
		{`{ rootName = "cleared" }`, "", []string{cleared}},
		{mixed, "", []string{rooted, cleared}},
		{mixed, traceql.TransformationOrToIn, []string{rooted, cleared}},
		{`{ rootServiceName = "" || rootServiceName = "cleared-svc" }`, "", []string{rooted, cleared}},
		{`{ rootName =~ "" }`, "", []string{rooted}},
		{`{ rootName =~ "^$" }`, "", []string{rooted}},
		{`{ rootName =~ ".*" }`, "", []string{rooted, cleared}},
		{`{ rootName != "foo" }`, "", []string{rooted, cleared}},
		{`{ rootName !~ ".+" }`, "", []string{rooted}},
		{`{ rootName <= "" }`, "", []string{rooted}},
		{`{ rootServiceName =~ "^$" }`, "", []string{rooted}},
		{`{ rootServiceName != "foo" && rootServiceName != "bar" }`, "", []string{rooted, cleared}},
	} {
		t.Run(tc.query+tc.skip, func(t *testing.T) {
			resp, err := traceql.NewEngine().ExecuteSearch(t.Context(), &tempopb.SearchRequest{Query: tc.query}, fetcher, traceql.WithSkipOptimization(tc.skip))
			require.NoError(t, err)
			var ids []string
			for _, tr := range resp.Traces {
				ids = append(ids, tr.TraceID)
			}
			require.ElementsMatch(t, tc.want, ids)
		})
	}

	for _, tc := range []struct {
		query string
		skip  string
		want  float64
	}{
		{both + count, "", 2},
		{`{ rootName = "" } | by(rootName)` + count, "", 2},
		{`{ rootServiceName = "" } | by(rootServiceName)` + count, "", 2},
		{mixed + count, "", 6},
		{mixed + count, traceql.TransformationOrToIn, 6},
		{`{ rootServiceName = "" || rootServiceName = "cleared-svc" }` + count, "", 6},
		{`{ rootName =~ "^$" }` + count, "", 2},
		{`{ rootServiceName != "foo" }` + count, "", 6},
		{`{} | count_over_time() by (rootName)`, "", 7},
		{`{ !(rootName != "") }` + count, traceql.TransformationDeMorgan, 2},
	} {
		t.Run("metrics/"+tc.query+tc.skip, func(t *testing.T) {
			req := &tempopb.QueryRangeRequest{Query: tc.query, Start: second, End: 2 * second, Step: second, MaxSeries: 10}
			eval, err := traceql.NewEngine().CompileMetricsQueryRange(req, traceql.WithSkipOptimization(tc.skip))
			require.NoError(t, err)
			require.NoError(t, eval.Do(t.Context(), fetcher, req.Start, req.End, int(req.MaxSeries)))
			var total float64
			for _, series := range eval.Results() {
				for _, value := range series.Values {
					total += value
				}
			}
			require.Equal(t, tc.want, total)
		})
	}

	emptyRootNames := []string{"", "child"}
	allRootedNames := []string{"", "child", "cleared", "dup"}
	name := traceql.NewIntrinsic(traceql.IntrinsicName)
	rootName, rootService := traceql.IntrinsicTraceRootSpanAttribute, traceql.IntrinsicTraceRootServiceAttribute
	for _, tc := range []struct {
		block common.Searcher
		tag   traceql.Attribute
		query string
		want  []string
	}{
		{b, name, `{ rootName = "" }`, emptyRootNames},
		{b, name, `{ rootName =~ "^$" }`, emptyRootNames},
		{b, name, mixed, allRootedNames},
		{b, name, `{ rootServiceName = "" || rootServiceName = "cleared-svc" }`, allRootedNames},
		{b, name, `{ rootServiceName =~ "^$" }`, emptyRootNames},
		{b, rootName, `{ name = "orphan" }`, nil},
		{b, rootService, `{ name = "orphan" }`, nil},
		{b, rootName, `{ name = "child" }`, []string{""}},
		{orphanOnly, rootName, "", nil},
		{orphanOnly, rootService, "", nil},
		{b, rootName, "", []string{"", "cleared"}},
		{b, rootService, "", []string{"", "cleared-svc"}},
	} {
		label := tc.tag.String() + tc.query
		if tc.block == orphanOnly {
			label += "/orphan only"
		}
		t.Run("autocomplete/"+label, func(t *testing.T) {
			req := traceql.FetchTagValuesRequest{TagName: tc.tag}
			if tc.query != "" {
				conds, err := traceql.ExtractFetchSpansRequest(tc.query)
				require.NoError(t, err)
				req.ConditionGroups = [][]traceql.Condition{append(conds.Conditions, traceql.Condition{Attribute: tc.tag, Op: traceql.OpNone})}
			}
			var values []string
			err := tc.block.FetchTagValues(t.Context(), req, func(v traceql.Static) bool {
				values = append(values, v.EncodeToString(false))
				return false
			}, func(uint64) {}, opts)
			require.NoError(t, err)
			require.ElementsMatch(t, tc.want, values)
		})
	}

	t.Run("autocomplete/without or_to_in", func(t *testing.T) {
		_, _, _, req, err := traceql.Compile(mixed, traceql.WithSkipOptimization(traceql.TransformationOrToIn))
		require.NoError(t, err)
		var groups [][]traceql.Condition
		for _, cond := range req.Conditions {
			groups = append(groups, []traceql.Condition{cond, {Attribute: name, Op: traceql.OpNone}})
		}
		var values []string
		err = b.FetchTagValues(t.Context(), traceql.FetchTagValuesRequest{TagName: name, ConditionGroups: groups}, func(v traceql.Static) bool {
			values = append(values, v.EncodeToString(false))
			return false
		}, func(uint64) {}, opts)
		require.NoError(t, err)
		require.ElementsMatch(t, allRootedNames, values)
	})

	t.Run("autocomplete/stop after first value", func(t *testing.T) {
		var calls int
		err := b.SearchTagValuesV2(t.Context(), rootName, func(traceql.Static) bool {
			calls++
			return true
		}, func(uint64) {}, opts)
		require.NoError(t, err)
		require.Equal(t, 1, calls)
	})

	t.Run("metadata projection", func(t *testing.T) {
		req := traceql.MustExtractFetchSpansRequestWithMetadata(`{ name = "orphan" }`)
		req.SecondPassSelectAll = true
		res, err := orphanOnly.Fetch(t.Context(), req, opts)
		require.NoError(t, err)
		defer res.Results.Close()
		ss, err := res.Results.Next(t.Context())
		require.NoError(t, err)
		require.NotNil(t, ss)
		require.Len(t, ss.Spans, 1)
		for _, attr := range []traceql.Attribute{rootName, rootService} {
			_, ok := ss.Spans[0].AttributeFor(attr)
			require.False(t, ok, attr.String())
		}
	})
}
