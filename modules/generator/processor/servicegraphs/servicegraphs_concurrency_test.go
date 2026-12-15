package servicegraphs

import (
	"context"
	"encoding/binary"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-kit/log"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/modules/generator/registry"
	filterconfig "github.com/grafana/tempo/v3/pkg/spanfilter/config"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	common_v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resource_v1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	trace_v1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
)

// TestServiceGraphs_concurrentPushesMatchSerial pushes the same spans from one
// goroutine and from several, with the two halves of each edge pushed by
// different goroutines, and requires the same series, values and counters.
func TestServiceGraphs_concurrentPushesMatchSerial(t *testing.T) {
	const edges = 2_000

	serial := pushServiceGraphEdges(t, t.Name()+"/serial", edges, 1)
	concurrent := pushServiceGraphEdges(t, t.Name()+"/concurrent", edges, 8)
	require.Equal(t, serial, concurrent)

	// Check the serial run against the edge kinds in concurrencyTestSpans, so
	// a pairing bug that affects both runs alike still fails.
	var completed, failed float64
	for i := 0; i < edges; i++ {
		switch i % 10 {
		case 4, 5: // unmatched, dropped
			continue
		case 2: // root server span with an OK status
		default:
			if i%7 == 0 {
				failed++
			}
		}
		completed++
	}
	require.Equal(t, 0.8*edges, completed)
	require.Equal(t, completed, sumSeries(serial.series, metricRequestTotal))
	require.Equal(t, failed, sumSeries(serial.series, metricRequestFailedTotal))
	require.Equal(t, 0.1*edges, sumSeries(serial.series, metricRequestMessagingSystemSeconds+"_count"))
	require.Equal(t, serviceGraphPushResult{
		series:        serial.series,
		expiredClient: 0.1 * edges,
		droppedEdges:  0.1 * edges,
	}, serial)
}

// sumSeries adds up the values of every series of metric in a TestRegistry dump.
func sumSeries(dump, metric string) float64 {
	var sum float64
	for _, line := range strings.Split(dump, "\n") {
		if !strings.HasPrefix(line, metric+"{") {
			continue
		}
		v, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
		if err != nil {
			panic(err)
		}
		sum += v
	}
	return sum
}

// serviceGraphPushResult leaves out metricTotalEdges: when a filtered server
// half arrives before its client half, the client half is rejected without
// being counted, so that count depends on arrival order between workers.
type serviceGraphPushResult struct {
	series        string
	expiredClient float64
	expiredServer float64
	droppedEdges  float64
	droppedSpans  float64
}

