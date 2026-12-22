package frontend

import (
	"bytes"
	"encoding/hex"
	"math"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/go-kit/log" //nolint:all //deprecated
	"github.com/grafana/tempo/v3/modules/frontend/combiner"
	"github.com/grafana/tempo/v3/modules/frontend/jobcost"
	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/querier"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/blockboundary"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/validation"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	minQueryShards = 2
	maxQueryShards = 100_000
)

type asyncTraceSharder struct {
	next                  pipeline.AsyncRoundTripper[combiner.PipelineResponse]
	cfg                   *TraceByIDConfig
	reader                tempodb.Reader
	logger                log.Logger
	blockBoundaries       [][]byte
	jobsPerQuery          *prometheus.HistogramVec
	maxDynamicBlockShards int // 0 means uncapped
	estimator             *jobcost.Estimator
	lazyMetrics           *lazyMetrics
	now                   func() time.Time
}

func newAsyncTraceIDSharder(cfg *TraceByIDConfig, maxOutstandingPerTenant int, reader tempodb.Reader, jobsPerQuery *prometheus.HistogramVec, lazyMetrics *lazyMetrics, estimator *jobcost.Estimator, logger log.Logger) pipeline.AsyncMiddleware[combiner.PipelineResponse] {
	return pipeline.AsyncMiddlewareFunc[combiner.PipelineResponse](func(next pipeline.AsyncRoundTripper[combiner.PipelineResponse]) pipeline.AsyncRoundTripper[combiner.PipelineResponse] {
		// Fixed jobs that are always emitted: 1 ingester (+ 1 external when enabled).
		fixedJobs := 1
		if cfg.ExternalEnabled {
			fixedJobs++
		}

		// Pre-computed boundaries for the query_shards path (used when blocks_per_shard isn't configured).
		fixedBlockShards := cfg.QueryShards - fixedJobs
		blockBoundaries := blockboundary.CreateBlockBoundaries(fixedBlockShards)

		// Set the maximum for the dynamic blocks_per_shard path, which can never exceed
		// the max number of jobs per tenant (minus the fixed jobs).
		maxDynamicBlockShards := 0
		if maxOutstandingPerTenant > 0 {
			maxDynamicBlockShards = maxOutstandingPerTenant - fixedJobs
		}

		return asyncTraceSharder{
			next:                  next,
			cfg:                   cfg,
			reader:                reader,
			logger:                logger,
			blockBoundaries:       blockBoundaries,
			jobsPerQuery:          jobsPerQuery,
			maxDynamicBlockShards: maxDynamicBlockShards,
			estimator:             estimator,
			lazyMetrics:           lazyMetrics,
			now:                   time.Now,
		}
	})
}

// RoundTrip implements http.RoundTripper
func (s asyncTraceSharder) RoundTrip(pipelineRequest pipeline.Request) (pipeline.Responses[combiner.PipelineResponse], error) {
	ctx, span := tracer.Start(pipelineRequest.Context(), "frontend.ShardQuery")
	defer span.End()
	pipelineRequest.SetContext(ctx)

	traceByIDReq, err := api.ParseTraceByIDRequest(pipelineRequest.HTTPRequest())
	if err != nil {
		return pipeline.NewBadRequest(err), nil
	}

	if s.lazySearch(pipelineRequest) {
		return s.lazyRoundTrip(pipelineRequest, traceByIDReq)
	}

	reqs, err := s.buildShardedRequests(pipelineRequest, traceByIDReq)
	if err != nil {
		return nil, err
	}

	shards := len(reqs)
	s.jobsPerQuery.WithLabelValues(traceByIDOp).Observe(float64(shards))

	// execute requests
	concurrentShards := uint(shards)
	// if concurrent shards is set, respect that value
	if s.cfg.ConcurrentShards > 0 {
		concurrentShards = uint(s.cfg.ConcurrentShards)
	}

	// concurrent_shards greater than totalShards should not be allowed because it would create
	// more goroutines than the jobs to send to queriers.
	if concurrentShards > uint(shards) {
		concurrentShards = uint(shards)
	}

	return pipeline.NewAsyncSharderFunc(ctx, int(concurrentShards), len(reqs), func(i int) pipeline.Request {
		pipelineReq := reqs[i]
		return pipelineReq
	}, s.next), nil
}

// lazySearch reports whether the blocks of the request are searched lazily. A request with start or
// end is always searched in full, even if its mode ignores the range, like mode=ingesters.
func (s asyncTraceSharder) lazySearch(req pipeline.Request) bool {
	if !s.cfg.LazySearch.Enabled || fullTraceByIDSearchRequested(req.Context()) {
		return false
	}

	query := req.HTTPRequest().URL.Query()
	return !query.Has("start") && !query.Has("end")
}

