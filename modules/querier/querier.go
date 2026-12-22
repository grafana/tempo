package querier

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/go-kit/log/level"
	httpgrpc_server "github.com/grafana/dskit/httpgrpc/server"
	"github.com/grafana/dskit/ring"
	ring_client "github.com/grafana/dskit/ring/client"
	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	livestore_client "github.com/grafana/tempo/v3/modules/livestore/client"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/modules/querier/external"
	"github.com/grafana/tempo/v3/modules/querier/worker"
	"github.com/grafana/tempo/v3/modules/storage"
	"github.com/grafana/tempo/v3/pkg/api"
	"github.com/grafana/tempo/v3/pkg/collector"
	"github.com/grafana/tempo/v3/pkg/model/trace"
	"github.com/grafana/tempo/v3/pkg/search"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/traceql"
	"github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/pkg/validation"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

var tracer = otel.Tracer("modules/querier")

var metricMetricsLiveStoreClients = promauto.NewGauge(prometheus.GaugeOpts{
	Namespace: "tempo",
	Name:      "querier_livestore_clients",
	Help:      "The current number of livestore clients.",
})

// metricBackendProcessingDuration times how long the querier spends processing
// backend blocks (vs recent live-store data), by operation and tenant.
var metricBackendProcessingDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
	Namespace:                       "tempo",
	Name:                            "querier_backend_processing_duration_seconds",
	Help:                            "Time the querier spends processing backend blocks (object-store scan + interleaved I/O), by operation and tenant. Excludes recent (live-store) data.",
	Buckets:                         prometheus.ExponentialBuckets(0.005, 4, 6),
	NativeHistogramBucketFactor:     1.1,
	NativeHistogramMaxBucketNumber:  100,
	NativeHistogramMinResetDuration: time.Hour,
}, []string{"operation", "tenant"})

func observeBackendProcessing(operation, tenant string, start time.Time) {
	metricBackendProcessingDuration.WithLabelValues(operation, tenant).Observe(time.Since(start).Seconds())
}

type (
	forEachFn        func(ctx context.Context, client tempopb.QuerierClient) (any, error)
	forEachMetricsFn func(ctx context.Context, client tempopb.MetricsClient) (any, error)
)

// Querier handlers queries.
type Querier struct {
	services.Service

	cfg Config

	liveStorePool *ring_client.Pool
	partitionRing *ring.PartitionInstanceRing

	engine *traceql.Engine
	store  storage.Store
	limits overrides.Interface

	externalClient *external.Client

	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher
}

// New makes a new Querier.
//
// Recent data is queried via the partition ring.
func New(
	cfg Config,

	liveStoreRing ring.ReadRing,
	liveStoreClientConfig livestore_client.Config,
	partitionRing *ring.PartitionInstanceRing,

	queryExternal bool,
	store storage.Store,
	limits overrides.Interface,
) (*Querier, error) {
	var liveStoreClientFactory ring_client.PoolAddrFunc = func(addr string) (ring_client.PoolClient, error) {
		return livestore_client.New(addr, liveStoreClientConfig)
	}

	q := &Querier{
		cfg:           cfg,
		partitionRing: partitionRing,
		liveStorePool: ring_client.NewPool("querier_to_livestore_pool",
			liveStoreClientConfig.PoolConfig,
			ring_client.NewRingServiceDiscovery(liveStoreRing),
			liveStoreClientFactory,
			metricMetricsLiveStoreClients,
			log.Logger),
		engine: traceql.NewEngine(),
		store:  store,
		limits: limits,
	}

	if queryExternal {
		// Cap external reads at the gRPC send ceiling: a larger response cannot be returned to the frontend.
		externalClient, err := external.NewClient(cfg.TraceByID.External.Endpoint, cfg.TraceByID.External.Timeout, cfg.Worker.GRPCClientConfig.MaxSendMsgSize)
		if err != nil {
			return nil, fmt.Errorf("failed to create external client: %w", err)
		}
		q.externalClient = externalClient
	}

	q.Service = services.NewBasicService(q.starting, q.running, q.stopping)
	return q, nil
}

func (q *Querier) CreateAndRegisterWorker(handler http.Handler) error {
	q.cfg.Worker.MaxConcurrentRequests = q.cfg.MaxConcurrentQueries
	worker, err := worker.NewQuerierWorker(
		q.cfg.Worker,
		httpgrpc_server.NewServer(handler),
		log.Logger,
		nil,
	)
	if err != nil {
		return fmt.Errorf("failed to create frontend worker: %w", err)
	}

	subservices := []services.Service{worker, q.liveStorePool}
	err = q.RegisterSubservices(subservices...)
	if err != nil {
		return fmt.Errorf("failed to register live-store pool sub-service: %w", err)
	}

	return nil
}

