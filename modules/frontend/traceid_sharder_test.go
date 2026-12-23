package frontend

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grafana/dskit/user"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/blockboundary"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/stretchr/testify/require"
)

func TestBuildShardedRequests(t *testing.T) {
	queryShards := 2

	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards: queryShards,
		},
		reader:          &mockReader{},
		blockBoundaries: blockboundary.CreateBlockBoundaries(queryShards - 1),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, queryShards)

	require.Equal(t, "/querier?mode=ingesters", shardedReqs[0].HTTPRequest().RequestURI)
	urisEqual(t, []string{"/querier?blockEnd=ffffffffffffffffffffffffffffffff&blockStart=00000000000000000000000000000000&blocks=&mode=blocks"}, []string{shardedReqs[1].HTTPRequest().RequestURI})
}

func TestBuildShardedRequestsWithExternal(t *testing.T) {
	queryShards := 4

	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards:     queryShards,
			ExternalEnabled: true,
		},
		reader:          &mockReader{},
		blockBoundaries: blockboundary.CreateBlockBoundaries(queryShards - 2),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, queryShards)

	require.Equal(t, "/querier?mode=ingesters", shardedReqs[0].HTTPRequest().RequestURI)
	require.Equal(t, "/querier?mode=external", shardedReqs[1].HTTPRequest().RequestURI)

	// Verify block shard requests
	for i := 2; i < queryShards; i++ {
		require.Contains(t, shardedReqs[i].HTTPRequest().RequestURI, "mode=blocks")
		require.Contains(t, shardedReqs[i].HTTPRequest().RequestURI, "blockStart")
		require.Contains(t, shardedReqs[i].HTTPRequest().RequestURI, "blockEnd")
	}
}

// TestBuildShardedRequestsBlocksPerShard verifies that when blocks_per_shard is set the
// number of block shards is derived from the live blocklist rather than query_shards.
func TestBuildShardedRequestsBlocksPerShard(t *testing.T) {
	tests := []struct {
		name            string
		blocksPerShard  uint
		numBlocks       int
		wantTotalShards int // ingester + block shards
		wantBlockShards int
	}{
		{
			name:            "zero blocks – single block shard",
			blocksPerShard:  10,
			numBlocks:       0,
			wantTotalShards: 2, // 1 ingester + 1 block shard (floor of 0 rounds up to 1)
			wantBlockShards: 1,
		},
		{
			name:            "blocks divide evenly",
			blocksPerShard:  5,
			numBlocks:       20,
			wantTotalShards: 5, // 1 ingester + 4 block shards
			wantBlockShards: 4,
		},
		{
			name:            "blocks do not divide evenly – rounds up",
			blocksPerShard:  5,
			numBlocks:       21,
			wantTotalShards: 6, // 1 ingester + 5 block shards (ceil(21/5) = 5)
			wantBlockShards: 5,
		},
		{
			name:            "single block",
			blocksPerShard:  10,
			numBlocks:       1,
			wantTotalShards: 2, // 1 ingester + 1 block shard
			wantBlockShards: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Build a mock blocklist for the tenant "test-tenant"
			metas := make([]*backend.BlockMeta, tc.numBlocks)
			for i := range metas {
				metas[i] = &backend.BlockMeta{}
			}

			sharder := &asyncTraceSharder{
				cfg: &TraceByIDConfig{
					// query_shards is intentionally set to a value that would produce a
					// different answer than blocks_per_shard so we can confirm the right
					// path is taken.
					QueryShards:    100,
					BlocksPerShard: tc.blocksPerShard,
				},
				reader: &mockReader{metas: metas},
				// blockBoundaries is pre-computed from QueryShards but must NOT be used
				// when BlocksPerShard > 0.
				blockBoundaries: blockboundary.CreateBlockBoundaries(99),
			}

			ctx := user.InjectOrgID(context.Background(), "test-tenant")
			req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

			shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
			require.NoError(t, err)
			require.Len(t, shardedReqs, tc.wantTotalShards, "total shards (ingester + block shards)")

			// First request is always the ingester shard.
			require.Equal(t, "/querier?mode=ingesters", shardedReqs[0].HTTPRequest().RequestURI)

			// Remaining requests are block shards.
			for i := 1; i < len(shardedReqs); i++ {
				uri := shardedReqs[i].HTTPRequest().RequestURI
				require.Contains(t, uri, "mode=blocks", "shard %d should be a block shard", i)
				require.Contains(t, uri, "blockStart", "shard %d should contain blockStart", i)
				require.Contains(t, uri, "blockEnd", "shard %d should contain blockEnd", i)
			}
		})
	}
}

