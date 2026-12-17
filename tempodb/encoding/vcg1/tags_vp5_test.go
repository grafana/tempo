package vcg1_test

import (
	"context"
	"sort"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vcg1"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
)

// TestTagsParityWithVP5 verifies 100% parity between vCG1 and vParquet5 across SearchTags,
// SearchTagValues, SearchTagValuesV2, FetchTagNames, and FetchTagValues on identical traces.
func TestTagsParityWithVP5(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	rawReader, rawWriter, _, err := local.New(&local.Config{Path: dir})
	require.NoError(t, err)
	reader := backend.NewReader(rawReader)
	writer := backend.NewWriter(rawWriter)

	traces := makeTestTraces(60, 42)
	cfg := &common.BlockConfig{BloomFP: 0.01}

	cgMeta, err := vcg1.CreateBlock(ctx, cfg, backend.NewBlockMeta("tenant", uuid.New(), vcg1.VersionString), &testTraceIter{traces: traces}, reader, writer)
	require.NoError(t, err)
	cgBlock, err := (vcg1.Encoding{}).OpenBlock(cgMeta, reader)
	require.NoError(t, err)

	vpEnc := vparquet5.Encoding{}
	vpMeta, err := vpEnc.CreateBlock(ctx, cfg, backend.NewBlockMeta("tenant", uuid.New(), vpEnc.Version()), &testTraceIter{traces: traces}, reader, writer)
	require.NoError(t, err)
	vpBlock, err := vpEnc.OpenBlock(vpMeta, reader)
	require.NoError(t, err)

	opts := common.DefaultSearchOptions()
	nopMetrics := func(uint64) {}

	sortedSet := func(m map[string]struct{}) []string {
		out := make([]string, 0, len(m))
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	// 1. SearchTags across every attribute scope.
	scopes := []traceql.AttributeScope{
		traceql.AttributeScopeNone,
		traceql.AttributeScopeResource,
		traceql.AttributeScopeInstrumentation,
		traceql.AttributeScopeSpan,
		traceql.AttributeScopeEvent,
		traceql.AttributeScopeLink,
	}
	for _, scope := range scopes {
		t.Run("SearchTags/"+scope.String(), func(t *testing.T) {
			collect := func(blk common.BackendBlock) []string {
				seen := map[string]struct{}{}
				err := blk.SearchTags(ctx, scope, func(name string, sc traceql.AttributeScope) {
					seen[sc.String()+"|"+name] = struct{}{}
				}, nopMetrics, opts)
				require.NoError(t, err)
				return sortedSet(seen)
			}
			require.Equal(t, collect(vpBlock), collect(cgBlock))
		})
	}

	// 2. SearchTagValuesV2 across intrinsics, scoped attributes, and unscoped attributes.
	valueTags := []traceql.Attribute{
		traceql.NewIntrinsic(traceql.IntrinsicName),
		traceql.NewIntrinsic(traceql.IntrinsicStatus),
		traceql.NewIntrinsic(traceql.IntrinsicKind),
		traceql.NewIntrinsic(traceql.IntrinsicTraceRootService),
		traceql.NewIntrinsic(traceql.IntrinsicTraceRootSpan),
		traceql.NewIntrinsic(traceql.IntrinsicEventName),
		traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "service.name"),
		traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "cluster"),
		traceql.NewScopedAttribute(traceql.AttributeScopeResource, false, "process.pid"),
		traceql.NewScopedAttribute(traceql.AttributeScopeInstrumentation, false, "scope.env"),
		traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "http.route"),
		traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "blockSize"),
		traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "sampled"),
		traceql.NewScopedAttribute(traceql.AttributeScopeSpan, false, "ratio"),
		traceql.NewScopedAttribute(traceql.AttributeScopeEvent, false, "exception.type"),
		traceql.NewScopedAttribute(traceql.AttributeScopeLink, false, "link.ref"),
		traceql.NewAttribute("http.route"),
		traceql.NewAttribute("cluster"),
	}
	for _, attr := range valueTags {
		t.Run("SearchTagValuesV2/"+attr.String(), func(t *testing.T) {
			collect := func(blk common.BackendBlock) []string {
				seen := map[string]struct{}{}
				err := blk.SearchTagValuesV2(ctx, attr, func(val traceql.Static) bool {
					seen[val.String()] = struct{}{}
					return false
				}, nopMetrics, opts)
				require.NoError(t, err)
				return sortedSet(seen)
			}
			require.Equal(t, collect(vpBlock), collect(cgBlock))
		})
	}

	// 3. SearchTagValues (v1 tag names).
	for _, tag := range []string{"name", "service.name", "cluster", "http.method", "http.route"} {
		t.Run("SearchTagValuesV1/"+tag, func(t *testing.T) {
			collect := func(blk common.BackendBlock) []string {
				seen := map[string]struct{}{}
				err := blk.SearchTagValues(ctx, tag, func(val string) bool {
					seen[val] = struct{}{}
					return false
				}, nopMetrics, opts)
				require.NoError(t, err)
				return sortedSet(seen)
			}
			require.Equal(t, collect(vpBlock), collect(cgBlock))
		})
	}

	// 4. Filtered FetchTagNames and FetchTagValues across multi-scope TraceQL filters.
	filterQueries := []string{
		`{ resource.cluster = "cluster-1" }`,
		`{ span.http.route = "/v1/item/2" }`,
		`{ resource.cluster = "cluster-0" && span.blockSize >= 3 }`,
	}
	engine := traceql.NewEngine()
	for _, query := range filterQueries {
		groups, err := traceql.ExtractConditionGroups(query, 100)
		require.NoError(t, err)

		t.Run("FetchTagNames/"+query, func(t *testing.T) {
			collect := func(blk common.BackendBlock) []string {
				seen := map[string]struct{}{}
				err := blk.FetchTagNames(ctx, traceql.FetchTagsRequest{
					ConditionGroups: groups,
					Scope:           traceql.AttributeScopeNone,
				}, func(name string, sc traceql.AttributeScope) bool {
					seen[sc.String()+"|"+name] = struct{}{}
					return false
				}, nopMetrics, opts)
				require.NoError(t, err)
				return sortedSet(seen)
			}
			require.Equal(t, collect(vpBlock), collect(cgBlock))
		})

		for _, tagExpr := range []string{"resource.cluster", "span.http.route", "event.exception.type"} {
			tagAttr, err := traceql.ParseIdentifier(tagExpr)
			require.NoError(t, err)
			t.Run("FetchTagValues/"+tagExpr+"/"+query, func(t *testing.T) {
				collect := func(blk common.BackendBlock) []string {
					seen := map[string]struct{}{}
					fetcher := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
						return blk.FetchTagValues(ctx, req, cb, nopMetrics, opts)
					})
					err := engine.ExecuteTagValues(ctx, tagAttr, groups, func(val traceql.Static) bool {
						seen[val.String()] = struct{}{}
						return false
					}, fetcher, 100)
					require.NoError(t, err)
					return sortedSet(seen)
				}
				require.Equal(t, collect(vpBlock), collect(cgBlock))
			})
		}
	}

	// Ground-truth checks for queries where vParquet5 has known autocomplete quirks
	// (e.g. int-filtered tag values or event-scoped filters).
	t.Run("FetchTagValues/ground_truth_int_filter", func(t *testing.T) {
		groups, err := traceql.ExtractConditionGroups(`{ resource.cluster = "cluster-0" && span.blockSize >= 3 }`, 100)
		require.NoError(t, err)
		tagAttr, err := traceql.ParseIdentifier("span.blockSize")
		require.NoError(t, err)
		seen := map[string]struct{}{}
		fetcher := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
			return cgBlock.FetchTagValues(ctx, req, cb, nopMetrics, opts)
		})
		require.NoError(t, engine.ExecuteTagValues(ctx, tagAttr, groups, func(val traceql.Static) bool {
			seen[val.String()] = struct{}{}
			return false
		}, fetcher, 100))
		require.Equal(t, []string{"3", "4", "5", "6"}, sortedSet(seen))
	})

	t.Run("FetchTagValues/ground_truth_event_filter", func(t *testing.T) {
		groups, err := traceql.ExtractConditionGroups(`{ event.exception.type = "err-1" }`, 100)
		require.NoError(t, err)
		tagAttr, err := traceql.ParseIdentifier("resource.cluster")
		require.NoError(t, err)
		seen := map[string]struct{}{}
		fetcher := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
			return cgBlock.FetchTagValues(ctx, req, cb, nopMetrics, opts)
		})
		require.NoError(t, engine.ExecuteTagValues(ctx, tagAttr, groups, func(val traceql.Static) bool {
			seen[val.String()] = struct{}{}
			return false
		}, fetcher, 100))
		require.Equal(t, []string{"`cluster-1`"}, sortedSet(seen))
	})
}
