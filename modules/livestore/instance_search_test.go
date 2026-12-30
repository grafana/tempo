/*
livestore instance_search_test is mostly based on the tests in ingest.
*/
package livestore

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/protobuf/proto"
	"github.com/google/uuid"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv/consul"
	"github.com/grafana/dskit/ring"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/pkg/collector"
	"github.com/grafana/tempo/v3/pkg/ingest/testkafka"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	trace_v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/wal"
)

const (
	// todo: these are the dumbest consts i've ever seen. is the linter forcing us to do this?
	foo          = "foo"
	bar          = "bar"
	testTenantID = "fake"
)

func TestInstanceSearch(t *testing.T) {
	i, ls := defaultInstanceAndTmpDir(t)

	tagKey := foo
	tagValue := bar
	ids, _, _, _ := writeTracesForSearch(t, i, "", tagKey, tagValue, false, false)

	req := &tempopb.SearchRequest{
		Query: fmt.Sprintf(`{ span.%s = "%s" }`, tagKey, tagValue),
	}
	req.Limit = uint32(len(ids)) + 1

	// Test after appending to WAL. writeTracesforSearch() makes sure all traces are in the wal
	sr, err := i.Search(t.Context(), req)
	assert.NoError(t, err)
	assert.Len(t, sr.Traces, len(ids))
	checkEqual(t, ids, sr)

	// Test after cutting new headblock
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	assert.NotEqual(t, blockID, uuid.Nil)

	sr, err = i.Search(t.Context(), req)
	assert.NoError(t, err)
	assert.Len(t, sr.Traces, len(ids))
	checkEqual(t, ids, sr)

	// Test after completing a block
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	sr, err = i.Search(t.Context(), req)
	assert.NoError(t, err)
	assert.Len(t, sr.Traces, len(ids))
	checkEqual(t, ids, sr)

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

// TestInstanceSearchTraceQL is duplicate of TestInstanceSearch for now
func TestInstanceSearchTraceQL(t *testing.T) {
	queries := []string{
		`{ .service.name = "test-service" }`,
		`{ duration >= 1s }`,
		`{ duration >= 1s && .service.name = "test-service" }`,
	}

	for _, query := range queries {
		t.Run(fmt.Sprintf("Query:%s", query), func(t *testing.T) {
			i, ls := defaultInstanceAndTmpDir(t)

			_, ids := pushTracesToInstance(t, i, 10)

			req := &tempopb.SearchRequest{Query: query, Limit: 20, SpansPerSpanSet: 10}

			// Test live traces, these are cut roughly every 5 seconds so these should
			// not exist yet.
			sr, err := i.Search(t.Context(), req)
			assert.NoError(t, err)
			assert.Len(t, sr.Traces, 0)

			// Test after appending to WAL
			drained, cutErr := i.cutIdleTraces(t.Context(), true)
			require.NoError(t, cutErr)
			require.True(t, drained, "should drain live traces in one iteration")

			sr, err = i.Search(t.Context(), req)
			assert.NoError(t, err)
			assert.Len(t, sr.Traces, len(ids))
			checkEqual(t, ids, sr)

			// Test after cutting new headBlock
			blockID, err := i.cutBlocks(t.Context(), true)
			require.NoError(t, err)
			assert.NotEqual(t, blockID, uuid.Nil)

			sr, err = i.Search(t.Context(), req)
			assert.NoError(t, err)
			assert.Len(t, sr.Traces, len(ids))
			checkEqual(t, ids, sr)

			// Test after completing a block
			_, err = i.completeBlock(t.Context(), blockID)
			require.NoError(t, err)

			sr, err = i.Search(t.Context(), req)
			assert.NoError(t, err)
			assert.Len(t, sr.Traces, len(ids))
			checkEqual(t, ids, sr)

			err = services.StopAndAwaitTerminated(t.Context(), ls)
			require.NoError(t, err)
		})
	}
}

func TestInstanceSearchWithStartAndEnd(t *testing.T) {
	i, ls := defaultInstanceAndTmpDir(t)

	tagKey := foo
	tagValue := bar
	ids, _, _, _ := writeTracesForSearch(t, i, "", tagKey, tagValue, false, false)

	search := func(req *tempopb.SearchRequest, start, end uint32) *tempopb.SearchResponse {
		req.Start = start
		req.End = end
		sr, err := i.Search(t.Context(), req)
		assert.NoError(t, err)
		return sr
	}

	searchAndAssert := func(req *tempopb.SearchRequest) {
		sr := search(req, 0, 0)
		assert.Len(t, sr.Traces, len(ids))
		checkEqual(t, ids, sr)

		// writeTracesForSearch will build spans that end 1 second from now
		// query 2 min range to have extra slack and always be within range
		sr = search(req, uint32(time.Now().Add(-5*time.Minute).Unix()), uint32(time.Now().Add(5*time.Minute).Unix()))
		assert.Len(t, sr.Traces, len(ids))
		checkEqual(t, ids, sr)

		// search with start=5m from now, end=10m from now
		sr = search(req, uint32(time.Now().Add(5*time.Minute).Unix()), uint32(time.Now().Add(10*time.Minute).Unix()))
		// no results and should inspect 100 traces in wal
		assert.Len(t, sr.Traces, 0)
	}

	req := &tempopb.SearchRequest{
		Query: fmt.Sprintf(`{ span.%s = "%s" }`, tagKey, tagValue),
	}
	req.Limit = uint32(len(ids)) + 1

	// Test after appending to WAL.
	// writeTracesforSearch() makes sure all traces are in the wal
	searchAndAssert(req)

	// Test after cutting new headblock
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	assert.NotEqual(t, blockID, uuid.Nil)
	searchAndAssert(req)

	// Test after completing a block
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)
	searchAndAssert(req)

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func checkEqual(t *testing.T, ids [][]byte, sr *tempopb.SearchResponse) {
	for _, meta := range sr.Traces {
		parsedTraceID, err := util.HexStringToTraceID(meta.TraceID)
		assert.NoError(t, err)

		present := false
		for _, id := range ids {
			if bytes.Equal(parsedTraceID, id) {
				present = true
			}
		}
		assert.True(t, present)
	}
}

func TestInstanceSearchTags(t *testing.T) {
	i, ls := defaultInstance(t)

	// add dummy search data
	tagKey := foo
	tagValue := bar

	_, expectedTagValues, _, _ := writeTracesForSearch(t, i, "", tagKey, tagValue, true, false)

	userCtx := user.InjectOrgID(t.Context(), "fake")

	// Test after appending to WAL
	testSearchTagsAndValues(t, userCtx, i, tagKey, expectedTagValues)

	// Test after cutting new headblock
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	assert.NotEqual(t, blockID, uuid.Nil)

	testSearchTagsAndValues(t, userCtx, i, tagKey, expectedTagValues)

	// Test after completing a block
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	testSearchTagsAndValues(t, userCtx, i, tagKey, expectedTagValues)

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestSearchTagValuesV2DiskCache(t *testing.T) {
	i, ls := defaultInstance(t)

	tagKey := foo
	tagValue := bar

	// Write traces and cut to a complete block
	_, _, _, _ = writeTracesForSearch(t, i, "", tagKey, tagValue, true, false)

	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, blockID)

	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	userCtx := user.InjectOrgID(t.Context(), testTenantID)
	req := &tempopb.SearchTagValuesRequest{TagName: "." + tagKey}

	// First query: cache miss, should populate cache
	resp1, err := i.SearchTagValuesV2(userCtx, req)
	require.NoError(t, err)
	require.NotEmpty(t, resp1.TagValues)

	// Verify cache was written on the complete block
	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)

	limit := i.overrides.MaxBytesPerTagValuesQuery(testTenantID)
	cacheKey := searchTagValuesV2CacheKey(req, limit, "cache_search_tagvaluesv2")
	cacheData, err := block.GetDiskCache(t.Context(), cacheKey)
	require.NoError(t, err)
	require.NotEmpty(t, cacheData, "disk cache should have been populated after first query")

	// Second query: should hit cache and return same results with lower inspected bytes
	resp2, err := i.SearchTagValuesV2(userCtx, req)
	require.NoError(t, err)

	// Cache hit should inspect significantly fewer bytes than the original search
	require.Less(t, resp2.Metrics.InspectedBytes, resp1.Metrics.InspectedBytes,
		"cache hit should inspect fewer bytes than cache miss")

	// Sort both for stable comparison
	sort.Slice(resp1.TagValues, func(a, b int) bool { return resp1.TagValues[a].Value < resp1.TagValues[b].Value })
	sort.Slice(resp2.TagValues, func(a, b int) bool { return resp2.TagValues[a].Value < resp2.TagValues[b].Value })
	require.Equal(t, len(resp1.TagValues), len(resp2.TagValues))
	for idx := range resp1.TagValues {
		require.Equal(t, resp1.TagValues[idx].Value, resp2.TagValues[idx].Value)
	}

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

// TestSearchTagValuesV2CacheKeyIncludesLimits ensures the disk-cache key varies
// with MaxTagValues / StaleValueThreshold. Since the cached per-block values are
// truncated at these limits, sharing one entry across differing limits would
// serve a truncated set as complete once those params propagate (tempo-squad#1355).
func TestSearchTagValuesV2CacheKeyIncludesLimits(t *testing.T) {
	const limit = 500000
	newReq := func(mut func(*tempopb.SearchTagValuesRequest)) *tempopb.SearchTagValuesRequest {
		r := &tempopb.SearchTagValuesRequest{TagName: "span.foo", Query: "{ span.bar = `baz` }"}
		mut(r)
		return r
	}

	base := searchTagValuesV2CacheKey(newReq(func(*tempopb.SearchTagValuesRequest) {}), limit, "p")
	withLimit := searchTagValuesV2CacheKey(newReq(func(r *tempopb.SearchTagValuesRequest) { r.MaxTagValues = 100 }), limit, "p")
	withStale := searchTagValuesV2CacheKey(newReq(func(r *tempopb.SearchTagValuesRequest) { r.StaleValueThreshold = 50 }), limit, "p")

	require.NotEqual(t, base, withLimit, "cache key must vary with MaxTagValues")
	require.NotEqual(t, base, withStale, "cache key must vary with StaleValueThreshold")
}

// TestSearchTagValuesV2CacheKeyEmptyAttributeName ensures a query on an empty
// attribute name gets its own disk-cache key. The key is built from the query's
// string form, which used to drop the empty name and then fail to parse, so the
// query fell back to the unfiltered request's key and shared its cache entry.
func TestSearchTagValuesV2CacheKeyEmptyAttributeName(t *testing.T) {
	const limit = 500000
	unfiltered := searchTagValuesV2CacheKey(&tempopb.SearchTagValuesRequest{TagName: "span.foo"}, limit, "p")
	for _, q := range []string{`{ span."" = "z" }`, `{ resource."" = "z" }`, `{ ."" = "z" }`} {
		filtered := searchTagValuesV2CacheKey(&tempopb.SearchTagValuesRequest{TagName: "span.foo", Query: q}, limit, "p")
		require.NotEqual(t, unfiltered, filtered, "query %s must not share the unfiltered cache key", q)
	}
}

// BenchmarkLocalBlockSearchTagValuesV2Limit measures the block scan cost saved
// by the per-request count limit (MaxTagValues) and stale-value threshold on the
// unfiltered tag-value path. The "unlimited" case reflects production behavior
// before tempo-squad#1355 (limits never reached the block); the limited/stale
// cases are what the fix enables. Runs at the block level to isolate scan cost
// from the instance disk cache.
func BenchmarkLocalBlockSearchTagValuesV2Limit(b *testing.B) {
	const (
		numTraces = 4000
		hcTag     = "bench_hc" // unique value per trace (high cardinality)
		lcTag     = "bench_lc" // 10 distinct values, many repeats (low cardinality)
	)

	i, ls := defaultInstance(b)
	b.Cleanup(func() { _ = services.StopAndAwaitTerminated(context.Background(), ls) })

	ctx := user.InjectOrgID(context.Background(), testTenantID)
	now := time.Now()
	for j := 0; j < numTraces; j++ {
		id := make([]byte, 16)
		_, err := crand.Read(id)
		require.NoError(b, err)

		tt := test.MakeTrace(1, id)
		hcKV := &v1.KeyValue{Key: hcTag, Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "hc-" + strconv.Itoa(j)}}}
		lcKV := &v1.KeyValue{Key: lcTag, Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "lc-" + strconv.Itoa(j%10)}}}
		for _, batch := range tt.ResourceSpans {
			for _, ils := range batch.ScopeSpans {
				for _, span := range ils.Spans {
					span.StartTimeUnixNano = uint64(now.UnixNano())
					span.EndTimeUnixNano = uint64(now.UnixNano())
					span.Attributes = append(span.Attributes, hcKV, lcKV)
				}
			}
		}
		trace.SortTrace(tt)
		traceBytes, err := tt.Marshal()
		require.NoError(b, err)
		i.pushBytes(ctx, now, &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		})
	}

	// Move live traces -> head -> WAL -> complete block. cutIdleTraces cuts the
	// head early when it reaches MaxBlockBytes, so loop until all live traces are drained.
	for {
		drained, err := i.cutIdleTraces(ctx, true)
		require.NoError(b, err)
		blockID, err := i.cutBlocks(ctx, true)
		require.NoError(b, err)
		if blockID != uuid.Nil {
			_, err = i.completeBlock(ctx, blockID)
			require.NoError(b, err)
		}
		if drained {
			break
		}
	}

	// pick the largest complete block so the scan has meaningful cardinality
	var block *LocalBlock
	for _, bl := range i.blocks.Load().completeBlocks {
		if block == nil || bl.BlockMeta().TotalRecords > block.BlockMeta().TotalRecords {
			block = bl
		}
	}
	require.NotNil(b, block)
	b.Logf("benchmark block: %d records, %d bytes", block.BlockMeta().TotalRecords, block.BlockMeta().Size_)

	opts := common.DefaultSearchOptions()
	lenFn := func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) }

	cases := []struct {
		tag       string
		name      string
		maxValues uint32
		stale     uint32
	}{
		{"span." + hcTag, "highcard/unlimited", 0, 0},
		{"span." + hcTag, "highcard/limit_100", 100, 0},
		{"span." + hcTag, "highcard/limit_1000", 1000, 0},
		{"span." + lcTag, "lowcard/unlimited", 0, 0},
		{"span." + lcTag, "lowcard/stale_50", 0, 50},
	}

	for _, tc := range cases {
		tag, err := traceql.ParseIdentifier(tc.tag)
		require.NoError(b, err)

		// Time (ns/op) and -benchmem (B/op, allocs/op) capture the win: the count
		// limit and stale threshold stop the scan early, so fewer values are
		// materialized. Block-level BytesRead() is page-granular and does not drop
		// on an already-open block, so it is not reported here; the cross-block
		// byte savings come from Exceeded() skipping whole blocks at the instance layer.
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for n := 0; n < b.N; n++ {
				d := collector.NewDistinctValue(500_000, tc.maxValues, tc.stale, lenFn)
				mc := collector.NewMetricsCollector()
				err := block.SearchTagValuesV2(ctx, tag, traceql.MakeCollectTagValueFunc(d.Collect), mc.Add, opts)
				require.NoError(b, err)
			}
		})
	}
}