// TestBlocksPerShardTimeRangeFiltering verifies that when blocks_per_shard > 0 and startTime/endTime
// are non-zero, only blocks that overlap the time range are counted when computing block shards.
func TestBlocksPerShardTimeRangeFiltering(t *testing.T) {
	inRange := &backend.BlockMeta{
		StartTime: time.Unix(1000, 0),
		EndTime:   time.Unix(2000, 0),
	}
	outOfRange := &backend.BlockMeta{
		StartTime: time.Unix(5000, 0),
		EndTime:   time.Unix(6000, 0),
	}
	partialOverlap := &backend.BlockMeta{
		StartTime: time.Unix(1500, 0),
		EndTime:   time.Unix(3000, 0),
	}

	tests := []struct {
		name            string
		blocks          []*backend.BlockMeta
		blocksPerShard  uint
		startTime       time.Time
		endTime         time.Time
		wantTotalShards int // ingester + block shards
	}{
		{
			name:            "no time range – all blocks counted",
			blocks:          []*backend.BlockMeta{inRange, outOfRange},
			blocksPerShard:  1,
			startTime:       time.Time{},
			endTime:         time.Time{},
			wantTotalShards: 3, // 1 ingester + 2 block shards
		},
		{
			name:            "time range filters out-of-range blocks",
			blocks:          []*backend.BlockMeta{inRange, outOfRange},
			blocksPerShard:  1,
			startTime:       time.Unix(1000, 0),
			endTime:         time.Unix(2000, 0),
			wantTotalShards: 2, // 1 ingester + 1 block shard (only inRange matches)
		},
		{
			name:            "partial overlap is included",
			blocks:          []*backend.BlockMeta{inRange, outOfRange, partialOverlap},
			blocksPerShard:  1,
			startTime:       time.Unix(1000, 0),
			endTime:         time.Unix(2000, 0),
			wantTotalShards: 3, // 1 ingester + 2 block shards (inRange + partialOverlap)
		},
		{
			name:            "time range with no matching blocks falls back to 1 block shard",
			blocks:          []*backend.BlockMeta{inRange},
			blocksPerShard:  1,
			startTime:       time.Unix(9000, 0),
			endTime:         time.Unix(10000, 0),
			wantTotalShards: 2, // 1 ingester + 1 block shard (minimum)
		},
		{
			name:            "blocks per shard groups filtered blocks",
			blocks:          []*backend.BlockMeta{inRange, outOfRange, partialOverlap},
			blocksPerShard:  2,
			startTime:       time.Unix(1000, 0),
			endTime:         time.Unix(2000, 0),
			wantTotalShards: 2, // 1 ingester + 1 block shard (ceil(2/2)=1)
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sharder := &asyncTraceSharder{
				cfg: &TraceByIDConfig{
					QueryShards:    100,
					BlocksPerShard: tc.blocksPerShard,
				},
				reader:          &mockReader{metas: tc.blocks},
				blockBoundaries: blockboundary.CreateBlockBoundaries(99),
			}

			ctx := user.InjectOrgID(context.Background(), "test-tenant")
			req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

			shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{Start: tc.startTime, End: tc.endTime})
			require.NoError(t, err)
			require.Len(t, shardedReqs, tc.wantTotalShards)

			require.Equal(t, "/querier?mode=ingesters", shardedReqs[0].HTTPRequest().RequestURI)
			for i := 1; i < len(shardedReqs); i++ {
				uri := shardedReqs[i].HTTPRequest().RequestURI
				require.Contains(t, uri, "mode=blocks", "shard %d should be a block shard", i)
			}
		})
	}
}