// lazyRoundTrip searches the blocks wave by wave, see lazyTraceIDPlanner.
func (s asyncTraceSharder) lazyRoundTrip(parent pipeline.Request, traceByIDReq *tempopb.TraceByIDRequest) (pipeline.Responses[combiner.PipelineResponse], error) {
	userID, err := validation.ExtractValidTenantID(parent.Context())
	if err != nil {
		return nil, err
	}

	// ends when the planner is done, the sharder returns long before
	ctx, span := tracer.Start(parent.Context(), "frontend.LazyTraceByID")

	now := s.now()
	blocks := s.reader.TraceByIDBlockMetas(ctx, userID, time.Time{}, time.Time{})
	if len(blocks) > 0 {
		startJobCostQuery(parent.Context(), s.estimator, userID, jobcost.OpTraceByID)
	}
	planner := newLazyTraceIDPlanner(s.cfg.LazySearch, now, blocks)
	planner.metrics = s.lazyMetrics
	planner.jobsPerQuery = s.jobsPerQuery.WithLabelValues(traceByIDOp)
	planner.span = span
	planner.buildLive = func() ([]pipeline.Request, error) {
		req, err := s.ingesterRequest(parent, userID)
		if err != nil {
			return nil, err
		}
		req.SetResponseData(lazyJob{oldestStart: now})
		reqs := []pipeline.Request{req}

		if s.cfg.ExternalEnabled {
			req, err = s.externalRequest(parent, userID, traceByIDReq)
			if err != nil {
				return nil, err
			}
			req.SetResponseData(lazyJob{external: true})
			reqs = append(reqs, req)
		}
		return reqs, nil
	}
	planner.buildBlocks = func(blocks []*backend.BlockMeta) (pipeline.Request, error) {
		// The range is for queriers that poll the blocklist and ignore the blocks. They search all
		// of their blocks within it, so it is as narrow as the blocks allow.
		minID, maxID := blockIDRange(blocks)
		req, err := s.blockRequest(parent, userID, traceByIDReq, minID, maxID, blocks)
		if err != nil {
			return nil, err
		}
		req.SetResponseData(lazyJobFromBlocks(blocks))
		return req, nil
	}
	planner.blocksPerJob = func(n int) int {
		perJob := int(s.cfg.BlocksPerShard)
		// never exceed the max queue depth, a job with more blocks is better than a failed query
		if s.maxDynamicBlockShards > 0 && (n+perJob-1)/perJob > s.maxDynamicBlockShards {
			perJob = (n + s.maxDynamicBlockShards - 1) / s.maxDynamicBlockShards
		}
		return perJob
	}

	return pipeline.NewAsyncWaves(ctx, s.cfg.ConcurrentShards, planner, s.next), nil
}

// blockIDRange returns the smallest and the largest id of the blocks.
func blockIDRange(blocks []*backend.BlockMeta) (minID, maxID []byte) {
	for _, b := range blocks {
		id := b.BlockID[:]
		if minID == nil || bytes.Compare(id, minID) < 0 {
			minID = id
		}
		if maxID == nil || bytes.Compare(id, maxID) > 0 {
			maxID = id
		}
	}
	return minID, maxID
}

// blockBoundariesForTenant returns the block boundaries to use when building sharded requests.
//
// When cfg.BlocksPerShard > 0 the number of block shards is derived dynamically from
// the number of blocks the jobs will carry: numBlockShards = ceil(numBlocks / BlocksPerShard).
// Otherwise the pre-computed boundaries (based on QueryShards) are returned unchanged.
func (s *asyncTraceSharder) blockBoundariesForTenant(numBlocks int) [][]byte {
	if s.cfg.BlocksPerShard == 0 {
		return s.blockBoundaries
	}

	numBlockShards := int(math.Ceil(float64(numBlocks) / float64(s.cfg.BlocksPerShard)))

	// Always ensure at least one job is created.
	// Older queriers ignore the blocks and search their own blocklist, so they still need a block job.
	// TODO: remove with querier blocklist polling, then zero blocks can mean zero block jobs
	if numBlockShards < 1 {
		numBlockShards = 1
	}

	// Never exceed the max queue depth (0 means uncapped).
	// It is better to run with sub-optimal sharding, than exceed the max queue depth and fail.
	if s.maxDynamicBlockShards > 0 && numBlockShards > s.maxDynamicBlockShards {
		numBlockShards = s.maxDynamicBlockShards
	}

	return blockboundary.CreateBlockBoundaries(numBlockShards)
}