// TestSearchTagValuesV2ToleratesCorruptDiskCache ensures a block whose disk-cache
// entry is unreadable/corrupt is still searched, rather than silently skipped and
// dropped from the response (tempo-squad#1358).
func TestSearchTagValuesV2ToleratesCorruptDiskCache(t *testing.T) {
	i, ls := defaultInstance(t)

	tagKey := foo
	tagValue := bar

	_, expectedTagValues, _, _ := writeTracesForSearch(t, i, "", tagKey, tagValue, true, false)

	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, blockID)
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	userCtx := user.InjectOrgID(t.Context(), testTenantID)
	req := &tempopb.SearchTagValuesRequest{TagName: "." + tagKey}

	// seed a corrupt (non-unmarshalable) cache entry on the complete block
	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)
	limit := i.overrides.MaxBytesPerTagValuesQuery(testTenantID)
	cacheKey := searchTagValuesV2CacheKey(req, limit, "cache_search_tagvaluesv2")
	// field 1, length-delimited, claims 10 bytes but supplies none -> proto.Unmarshal fails
	require.NoError(t, block.SetDiskCache(userCtx, cacheKey, []byte{0x0a, 0x0a}))

	// the block must still be searched despite the corrupt entry
	resp, err := i.SearchTagValuesV2(userCtx, req)
	require.NoError(t, err)

	got := make([]string, 0, len(resp.TagValues))
	for _, v := range resp.TagValues {
		got = append(got, v.Value)
	}
	for _, want := range expectedTagValues {
		require.Contains(t, got, want, "corrupt cache must not drop the block's values")
	}

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

// TestSearchTagValuesV2CachesEmptyResults ensures a block that yields no values
// for the requested tag still writes a cache entry, so tag-less blocks aren't
// re-scanned on every query (tempo-squad#1359).
func TestSearchTagValuesV2CachesEmptyResults(t *testing.T) {
	i, ls := defaultInstance(t)

	// block contains foo=bar* but not the tag we will query
	_, _, _, _ = writeTracesForSearch(t, i, "", foo, bar, true, false)

	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, blockID)
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	userCtx := user.InjectOrgID(t.Context(), testTenantID)
	req := &tempopb.SearchTagValuesRequest{TagName: "span.does_not_exist"}

	// first query: cache miss, scans the block and finds nothing
	resp1, err := i.SearchTagValuesV2(userCtx, req)
	require.NoError(t, err)
	require.Empty(t, resp1.TagValues, "tag is absent from the block")

	// a cache entry (sentinel) should have been written for the tag-less block
	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)
	limit := i.overrides.MaxBytesPerTagValuesQuery(testTenantID)
	cacheKey := searchTagValuesV2CacheKey(req, limit, "cache_search_tagvaluesv2")
	cacheData, err := block.GetDiskCache(t.Context(), cacheKey)
	require.NoError(t, err)
	require.NotEmpty(t, cacheData, "an empty tag-value result should still be cached so the block isn't re-scanned next time")

	// second query: must be a negative-cache hit -- still empty, and inspecting far
	// fewer bytes than the initial scan (it reads only the sentinel, not the block)
	resp2, err := i.SearchTagValuesV2(userCtx, req)
	require.NoError(t, err)
	require.Empty(t, resp2.TagValues)
	require.Less(t, resp2.Metrics.InspectedBytes, resp1.Metrics.InspectedBytes,
		"negative-cache hit should inspect fewer bytes than the initial block scan")

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