// TestBlocksPerShardRespectsMaxOutstanding verifies that the number of block shards is
// capped so that total jobs never exceed maxOutstandingPerTenant.
func TestBlocksPerShardRespectsMaxOutstanding(t *testing.T) {
	tests := []struct {
		name                  string
		numBlocks             int
		blocksPerShard        uint
		maxDynamicBlockShards int // 0 = uncapped
		externalEnabled       bool
		wantTotalShards       int
	}{
		{
			name:                  "cap not reached",
			numBlocks:             10,
			blocksPerShard:        1,
			maxDynamicBlockShards: 19, // maxOutstandingPerTenant=20 minus 1 ingester
			wantTotalShards:       11, // 1 ingester + 10 block shards
		},
		{
			name:                  "cap exactly reached",
			numBlocks:             10,
			blocksPerShard:        1,
			maxDynamicBlockShards: 10, // maxOutstandingPerTenant=11 minus 1 ingester
			wantTotalShards:       11, // 1 ingester + 10 block shards
		},
		{
			name:                  "cap exceeded – block shards trimmed",
			numBlocks:             100,
			blocksPerShard:        1,
			maxDynamicBlockShards: 10, // maxOutstandingPerTenant=11 minus 1 ingester
			wantTotalShards:       11, // 1 ingester + 10 block shards (capped)
		},
		{
			name:                  "external enabled reduces available block shards",
			numBlocks:             100,
			blocksPerShard:        1,
			externalEnabled:       true,
			maxDynamicBlockShards: 9,  // maxOutstandingPerTenant=11 minus 1 ingester minus 1 external
			wantTotalShards:       11, // 1 ingester + 1 external + 9 block shards (capped)
		},
		{
			name:                  "zero maxDynamicBlockShards disables cap",
			numBlocks:             100,
			blocksPerShard:        1,
			maxDynamicBlockShards: 0,
			wantTotalShards:       101, // 1 ingester + 100 block shards (uncapped)
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			metas := make([]*backend.BlockMeta, tc.numBlocks)
			for i := range metas {
				metas[i] = &backend.BlockMeta{}
			}

			sharder := &asyncTraceSharder{
				cfg: &TraceByIDConfig{
					QueryShards:     100,
					BlocksPerShard:  tc.blocksPerShard,
					ExternalEnabled: tc.externalEnabled,
				},
				reader:                &mockReader{metas: metas},
				blockBoundaries:       blockboundary.CreateBlockBoundaries(99),
				maxDynamicBlockShards: tc.maxDynamicBlockShards,
			}

			ctx := user.InjectOrgID(context.Background(), "test-tenant")
			req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

			shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
			require.NoError(t, err)
			require.Len(t, shardedReqs, tc.wantTotalShards)
		})
	}
}

// TestBlocksPerShardFallsBackToQueryShards verifies that when blocks_per_shard == 0
// the sharder behaves identically to the legacy query_shards path.
func TestBlocksPerShardFallsBackToQueryShards(t *testing.T) {
	queryShards := 3
	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards:    queryShards,
			BlocksPerShard: 0, // disabled – should fall back to QueryShards
		},
		reader:          &mockReader{},
		blockBoundaries: blockboundary.CreateBlockBoundaries(queryShards - 1),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, queryShards)

	require.Equal(t, "/querier?mode=ingesters", shardedReqs[0].HTTPRequest().RequestURI)
	for i := 1; i < queryShards; i++ {
		uri := shardedReqs[i].HTTPRequest().RequestURI
		require.Contains(t, uri, "mode=blocks")
	}
}