func (q *Querier) RegisterSubservices(s ...services.Service) error {
	var err error
	q.subservices, err = services.NewManager(s...)
	q.subservicesWatcher = services.NewFailureWatcher()
	q.subservicesWatcher.WatchManager(q.subservices)
	return err
}

func (q *Querier) starting(ctx context.Context) error {
	if q.subservices != nil {
		err := services.StartManagerAndAwaitHealthy(ctx, q.subservices)
		if err != nil {
			return fmt.Errorf("failed to start subservices: %w", err)
		}
	}

	return nil
}

func (q *Querier) running(ctx context.Context) error {
	if q.subservices != nil {
		select {
		case <-ctx.Done():
			return nil
		case err := <-q.subservicesWatcher.Chan():
			return fmt.Errorf("subservices failed: %w", err)
		}
	} else {
		<-ctx.Done()
	}
	return nil
}

func (q *Querier) stopping(_ error) error {
	if q.subservices != nil {
		return services.StopManagerAndAwaitStopped(context.Background(), q.subservices)
	}
	return nil
}

// ErrTraceByIDBlocksRequired fails a job with no blocks, because a querier without a blocklist would miss every backend trace.
var ErrTraceByIDBlocksRequired = errors.New("query-frontend must send the blocks to search when querier blocklist polling is disabled")