// nolint:revive,unparam
func testSearchTagsAndValues(t *testing.T, ctx context.Context, i *instance, tagName string, expectedTagValues []string) {
	checkSearchTags := func(scope string, contains bool) {
		sr, err := i.SearchTags(ctx, scope)
		require.NoError(t, err)
		require.Greater(t, sr.Metrics.InspectedBytes, uint64(100)) // at least 100 bytes are inspected
		if contains {
			require.Contains(t, sr.TagNames, tagName)
		} else {
			require.NotContains(t, sr.TagNames, tagName)
		}
	}

	checkSearchTags("", true)
	checkSearchTags("span", true)
	// tags are added to the spans and not resources so they should not be present on resource
	checkSearchTags("resource", false)
	checkSearchTags("event", true)
	checkSearchTags("link", true)

	srv, err := i.SearchTagValues(ctx, &tempopb.SearchTagValuesRequest{
		TagName:             tagName,
		MaxTagValues:        0,
		StaleValueThreshold: 0,
	})
	require.NoError(t, err)
	require.Greater(t, srv.Metrics.InspectedBytes, uint64(100)) // we scanned at-least 100 bytes

	sort.Strings(expectedTagValues)
	sort.Strings(srv.TagValues)
	require.Equal(t, expectedTagValues, srv.TagValues)
}

func TestInstanceSearchNoData(t *testing.T) {
	i, ls := defaultInstance(t)

	req := &tempopb.SearchRequest{
		Query: "{}",
	}

	sr, err := i.Search(t.Context(), req)
	assert.NoError(t, err)
	require.Len(t, sr.Traces, 0)

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	if errors.Is(err, context.Canceled) {
		return
	}
	require.NoError(t, err)
}