// TestBuildShardedRequestsAttachesBlocks verifies that each block shard carries the blocks in its id range.
func TestBuildShardedRequestsAttachesBlocks(t *testing.T) {
	queryShards := 5
	metas := []*backend.BlockMeta{
		{BlockID: backend.MustParse("f0000000-0000-0000-0000-000000000000")},
		{BlockID: backend.MustParse("10000000-0000-0000-0000-000000000000")},
		{BlockID: backend.MustParse("51000000-0000-0000-0000-000000000000")},
		{BlockID: backend.MustParse("50000000-0000-0000-0000-000000000000")},
	}

	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards: queryShards,
		},
		reader:          &mockReader{metas: metas},
		blockBoundaries: blockboundary.CreateBlockBoundaries(queryShards - 1),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, queryShards)

	// nil is no blocks param, empty is an explicit empty list
	expected := [][]string{
		nil, // ingesters
		{"10000000-0000-0000-0000-000000000000"},
		{"50000000-0000-0000-0000-000000000000", "51000000-0000-0000-0000-000000000000"},
		{},
		{"f0000000-0000-0000-0000-000000000000"},
	}
	for i, r := range shardedReqs {
		traceByIDReq, err := api.ParseTraceByIDRequest(r.HTTPRequest())
		require.NoError(t, err)
		var blocks []*backend.BlockMeta
		if traceByIDReq.Blocks != nil {
			blocks, err = backend.MetasFromTraceByIDBlocks(traceByIDReq.Blocks, "blerg")
			require.NoError(t, err)
		}

		var ids []string
		if blocks != nil {
			ids = []string{}
		}
		for _, b := range blocks {
			ids = append(ids, b.BlockID.String())
		}
		require.Equal(t, expected[i], ids, "shard %d", i)
	}
}

func TestBuildShardedRequestsIgnoresCallerParams(t *testing.T) {
	queryShards := 3
	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards: queryShards,
		},
		reader:          &mockReader{},
		blockBoundaries: blockboundary.CreateBlockBoundaries(queryShards - 1),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/?mode=ingesters&blockStart=00000000000000000000000000000000&blockEnd=ffffffffffffffffffffffffffffffff&"+api.BlocksKey+"=callerblocks", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, queryShards)

	// queriers read the first value of a param, so a caller's value must never reach a job
	for i, r := range shardedReqs {
		q := r.HTTPRequest().URL.Query()
		require.Len(t, q[api.QueryModeKey], 1, "shard %d", i)
		require.NotContains(t, r.HTTPRequest().RequestURI, "callerblocks", "shard %d", i)
		if i > 0 {
			require.Equal(t, api.QueryModeBlocks, q.Get(api.QueryModeKey), "shard %d", i)
			require.Len(t, q[api.BlockStartKey], 1, "shard %d", i)
		}
	}
}

func TestBuildShardedRequestsWithoutBlockShards(t *testing.T) {
	// query_shards 2 with the external job leaves no block shards
	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards:     2,
			ExternalEnabled: true,
		},
		reader:          &mockReader{},
		blockBoundaries: blockboundary.CreateBlockBoundaries(0),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, 2)
}

func TestBlocksInRange(t *testing.T) {
	id := func(s string) []byte {
		u := backend.MustParse(s)
		return u[:]
	}
	blocks := []*backend.BlockMeta{
		{BlockID: backend.MustParse("10000000-0000-0000-0000-000000000000")},
		{BlockID: backend.MustParse("40000000-0000-0000-0000-000000000000")},
		{BlockID: backend.MustParse("80000000-0000-0000-0000-000000000000")},
	}

	tests := []struct {
		name       string
		start, end []byte
		expected   []*backend.BlockMeta
	}{
		{name: "start and end are inclusive", start: id("40000000-0000-0000-0000-000000000000"), end: id("80000000-0000-0000-0000-000000000000"), expected: blocks[1:3]},
		{name: "all", start: id("00000000-0000-0000-0000-000000000000"), end: id("ffffffff-ffff-ffff-ffff-ffffffffffff"), expected: blocks},
		{name: "none", start: id("81000000-0000-0000-0000-000000000000"), end: id("ffffffff-ffff-ffff-ffff-ffffffffffff"), expected: []*backend.BlockMeta{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, blocksInRange(blocks, tc.start, tc.end))
		})
	}
}

func TestBlocksPerShardCountsRecentlyCompactedBlocks(t *testing.T) {
	sharder := &asyncTraceSharder{
		cfg: &TraceByIDConfig{
			QueryShards:    100,
			BlocksPerShard: 1,
		},
		reader: &mockReader{
			metas:          []*backend.BlockMeta{{BlockID: backend.NewUUID()}},
			compactedMetas: []*backend.BlockMeta{{BlockID: backend.NewUUID()}, {BlockID: backend.NewUUID()}},
		},
		blockBoundaries: blockboundary.CreateBlockBoundaries(99),
	}

	ctx := user.InjectOrgID(context.Background(), "blerg")
	req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

	// the jobs carry the compacted blocks too, so they count toward the shard size
	shardedReqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
	require.NoError(t, err)
	require.Len(t, shardedReqs, 4) // 1 ingester + 3 block shards
}

