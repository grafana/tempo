package servicegraphs

import (
	"context"
	"encoding/binary"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/grafana/tempo/v3/modules/generator/registry"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	common_v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resource_v1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	trace_v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
)

const (
	// Per request: client halves of parallelBenchPairedEdges edges, the server
	// halves of the previous request's edges, and spans that never pair.
	parallelBenchPairedEdges = 50
	// Client spans to an uninstrumented peer; completed as virtual nodes on expiry.
	parallelBenchPeerSpans = 3
	// Root server spans; completed with client "user" on expiry.
	parallelBenchRootSpans    = 2
	parallelBenchSpansPerPush = 2*parallelBenchPairedEdges + parallelBenchPeerSpans + parallelBenchRootSpans

	parallelBenchPendingEdges   = 100_000
	parallelBenchPrewarmPerPush = 1_000

	// Trace ID owners and indexes that the request goroutines never use.
	parallelBenchPrewarmOwner = 1
	parallelBenchRootIndex    = 1 << 16
)

// BenchmarkServiceGraphsPushSpansParallel measures how one tenant's
// service-graphs throughput scales with the number of goroutines pushing into
// its Processor, as the Kafka consumer's ingest workers do.
//
// Goroutines take requests from a shared sequence, as ingest workers take
// records from one channel. Request i carries the client halves of batch i and
// the server halves of batch i-1, so with more than one goroutine the two
// halves of an edge come from different goroutines, in either order, close
// together in time. About 5% of the spans never pair and complete through
// the Processor's own expiry workers, against a store pre-warmed with 100k
// pending edges. Dimensions and native histograms are on.
//
// Run with -cpu of at least 8 and a -benchtime of at least 4s. The expiry
// workers first tick 2s after the Processor is created, so a shorter run
// times no sweep, including the one that expires the pre-warmed edges.
//
// Wait is shorter than in production, and max_items larger, so that at
// benchmark throughput the pending edges stay well below max_items: spans
// rejected for max_items skip most of the work and would inflate the result,
// so the benchmark fails if any are rejected.
func BenchmarkServiceGraphsPushSpansParallel(b *testing.B) {
	for _, goroutines := range []int{1, 2, 4, 8, 16} {
		b.Run("goroutines="+strconv.Itoa(goroutines), func(b *testing.B) {
			benchmarkServiceGraphsPushSpansParallel(b, goroutines)
		})
	}
}

func benchmarkServiceGraphsPushSpansParallel(b *testing.B, goroutines int) {
	ctx := context.Background()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Wait = time.Second
	cfg.MaxItems = 2_000_000
	cfg.Workers = 5
	cfg.Dimensions = []string{"beast", "god"}
	cfg.HistogramOverride = registry.HistogramModeNative

	registryCfg := &registry.Config{}
	registryCfg.RegisterFlagsAndApplyDefaults("", nil)
	managedRegistry := registry.New(
		registryCfg,
		serviceGraphRegistryOverrides{
			nativeHistogramBucketFactor:     1.1,
			nativeHistogramMaxBucketNumber:  100,
			nativeHistogramMinResetDuration: 15 * time.Minute,
		},
		"bench",
		&serviceGraphCapturingAppender{},
		log.NewNopLogger(),
		serviceGraphNoopLimiter{},
	)
	defer managedRegistry.Close()

	proc, err := New(
		cfg,
		"bench",
		managedRegistry,
		log.NewNopLogger(),
		prometheus.NewCounter(prometheus.CounterOpts{}),
		prometheus.NewCounter(prometheus.CounterOpts{}),
	)
	if err != nil {
		b.Fatal(err)
	}
	p := proc.(*Processor)
	defer p.Shutdown(ctx)

	prewarm := newParallelBenchPrewarmRequest()
	for i := 0; i < parallelBenchPendingEdges/parallelBenchPrewarmPerPush; i++ {
		prewarm.setBatch(i)
		p.PushSpans(ctx, prewarm.req)
	}

	reqs := make([]*parallelBenchRequest, goroutines)
	for g := range reqs {
		reqs[g] = newParallelBenchRequest()
	}
	// Request 0 creates the registry series and fills the edge pool. Its
	// server halves belong to no batch and expire unpaired.
	reqs[0].setBatch(0)
	p.PushSpans(ctx, reqs[0].req)

	droppedBefore := testutil.ToFloat64(p.metricDroppedSpans)
	expiredBefore := parallelBenchExpiredEdges(p)

	b.ReportAllocs()
	b.ResetTimer()

	var next atomic.Int64
	var pushers sync.WaitGroup
	for _, req := range reqs {
		pushers.Go(func() {
			for {
				i := int(next.Add(1))
				if i > b.N {
					return
				}
				req.setBatch(i)
				p.PushSpans(ctx, req.req)
			}
		})
	}
	pushers.Wait()

	b.StopTimer()

	if dropped := testutil.ToFloat64(p.metricDroppedSpans) - droppedBefore; dropped > 0 {
		b.Fatalf("%.0f spans dropped for max_items", dropped)
	}
	b.ReportMetric(float64(b.N*parallelBenchSpansPerPush)/b.Elapsed().Seconds(), "spans/s")
	// Edges that expired without a pair or a virtual node. Should stay near zero.
	b.ReportMetric((parallelBenchExpiredEdges(p)-expiredBefore)/float64(b.N), "expired/op")
}