// TestInstanceSearchMaxBytesPerTagValuesQueryReturnsPartial confirms that SearchTagValues returns
// partial results if the bytes of the found tag value exceeds the MaxBytesPerTagValuesQuery limit
func TestInstanceSearchMaxBytesPerTagValuesQueryReturnsPartial(t *testing.T) {
	limits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Read: overrides.ReadOverrides{
				MaxBytesPerTagValuesQuery: 12,
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	assert.NoError(t, err, "unexpected error creating limits")

	instance, ls := defaultInstance(t)
	instance.overrides = limits

	tagKey := foo
	tagValue := bar

	// create multiple distinct values like bar0, bar1, ...
	_, _, _, _ = writeTracesForSearch(t, instance, "", tagKey, tagValue, true, false)

	userCtx := user.InjectOrgID(t.Context(), testTenantID)

	t.Run("SearchTagValues", func(t *testing.T) {
		resp, err := instance.SearchTagValues(userCtx, &tempopb.SearchTagValuesRequest{
			TagName:             tagKey,
			MaxTagValues:        0,
			StaleValueThreshold: 0,
		})
		require.NoError(t, err)
		require.Equal(t, 2, len(resp.TagValues)) // Only two values of the form "bar<idx>" fit in the 12 byte limit above.
	})

	t.Run("SearchTagValuesV2", func(t *testing.T) {
		resp, err := instance.SearchTagValuesV2(userCtx, &tempopb.SearchTagValuesRequest{
			TagName: "." + tagKey,
		})
		require.NoError(t, err)
		require.Equal(t, 1, len(resp.TagValues))
	})

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

// TestInstanceSearchMaxBlocksPerTagValuesQueryReturnsPartial confirms that SearchTagValues returns
// partial results if the number of inspected blocks is limited by MaxBlocksPerTagValuesQuery
func TestInstanceSearchMaxBlocksPerTagValuesQueryReturnsPartial(t *testing.T) {
	limits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Read: overrides.ReadOverrides{
				MaxBlocksPerTagValuesQuery: 1,
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	assert.NoError(t, err, "unexpected error creating limits")

	instance, ls := defaultInstance(t)
	instance.overrides = limits

	tagKey := foo
	tagValue := bar

	// First block worth of traces
	_, _, _, _ = writeTracesForSearch(t, instance, "", tagKey, tagValue, true, false)

	// Cut the headblock so the next writes land in a new block
	blockID, err := instance.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	assert.NotEqual(t, blockID, uuid.Nil)

	// Second block worth of traces
	_, _, _, _ = writeTracesForSearch(t, instance, "", tagKey, "another-"+bar, true, false)

	userCtx := user.InjectOrgID(t.Context(), testTenantID)

	respV1, err := instance.SearchTagValues(userCtx, &tempopb.SearchTagValuesRequest{
		TagName:             tagKey,
		MaxTagValues:        0,
		StaleValueThreshold: 0,
	})
	require.NoError(t, err)
	// livestore writeTracesForSearch creates 5 values per block
	assert.Equal(t, 5, len(respV1.TagValues))

	respV2, err := instance.SearchTagValuesV2(userCtx, &tempopb.SearchTagValuesRequest{TagName: fmt.Sprintf(".%s", tagKey)})
	require.NoError(t, err)
	assert.Equal(t, 5, len(respV2.TagValues))

	// Now test with unlimited blocks
	limits2, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	assert.NoError(t, err, "unexpected error creating limits")
	instance.overrides = limits2

	respV1, err = instance.SearchTagValues(userCtx, &tempopb.SearchTagValuesRequest{
		TagName:             tagKey,
		MaxTagValues:        0,
		StaleValueThreshold: 0,
	})
	require.NoError(t, err)
	assert.Equal(t, 10, len(respV1.TagValues))

	respV2, err = instance.SearchTagValuesV2(userCtx, &tempopb.SearchTagValuesRequest{TagName: fmt.Sprintf(".%s", tagKey)})
	require.NoError(t, err)
	assert.Equal(t, 10, len(respV2.TagValues))

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestSearchTagsV2Limits(t *testing.T) {
	ctx := user.InjectOrgID(t.Context(), "test")

	for _, testCase := range []struct {
		MaxBytesPerTagValuesQuery int
	}{
		{
			MaxBytesPerTagValuesQuery: 0,
		},
		{
			MaxBytesPerTagValuesQuery: 10,
		},
		{
			MaxBytesPerTagValuesQuery: 50,
		},
		{
			MaxBytesPerTagValuesQuery: 100,
		},
		{
			MaxBytesPerTagValuesQuery: 500,
		},
		{
			MaxBytesPerTagValuesQuery: 1000,
		},
	} {
		t.Run(fmt.Sprintf("MaxBytesPerTagValuesQuery=%d", testCase.MaxBytesPerTagValuesQuery), func(t *testing.T) {
			instance, ls := defaultInstance(t)
			limits, err := overrides.NewOverrides(overrides.Config{
				Defaults: overrides.Overrides{
					Read: overrides.ReadOverrides{
						MaxBytesPerTagValuesQuery: testCase.MaxBytesPerTagValuesQuery,
					},
				},
			}, nil, prometheus.DefaultRegisterer)
			require.NoError(t, err)

			defer func() {
				err := services.StopAndAwaitTerminated(t.Context(), ls)
				require.NoError(t, err)
			}()

			instance.overrides = limits

			// push traces
			uniqueKeys := map[string]struct{}{}
			numTraces := 10
			for i := 0; i < numTraces; i++ {
				id := test.ValidTraceID(nil)
				trace := test.MakeTrace(1, id)

				traceBytes, err := trace.Marshal()
				require.NoError(t, err)

				for _, rs := range trace.ResourceSpans {
					for _, ss := range rs.ScopeSpans {
						for _, sp := range ss.Spans {
							for _, tag := range sp.Attributes {
								uniqueKeys[tag.Key] = struct{}{}
							}
						}
					}
				}

				// Create a push request for livestore
				req := &tempopb.PushBytesRequest{
					Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
					Ids:    [][]byte{id},
				}
				instance.pushBytes(t.Context(), time.Now(), req)
				drained, err := instance.cutIdleTraces(t.Context(), true)
				require.NoError(t, err)
				require.True(t, drained, "should drain live traces in one iteration")
				blockID, err := instance.cutBlocks(t.Context(), true)
				require.NoError(t, err)
				_, err = instance.completeBlock(ctx, blockID)
				require.NoError(t, err)
			}
			expectedTags := len(uniqueKeys)

			res, err := instance.SearchTagsV2(ctx, &tempopb.SearchTagsRequest{
				Scope: "span",
			})
			require.NoError(t, err)
			require.NotNil(t, res)
			require.Greater(t, res.Metrics.InspectedBytes, uint64(0))

			require.Len(t, res.Scopes, 1)
			require.Equal(t, "span", res.Scopes[0].Name)

			// if MaxBytesPerTagValuesQuery is 0, we expect all tags to be returned
			if testCase.MaxBytesPerTagValuesQuery == 0 {
				require.Equal(t, expectedTags, len(res.Scopes[0].Tags))
				return
			}

			// if MaxBytesPerTagValuesQuery is > 0, let's count their actualSz and confirm it's less than the limit
			actualSz := 0
			for _, tag := range res.Scopes[0].Tags {
				actualSz += len(tag)
			}
			require.LessOrEqual(t, actualSz, testCase.MaxBytesPerTagValuesQuery)

			err = services.StopAndAwaitTerminated(ctx, ls)
			require.NoError(t, err)
		})
	}
}

// Helper functions adapted from ingester module
func defaultInstance(t testing.TB) (*instance, *LiveStore) {
	instance, liveStore := defaultInstanceAndTmpDir(t)
	return instance, liveStore
}

func defaultInstanceAndTmpDir(t testing.TB) (*instance, *LiveStore) {
	tmpDir := t.TempDir()

	liveStore, err := defaultLiveStore(t, tmpDir)
	require.NoError(t, err)
	liveStore.cfg.QueryBlockConcurrency = 1

	// Create a fake instance for testing
	instance, err := liveStore.getOrCreateInstance(testTenantID)
	require.NoError(t, err, "unexpected error creating new instance")

	return instance, liveStore
}

func defaultConfig(t testing.TB, tmpDir string) Config {
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", flag.NewFlagSet("", flag.ContinueOnError))
	cfg.WAL.Filepath = tmpDir
	cfg.WAL.Version = encoding.LatestEncoding().Version()
	cfg.ShutdownMarkerDir = tmpDir

	cfg.BlockConfig.RegisterFlagsAndApplyDefaults("", flag.NewFlagSet("", flag.ContinueOnError))
	cfg.BlockConfig.Version = encoding.LatestEncoding().Version()

	// Set up test Kafka configuration
	const testTopic = "traces"
	_, kafkaAddr := testkafka.CreateCluster(t, 1, testTopic)

	cfg.IngestConfig.Kafka.Address = flagext.StringSliceCSV{kafkaAddr}
	cfg.IngestConfig.Kafka.Topic = testTopic
	cfg.IngestConfig.Kafka.ConsumerGroup = "test-consumer-group"
	// at the default 10s this costs ~10s per live store shutdown, which dominates this package's runtime
	cfg.IngestConfig.Kafka.SetMetadataAges(10*time.Millisecond, 100*time.Millisecond)

	cfg.holdAllBackgroundProcesses = true // note that the default testing live store disables background processes so we can deterministically run tests

	cfg.Ring.RegisterFlagsAndApplyDefaults("", flag.NewFlagSet("", flag.ContinueOnError))
	//	flagext.DefaultValues(&cfg.Ring)
	mockParititionStore, _ := consul.NewInMemoryClient(
		ring.GetPartitionRingCodec(),
		log.NewNopLogger(),
		nil,
	)
	mockStore, _ := consul.NewInMemoryClient(
		ring.GetCodec(),
		log.NewNopLogger(),
		nil,
	)

	cfg.Ring.KVStore.Mock = mockStore
	cfg.Ring.ListenPort = 0
	cfg.Ring.InstanceAddr = "localhost"
	cfg.Ring.InstanceID = "test-0" // Owns the fixture's only Kafka partition.
	cfg.PartitionRing.KVStore.Mock = mockParititionStore
	return cfg
}

func defaultLiveStore(t testing.TB, tmpDir string) (*LiveStore, error) {
	cfg := defaultConfig(t, tmpDir)
	return liveStoreWithConfig(t, cfg)
}

func liveStoreWithConfig(t testing.TB, cfg Config) (*LiveStore, error) {
	// Create overrides
	limits, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	if err != nil {
		return nil, err
	}

	// Create metrics
	reg := prometheus.NewRegistry()

	logger := test.NewTestingLogger(t)

	// Use fake Kafka cluster for testing
	liveStore, err := New(cfg, limits, noopCompleteBlockFlusher{}, logger, reg)
	if err != nil {
		return nil, err
	}

	return liveStore, services.StartAndAwaitRunning(t.Context(), liveStore)
}

func pushTracesToInstance(t *testing.T, i *instance, numTraces int) ([]*tempopb.Trace, [][]byte) {
	var ids [][]byte
	var traces []*tempopb.Trace

	for j := 0; j < numTraces; j++ {
		id := make([]byte, 16)
		_, err := crand.Read(id)
		require.NoError(t, err)

		testTrace := test.MakeTrace(10, id)
		trace.SortTrace(testTrace)
		traceBytes, err := testTrace.Marshal()
		require.NoError(t, err)

		// Create a push request for livestore
		req := &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		}
		i.pushBytes(t.Context(), time.Now(), req)

		ids = append(ids, id)
		traces = append(traces, testTrace)
	}
	return traces, ids
}

// writes traces to the given instance along with search data. returns
// ids expected to be returned from a tag search and strings expected to
// be returned from a tag value search
// nolint:revive,unparam
func writeTracesForSearch(t *testing.T, i *instance, spanName, tagKey, tagValue string, postFixValue bool, includeEventLink bool) ([][]byte, []string, []string, []string) {
	numTraces := 5
	ids := make([][]byte, 0, numTraces)
	expectedTagValues := make([]string, 0, numTraces)
	expectedEventTagValues := make([]string, 0, numTraces)
	expectedLinkTagValues := make([]string, 0, numTraces)

	now := time.Now()
	for j := 0; j < numTraces; j++ {
		id := make([]byte, 16)
		_, err := crand.Read(id)
		require.NoError(t, err)

		tv := tagValue
		if postFixValue {
			tv += strconv.Itoa(j)
		}
		kv := &v1.KeyValue{Key: tagKey, Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: tv}}}
		eTv := "event-" + tv
		lTv := "link-" + tv
		eventKv := &v1.KeyValue{Key: tagKey, Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: eTv}}}
		linkKv := &v1.KeyValue{Key: tagKey, Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: lTv}}}
		expectedTagValues = append(expectedTagValues, tv)
		if includeEventLink {
			expectedEventTagValues = append(expectedEventTagValues, eTv)
			expectedLinkTagValues = append(expectedLinkTagValues, lTv)
		}
		ids = append(ids, id)

		testTrace := test.MakeTrace(10, id)
		// add the time
		for _, batch := range testTrace.ResourceSpans {
			for _, ils := range batch.ScopeSpans {
				ils.Scope = &v1.InstrumentationScope{
					Name:       "scope-name",
					Version:    "scope-version",
					Attributes: []*v1.KeyValue{kv},
				}
				for _, span := range ils.Spans {
					span.Name = spanName
					span.StartTimeUnixNano = uint64(now.UnixNano())
					span.EndTimeUnixNano = uint64(now.UnixNano())
				}
			}
		}
		testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes = append(testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Attributes, kv)
		// add link and event
		event := &trace_v1.Span_Event{Name: "event-name", Attributes: []*v1.KeyValue{eventKv}}
		link := &trace_v1.Span_Link{TraceId: id, SpanId: id, Attributes: []*v1.KeyValue{linkKv}}
		testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Events = append(testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Events, event)
		testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Links = append(testTrace.ResourceSpans[0].ScopeSpans[0].Spans[0].Links, link)

		trace.SortTrace(testTrace)

		traceBytes, err := testTrace.Marshal()
		require.NoError(t, err)

		// Create a push request for livestore
		req := &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		}
		i.pushBytes(t.Context(), now, req)
	}

	// traces have to be cut to show up in searches
	drained, err := i.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained, "should drain live traces in one iteration")

	return ids, expectedTagValues, expectedEventTagValues, expectedLinkTagValues
}

