package v1

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/grafana/dskit/flagext"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/go-kit/log"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/httpgrpc"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/grafana/tempo/v3/modules/frontend/pipeline"
	"github.com/grafana/tempo/v3/modules/frontend/queue"
	"github.com/grafana/tempo/v3/modules/frontend/v1/frontendv1pb"
	"github.com/grafana/tempo/v3/pkg/util"
)

var tracer = otel.Tracer("modules/frontend/v1")

// Config for a Frontend.
type Config struct {
	MaxOutstandingPerTenant int                    `yaml:"max_outstanding_per_tenant"`
	MaxBatchSize            int                    `yaml:"max_batch_size"`
	LogQueryRequestHeaders  flagext.StringSliceCSV `yaml:"log_query_request_headers"`
}

// RegisterFlags adds the flags required to config this to the given FlagSet.
func (cfg *Config) RegisterFlags(f *flag.FlagSet) {
	f.IntVar(&cfg.MaxOutstandingPerTenant, "querier.max-outstanding-requests-per-tenant", 2000, "Maximum number of outstanding requests per tenant per frontend; requests beyond this error with HTTP 429.")
	f.Var(&cfg.LogQueryRequestHeaders, "query-frontend.log-query-request-headers", "Comma-separated list of request header names to include in query logs. Applies to both the query stats log line and the per-query response log lines for search, metrics, trace by ID and tag queries. Each header value is truncated to 1 KiB. Do not include headers that carry credentials or session material, such as Authorization or Cookie, because their values are written to the logs.")
}

// Frontend queues HTTP requests, dispatches them to backends, and handles retries
// for requests which failed.
type Frontend struct {
	services.Service

	cfg Config
	log log.Logger

	requestQueue *queue.RequestQueue
	activeUsers  *util.ActiveUsersCleanupService

	connectedQuerierWorkers *atomic.Int32

	// Subservices manager.
	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher

	// Metrics.
	queueLength       *prometheus.GaugeVec
	inflightJobs      *prometheus.GaugeVec
	executingJobs     *prometheus.GaugeVec
	discardedRequests *prometheus.CounterVec
	numClients        prometheus.GaugeFunc
	queueDuration     *prometheus.HistogramVec
	actualBatchSize   prometheus.Histogram
	batchWeight       *prometheus.HistogramVec
}

type request struct {
	enqueueTime time.Time
	queueSpan   trace.Span

	request  pipeline.Request
	err      chan error
	response chan *http.Response
}

func (r *request) Weight() int {
	return r.request.Weight()
}

// Fail unblocks RoundTrip when the queue stops before this request reaches a querier.
func (r *request) Fail(err error) {
	r.err <- err
}

func (r *request) OriginalContext() context.Context {
	return r.request.Context()
}

// queryOp returns the query type used to label queue metrics. Every pipeline
// stamps a shape via the weight middleware before sharding, so this is only
// empty for requests built outside a pipeline.
func queryOp(req pipeline.Request) string {
	if t := req.QueryShape().Type; t != "" {
		return t
	}
	return "unknown"
}