// FindTraceByID implements tempopb.Querier.
func (q *Querier) FindTraceByID(ctx context.Context, req *tempopb.TraceByIDRequest) (resp *tempopb.TraceByIDResponse, err error) {
	if !validation.ValidTraceID(req.TraceID) {
		return nil, errors.New("invalid trace id")
	}

	ctx, span, userID, err := startTraceByIDSpan(ctx, "Querier.FindTraceByID", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.FindTraceByID: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	// TODO: remove with querier blocklist polling, then always require blocks for blocks and all modes
	if req.Blocks == nil && !q.cfg.BlocklistPolling && (req.QueryMode == QueryModeBlocks || req.QueryMode == QueryModeAll) {
		return nil, ErrTraceByIDBlocksRequired
	}

	maxBytes := q.limits.MaxBytesPerTrace(userID)
	combiner := trace.NewCombiner(maxBytes, req.AllowPartialTrace)
	metrics := &tempopb.TraceByIDMetrics{}

	if req.QueryMode == QueryModeIngesters || req.QueryMode == QueryModeAll {
		// Get responses from all live stores in parallel.
		span.AddEvent("searching live-stores")
		forEach := func(funcCtx context.Context, client tempopb.QuerierClient) (any, error) {
			return client.FindTraceByID(funcCtx, req)
		}
		partialTraces, err := q.forLiveStoreRing(ctx, forEach)
		if err != nil {
			return nil, fmt.Errorf("error querying live-stores in Querier.FindTraceByID: %w", err)
		}

		found, spanCountTotal, traceCountTotal, err := combineLiveStoreResponses(partialTraces, combiner, metrics)
		if err != nil {
			return nil, fmt.Errorf("error combining live-store results in Querier.FindTraceByID: %w", err)
		}

		span.AddEvent("done searching live-stores", oteltrace.WithAttributes(
			attribute.Bool("found", found),
			attribute.Int64("combinedSpans", spanCountTotal),
			attribute.Int64("combinedTraces", traceCountTotal),
		))
	}

	if req.QueryMode == QueryModeBlocks || req.QueryMode == QueryModeAll {
		span.AddEvent("searching store", oteltrace.WithAttributes(
			attribute.String("timeStart", req.Start.String()),
			attribute.String("timeEnd", req.End.String()),
		))

		opts := common.DefaultSearchOptionsWithMaxBytes(maxBytes)

		findStart := time.Now()
		partialTraces, blockErrs, err := q.store.Find(ctx, userID, req, opts)
		observeBackendProcessing(api.OpTraceByID, userID, findStart)
		if err != nil {
			return nil, fmt.Errorf("error querying store in Querier.FindTraceByID: %w", err)
		}

		if len(blockErrs) > 0 {
			return nil, errors.Join(blockErrs...)
		}

		// blocks without the trace respond with metrics only
		foundPartialTraces := 0
		for _, partialTrace := range partialTraces {
			if partialTrace == nil {
				continue
			}
			if partialTrace.Trace != nil {
				foundPartialTraces++
			}
			_, err = combiner.Consume(partialTrace.Trace)
			if err != nil {
				return nil, err
			}
			tempopb.MergeTraceByIDMetrics(metrics, partialTrace.Metrics)
		}

		span.AddEvent("done searching store", oteltrace.WithAttributes(
			attribute.Int("foundPartialTraces", foundPartialTraces),
			attribute.Int("blockResponses", len(partialTraces)),
		))
	}

	if q.externalClient != nil {
		if req.QueryMode == QueryModeExternal || req.QueryMode == QueryModeAll {
			span.AddEvent("searching external", oteltrace.WithAttributes(
				attribute.String("traceID", hex.EncodeToString(req.TraceID)),
				attribute.String("timeStart", req.Start.String()),
				attribute.String("timeEnd", req.End.String()),
			))
			externalResp, err := q.externalClient.TraceByID(ctx, userID, req.TraceID, req.Start, req.End)
			if err != nil {
				return nil, fmt.Errorf("error querying external in Querier.FindTraceByID: %w", err)
			}
			span.AddEvent("done searching external", oteltrace.WithAttributes(
				attribute.Int("spansFound", countSpans(externalResp.Trace)),
			))
			_, err = combiner.Consume(externalResp.Trace)
			if err != nil {
				return nil, err
			}
		}
	} else if req.QueryMode == QueryModeExternal {
		return nil, fmt.Errorf("external mode is not enabled")
	}

	completeTrace, _ := combiner.Result()
	resp = &tempopb.TraceByIDResponse{
		Trace:   completeTrace,
		Metrics: metrics,
	}

	if combiner.IsPartialTrace() {
		resp.Status = tempopb.PartialStatus_PARTIAL
		resp.Message = fmt.Sprintf("Trace exceeds maximum size of %d bytes, a partial trace is returned", maxBytes)
	}

	return resp, nil
}

// combineLiveStoreResponses consumes the traces returned by the live-stores into combiner and
// merges their metrics into metrics. Metrics are merged for every response, including those
// without a trace, because the live-stores also report the bytes read while looking for it.
func combineLiveStoreResponses(partialTraces []any, combiner *trace.Combiner, metrics *tempopb.TraceByIDMetrics) (found bool, spanCountTotal, traceCountTotal int64, err error) {
	for _, partialTrace := range partialTraces {
		resp := partialTrace.(*tempopb.TraceByIDResponse)
		tempopb.MergeTraceByIDMetrics(metrics, resp.GetMetrics())

		if resp.GetTrace() == nil {
			continue
		}

		found = true

		spanCount, err := combiner.Consume(resp.Trace)
		if err != nil {
			return found, spanCountTotal, traceCountTotal, err
		}

		spanCountTotal += int64(spanCount)
		traceCountTotal++
	}

	return found, spanCountTotal, traceCountTotal, nil
}

// forLiveStoreRing runs f, in parallel, for instances selected from the live-store ring.
func (q *Querier) forLiveStoreRing(ctx context.Context, f forEachFn) ([]any, error) {
	if ctx.Err() != nil {
		_ = level.Debug(log.Logger).Log("forLiveStoreRing context error", "ctx.Err()", ctx.Err().Error())
		return nil, ctx.Err()
	}

	ctx, span := tracer.Start(ctx, "Querier.forLiveStoreRing")
	defer span.End()

	if q.partitionRing == nil {
		return nil, errors.New("forLiveStoreRing: partition ring is not configured")
	}

	rs, err := q.liveStoreReplicationSets(time.Now())
	if err != nil {
		return nil, fmt.Errorf("error finding partition ring replicas: %w", err)
	}
	return forPartitionRingReplicaSets(ctx, q, rs, f)
}

// forLiveStoreMetricsRing runs f, in parallel, for instances selected from the live-store ring.
func (q *Querier) forLiveStoreMetricsRing(ctx context.Context, f forEachMetricsFn) ([]any, error) {
	if ctx.Err() != nil {
		_ = level.Debug(log.Logger).Log("forLiveStoreMetricsRing context error", "ctx.Err()", ctx.Err().Error())
		return nil, ctx.Err()
	}

	ctx, span := tracer.Start(ctx, "Querier.forLiveStoreMetricsRing")
	defer span.End()

	if q.partitionRing == nil {
		return nil, errors.New("forLiveStoreMetricsRing: partition ring is not configured")
	}
	rs, err := q.liveStoreReplicationSets(time.Now())
	if err != nil {
		return nil, fmt.Errorf("error finding partition ring replicas: %w", err)
	}
	return forPartitionRingReplicaSets(ctx, q, rs, f)
}

func (q *Querier) SearchRecent(ctx context.Context, req *tempopb.SearchRequest) (resp *tempopb.SearchResponse, err error) {
	ctx, span, _, err := startSearchRequestSpan(ctx, "Querier.SearchRecent", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchRecent: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	results, err := q.forLiveStoreRing(ctx, func(ctx context.Context, client tempopb.QuerierClient) (any, error) {
		return client.SearchRecent(ctx, req)
	})
	if err != nil {
		return nil, fmt.Errorf("error querying live-stores in Querier.SearchRecent: %w", err)
	}

	return q.postProcessIngesterSearchResults(req, results), nil
}

func (q *Querier) SearchTagsBlocks(ctx context.Context, req *tempopb.SearchTagsBlockRequest) (resp *tempopb.SearchTagsResponse, err error) {
	ctx, span, tenantID, err := startTagsBlockSpan(ctx, "Querier.SearchTagsBlocks", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagsBlocks: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	v2Response, err := q.internalTagsSearchBlockV2(ctx, req, tenantID)
	if err != nil {
		return nil, err
	}

	distinctValues := collector.NewDistinctString(0, 0, 0)

	// flatten v2 response
	for _, s := range v2Response.Scopes {
		for _, t := range s.Tags {
			distinctValues.Collect(t)
			if distinctValues.Exceeded() {
				break // stop early
			}
		}
	}

	return &tempopb.SearchTagsResponse{
		TagNames: distinctValues.Strings(),
		Metrics:  v2Response.Metrics,
	}, nil
}

func (q *Querier) SearchTagValuesBlocks(ctx context.Context, req *tempopb.SearchTagValuesBlockRequest) (resp *tempopb.SearchTagValuesResponse, err error) {
	ctx, span, tenantID, err := startTagValuesBlockSpan(ctx, "Querier.SearchTagValuesBlocks", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagValuesBlocks: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()
	return q.internalTagValuesSearchBlock(ctx, req, tenantID)
}

func (q *Querier) SearchTagsBlocksV2(ctx context.Context, req *tempopb.SearchTagsBlockRequest) (resp *tempopb.SearchTagsV2Response, err error) {
	ctx, span, tenantID, err := startTagsBlockSpan(ctx, "Querier.SearchTagsBlocksV2", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagsBlocksV2: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()
	return q.internalTagsSearchBlockV2(ctx, req, tenantID)
}

func (q *Querier) SearchTagValuesBlocksV2(ctx context.Context, req *tempopb.SearchTagValuesBlockRequest) (resp *tempopb.SearchTagValuesV2Response, err error) {
	ctx, span, tenantID, err := startTagValuesBlockSpan(ctx, "Querier.SearchTagValuesBlocksV2", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagValuesBlocksV2: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()
	return q.internalTagValuesSearchBlockV2(ctx, req, tenantID)
}

func (q *Querier) SearchTags(ctx context.Context, req *tempopb.SearchTagsRequest) (resp *tempopb.SearchTagsResponse, err error) {
	ctx, span, userID, err := startTagsRequestSpan(ctx, "Querier.SearchTags", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTags: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	maxDataSize := q.limits.MaxBytesPerTagValuesQuery(userID)
	distinctValues := collector.NewDistinctString(maxDataSize, req.MaxTagsPerScope, req.StaleValuesThreshold)
	metrics := &tempopb.MetadataMetrics{}

	results, err := q.forLiveStoreRing(ctx, func(ctx context.Context, client tempopb.QuerierClient) (any, error) {
		return client.SearchTags(ctx, req)
	})
	if err != nil {
		return nil, fmt.Errorf("error querying live-stores in Querier.SearchTags: %w", err)
	}

outer:
	for _, result := range results {
		resp := result.(*tempopb.SearchTagsResponse)
		tempopb.MergeMetadataMetrics(metrics, resp.Metrics)

		for _, tag := range resp.TagNames {
			distinctValues.Collect(tag)
			if distinctValues.Exceeded() {
				break outer
			}
		}
	}

	if distinctValues.Exceeded() {
		level.Warn(log.Logger).Log("msg", "size of tags in instance exceeded limit, reduce cardinality or size of tags", "userID", userID, "maxDataSize", maxDataSize, "size", distinctValues.Size())
	}

	return &tempopb.SearchTagsResponse{
		TagNames: distinctValues.Strings(),
		Metrics:  metrics,
	}, nil
}

func (q *Querier) SearchTagsV2(ctx context.Context, req *tempopb.SearchTagsRequest) (resp *tempopb.SearchTagsV2Response, err error) {
	ctx, span, orgID, err := startTagsRequestSpan(ctx, "Querier.SearchTagsV2", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagsV2: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	maxBytesPerTag := q.limits.MaxBytesPerTagValuesQuery(orgID)
	distinctValues := collector.NewScopedDistinctString(maxBytesPerTag, req.MaxTagsPerScope, req.StaleValuesThreshold)
	metrics := &tempopb.MetadataMetrics{}

	// Get results from all live stores.
	results, err := q.forLiveStoreRing(ctx, func(ctx context.Context, client tempopb.QuerierClient) (any, error) {
		return client.SearchTagsV2(ctx, req)
	})
	if err != nil {
		return nil, fmt.Errorf("error querying live-stores in Querier.SearchTags: %w", err)
	}

outer:
	for _, result := range results {
		resp := result.(*tempopb.SearchTagsV2Response)
		tempopb.MergeMetadataMetrics(metrics, resp.Metrics)

		for _, res := range resp.Scopes {
			for _, tag := range res.Tags {
				if distinctValues.Collect(res.Name, tag) {
					break outer
				}
			}
		}
	}

	if distinctValues.Exceeded() {
		level.Warn(log.Logger).Log("msg", "Search tags exceeded limit, reduce cardinality or size of tags", "orgID", orgID, "stopReason", distinctValues.StopReason())
	}

	collected := distinctValues.Strings()
	resp = &tempopb.SearchTagsV2Response{
		Scopes:  make([]*tempopb.SearchTagsV2Scope, 0, len(collected)),
		Metrics: metrics,
	}
	for scope, vals := range collected {
		resp.Scopes = append(resp.Scopes, &tempopb.SearchTagsV2Scope{
			Name: scope,
			Tags: vals,
		})
	}

	return resp, nil
}

func (q *Querier) SearchTagValues(ctx context.Context, req *tempopb.SearchTagValuesRequest) (resp *tempopb.SearchTagValuesResponse, err error) {
	ctx, span, userID, err := startTagValuesRequestSpan(ctx, "Querier.SearchTagValues", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagValues: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	maxDataSize := q.limits.MaxBytesPerTagValuesQuery(userID)
	distinctValues := collector.NewDistinctString(maxDataSize, req.MaxTagValues, req.StaleValueThreshold)
	metrics := &tempopb.MetadataMetrics{}

	// Virtual tags values. Get these first.
	for _, v := range search.GetVirtualTagValues(req.TagName) {
		// virtual tags are small so no need to stop early here
		distinctValues.Collect(v)
	}

	results, err := q.forLiveStoreRing(ctx, func(ctx context.Context, client tempopb.QuerierClient) (any, error) {
		return client.SearchTagValues(ctx, req)
	})
	if err != nil {
		return nil, fmt.Errorf("error querying live-stores in Querier.SearchTagValues: %w", err)
	}

outer:
	for _, result := range results {
		resp := result.(*tempopb.SearchTagValuesResponse)
		tempopb.MergeMetadataMetrics(metrics, resp.Metrics)

		for _, res := range resp.TagValues {
			distinctValues.Collect(res)
			if distinctValues.Exceeded() {
				break outer
			}
		}
	}

	if distinctValues.Exceeded() {
		level.Warn(log.Logger).Log("msg", "Search of tag values exceeded limit, reduce cardinality or size of tags", "tag", req.TagName, "orgID", userID, "stopReason", distinctValues.StopReason())
	}

	return &tempopb.SearchTagValuesResponse{
		TagValues: distinctValues.Strings(),
		Metrics:   metrics,
	}, nil
}

func (q *Querier) SearchTagValuesV2(ctx context.Context, req *tempopb.SearchTagValuesRequest) (resp *tempopb.SearchTagValuesV2Response, err error) {
	ctx, span, userID, err := startTagValuesRequestSpan(ctx, "Querier.SearchTagValuesV2", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchTagValuesV2: %w", err)
	}
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	maxDataSize := q.limits.MaxBytesPerTagValuesQuery(userID)
	distinctValues := collector.NewDistinctValue(maxDataSize, req.MaxTagValues, req.StaleValueThreshold, func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })
	metrics := &tempopb.MetadataMetrics{}

	// Virtual tags values. Get these first.
	virtualVals := search.GetVirtualTagValuesV2(req.TagName)
	for _, v := range virtualVals {
		// no need to stop early here, virtual tags are small
		distinctValues.Collect(v)
	}

	// with v2 search we can confidently bail if GetVirtualTagValuesV2 gives us any hits. this doesn't work
	// in v1 search b/c intrinsic tags like "status" are conflated with attributes named "status"
	if virtualVals != nil {
		// no data was read to collect virtual tags so 0 bytesRead
		return valuesToV2Response(distinctValues, metrics), nil
	}

	results, err := q.forLiveStoreRing(ctx, func(ctx context.Context, client tempopb.QuerierClient) (any, error) {
		return client.SearchTagValuesV2(ctx, req)
	})
	if err != nil {
		return nil, fmt.Errorf("error querying live-stores in Querier.SearchTagValues: %w", err)
	}

outer:
	for _, result := range results {
		resp := result.(*tempopb.SearchTagValuesV2Response)
		tempopb.MergeMetadataMetrics(metrics, resp.Metrics)

		for _, res := range resp.TagValues {
			distinctValues.Collect(*res)
			if distinctValues.Exceeded() {
				break outer
			}
		}
	}

	if distinctValues.Exceeded() {
		_ = level.Warn(log.Logger).Log("msg", "Search of tag values exceeded limit, reduce cardinality or size of tags", "tag", req.TagName, "orgID", userID, "stopReason", distinctValues.StopReason())
	}

	return valuesToV2Response(distinctValues, metrics), nil
}

func valuesToV2Response(distinctValues *collector.DistinctValue[tempopb.TagValue], metrics *tempopb.MetadataMetrics) *tempopb.SearchTagValuesV2Response {
	if metrics == nil {
		metrics = &tempopb.MetadataMetrics{}
	}

	resp := &tempopb.SearchTagValuesV2Response{
		Metrics: metrics,
	}
	for _, v := range distinctValues.Values() {
		v2 := v
		resp.TagValues = append(resp.TagValues, &v2)
	}
	return resp
}

// SearchBlock searches the specified subset of the block for the passed tags.
func (q *Querier) SearchBlock(ctx context.Context, req *tempopb.SearchBlockRequest) (resp *tempopb.SearchResponse, err error) {
	ctx, span, tenantID, err := startSearchBlockSpan(ctx, "Querier.SearchBlock", req)
	if err != nil {
		return nil, fmt.Errorf("error extracting org id in Querier.SearchBlock: %w", err)
	}
	defer observeBackendProcessing(api.OpSearch, tenantID, time.Now())
	defer func() { finishQuerierSpan(span, err, resp.GetMetrics()) }()

	blockID, err := backend.ParseUUID(req.BlockID)
	if err != nil {
		return nil, err
	}

	dc, err := backend.DedicatedColumnsFromTempopb(req.DedicatedColumns)
	if err != nil {
		return nil, err
	}

	meta := &backend.BlockMeta{
		Version:          req.Version,
		TenantID:         tenantID,
		Size_:            req.Size_,
		IndexPageSize:    req.IndexPageSize,
		TotalRecords:     req.TotalRecords,
		BlockID:          blockID,
		FooterSize:       req.FooterSize,
		DedicatedColumns: dc,
	}

	opts := common.DefaultSearchOptions()
	opts.StartPage = int(req.StartPage)
	opts.TotalPages = int(req.PagesToSearch)
	opts.MaxBytes = q.limits.MaxBytesPerTrace(tenantID)

	if api.IsTraceQLQuery(req.SearchReq) {
		fetcher := traceql.NewSpansetFetcherWrapperBoth(
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansResponse, error) {
				return q.store.Fetch(ctx, meta, req, opts)
			},
			func(ctx context.Context, req traceql.FetchSpansRequest) (traceql.FetchSpansOnlyResponse, error) {
				return q.store.FetchSpans(ctx, meta, req, opts)
			},
		)

		var compileOpts []traceql.CompileOption
		if q.limits.UnsafeQueryHints(tenantID) {
			compileOpts = append(compileOpts, traceql.WithUnsafeHints(true))
		}
		for _, name := range req.SearchReq.SkipASTTransformations {
			compileOpts = append(compileOpts, traceql.WithSkipOptimization(name))
		}
		compileOpts = append(compileOpts, overrides.SpanPruningAwarenessCompileOptions(q.limits.SpanPruningAwareness(tenantID))...)
		if p := q.limits.EngineBytesTracking(tenantID); p != nil {
			compileOpts = append(compileOpts, traceql.WithEngineBytesTracking(*p))
		}
		if p := q.limits.ArrayFetch(tenantID); p != nil {
			compileOpts = append(compileOpts, traceql.WithArrayFetch(*p))
		}
		return q.engine.ExecuteSearch(ctx, req.SearchReq, fetcher, compileOpts...)
	}

	return q.store.Search(ctx, meta, req.SearchReq, opts)
}

func (q *Querier) internalTagsSearchBlockV2(ctx context.Context, req *tempopb.SearchTagsBlockRequest, tenantID string) (resp *tempopb.SearchTagsV2Response, err error) {
	// For the intrinsic scope there is nothing to do in the querier,
	// these are always added by the frontend. Return before timing.
	if req.SearchReq.Scope == api.ParamScopeIntrinsic {
		return &tempopb.SearchTagsV2Response{}, nil
	}

	defer observeBackendProcessing(api.OpSearchTags, tenantID, time.Now())

	blockID, err := backend.ParseUUID(req.BlockID)
	if err != nil {
		return nil, err
	}

	dc, err := backend.DedicatedColumnsFromTempopb(req.DedicatedColumns)
	if err != nil {
		return nil, err
	}

	meta := &backend.BlockMeta{
		Version:          req.Version,
		TenantID:         tenantID,
		Size_:            req.Size_,
		IndexPageSize:    req.IndexPageSize,
		TotalRecords:     req.TotalRecords,
		BlockID:          blockID,
		FooterSize:       req.FooterSize,
		DedicatedColumns: dc,
	}

	opts := common.DefaultSearchOptions()
	opts.StartPage = int(req.StartPage)
	opts.TotalPages = int(req.PagesToSearch)

	conditionGroups, err := traceql.ExtractConditionGroups(req.SearchReq.Query, q.limits.MaxConditionGroupsPerTagQuery())
	if err != nil {
		if errors.Is(err, traceql.ErrMaxConditionGroupsPerTagQueryReached) {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err)
		}
		return nil, err
	}
	if len(conditionGroups) == 0 {
		return q.store.SearchTags(ctx, meta, req, opts)
	}

	valueCollector := collector.NewScopedDistinctString(q.limits.MaxBytesPerTagValuesQuery(tenantID), req.MaxTagsPerScope, req.StaleValueThreshold)
	var inspectedBytes uint64

	fetcher := traceql.NewTagNamesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagsRequest, cb traceql.FetchTagsCallback) error {
		return q.store.FetchTagNames(ctx, meta, req, cb, func(bytesRead uint64) { inspectedBytes += bytesRead }, opts)
	})

	scope := traceql.AttributeScopeFromString(req.SearchReq.Scope)
	if scope == traceql.AttributeScopeUnknown {
		return nil, fmt.Errorf("unknown scope: %s", req.SearchReq.Scope)
	}

	err = q.engine.ExecuteTagNames(ctx, scope, conditionGroups, func(tag string, scope traceql.AttributeScope) bool {
		return valueCollector.Collect(scope.String(), tag)
	}, fetcher)
	if err != nil {
		return nil, err
	}

	if valueCollector.Exceeded() {
		level.Warn(log.Logger).Log("msg", "Search tags exceeded limit, reduce cardinality or size of tags", "orgID", tenantID, "stopReason", valueCollector.StopReason())
	}

	scopedVals := valueCollector.Strings()
	resp = &tempopb.SearchTagsV2Response{
		Scopes:  make([]*tempopb.SearchTagsV2Scope, 0, len(scopedVals)),
		Metrics: &tempopb.MetadataMetrics{InspectedBytes: inspectedBytes},
	}
	for scope, vals := range scopedVals {
		resp.Scopes = append(resp.Scopes, &tempopb.SearchTagsV2Scope{
			Name: scope,
			Tags: vals,
		})
	}

	return resp, nil
}

func (q *Querier) internalTagValuesSearchBlock(ctx context.Context, req *tempopb.SearchTagValuesBlockRequest, tenantID string) (resp *tempopb.SearchTagValuesResponse, err error) {
	defer observeBackendProcessing(api.OpSearchTagValues, tenantID, time.Now())

	blockID, err := backend.ParseUUID(req.BlockID)
	if err != nil {
		return &tempopb.SearchTagValuesResponse{}, err
	}

	dc, err := backend.DedicatedColumnsFromTempopb(req.DedicatedColumns)
	if err != nil {
		return &tempopb.SearchTagValuesResponse{}, err
	}

	meta := &backend.BlockMeta{
		Version:          req.Version,
		TenantID:         tenantID,
		Size_:            req.Size_,
		IndexPageSize:    req.IndexPageSize,
		TotalRecords:     req.TotalRecords,
		BlockID:          blockID,
		FooterSize:       req.FooterSize,
		DedicatedColumns: dc,
	}

	opts := common.DefaultSearchOptions()
	opts.StartPage = int(req.StartPage)
	opts.TotalPages = int(req.PagesToSearch)

	resp, err = q.store.SearchTagValues(ctx, meta, req, opts)
	if err != nil {
		return &tempopb.SearchTagValuesResponse{}, err
	}

	return resp, nil
}

func (q *Querier) internalTagValuesSearchBlockV2(ctx context.Context, req *tempopb.SearchTagValuesBlockRequest, tenantID string) (resp *tempopb.SearchTagValuesV2Response, err error) {
	defer observeBackendProcessing(api.OpSearchTagValues, tenantID, time.Now())

	blockID, err := backend.ParseUUID(req.BlockID)
	if err != nil {
		return &tempopb.SearchTagValuesV2Response{}, err
	}

	dc, err := backend.DedicatedColumnsFromTempopb(req.DedicatedColumns)
	if err != nil {
		return &tempopb.SearchTagValuesV2Response{}, err
	}

	meta := &backend.BlockMeta{
		Version:          req.Version,
		TenantID:         tenantID,
		Size_:            req.Size_,
		IndexPageSize:    req.IndexPageSize,
		TotalRecords:     req.TotalRecords,
		BlockID:          blockID,
		FooterSize:       req.FooterSize,
		DedicatedColumns: dc,
	}

	opts := common.DefaultSearchOptions()
	opts.StartPage = int(req.StartPage)
	opts.TotalPages = int(req.PagesToSearch)

	conditionGroups, err := traceql.ExtractConditionGroups(req.SearchReq.Query, q.limits.MaxConditionGroupsPerTagQuery())
	if err != nil {
		if errors.Is(err, traceql.ErrMaxConditionGroupsPerTagQueryReached) {
			return nil, status.Errorf(codes.InvalidArgument, "%s", err)
		}
		return nil, err
	}
	if len(conditionGroups) == 0 {
		return q.store.SearchTagValuesV2(ctx, meta, req.SearchReq, opts)
	}

	tag, err := traceql.ParseIdentifier(req.SearchReq.TagName)
	if err != nil {
		return nil, err
	}

	valueCollector := collector.NewDistinctValue(q.limits.MaxBytesPerTagValuesQuery(tenantID),
		req.SearchReq.MaxTagValues, req.SearchReq.StaleValueThreshold,
		func(v tempopb.TagValue) int { return len(v.Type) + len(v.Value) })

	var inspectedBytes uint64

	fetcher := traceql.NewTagValuesFetcherWrapper(func(ctx context.Context, req traceql.FetchTagValuesRequest, cb traceql.FetchTagValuesCallback) error {
		return q.store.FetchTagValues(ctx, meta, req, cb, func(bytesRead uint64) { inspectedBytes += bytesRead }, opts)
	})

	err = q.engine.ExecuteTagValues(ctx, tag, conditionGroups, traceql.MakeCollectTagValueFunc(valueCollector.Collect), fetcher, q.limits.MaxConditionGroupsPerTagQuery())
	if err != nil {
		return nil, err
	}

	if valueCollector.Exceeded() {
		level.Warn(log.Logger).Log("msg", "Search tags exceeded limit, reduce cardinality or size of tags", "orgID", tenantID, "stopReason", valueCollector.StopReason())
	}

	return valuesToV2Response(valueCollector, &tempopb.MetadataMetrics{InspectedBytes: inspectedBytes}), nil
}

func (q *Querier) postProcessIngesterSearchResults(req *tempopb.SearchRequest, results []any) *tempopb.SearchResponse {
	response := &tempopb.SearchResponse{
		Metrics: &tempopb.SearchMetrics{},
	}

	traces := map[string]*tempopb.TraceSearchMetadata{}

	for _, result := range results {
		sr := result.(*tempopb.SearchResponse)

		for _, t := range sr.Traces {
			// Just simply take first result for each trace
			if _, ok := traces[t.TraceID]; !ok {
				traces[t.TraceID] = t
			}
		}
		response.Metrics = tempopb.MergeSearchMetrics(response.Metrics, sr.Metrics)
	}

	for _, t := range traces {
		response.Traces = append(response.Traces, t)
	}

	// Sort and limit results
	slices.SortFunc(response.Traces, func(a, b *tempopb.TraceSearchMetadata) int {
		return cmp.Compare(b.StartTimeUnixNano, a.StartTimeUnixNano)
	})
	if req.Limit != 0 && int(req.Limit) < len(response.Traces) {
		response.Traces = response.Traces[:req.Limit]
	}

	return response
}

func countSpans(trace *tempopb.Trace) int {
	count := 0
	for _, b := range trace.ResourceSpans {
		for _, ss := range b.ScopeSpans {
			count += len(ss.Spans)
		}
	}
	return count
}