// pushServiceGraphEdges pushes a mix of edges from the given number of
// goroutines, then expires what is left. Latencies are multiples of 1/4s so
// histogram sums do not depend on the order of the observations. Counters are
// returned as deltas, since the tenant's counters are global.
func pushServiceGraphEdges(t *testing.T, tenant string, edges, goroutines int) serviceGraphPushResult {
	t.Helper()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	// Every pending edge is already expired, but Expire only runs once, after
	// all pushes, so pairing does not depend on timing.
	cfg.Wait = -time.Second
	cfg.Workers = 0
	cfg.MaxItems = 2 * edges
	cfg.HistogramBuckets = []float64{0.3, 1}
	cfg.Dimensions = []string{"beast", "god"}
	cfg.EnableVirtualNodeLabel = true
	cfg.EnableMessagingSystemLatencyHistogram = true
	cfg.Subprocessors[ConnectionInfo] = true
	cfg.FilterPolicies = []filterconfig.FilterPolicy{{
		Exclude: &filterconfig.PolicyMatch{
			MatchType:  filterconfig.Strict,
			Attributes: []filterconfig.MatchPolicyAttribute{{Key: "span.filtered", Value: "yes"}},
		},
	}}

	testRegistry := registry.NewTestRegistry()
	proc, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	p := proc.(*Processor)
	defer p.Shutdown(context.Background())

	counters := func() serviceGraphPushResult {
		return serviceGraphPushResult{
			expiredClient: testutil.ToFloat64(p.metricExpiredEdges.WithLabelValues(trace_v1.Span_SPAN_KIND_CLIENT.String())),
			expiredServer: testutil.ToFloat64(p.metricExpiredEdges.WithLabelValues(trace_v1.Span_SPAN_KIND_SERVER.String())),
			droppedEdges:  testutil.ToFloat64(p.metricDroppedEdges),
			droppedSpans:  testutil.ToFloat64(p.metricDroppedSpans),
		}
	}
	before := counters()

	// Each goroutine pushes its spans in requests of a few spans each. The
	// client half of edge i goes to goroutine i, the server half to i+1.
	// Dimensions come from one side only: without the client/server prefix,
	// a dimension set by both halves takes whichever value arrives last.
	spans := make([][]*trace_v1.ResourceSpans, goroutines)
	add := func(g int, span *trace_v1.Span, attrs ...*common_v1.KeyValue) {
		spans[g%goroutines] = append(spans[g%goroutines], &trace_v1.ResourceSpans{
			Resource:   &resource_v1.Resource{Attributes: attrs},
			ScopeSpans: []*trace_v1.ScopeSpans{{Spans: []*trace_v1.Span{span}}},
		})
	}
	for i := 0; i < edges; i++ {
		client, server := concurrencyTestSpans(i)
		if client != nil {
			add(i, client,
				tempopb.MakeKeyValueStringPtr("service.name", "client-"+strconv.Itoa(i%3)),
				tempopb.MakeKeyValueStringPtr("beast", "beast-"+strconv.Itoa(i%4)))
		}
		if server != nil {
			add(i+1, server, tempopb.MakeKeyValueStringPtr("service.name", "server-"+strconv.Itoa(i%5)))
		}
	}

	var wg sync.WaitGroup
	for _, rs := range spans {
		wg.Go(func() {
			const perRequest = 7
			for len(rs) > 0 {
				n := min(perRequest, len(rs))
				p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: rs[:n]})
				rs = rs[n:]
			}
		})
	}
	wg.Wait()
	p.store.Expire()

	after := counters()
	return serviceGraphPushResult{
		series:        testRegistry.String(),
		expiredClient: after.expiredClient - before.expiredClient,
		expiredServer: after.expiredServer - before.expiredServer,
		droppedEdges:  after.droppedEdges - before.droppedEdges,
		droppedSpans:  after.droppedSpans - before.droppedSpans,
	}
}

// concurrencyTestSpans returns the client and server spans of edge i. Either
// may be nil. Edges cycle through the kinds the processor handles differently.
func concurrencyTestSpans(i int) (client, server *trace_v1.Span) {
	traceID := make([]byte, 16)
	binary.BigEndian.PutUint64(traceID[:8], 0xfeed)
	binary.BigEndian.PutUint64(traceID[8:], uint64(i))
	clientSpanID := make([]byte, 8)
	binary.BigEndian.PutUint64(clientSpanID, uint64(2*i+1))
	serverSpanID := make([]byte, 8)
	binary.BigEndian.PutUint64(serverSpanID, uint64(2*i+2))

	const base = uint64(1_700_000_000_000_000_000)
	quarter := uint64(250 * time.Millisecond)
	status := &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK}
	if i%7 == 0 {
		status = &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_ERROR}
	}

	client = &trace_v1.Span{
		TraceId:           traceID,
		SpanId:            clientSpanID,
		Kind:              trace_v1.Span_SPAN_KIND_CLIENT,
		StartTimeUnixNano: base,
		EndTimeUnixNano:   base + uint64(i%4+1)*quarter,
		Status:            status,
		Attributes:        []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("god", "god-"+strconv.Itoa(i%2))},
	}
	server = &trace_v1.Span{
		TraceId:           traceID,
		SpanId:            serverSpanID,
		ParentSpanId:      clientSpanID,
		Kind:              trace_v1.Span_SPAN_KIND_SERVER,
		StartTimeUnixNano: base + quarter,
		EndTimeUnixNano:   base + uint64(i%3+2)*quarter,
		Status:            &trace_v1.Status{Code: trace_v1.Status_STATUS_CODE_OK},
	}

	switch i % 10 {
	case 1:
		// Database client span: completes without a server span.
		client.Attributes = append(client.Attributes, tempopb.MakeKeyValueStringPtr("db.namespace", "orders"))
		return client, nil
	case 2:
		// Root server span: expires as a virtual "user" client.
		server.ParentSpanId = nil
		return nil, server
	case 3:
		// Client span to an uninstrumented peer: expires as a virtual server.
		client.Attributes = append(client.Attributes, tempopb.MakeKeyValueStringPtr("peer.service", "external"))
		return client, nil
	case 4:
		// Client span whose server never arrives and has no peer: expires unmatched.
		return client, nil
	case 5:
		// Filtered server span: its client half is dropped, whichever arrives first.
		server.Attributes = append(server.Attributes, tempopb.MakeKeyValueStringPtr("filtered", "yes"))
	case 6:
		// Messaging edge, consumed a quarter second after it was produced.
		client.Kind = trace_v1.Span_SPAN_KIND_PRODUCER
		server.Kind = trace_v1.Span_SPAN_KIND_CONSUMER
		server.StartTimeUnixNano = client.EndTimeUnixNano + quarter
		server.EndTimeUnixNano = server.StartTimeUnixNano + quarter
	}
	return client, server
}