// New creates a new frontend. Frontend implements service, and must be started and stopped.
func New(cfg Config, log log.Logger, registerer prometheus.Registerer) (*Frontend, error) {
	const batchBucketCount = 5
	if cfg.MaxBatchSize <= 0 {
		return nil, errors.New("max_batch_size must be positive")
	}
	batchBucketSize := float64(cfg.MaxBatchSize) / float64(batchBucketCount)

	f := &Frontend{
		cfg: cfg,
		log: log,
		queueLength: promauto.With(registerer).NewGaugeVec(prometheus.GaugeOpts{
			Name: "tempo_query_frontend_queue_length",
			Help: "Number of queries in the queue.",
		}, []string{"user"}),
		inflightJobs: promauto.With(registerer).NewGaugeVec(prometheus.GaugeOpts{
			Name: "tempo_query_frontend_inflight_jobs",
			Help: "Number of jobs queued or executing on queriers.",
		}, []string{"user", "op"}),
		executingJobs: promauto.With(registerer).NewGaugeVec(prometheus.GaugeOpts{
			Name: "tempo_query_frontend_executing_jobs",
			Help: "Number of jobs currently executing on queriers.",
		}, []string{"user", "op"}),
		batchWeight: promauto.With(registerer).NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "tempo_query_frontend_batch_weight",
			Help:                            "Weight of the batch.",
			Buckets:                         prometheus.LinearBuckets(1, 1, cfg.MaxBatchSize),
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}, []string{"user"}),
		discardedRequests: promauto.With(registerer).NewCounterVec(prometheus.CounterOpts{
			Name: "tempo_query_frontend_discarded_requests_total",
			Help: "Total number of query requests discarded.",
		}, []string{"user"}),
		queueDuration: promauto.With(registerer).NewHistogramVec(prometheus.HistogramOpts{
			Name:                            "tempo_query_frontend_queue_duration_seconds",
			Help:                            "Time spend by requests queued.",
			Buckets:                         prometheus.DefBuckets,
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}, []string{"op"}),
		actualBatchSize: promauto.With(registerer).NewHistogram(prometheus.HistogramOpts{
			Name:                            "tempo_query_frontend_actual_batch_size",
			Help:                            "Batch size.",
			Buckets:                         prometheus.LinearBuckets(1, batchBucketSize, batchBucketCount),
			NativeHistogramBucketFactor:     1.1,
			NativeHistogramMaxBucketNumber:  100,
			NativeHistogramMinResetDuration: 1 * time.Hour,
		}),
		connectedQuerierWorkers: &atomic.Int32{},
	}

	f.requestQueue = queue.NewRequestQueue(cfg.MaxOutstandingPerTenant, f.queueLength, f.batchWeight, f.discardedRequests)
	f.activeUsers = util.NewActiveUsersCleanupWithDefaultValues(f.cleanupInactiveUserMetrics)

	var err error
	f.subservices, err = services.NewManager(f.requestQueue, f.activeUsers)
	if err != nil {
		return nil, err
	}

	f.numClients = promauto.With(registerer).NewGaugeFunc(prometheus.GaugeOpts{
		Name: "tempo_query_frontend_connected_clients",
		Help: "Number of worker clients currently connected to the frontend.",
	}, func() float64 {
		return float64(f.connectedQuerierWorkers.Load())
	})

	f.Service = services.NewBasicService(f.starting, f.running, f.stopping)
	return f, nil
}

func (f *Frontend) starting(ctx context.Context) error {
	f.subservicesWatcher = services.NewFailureWatcher()
	f.subservicesWatcher.WatchManager(f.subservices)

	if err := services.StartManagerAndAwaitHealthy(ctx, f.subservices); err != nil {
		return fmt.Errorf("unable to start frontend subservices: %w", err)
	}

	return nil
}

func (f *Frontend) running(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-f.subservicesWatcher.Chan():
			return fmt.Errorf("frontend subservice failed: %w", err)
		}
	}
}

func (f *Frontend) stopping(_ error) error {
	// This will also stop the requests queue, which stop accepting new requests and errors out any pending requests.
	return services.StopManagerAndAwaitStopped(context.Background(), f.subservices)
}

func (f *Frontend) cleanupInactiveUserMetrics(user string) {
	f.queueLength.DeleteLabelValues(user)
	f.discardedRequests.DeleteLabelValues(user)
	f.inflightJobs.DeletePartialMatch(prometheus.Labels{"user": user})
	f.executingJobs.DeletePartialMatch(prometheus.Labels{"user": user})
}

// RoundTrip a HTTP request
func (f *Frontend) RoundTrip(req pipeline.Request) (*http.Response, error) {
	request := request{
		request: req,

		// Buffer of 1 to ensure response can be written by the server side
		// of the Process stream, even if this goroutine goes away due to
		// client context cancellation.
		err:      make(chan error, 1),
		response: make(chan *http.Response, 1),
	}

	ctx := req.Context()
	userID, err := tenantIDFromContext(ctx)
	if err != nil {
		return nil, err
	}
	if err := f.queueRequest(ctx, userID, &request); err != nil {
		return nil, err
	}
	// Hold the child so a decrement after user cleanup can't recreate the series.
	inflight := f.inflightJobs.WithLabelValues(userID, queryOp(req))
	inflight.Inc()
	defer inflight.Dec()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()

	case resp := <-request.response:
		return resp, nil

	case err := <-request.err:
		return nil, err
	}
}