func TestInstanceSearchDoesNotRace(t *testing.T) {
	i, ls := defaultInstanceAndTmpDir(t)

	// add dummy search data
	tagKey := foo
	tagValue := bar

	req := &tempopb.SearchRequest{
		Query: fmt.Sprintf(`{ span.%s = "%s" }`, tagKey, tagValue),
	}

	end := make(chan struct{})
	wg := sync.WaitGroup{}

	concurrent := func(f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-end:
					return
				default:
					f()
				}
			}
		}()
	}

	concurrent(func() {
		id := make([]byte, 16)
		_, err := crand.Read(id)
		require.NoError(t, err)

		trace := test.MakeTrace(10, id)
		traceBytes, err := trace.Marshal()
		require.NoError(t, err)

		// Create a push request for livestore
		req := &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		}
		i.pushBytes(t.Context(), time.Now(), req)
	})

	concurrent(func() {
		drained, err := i.cutIdleTraces(t.Context(), true)
		require.NoError(t, err, "error cutting complete traces")
		require.True(t, drained, "should drain live traces in one iteration")
	})

	concurrent(func() {
		// Cut wal, complete
		blockID, _ := i.cutBlocks(t.Context(), true)
		if blockID != uuid.Nil {
			_, err := i.completeBlock(t.Context(), blockID)
			require.NoError(t, err)
		}
	})

	concurrent(func() {
		err := i.deleteOldBlocks() // livestore cleanup
		require.NoError(t, err)
	})

	concurrent(func() {
		_, err := i.Search(t.Context(), req)
		require.NoError(t, err, "error searching")
	})

	concurrent(func() {
		// SearchTags queries now require userID in ctx
		ctx := user.InjectOrgID(t.Context(), "test")
		_, err := i.SearchTags(ctx, "")
		require.NoError(t, err, "error getting search tags")
	})

	concurrent(func() {
		// SearchTagValues queries now require userID in ctx
		ctx := user.InjectOrgID(t.Context(), "test")
		_, err := i.SearchTagValues(ctx, &tempopb.SearchTagValuesRequest{
			TagName:             tagKey,
			MaxTagValues:        0,
			StaleValueThreshold: 0,
		})
		require.NoError(t, err, "error getting search tag values")
	})

	time.Sleep(2000 * time.Millisecond)
	close(end)
	// Wait for go funcs to quit before
	// exiting and cleaning up
	wg.Wait()

	err := services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestInstanceSearchConcurrentBlocks(t *testing.T) {
	const (
		totalBlocks    = 4
		tracesPerBlock = 5
		limit          = 2
		iterations     = 20
	)

	i, ls := defaultInstanceAndTmpDir(t)
	defer func() {
		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	}()
	i.Cfg.QueryBlockConcurrency = totalBlocks

	ctx := user.InjectOrgID(t.Context(), testTenantID)
	base := time.Now().Add(-2 * time.Minute).Truncate(time.Second)
	// Give every block a common EndTime after all trace start times so an older
	// block cannot return errComplete early and cancel a newer block mid-search.
	commonEnd := base.Add(time.Minute)

	for blk := range totalBlocks {
		for trIdx := range tracesPerBlock {
			id := make([]byte, 16)
			_, err := crand.Read(id)
			require.NoError(t, err)

			ts := base.Add(time.Duration(blk*tracesPerBlock+trIdx) * time.Second)
			endTS := ts.Add(time.Millisecond)
			if trIdx == 0 {
				endTS = commonEnd
			}
			tt := test.MakeTraceWithTimeRange(1, id, uint64(ts.UnixNano()), uint64(endTS.UnixNano()))
			trace.SortTrace(tt)
			traceBytes, err := tt.Marshal()
			require.NoError(t, err)

			i.pushBytes(ctx, ts, &tempopb.PushBytesRequest{
				Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
				Ids:    [][]byte{id},
			})
		}

		drained, err := i.cutIdleTraces(ctx, true)
		require.NoError(t, err)
		require.True(t, drained, "should drain live traces in one iteration")

		blockID, err := i.cutBlocks(ctx, true)
		require.NoError(t, err)
		require.NotEqual(t, uuid.Nil, blockID)

		// Complete half the blocks so Search exercises concurrent walBlocks and completeBlocks.
		if blk < totalBlocks/2 {
			_, err = i.completeBlock(ctx, blockID)
			require.NoError(t, err)
		}
	}

	snap := i.blocks.Load()
	require.Len(t, snap.completeBlocks, totalBlocks/2)
	require.Len(t, snap.walBlocks, totalBlocks-totalBlocks/2)
	for _, b := range snap.completeBlocks {
		require.Equal(t, commonEnd.Unix(), b.BlockMeta().EndTime.Unix())
	}
	for _, b := range snap.walBlocks {
		require.Equal(t, commonEnd.Unix(), b.BlockMeta().EndTime.Unix())
	}

	const totalTraces = totalBlocks * tracesPerBlock
	wantMostRecentTimes := make([]uint64, limit)
	for idx := range limit {
		ts := base.Add(time.Duration(totalTraces-1-idx) * time.Second)
		wantMostRecentTimes[idx] = uint64(ts.UnixNano())
	}

	tests := []struct {
		name       string
		query      string
		mostRecent bool
	}{
		{
			name:  "default combiner",
			query: `{ .service.name = "test-service" }`,
		},
		{
			name:       "most recent combiner",
			query:      `{ .service.name = "test-service" } with(most_recent=true)`,
			mostRecent: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &tempopb.SearchRequest{
				Query:           tc.query,
				Limit:           limit,
				SpansPerSpanSet: 1,
			}

			for range iterations {
				resp, err := i.Search(ctx, req)
				require.NoError(t, err)
				require.Len(t, resp.Traces, limit)

				for idx := 1; idx < len(resp.Traces); idx++ {
					require.GreaterOrEqual(t, resp.Traces[idx-1].StartTimeUnixNano, resp.Traces[idx].StartTimeUnixNano)
				}
				if tc.mostRecent {
					gotTimes := make([]uint64, len(resp.Traces))
					for idx, tr := range resp.Traces {
						gotTimes[idx] = tr.StartTimeUnixNano
					}
					require.Equal(t, wantMostRecentTimes, gotTimes)
				}
			}
		})
	}
}

func TestInstanceSearchMetrics(t *testing.T) {
	t.Parallel()
	i, ls := defaultInstance(t)

	numTraces := uint32(500)
	numBytes := uint64(0)
	for j := uint32(0); j < numTraces; j++ {
		id := test.ValidTraceID(nil)

		// Trace bytes have to be pushed as raw tempopb.Trace bytes
		trace := test.MakeTrace(10, id)

		traceBytes, err := trace.Marshal()
		require.NoError(t, err)

		// Create a push request for livestore
		req := &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		}
		i.pushBytes(t.Context(), time.Now(), req)
	}

	search := func() *tempopb.SearchMetrics {
		sr, err := i.Search(t.Context(), &tempopb.SearchRequest{
			Query: fmt.Sprintf(`{ span.%s = "%s" }`, "foo", "bar"),
		})
		require.NoError(t, err)
		return sr.Metrics
	}

	// Live traces
	m := search()
	require.Equal(t, uint32(0), m.InspectedTraces) // we don't search live traces
	require.Equal(t, uint64(0), m.InspectedBytes)  // we don't search live traces

	// Test after appending to WAL
	drained, err := i.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained, "should drain live traces in one iteration")
	m = search()
	require.Less(t, numBytes, m.InspectedBytes)

	// Test after cutting new headblock
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	m = search()
	require.Less(t, numBytes, m.InspectedBytes)

	// Test after completing a block
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)
	m = search()
	require.Less(t, numBytes, m.InspectedBytes)

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestInstanceFindByTraceID(t *testing.T) {
	i, ls := defaultInstanceAndTmpDir(t)

	tagKey := foo
	tagValue := bar
	ids, _, _, _ := writeTracesForSearch(t, i, "", tagKey, tagValue, false, false)
	require.Greater(t, len(ids), 0, "writeTracesForSearch should create traces")

	// Test 1: Find traces after being cut to WAL
	resp, err := i.FindByTraceID(t.Context(), ids[0], true)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.NotNil(t, resp.Trace)
	require.Equal(t, ids[0], resp.Trace.ResourceSpans[0].ScopeSpans[0].Spans[0].TraceId)

	// Test 2: Move traces through different sections
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	require.NotEqual(t, blockID, uuid.Nil)

	// Verify we can still find traces from walBlocks
	resp, err = i.FindByTraceID(t.Context(), ids[0], true)
	require.NoError(t, err)
	require.NotNil(t, resp.Trace)

	// Test 3: Complete block (moves to completeBlocks)
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	// Verify we can find traces from completed blocks
	resp, err = i.FindByTraceID(t.Context(), ids[0], true)
	require.NoError(t, err)
	require.NotNil(t, resp.Trace)

	// Test 4: Add more traces to new head block
	moreIDs, _, _, _ := writeTracesForSearch(t, i, "", tagKey, "baz", false, false)
	require.Greater(t, len(moreIDs), 0, "should create more traces")

	// Verify we can find both old and new traces
	resp1, err := i.FindByTraceID(t.Context(), ids[0], true)
	require.NoError(t, err)
	require.NotNil(t, resp1.Trace, "Should find trace from completed blocks")

	resp2, err := i.FindByTraceID(t.Context(), moreIDs[0], true)
	require.NoError(t, err)
	require.NotNil(t, resp2.Trace, "Should find trace from head block")

	err = services.StopAndAwaitTerminated(t.Context(), ls)
	require.NoError(t, err)
}