// TestServiceGraphs_concurrentPushesWithExpiry runs pushes, expiry and the
// real registry concurrently. It exists for the race detector, which CI runs:
// halves of an edge come from different goroutines and every pending edge is
// already expired, so completion and expiry race on the same series.
func TestServiceGraphs_concurrentPushesWithExpiry(t *testing.T) {
	for _, mode := range []registry.HistogramMode{registry.HistogramModeClassic, registry.HistogramModeNative} {
		t.Run(registry.HistogramModeToString[mode], func(t *testing.T) {
			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.Wait = -time.Second
			cfg.Workers = 0
			cfg.MaxItems = 100_000
			cfg.HistogramOverride = mode
			cfg.Dimensions = []string{"beast", "god"}
			cfg.EnableVirtualNodeLabel = true
			cfg.Subprocessors[ConnectionInfo] = true

			registryCfg := &registry.Config{}
			registryCfg.RegisterFlagsAndApplyDefaults("", nil)
			managedRegistry := registry.New(registryCfg, serviceGraphRegistryOverrides{
				nativeHistogramBucketFactor:     1.1,
				nativeHistogramMaxBucketNumber:  100,
				nativeHistogramMinResetDuration: 15 * time.Minute,
			}, t.Name(), &serviceGraphCapturingAppender{}, log.NewNopLogger(), serviceGraphNoopLimiter{})
			defer managedRegistry.Close()

			proc, err := New(cfg, t.Name(), managedRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			p := proc.(*Processor)
			defer p.Shutdown(context.Background())
			droppedBefore := testutil.ToFloat64(p.metricDroppedSpans)

			const (
				edges      = 5_000
				goroutines = 8
			)
			spans := make([][]*trace_v1.ResourceSpans, goroutines)
			for i := 0; i < edges; i++ {
				client, server := concurrencyTestSpans(i)
				for g, span := range []*trace_v1.Span{client, server} {
					if span == nil {
						continue
					}
					spans[(i+g)%goroutines] = append(spans[(i+g)%goroutines], &trace_v1.ResourceSpans{
						Resource:   &resource_v1.Resource{Attributes: []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("service.name", "svc-"+strconv.Itoa((i+g)%4))}},
						ScopeSpans: []*trace_v1.ScopeSpans{{Spans: []*trace_v1.Span{span}}},
					})
				}
			}

			stop := make(chan struct{})
			var expirers sync.WaitGroup
			for range 2 {
				expirers.Go(func() {
					for {
						select {
						case <-stop:
							return
						default:
							p.store.Expire()
						}
					}
				})
			}

			var pushers sync.WaitGroup
			for _, rs := range spans {
				pushers.Go(func() {
					for len(rs) > 0 {
						n := min(5, len(rs))
						p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: rs[:n]})
						rs = rs[n:]
					}
				})
			}
			pushers.Wait()
			close(stop)
			expirers.Wait()
			p.store.Expire()

			require.Equal(t, droppedBefore, testutil.ToFloat64(p.metricDroppedSpans))
		})
	}
}