// Process allows backends to pull requests from the frontend.
func (f *Frontend) Process(server frontendv1pb.Frontend_ProcessServer) error {
	querierInfo, err := getQuerierInfo(server)
	if err != nil {
		return err
	}

	f.connectedQuerierWorkers.Add(1)
	defer f.connectedQuerierWorkers.Add(-1)

	if querierInfo.Features&int32(frontendv1pb.Feature_SLOT_SCHEDULING) != 0 {
		if querierInfo.Slots == 0 {
			return errors.New("slot scheduling requires positive stream capacity")
		}
		level.Info(f.log).Log("msg", "querier stream using slot scheduling", "querier", querierInfo.ClientID, "slots", querierInfo.Slots)
		return f.processSlots(server, int(querierInfo.Slots))
	}

	lastUserIndex := queue.FirstUser()

	reqBatch := &requestBatch{}
	batchSize := 1
	if querierSupportsBatching(querierInfo.Features) {
		batchSize = f.cfg.MaxBatchSize
	}
	for {
		reqSlice := make([]queue.Request, batchSize)
		reqSlice, idx, err := f.requestQueue.GetNextRequestForQuerier(server.Context(), lastUserIndex, reqSlice)
		if err != nil {
			return err
		}
		lastUserIndex = idx

		reqBatch.clear()
		for _, reqWrapper := range reqSlice {
			req := reqWrapper.(*request)

			f.queueDuration.WithLabelValues(queryOp(req.request)).Observe(time.Since(req.enqueueTime).Seconds())
			req.queueSpan.End()

			// only add if not expired
			if req.OriginalContext().Err() != nil {
				continue
			}
			pipeline.MarkDequeued(req.OriginalContext())

			err = reqBatch.add(req)
			if err != nil {
				return fmt.Errorf("unexpected error adding request to batch: %w", err)
			}
		}

		// if all requests are expired then continue requesting jobs for this user. this nicely
		// drains a large expired query for a tenant and allows them to execute a real query
		if reqBatch.len() == 0 {
			lastUserIndex = lastUserIndex.ReuseLastUser()
			continue
		}

		f.actualBatchSize.Observe(float64(reqBatch.len()))

		// the jobs execute from the moment the batch is handed to the querier until
		// the responses are reported, the stream fails or the requests are canceled
		executing := f.incExecuting(reqBatch)

		// Handle the stream sending & receiving on a goroutine so we can
		// monitoring the contexts in a select and cancel things appropriately.
		resps := make(chan *frontendv1pb.ClientToFrontend, 1)
		errs := make(chan error, 1)
		go func() {
			// Local err: this goroutine can outlive reportResponseUpstream, so
			// writing the outer err would race with it. Report via errs instead.
			var err error

			// todo: we are still sending the old Type_HTTP_REQUEST for backwards compat
			// with queriers that don't support the new Type_HTTP_REQUEST_BATCH. this feature
			// was introduced in 2.2. We should remove this in a few versions
			var msg *frontendv1pb.FrontendToClient
			if reqBatch.len() == 1 {
				msg = &frontendv1pb.FrontendToClient{
					Type:        frontendv1pb.Type_HTTP_REQUEST,
					HttpRequest: reqBatch.httpGrpcRequests()[0],
				}
			} else {
				msg = &frontendv1pb.FrontendToClient{
					Type:             frontendv1pb.Type_HTTP_REQUEST_BATCH,
					HttpRequestBatch: reqBatch.httpGrpcRequests(),
				}
			}
			err = server.Send(msg)
			if status.Code(err) == codes.ResourceExhausted {
				// the gRPC error has the sizes but not which tenant and query sent the oversized batch
				req := reqBatch.pipelineRequests[0].request
				userID, _ := tenant.TenantID(req.Context())
				level.Error(f.log).Log("msg", "batch of requests exceeds the gRPC send limit. lower max_batch_size or blocks_per_shard, or raise grpc_server_max_send_msg_size",
					"tenant", userID, "op", queryOp(req), "requests", reqBatch.len(), "bytes", msg.Size(), "err", err)
			}
			if err != nil {
				errs <- err
				return
			}

			resp, err := server.Recv()
			if err != nil {
				errs <- err
				return
			}

			resps <- resp
		}()

		err = func() error {
			defer func() {
				for _, g := range executing {
					g.Dec()
				}
			}()
			return reportResponseUpstream(reqBatch, errs, resps)
		}()
		if err != nil {
			return err
		}
	}
}