func TestInstanceFindByTraceIDDoesNotShareLiveTraceBackingArray(t *testing.T) {
	i, ls := defaultInstanceAndTmpDir(t)
	defer func() {
		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	}()

	id := test.ValidTraceID(nil)
	now := time.Now()
	push := func(batches int) {
		traceBytes, err := test.MakeTrace(batches, id).Marshal()
		require.NoError(t, err)
		i.pushBytes(t.Context(), now, &tempopb.PushBytesRequest{
			Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
			Ids:    [][]byte{id},
		})
	}

	// Part of the trace is already in the head block ...
	push(1)
	drained, err := i.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained)

	// ... and the rest is still live, with spare capacity in Batches.
	push(3)
	i.liveTracesMtx.Lock()
	liveTrace := i.liveTraces.Traces[util.HashForTraceID(id)]
	i.liveTracesMtx.Unlock()
	require.NotNil(t, liveTrace)
	require.Len(t, liveTrace.Batches, 3)
	require.Greater(t, cap(liveTrace.Batches), len(liveTrace.Batches))

	resp, err := i.FindByTraceID(t.Context(), id, true)
	require.NoError(t, err)
	require.NotNil(t, resp.Trace)
	require.Len(t, resp.Trace.ResourceSpans, 4)
	batches := slices.Clone(resp.Trace.ResourceSpans)
	size := resp.Trace.Size()

	// More spans for the same trace arrive after the lookup. The response must not
	// change, otherwise Size() and Marshal() disagree and marshalling panics.
	push(1)
	for n, batch := range batches {
		require.Same(t, batch, resp.Trace.ResourceSpans[n])
	}
	require.Equal(t, size, resp.Trace.Size())
}

func TestInstanceFindByTraceIDWithSizeLimits(t *testing.T) {
	// Test that the maxBytesPerTrace limit is being passed to the combiner correctly
	i, ls := defaultInstance(t)
	defer func() {
		err := services.StopAndAwaitTerminated(t.Context(), ls)
		require.NoError(t, err)
	}()

	// Set generous ingestion limits initially so the trace can be fully ingested
	generousLimits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Global: overrides.GlobalOverrides{
				MaxBytesPerTrace: 10 * 1024 * 1024, // 10MB - very generous
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	i.overrides = generousLimits

	// Create a large trace
	traceID := test.ValidTraceID(nil)
	expectedTrace := test.MakeTraceWithSpanCount(10, 100, traceID)

	// Push the large trace with generous limits
	ctx := user.InjectOrgID(t.Context(), testTenantID)
	traceBytes, err := expectedTrace.Marshal()
	require.NoError(t, err)

	req := &tempopb.PushBytesRequest{
		Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
		Ids:    [][]byte{traceID},
	}
	i.pushBytes(ctx, time.Now(), req)

	// Cut to ensure we can find it
	drained, err := i.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained, "should drain live traces in one iteration")

	// and request it back
	resp, err := i.FindByTraceID(t.Context(), traceID, false)
	require.NoError(t, err)
	test.TracesEqual(t, expectedTrace, resp.Trace)

	// Now change the overrides to make the trace "too large"
	newLimit := resp.Trace.Size() / 3 // Much smaller than the ingested trace
	strictLimits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Global: overrides.GlobalOverrides{
				MaxBytesPerTrace: newLimit,
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	i.overrides = strictLimits

	// Test with allowPartialTrace=false - should return an error since trace exceeds the new limit
	resp1, err := i.FindByTraceID(t.Context(), traceID, false)

	require.Contains(t, err.Error(), "trace exceeds max size")
	// When there's an error, the response is nil - this is the current behavior
	require.Nil(t, resp1, "Response should be nil when there's an error")

	// Test with allowPartialTrace=true - should return partial trace without error
	resp, err = i.FindByTraceID(t.Context(), traceID, true)
	require.NoError(t, err)
	require.NotNil(t, resp.Trace) // can't validate the trace b/c its a subset of the original trace. as long as its non-nil, we're good
}

func TestIterateBlocksRecoversPanic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		populate func(t *testing.T, i *instance)
	}{
		{
			name: "head block",
			populate: func(t *testing.T, i *instance) {
				_, _, _, _ = writeTracesForSearch(t, i, "", foo, bar, false, false)
			},
		},
		{
			name: "wal block",
			populate: func(t *testing.T, i *instance) {
				_, _, _, _ = writeTracesForSearch(t, i, "", foo, bar, false, false)
				blockID, err := i.cutBlocks(t.Context(), true)
				require.NoError(t, err)
				require.NotEqual(t, uuid.Nil, blockID)
				i.blocksMtx.Lock()
				i.blocks.Store(i.blocks.Load().withHeadBlock(nil))
				i.blocksMtx.Unlock()
			},
		},
		{
			name: "complete block",
			populate: func(t *testing.T, i *instance) {
				_, _, _, _ = writeTracesForSearch(t, i, "", foo, bar, false, false)
				blockID, err := i.cutBlocks(t.Context(), true)
				require.NoError(t, err)
				require.NotEqual(t, uuid.Nil, blockID)
				_, err = i.completeBlock(t.Context(), blockID)
				require.NoError(t, err)
				i.blocksMtx.Lock()
				i.blocks.Store(i.blocks.Load().withHeadBlock(nil))
				i.blocksMtx.Unlock()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, ls := defaultInstanceAndTmpDir(t)
			defer func() {
				err := services.StopAndAwaitTerminated(t.Context(), ls)
				if err != nil && !errors.Is(err, context.Canceled) {
					require.NoError(t, err)
				}
			}()

			tc.populate(t, i)

			panicFn := func(_ context.Context, _ *backend.BlockMeta, _ block) error {
				panic("simulated parquet ByteArray panic")
			}

			err := i.iterateBlocks(t.Context(), time.Unix(0, 0), time.Unix(0, 0), panicFn)
			require.Error(t, err, "iterateBlocks should return an error rather than crash on panic")
			require.Contains(t, err.Error(), "panic")
		})
	}
}