func parallelBenchExpiredEdges(p *Processor) float64 {
	var n float64
	for _, kind := range []trace_v1.Span_SpanKind{trace_v1.Span_SPAN_KIND_CLIENT, trace_v1.Span_SPAN_KIND_SERVER} {
		n += testutil.ToFloat64(p.metricExpiredEdges.WithLabelValues(kind.String()))
	}
	return n
}

// parallelBenchRequest is a request owned by one goroutine. setBatch rewrites
// its trace IDs in place so every batch produces new edges without allocating.
type parallelBenchRequest struct {
	req *tempopb.PushSpansRequest

	// owner distinguishes the pre-warm request's trace IDs from the others.
	owner int

	// clientSpans hold the batch's trace IDs: paired client spans, then the
	// peer spans whose server never arrives.
	clientSpans []*trace_v1.Span
	// serverSpans hold the previous batch's trace IDs, pairing with its
	// client spans.
	serverSpans []*trace_v1.Span
	// rootSpans hold the batch's trace IDs and have no parent.
	rootSpans []*trace_v1.Span
}

func newParallelBenchRequest() *parallelBenchRequest {
	r := &parallelBenchRequest{}

	for j := 0; j < parallelBenchPairedEdges+parallelBenchPeerSpans; j++ {
		peer := "svc-server"
		if j >= parallelBenchPairedEdges {
			peer = "external-api"
		}
		r.clientSpans = append(r.clientSpans, &trace_v1.Span{
			TraceId:           make([]byte, 16),
			SpanId:            parallelBenchSpanID(2*j + 1),
			Name:              "GET /api/:id",
			Kind:              trace_v1.Span_SPAN_KIND_CLIENT,
			StartTimeUnixNano: uint64(1_700_000_000_000_000_000 + j),
			EndTimeUnixNano:   uint64(1_700_000_000_050_000_000 + j),
			Status:            &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK},
			Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("peer.service", peer),
				tempopb.MakeKeyValueStringPtr("beast", "client-"+strconv.Itoa(j%4)),
			},
		})
	}

	for j := 0; j < parallelBenchPairedEdges; j++ {
		r.serverSpans = append(r.serverSpans, &trace_v1.Span{
			TraceId:           make([]byte, 16),
			SpanId:            parallelBenchSpanID(2*j + 2),
			ParentSpanId:      parallelBenchSpanID(2*j + 1),
			Name:              "GET /api/:id",
			Kind:              trace_v1.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(1_700_000_000_010_000_000 + j),
			EndTimeUnixNano:   uint64(1_700_000_000_040_000_000 + j),
			Status:            &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK},
			Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("god", "server-"+strconv.Itoa(j%4)),
			},
		})
	}

	for k := 0; k < parallelBenchRootSpans; k++ {
		r.rootSpans = append(r.rootSpans, &trace_v1.Span{
			TraceId:           make([]byte, 16),
			SpanId:            parallelBenchSpanID(1),
			Name:              "GET /",
			Kind:              trace_v1.Span_SPAN_KIND_SERVER,
			StartTimeUnixNano: uint64(1_700_000_000_000_000_000 + k),
			EndTimeUnixNano:   uint64(1_700_000_000_090_000_000 + k),
			Status:            &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK},
			Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("god", "server-"+strconv.Itoa(k%4)),
			},
		})
	}

	r.req = &tempopb.PushSpansRequest{Batches: []*trace_v1.ResourceSpans{
		{
			Resource: &resource_v1.Resource{Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("service.name", "svc-client"),
			}},
			ScopeSpans: []*trace_v1.ScopeSpans{{Spans: r.clientSpans}},
		},
		{
			Resource: &resource_v1.Resource{Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("service.name", "svc-server"),
			}},
			ScopeSpans: []*trace_v1.ScopeSpans{{Spans: append(append([]*trace_v1.Span(nil), r.serverSpans...), r.rootSpans...)}},
		},
	}}
	return r
}