// incExecuting counts the jobs of the batch as executing and returns the incremented gauges. The
// caller decrements them when the jobs are done.
func (f *Frontend) incExecuting(batch *requestBatch) []prometheus.Gauge {
	gauges := make([]prometheus.Gauge, 0, batch.len())
	for _, r := range batch.pipelineRequests {
		userID, err := tenantIDFromContext(r.request.Context())
		if err != nil {
			continue
		}

		// Hold the child so a decrement after user cleanup can't recreate the series.
		g := f.executingJobs.WithLabelValues(userID, queryOp(r.request))
		g.Inc()
		gauges = append(gauges, g)
	}
	return gauges
}

func reportResponseUpstream(reqBatch *requestBatch, errs chan error, resps chan *frontendv1pb.ClientToFrontend) error {
	stopCh := make(chan struct{})
	defer close(stopCh)

	select {
	// If the upstream request is cancelled, we need to cancel the
	// downstream req.  Only way we can do that is to close the stream.
	// The worker client is expecting this semantics.
	case <-reqBatch.doneChan(stopCh):
		return reqBatch.contextError()

	// Is there was an error handling this request due to network IO,
	// then error out this upstream request _and_ stream.
	// The assumption appears to be that the querier will reestablish in the event of this kind
	// of error.
	case err := <-errs:
		reqBatch.reportErrorToPipeline(err)
		return err

	// Happy path :D
	case resp := <-resps:
		// todo: like above support for batches and single requests
		// can be removed in a few versions once all queriers support batching
		var err error
		if len(resp.HttpResponseBatch) == 0 {
			err = reqBatch.reportResultsToPipeline([]*httpgrpc.HTTPResponse{resp.HttpResponse})
		} else {
			err = reqBatch.reportResultsToPipeline(resp.HttpResponseBatch)
		}
		if err != nil {
			return fmt.Errorf("unexpected error reporting results upstream: %w", err)
		}
	}

	return nil
}

func (f *Frontend) NotifyClientShutdown(_ context.Context, req *frontendv1pb.NotifyClientShutdownRequest) (*frontendv1pb.NotifyClientShutdownResponse, error) {
	level.Info(f.log).Log("msg", "received shutdown notification from querier", "querier", req.GetClientID())

	return &frontendv1pb.NotifyClientShutdownResponse{}, nil
}

func getQuerierInfo(server frontendv1pb.Frontend_ProcessServer) (*frontendv1pb.ClientToFrontend, error) {
	err := server.Send(&frontendv1pb.FrontendToClient{
		Type: frontendv1pb.Type_GET_ID,
		// Old queriers don't support GET_ID, and will try to use the request.
		// To avoid confusing them, include dummy request.
		HttpRequest: &httpgrpc.HTTPRequest{
			Method: "GET",
			Url:    "/invalid_request_sent_by_frontend",
		},
	})
	if err != nil {
		return nil, err
	}

	return server.Recv()
}

// tenantIDFromContext returns the tenant ID in ctx, with multiple tenant IDs joined.
func tenantIDFromContext(ctx context.Context) (string, error) {
	tenantIDs, err := tenant.TenantIDs(ctx)
	if err != nil {
		return "", err
	}
	return tenant.JoinTenantIDs(tenantIDs), nil
}

func (f *Frontend) queueRequest(ctx context.Context, userID string, req *request) error {
	now := time.Now()
	req.enqueueTime = now
	_, req.queueSpan = tracer.Start(ctx, "queued")

	f.activeUsers.UpdateUserTimestamp(userID, now)

	return f.requestQueue.EnqueueRequest(userID, req)
}

// CheckReady determines if the query frontend is ready.  Function parameters/return
// chosen to match the same method in the ingester
func (f *Frontend) CheckReady(_ context.Context) error {
	// if we have more than one querier connected we will consider ourselves ready
	connectedClients := f.connectedQuerierWorkers.Load()
	if connectedClients > 0 {
		return nil
	}

	msg := fmt.Sprintf("not ready: number of queriers connected to query-frontend is %d", int64(connectedClients))
	level.Info(f.log).Log("msg", msg)
	return errors.New(msg)
}

func querierSupportsBatching(features int32) bool {
	return features&int32(frontendv1pb.Feature_REQUEST_BATCHING) != 0
}