func TestBuildShardedRequestsCost(t *testing.T) {
	var (
		lowBlock  = &backend.BlockMeta{BlockID: backend.MustParse("00000000-0000-0000-0000-000000000001")}
		highBlock = &backend.BlockMeta{BlockID: backend.MustParse("ffffffff-ffff-ffff-ffff-fffffffffffe")}
		ingester  = jobcost.Cost{Kind: jobcost.KindLiveStore, Estimate: 1000}
	)

	// trace by id jobs are estimated at 128 KiB per block
	const bytesPerBlock = 128 * 1024

	tcs := []struct {
		name     string
		external bool
		blocks   []*backend.BlockMeta
		expected []jobcost.Cost
	}{
		{
			name:   "blocks in both block jobs",
			blocks: []*backend.BlockMeta{lowBlock, highBlock, highBlock},
			expected: []jobcost.Cost{
				ingester,
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 1, Estimate: bytesPerBlock},
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 2, Estimate: 2 * bytesPerBlock},
			},
		},
		{
			name:   "block job without blocks",
			blocks: []*backend.BlockMeta{lowBlock},
			expected: []jobcost.Cost{
				ingester,
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 1, Estimate: bytesPerBlock},
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial},
			},
		},
		{
			name:     "the external job has no cost",
			external: true,
			blocks:   []*backend.BlockMeta{lowBlock, highBlock},
			expected: []jobcost.Cost{
				ingester,
				{},
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 1, Estimate: bytesPerBlock},
				{Kind: jobcost.KindBlock, Source: jobcost.SourceInitial, Base: 1, Estimate: bytesPerBlock},
			},
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			// ingester job, optional external job and 2 block jobs
			queryShards := 3
			if tc.external {
				queryShards = 4
			}

			sharder := &asyncTraceSharder{
				cfg:             &TraceByIDConfig{QueryShards: queryShards, ExternalEnabled: tc.external},
				reader:          &mockReader{metas: tc.blocks},
				blockBoundaries: blockboundary.CreateBlockBoundaries(2),
				estimator:       newTestEstimator(),
			}

			ctx := user.InjectOrgID(context.Background(), "blerg")
			req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)

			reqs, err := sharder.buildShardedRequests(pipeline.NewHTTPRequest(req), &tempopb.TraceByIDRequest{})
			require.NoError(t, err)

			actual := make([]jobcost.Cost, 0, len(reqs))
			for _, r := range reqs {
				actual = append(actual, r.Cost())
			}
			require.Equal(t, tc.expected, actual)
		})
	}
}

func TestBlockIDRange(t *testing.T) {
	block := func(last byte) *backend.BlockMeta {
		return &backend.BlockMeta{BlockID: backend.UUID{15: last}}
	}

	minID, maxID := blockIDRange([]*backend.BlockMeta{block(5), block(2), block(9), block(4)})
	require.Equal(t, block(2).BlockID[:], minID)
	require.Equal(t, block(9).BlockID[:], maxID)
}

func TestLazyBlocksPerJob(t *testing.T) {
	tcs := []struct {
		blocks, maxShards, want int
	}{
		{blocks: 0, want: 0},
		{blocks: 30, want: 30},
		{blocks: 31, want: 16},
		{blocks: 61, want: 21},
		{blocks: 100, maxShards: 2, want: 50},
	}

	for _, tc := range tcs {
		t.Run(fmt.Sprintf("blocks=%d max=%d", tc.blocks, tc.maxShards), func(t *testing.T) {
			s := asyncTraceSharder{cfg: &TraceByIDConfig{BlocksPerShard: 30}, maxDynamicBlockShards: tc.maxShards}
			require.Equal(t, tc.want, s.lazyBlocksPerJob(tc.blocks))
		})
	}
}