func TestIncludeBlock(t *testing.T) {
	tests := []struct {
		blocKStart int64
		blockEnd   int64
		reqStart   uint32
		reqEnd     uint32
		expected   bool
	}{
		// if request is 0s, block start/end don't matter
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   0,
			reqEnd:     0,
			expected:   true,
		},
		// req before
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   50,
			reqEnd:     99,
			expected:   false,
		},
		// overlap front
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   50,
			reqEnd:     150,
			expected:   true,
		},
		// inside block
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   110,
			reqEnd:     150,
			expected:   true,
		},
		// overlap end
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   150,
			reqEnd:     250,
			expected:   true,
		},
		// after block
		{
			blocKStart: 100,
			blockEnd:   200,
			reqStart:   201,
			reqEnd:     250,
			expected:   false,
		},
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("%d-%d-%d-%d", tc.blocKStart, tc.blockEnd, tc.reqStart, tc.reqEnd), func(t *testing.T) {
			actual := includeBlock(&backend.BlockMeta{
				StartTime: time.Unix(tc.blocKStart, 0),
				EndTime:   time.Unix(tc.blockEnd, 0),
			}, time.Unix(int64(tc.reqStart), 0), time.Unix(int64(tc.reqEnd), 0))

			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestLiveStoreQueryRange(t *testing.T) {
	// init configuration
	var (
		tempDir = t.TempDir()
		tenant  = "TestLiveStoreQueryRange"
	)

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	// Simulate modules.go injection of storage.trace.block config
	cfg.BlockConfig.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})
	cfg.BlockConfig.Version = encoding.DefaultEncoding().Version()
	cfg.Metrics.TimeOverlapCutoff = 0.5
	cfg.QueryBlockConcurrency = 10
	cfg.CompleteBlockTimeout = 5 * time.Minute

	// Create WAL
	walCfg := &wal.Config{
		Filepath: path.Join(tempDir, "wal"),
		Version:  encoding.DefaultEncoding().Version(),
	}
	w, err := wal.New(walCfg)
	require.NoError(t, err)
	defer func() {
		// WAL doesn't have a shutdown method, just clean up the temp directory
		_ = w.Clear()
	}()

	mover, err := overrides.NewOverrides(overrides.Config{}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	// Create instance
	lifecycle, err := newCompleteBlockLifecycle(cfg, noopCompleteBlockFlusher{}, log.NewNopLogger())
	require.NoError(t, err)
	inst, err := newInstance(tenant, cfg, w, encoding.DefaultEncoding(), lifecycle, mover, log.NewNopLogger())
	require.NoError(t, err)

	// Create test spans
	now := time.Now()
	duration := time.Millisecond
	span1Start := now.Add(-10 * time.Second)
	span2Start := now.Add(-time.Second + time.Millisecond)

	sp := test.MakeSpan(test.ValidTraceID(nil))
	sp.StartTimeUnixNano = uint64(span1Start.UnixNano())
	sp.EndTimeUnixNano = uint64(span1Start.Add(duration).UnixNano())
	sp.Kind = trace_v1.Span_SPAN_KIND_SERVER

	sp2 := test.MakeSpan(test.ValidTraceID(nil))
	sp2.StartTimeUnixNano = uint64(span2Start.UnixNano())
	sp2.EndTimeUnixNano = uint64(span2Start.Add(duration).UnixNano())
	sp2.Kind = trace_v1.Span_SPAN_KIND_SERVER

	// Create traces from spans
	trace1 := &tempopb.Trace{
		ResourceSpans: []*trace_v1.ResourceSpans{
			{
				ScopeSpans: []*trace_v1.ScopeSpans{
					{
						Spans: []*trace_v1.Span{sp},
					},
				},
			},
		},
	}

	trace2 := &tempopb.Trace{
		ResourceSpans: []*trace_v1.ResourceSpans{
			{
				ScopeSpans: []*trace_v1.ScopeSpans{
					{
						Spans: []*trace_v1.Span{sp2},
					},
				},
			},
		},
	}

	// Marshal traces to bytes
	trace1Bytes, err := trace1.Marshal()
	require.NoError(t, err)

	trace2Bytes, err := trace2.Marshal()
	require.NoError(t, err)

	// Create trace IDs
	traceID1 := test.ValidTraceID(nil)
	traceID2 := test.ValidTraceID(nil)

	// Push traces using pushBytes
	pushReq := &tempopb.PushBytesRequest{
		Traces: []tempopb.PreallocBytes{
			{Slice: trace1Bytes},
			{Slice: trace2Bytes},
		},
		Ids: [][]byte{traceID1, traceID2},
	}

	inst.pushBytes(t.Context(), now, pushReq)

	// Force block creation by cutting traces and blocks
	drained, err := inst.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained, "should drain live traces in one iteration")

	blockID, err := inst.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, blockID)

	// Complete the block
	ctx := t.Context()
	_, err = inst.completeBlock(ctx, blockID)
	require.NoError(t, err)

	// Wait a bit to ensure block is ready
	time.Sleep(100 * time.Millisecond)

	// Get the completed block for testing
	var block *LocalBlock
	for _, b := range inst.blocks.Load().completeBlocks {
		block = b
		break
	}

	require.NotNil(t, block, "block should have been created and completed")

	type testCase struct {
		name              string
		req               *tempopb.QueryRangeRequest
		expectedSpans     int
		expectedExemplars int
	}

	for _, tc := range []testCase{
		{
			// -------------- SP1 ------- SP2 ---------
			// ---------^------------^-----------------
			// ------- START ------ END ---------------
			name: "first trace",
			req: &tempopb.QueryRangeRequest{
				Query:     "{} | count_over_time()",
				Start:     uint64(span1Start.Add(-1 * time.Second).UnixNano()),
				End:       uint64(span1Start.Add(duration + time.Second).UnixNano()),
				Step:      uint64(time.Second),
				Exemplars: 2,
			},
			expectedSpans:     1,
			expectedExemplars: 1,
		},
		{
			// -------------- SP1 ------- SP2 ---------
			// ----------------------^------------^----
			// ------------------- START ------- END --
			name: "second trace",
			req: &tempopb.QueryRangeRequest{
				Query:     "{} | count_over_time()",
				Start:     uint64(span2Start.Add(-1 * time.Second).UnixNano()),
				End:       uint64(now.UnixNano()),
				Step:      uint64(time.Second),
				Exemplars: 2,
			},
			expectedSpans:     1,
			expectedExemplars: 1,
		},
		{
			// -------------- SP1 ------- SP2 -----------
			// ---------------^-------------------^------
			// ------------- START ------------- END ----
			name: "start of block included",
			req: &tempopb.QueryRangeRequest{
				Query:     "{} | count_over_time()",
				Start:     uint64(block.BlockMeta().StartTime.UnixNano()),
				End:       uint64(now.UnixNano()),
				Step:      uint64(time.Second),
				Exemplars: 2,
			},
			expectedSpans:     2,
			expectedExemplars: 2,
		},
		{
			// -------------- SP1 ------- SP2 ------------------
			// ----------------------------^-------------^------
			// ------------------------- START -------- END ----
			name: "end of block included",
			req: &tempopb.QueryRangeRequest{
				Query:     "{} | count_over_time()",
				Start:     uint64(block.BlockMeta().EndTime.UnixNano()),
				End:       uint64(now.UnixNano()),
				Step:      uint64(time.Second),
				Exemplars: 2,
			},
			expectedSpans:     0, // TODO: possible bug
			expectedExemplars: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.MaxSeries = 10
			req.Start, req.End, req.Step = traceql.TrimToBlockOverlap(req, block.BlockMeta().StartTime, block.BlockMeta().EndTime)

			results, err := inst.QueryRange(ctx, req)
			require.NoError(t, err)

			require.Equal(t, 1, len(results.Series))
			for _, ts := range results.Series {
				var sum float64
				for _, val := range ts.Samples {
					sum += val.Value
				}
				require.InDelta(t, tc.expectedSpans, sum, 0.000001)
				require.Equal(t, tc.expectedExemplars, len(ts.Exemplars))
			}
		})
	}
}

func TestQueryRangeToleratesCorruptCache(t *testing.T) {
	i, ls := defaultInstance(t)
	writeTracesForSearch(t, i, "", foo, bar, true, false)

	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)

	req := &tempopb.QueryRangeRequest{
		Query:     "{} | count_over_time()",
		Start:     uint64(block.BlockMeta().StartTime.Add(-time.Minute).UnixNano()),
		End:       uint64(block.BlockMeta().EndTime.Add(time.Minute).UnixNano()),
		Step:      uint64(time.Second),
		MaxSeries: 10,
	}

	first, err := i.QueryRange(t.Context(), req)
	require.NoError(t, err)

	blockDir := path.Join(i.wal.GetFilepath(), "blocks", i.tenantID, block.BlockMeta().BlockID.String())
	cacheFile := findCacheFile(t, blockDir)
	require.NoError(t, os.WriteFile(cacheFile, []byte("garbage"), 0o600))

	second, err := i.QueryRange(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, len(first.Series), len(second.Series))

	cached, err := os.ReadFile(cacheFile)
	require.NoError(t, err)
	var healed tempopb.QueryRangeResponse
	require.NoError(t, proto.Unmarshal(cached, &healed))

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestQueryRangeReportsInspectedBytes(t *testing.T) {
	i, ls := defaultInstance(t)

	engineBytesLimits, err := overrides.NewOverrides(overrides.Config{
		Defaults: overrides.Overrides{
			Read: overrides.ReadOverrides{
				EngineBytesTracking: new(true),
			},
		},
	}, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	i.overrides = engineBytesLimits

	writeTracesForSearch(t, i, "", foo, bar, true, false)

	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)

	// At this point the data is in a WAL block (not yet completed).
	now := time.Now()
	walReq := &tempopb.QueryRangeRequest{
		Query:     "{} | count_over_time()",
		Start:     uint64(now.Add(-time.Minute).UnixNano()),
		End:       uint64(now.Add(time.Minute).UnixNano()),
		Step:      uint64(time.Second),
		MaxSeries: 10,
	}
	walResp, err := i.QueryRange(t.Context(), walReq)
	require.NoError(t, err)
	require.NotNil(t, walResp.Metrics, "QueryRange should populate Metrics for WAL blocks")
	require.Greater(t, walResp.Metrics.InspectedBytes, uint64(0),
		"WAL-block QueryRange should report scanned bytes")

	// Complete the block to exercise the complete-block path.
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)

	req := &tempopb.QueryRangeRequest{
		Query:     "{} | count_over_time()",
		Start:     uint64(block.BlockMeta().StartTime.Add(-time.Minute).UnixNano()),
		End:       uint64(block.BlockMeta().EndTime.Add(time.Minute).UnixNano()),
		Step:      uint64(time.Second),
		MaxSeries: 10,
	}

	// First call: cache miss, the parquet block is scanned.
	first, err := i.QueryRange(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, first.Metrics, "QueryRange should populate Metrics")
	require.Greater(t, first.Metrics.InspectedBytes, uint64(0),
		"cache-miss QueryRange should report scanned bytes")
	require.Greater(t, first.Metrics.AdditionalMetrics[tempopb.AdditionalMetricEngineBytes], int64(0),
		"cache-miss QueryRange should report engineBytes")

	// Second call: cache hit, no parquet read so we expect zero inspected bytes,
	// but cacheable AdditionalMetrics (engineBytes) must still be present.
	second, err := i.QueryRange(t.Context(), req)
	require.NoError(t, err)
	require.NotNil(t, second.Metrics)
	require.Equal(t, uint64(0), second.Metrics.InspectedBytes,
		"cache-hit QueryRange should not report scanned bytes")
	require.Equal(t, first.Metrics.AdditionalMetrics[tempopb.AdditionalMetricEngineBytes],
		second.Metrics.AdditionalMetrics[tempopb.AdditionalMetricEngineBytes],
		"cacheable engineBytes must survive the complete-block cache hit")

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