// buildShardedRequests returns a slice of requests sharded on block boundaries.
// The boundaries come from blockBoundariesForTenant, sized from the blocks the jobs carry.
func (s *asyncTraceSharder) buildShardedRequests(parent pipeline.Request, traceByIDReq *tempopb.TraceByIDRequest) ([]pipeline.Request, error) {
	userID, err := validation.ExtractValidTenantID(parent.Context())
	if err != nil {
		return nil, err
	}

	// sorted by block id so each shard's blocks are one contiguous range
	blocks := s.reader.TraceByIDBlockMetas(parent.Context(), userID, traceByIDReq.Start, traceByIDReq.End)
	slices.SortFunc(blocks, func(a, b *backend.BlockMeta) int {
		return bytes.Compare(a.BlockID[:], b.BlockID[:])
	})
	if len(blocks) > 0 {
		startJobCostQuery(parent.Context(), s.estimator, userID, jobcost.OpTraceByID)
	}

	// shards are sized from the blocks the jobs carry, including recently compacted ones
	blockBoundaries := s.blockBoundariesForTenant(len(blocks))

	reqs := make([]pipeline.Request, 0, len(blockBoundaries))

	// Job 0: ingester job
	req, err := s.ingesterRequest(parent, userID)
	if err != nil {
		return nil, err
	}
	reqs = append(reqs, req)

	// Job 1: external job (if enabled)
	if s.cfg.ExternalEnabled {
		req, err = s.externalRequest(parent, userID, traceByIDReq)
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, req)
	}

	// Jobs 2 to N-1: block queries
	// When external is enabled, we have N-2 block shards
	// When external is disabled, we have N-1 block shards
	// blockBoundaries has length equal to numBlockShards+1, and we create shards between adjacent boundaries
	for i := 1; i < len(blockBoundaries); i++ {
		// TODO: remove with querier blocklist polling, then skip shards with no blocks
		req, err = s.blockRequest(parent, userID, traceByIDReq, blockBoundaries[i-1], blockBoundaries[i], blocksInRange(blocks, blockBoundaries[i-1], blockBoundaries[i]))
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, req)
	}

	return reqs, nil
}

// ingesterRequest builds the job that searches the live-stores.
func (s *asyncTraceSharder) ingesterRequest(parent pipeline.Request, userID string) (pipeline.Request, error) {
	req, err := cloneRequestforQueriers(parent, userID, func(r *http.Request) (*http.Request, error) {
		return api.BuildTraceByIDRequest(r, &tempopb.TraceByIDRequest{
			QueryMode: querier.QueryModeIngesters,
		})
	})
	if err != nil {
		return nil, err
	}
	req.SetCost(s.estimator.LiveStore())
	return req, nil
}

// externalRequest builds the job that searches the external backend.
func (s *asyncTraceSharder) externalRequest(parent pipeline.Request, userID string, traceByIDReq *tempopb.TraceByIDRequest) (pipeline.Request, error) {
	return cloneRequestforQueriers(parent, userID, func(r *http.Request) (*http.Request, error) {
		return api.BuildTraceByIDRequest(r, &tempopb.TraceByIDRequest{
			QueryMode: querier.QueryModeExternal,
			Start:     traceByIDReq.Start,
			End:       traceByIDReq.End,
		})
	})
}

// blockRequest builds the job that searches the given blocks. Queriers that poll the blocklist
// ignore the blocks and search their own blocks between blockStart and blockEnd instead.
func (s *asyncTraceSharder) blockRequest(parent pipeline.Request, userID string, traceByIDReq *tempopb.TraceByIDRequest, blockStart, blockEnd []byte, blocks []*backend.BlockMeta) (pipeline.Request, error) {
	shardBlocks := backend.TraceByIDBlocksFromMetas(blocks)

	req, err := cloneRequestforQueriers(parent, userID, func(r *http.Request) (*http.Request, error) {
		return api.BuildTraceByIDRequest(r, &tempopb.TraceByIDRequest{
			QueryMode:  querier.QueryModeBlocks,
			BlockStart: hex.EncodeToString(blockStart),
			BlockEnd:   hex.EncodeToString(blockEnd),
			Start:      traceByIDReq.Start,
			End:        traceByIDReq.End,
			Blocks:     shardBlocks,
		})
	})
	if err != nil {
		return nil, err
	}
	req.SetCost(s.estimator.Block(userID, jobcost.OpTraceByID, uint64(len(shardBlocks.Blocks))))
	return req, nil
}

// blocksInRange needs blocks sorted by id and matches includeBlock's inclusive bounds.
func blocksInRange(blocks []*backend.BlockMeta, start, end []byte) []*backend.BlockMeta {
	lo := sort.Search(len(blocks), func(i int) bool { return bytes.Compare(blocks[i].BlockID[:], start) >= 0 })
	hi := sort.Search(len(blocks), func(i int) bool { return bytes.Compare(blocks[i].BlockID[:], end) > 0 })
	return blocks[lo:hi]
}