// TestServiceGraphs_maxItemsAcrossShards checks that max_items caps the
// pending edges of the whole store, and that only buffered halves count.
func TestServiceGraphs_maxItemsAcrossShards(t *testing.T) {
	const maxItems = 10

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Wait = -time.Second // Expire evicts every pending edge
	cfg.Workers = 0
	cfg.MaxItems = maxItems
	cfg.FilterPolicies = []filterconfig.FilterPolicy{{
		Exclude: &filterconfig.PolicyMatch{
			MatchType:  filterconfig.Strict,
			Attributes: []filterconfig.MatchPolicyAttribute{{Key: "span.filtered", Value: "yes"}},
		},
	}}

	proc, err := New(cfg, t.Name(), registry.NewTestRegistry(), log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	p := proc.(*Processor)
	defer p.Shutdown(context.Background())

	droppedBefore := testutil.ToFloat64(p.metricDroppedSpans)
	dropped := func() float64 { return testutil.ToFloat64(p.metricDroppedSpans) - droppedBefore }
	push := func(spans ...*trace_v1.Span) {
		p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: []*trace_v1.ResourceSpans{{
			Resource:   &resource_v1.Resource{Attributes: []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("service.name", "svc")}},
			ScopeSpans: []*trace_v1.ScopeSpans{{Spans: spans}},
		}}})
	}
	// pushClients pushes n client spans to a server that never reports,
	// starting at edge index first.
	pushClients := func(first, n int) {
		for k := first; k < first+n; k++ {
			client, _ := concurrencyTestSpans(10*k + 4)
			push(client)
		}
	}

	// Database client spans complete at once and hold no slot.
	for k := 0; k < 500; k++ {
		client, _ := concurrencyTestSpans(10*k + 1)
		push(client)
	}
	// A client half is buffered, then dropped when its filtered server half
	// arrives, which frees its slot.
	for k := 0; k < 50; k++ {
		client, server := concurrencyTestSpans(10*k + 5)
		push(client)
		push(server)
	}

	pushClients(0, maxItems)
	require.Zero(t, dropped(), "the cap admits max_items pending edges")
	pushClients(maxItems, 1)
	require.Equal(t, 1.0, dropped(), "and no more")

	p.store.Expire()
	pushClients(maxItems+1, maxItems)
	require.Equal(t, 1.0, dropped(), "expiry frees the slots")
}

// TestServiceGraphs_expiryWorkersCoverEveryShard checks that the expiry
// workers sweep every shard of the store, and stop on Shutdown.
func TestServiceGraphs_expiryWorkersCoverEveryShard(t *testing.T) {
	// The registry's first label builder starts the drain sanitizer's cache
	// goroutine, which must not belong to the bubble.
	testRegistry := registry.NewTestRegistry()
	testRegistry.NewLabelBuilder()

	synctest.Test(t, func(t *testing.T) {
		const edges = 1_000

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.Wait = time.Second
		cfg.Workers = 3
		cfg.MaxItems = edges

		proc, err := New(cfg, t.Name(), testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		p := proc.(*Processor)

		// Client spans to an uninstrumented peer: each completes as a virtual
		// node only when its shard is swept.
		rs := &trace_v1.ResourceSpans{
			Resource:   &resource_v1.Resource{Attributes: []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("service.name", "client")}},
			ScopeSpans: []*trace_v1.ScopeSpans{{}},
		}
		for i := 0; i < edges; i++ {
			client, _ := concurrencyTestSpans(10 * i) // a plain client/server edge
			client.Attributes = []*common_v1.KeyValue{tempopb.MakeKeyValueStringPtr("peer.service", "external")}
			rs.ScopeSpans[0].Spans = append(rs.ScopeSpans[0].Spans, client)
		}
		p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: []*trace_v1.ResourceSpans{rs}})
		require.Zero(t, sumSeries(testRegistry.String(), metricRequestTotal))

		// The edges expire within Wait; the workers tick every 2s.
		time.Sleep(3 * time.Second)
		synctest.Wait()
		require.Equal(t, float64(edges), sumSeries(testRegistry.String(), metricRequestTotal))

		// synctest.Test fails if a worker goroutine outlives Shutdown.
		p.Shutdown(context.Background())
	})
}