func TestQueryRangeExtrapolate(t *testing.T) {
	tests := []struct {
		name        string
		extrapolate bool
		query       string
		multiplier  float64
	}{
		{"off", false, "{} | count_over_time()", 1},
		{"on", true, "{} | count_over_time()", 2},
		{"on, hint off", true, "{} | count_over_time() with(extrapolate=false)", 1},
		{"off, hint on", false, "{} | count_over_time() with(extrapolate=true)", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i, ls := defaultInstance(t)

			spanCount := pushSampledTrace(t, i)
			_, err := i.cutBlocks(t.Context(), true)
			require.NoError(t, err)

			now := time.Now()
			total := queryRangeTotal(t, i, tt.query, tt.extrapolate, now.Add(-time.Minute), now.Add(time.Minute))
			require.Equal(t, tt.multiplier*float64(spanCount), total)

			require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
		})
	}
}

// TestQueryRangeExtrapolateCache verifies that results cached for a complete block
// without extrapolation aren't returned for an extrapolated request, and vice versa.
func TestQueryRangeExtrapolateCache(t *testing.T) {
	i, ls := defaultInstance(t)

	spanCount := pushSampledTrace(t, i)
	blockID, err := i.cutBlocks(t.Context(), true)
	require.NoError(t, err)
	_, err = i.completeBlock(t.Context(), blockID)
	require.NoError(t, err)

	var block *LocalBlock
	for _, b := range i.blocks.Load().completeBlocks {
		block = b
		break
	}
	require.NotNil(t, block)
	start := block.BlockMeta().StartTime.Add(-time.Minute)
	end := block.BlockMeta().EndTime.Add(time.Minute)
	query := "{} | count_over_time()"

	require.Equal(t, float64(spanCount), queryRangeTotal(t, i, query, false, start, end))
	require.Equal(t, 2*float64(spanCount), queryRangeTotal(t, i, query, true, start, end))
	require.Equal(t, float64(spanCount), queryRangeTotal(t, i, query, false, start, end))

	require.NoError(t, services.StopAndAwaitTerminated(t.Context(), ls))
}

// pushSampledTrace pushes a trace whose spans all carry a 50% sampling threshold
// (ot=th:8), so each span extrapolates to 2. It returns the number of spans pushed.
func pushSampledTrace(t *testing.T, i *instance) int {
	now := time.Now()
	id := test.ValidTraceID(nil)
	tr := test.MakeTrace(2, id)
	var spanCount int
	for _, rs := range tr.ResourceSpans {
		for _, ss := range rs.ScopeSpans {
			for _, s := range ss.Spans {
				s.StartTimeUnixNano = uint64(now.UnixNano())
				s.EndTimeUnixNano = uint64(now.UnixNano())
				s.TraceState = "ot=th:8"
				spanCount++
			}
		}
	}
	require.Positive(t, spanCount)
	pushTrace(t.Context(), t, i, tr, id)

	drained, err := i.cutIdleTraces(t.Context(), true)
	require.NoError(t, err)
	require.True(t, drained)
	return spanCount
}

func queryRangeTotal(t *testing.T, i *instance, query string, extrapolate bool, start, end time.Time) float64 {
	resp, err := i.QueryRange(t.Context(), &tempopb.QueryRangeRequest{
		Query:       query,
		Start:       uint64(start.UnixNano()),
		End:         uint64(end.UnixNano()),
		Step:        uint64(time.Second),
		MaxSeries:   10,
		Extrapolate: extrapolate,
	})
	require.NoError(t, err)

	var total float64
	for _, s := range resp.Series {
		for _, sample := range s.Samples {
			total += sample.Value
		}
	}
	return total
}

func TestQueryRangeCacheName_StableForSameRequest(t *testing.T) {
	req := tempopb.QueryRangeRequest{
		Query: "{} | count_over_time()",
		Start: 1_000_000_000,
		End:   2_000_000_000,
		Step:  uint64(time.Second),
	}
	require.Equal(t, queryRangeCacheName(req), queryRangeCacheName(req))

	other := req
	other.End = 3_000_000_000
	require.NotEqual(t, queryRangeCacheName(req), queryRangeCacheName(other))

	extrapolated := req
	extrapolated.Extrapolate = true
	require.NotEqual(t, queryRangeCacheName(req), queryRangeCacheName(extrapolated))
}

func findCacheFile(t *testing.T, blockDir string) string {
	t.Helper()
	entries, err := os.ReadDir(blockDir)
	require.NoError(t, err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "cache_query_range_") {
			return path.Join(blockDir, e.Name())
		}
	}
	t.Fatalf("no cache_query_range_*.buf file found in %s", blockDir)
	return ""
}

// TestQueryRangeConcurrentWALBlocks covers the multi-WAL-block path with QueryBlockConcurrency > 1.
// The test asserts that no spans are lost or double counted when several blocks are evaluated at once
func TestQueryRangeConcurrentWALBlocks(t *testing.T) {
	const (
		walBlocks      = 4
		tracesPerBlock = 5
	)

	i, _ := defaultInstance(t)
	i.Cfg.QueryBlockConcurrency = walBlocks

	ctx := user.InjectOrgID(context.Background(), testTenantID)
	now := time.Now()

	// Each block gets its own value for span.blk, so the query below yields exactly one series
	// per block and the expected span count is known.
	totalSpans := 0
	for blk := range walBlocks {
		for range tracesPerBlock {
			id := make([]byte, 16)
			_, err := crand.Read(id)
			require.NoError(t, err)

			tt := test.MakeTrace(1, id)
			kv := &v1.KeyValue{Key: "blk", Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "b" + strconv.Itoa(blk)}}}
			for _, batch := range tt.ResourceSpans {
				for _, ils := range batch.ScopeSpans {
					for _, span := range ils.Spans {
						span.StartTimeUnixNano = uint64(now.UnixNano())
						span.EndTimeUnixNano = uint64(now.UnixNano())
						span.Attributes = append(span.Attributes, kv)
						totalSpans++
					}
				}
			}
			trace.SortTrace(tt)
			traceBytes, err := tt.Marshal()
			require.NoError(t, err)

			i.pushBytes(ctx, now, &tempopb.PushBytesRequest{
				Traces: []tempopb.PreallocBytes{{Slice: traceBytes}},
				Ids:    [][]byte{id},
			})
		}

		_, err := i.cutIdleTraces(ctx, true)
		require.NoError(t, err)
		_, err = i.cutBlocks(ctx, true)
		require.NoError(t, err)
	}

	// check wal blocks count to validate test setup
	require.Len(t, i.blocks.Load().walBlocks, walBlocks)

	newReq := func(maxSeries uint32) *tempopb.QueryRangeRequest {
		return &tempopb.QueryRangeRequest{
			Query:     "{} | count_over_time() by (span.blk)",
			Start:     uint64(now.Add(-time.Minute).UnixNano()),
			End:       uint64(now.Add(time.Minute).UnixNano()),
			Step:      uint64(15 * time.Second),
			MaxSeries: maxSeries,
		}
	}

	countSpans := func(resp *tempopb.QueryRangeResponse) float64 {
		var total float64
		for _, s := range resp.Series {
			for _, sample := range s.Samples {
				total += sample.Value
			}
		}
		return total
	}

	t.Run("all blocks contribute exactly once", func(t *testing.T) {
		// Repeated to catch a result that depends on the order blocks happen to finish in.
		for range 3 {
			resp, err := i.QueryRange(ctx, newReq(100))
			require.NoError(t, err)
			require.Len(t, resp.Series, walBlocks, "expected one series per WAL block")
			require.Equal(t, float64(totalSpans), countSpans(resp), "spans lost or double counted")
			require.Equal(t, tempopb.PartialStatus_COMPLETE, resp.Status)
		}
	})

	t.Run("MaxSeries reports partial", func(t *testing.T) {
		resp, err := i.QueryRange(ctx, newReq(2))
		require.NoError(t, err)
		require.Equal(t, tempopb.PartialStatus_PARTIAL, resp.Status)
		require.Len(t, resp.Series, 2)
	})
}

func TestQueryRangeNoDataReturnsZeroedSeries(t *testing.T) {
	i, _ := defaultInstance(t)
	ctx := user.InjectOrgID(context.Background(), testTenantID)

	end := time.Now().Truncate(time.Minute)
	req := &tempopb.QueryRangeRequest{
		Query:     "{} | count_over_time()",
		Start:     uint64(end.Add(-2 * time.Minute).UnixNano()),
		End:       uint64(end.UnixNano()),
		Step:      uint64(time.Minute),
		MaxSeries: 10,
	}

	resp, err := i.QueryRange(ctx, req)
	require.NoError(t, err)

	require.Len(t, resp.Series, 1, "an ungrouped query must still report a series when nothing matches")
	require.NotEmpty(t, resp.Series[0].Samples, "empty samples")
	for _, sample := range resp.Series[0].Samples {
		require.Zero(t, sample.Value, "no data in range, so every step must be zero")
	}
	require.Equal(t, tempopb.PartialStatus_COMPLETE, resp.Status)
}