// newParallelBenchPrewarmRequest returns client spans to an uninstrumented
// peer. They stay pending until they expire.
func newParallelBenchPrewarmRequest() *parallelBenchRequest {
	r := &parallelBenchRequest{owner: parallelBenchPrewarmOwner}
	for j := 0; j < parallelBenchPrewarmPerPush; j++ {
		r.clientSpans = append(r.clientSpans, &trace_v1.Span{
			TraceId:           make([]byte, 16),
			SpanId:            parallelBenchSpanID(1),
			Name:              "GET /api/:id",
			Kind:              trace_v1.Span_SPAN_KIND_CLIENT,
			StartTimeUnixNano: uint64(1_700_000_000_000_000_000 + j),
			EndTimeUnixNano:   uint64(1_700_000_000_050_000_000 + j),
			Status:            &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK},
			Attributes: []*common_v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("peer.service", "external-api"),
				tempopb.MakeKeyValueStringPtr("beast", "client-"+strconv.Itoa(j%4)),
			},
		})
	}
	r.req = &tempopb.PushSpansRequest{Batches: []*trace_v1.ResourceSpans{{
		Resource: &resource_v1.Resource{Attributes: []*common_v1.KeyValue{
			tempopb.MakeKeyValueStringPtr("service.name", "svc-client"),
		}},
		ScopeSpans: []*trace_v1.ScopeSpans{{Spans: r.clientSpans}},
	}}}
	return r
}

func (r *parallelBenchRequest) setBatch(batch int) {
	for j, span := range r.clientSpans {
		putParallelBenchTraceID(span.TraceId, r.owner, batch, j)
	}
	for j, span := range r.serverSpans {
		putParallelBenchTraceID(span.TraceId, r.owner, batch-1, j)
	}
	for k, span := range r.rootSpans {
		putParallelBenchTraceID(span.TraceId, r.owner, batch, parallelBenchRootIndex+k)
	}
}

// putParallelBenchTraceID writes a trace ID unique to (owner, batch, index).
// owner+1 is never zero, so no trace ID is all zeros.
func putParallelBenchTraceID(dst []byte, owner, batch, index int) {
	binary.BigEndian.PutUint32(dst[0:4], uint32(owner)+1)
	binary.BigEndian.PutUint64(dst[4:12], uint64(batch))
	binary.BigEndian.PutUint32(dst[12:16], uint32(index))
}

func parallelBenchSpanID(i int) []byte {
	id := make([]byte, 8)
	binary.BigEndian.PutUint64(id, uint64(i))
	return id
}
