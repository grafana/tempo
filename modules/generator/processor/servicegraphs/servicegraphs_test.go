package servicegraphs

import (
	"context"
	"errors"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/protobuf/jsonpb"
	"github.com/grafana/tempo/v3/modules/generator/processor/servicegraphs/store"
	"github.com/grafana/tempo/v3/modules/generator/registry"
	"github.com/grafana/tempo/v3/modules/overrides/histograms"
	filterconfig "github.com/grafana/tempo/v3/pkg/spanfilter/config"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	v1 "github.com/grafana/tempo/v3/pkg/tempopb/common/v1"
	resourcev1 "github.com/grafana/tempo/v3/pkg/tempopb/resource/v1"
	tracev1 "github.com/grafana/tempo/v3/pkg/tempopb/trace/v1"
	tempo_util "github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/prometheus/client_golang/prometheus"
	prometheus_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/exemplar"
	prom_histogram "github.com/prometheus/prometheus/model/histogram"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/metadata"
	"github.com/prometheus/prometheus/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	semconv "go.opentelemetry.io/otel/semconv/v1.25.0"
	semconvnew "go.opentelemetry.io/otel/semconv/v1.34.0"
)

// NOTE: This is a way to know if the contents of the semconv package have changed.
// Since we rely on the key contents in the span attributes, we want to know if
// there is ever a change to the ones we rely on.  This is not a complete test,
// but just a quick way to know about changes upstream.
func TestSemconvKeys(t *testing.T) {
	require.Equal(t, string(semconv.DBNameKey), "db.name")
	require.Equal(t, string(semconv.DBSystemKey), "db.system")
	require.Equal(t, string(semconv.PeerServiceKey), "peer.service")
	require.Equal(t, string(semconv.NetworkPeerAddressKey), "network.peer.address")
	require.Equal(t, string(semconv.NetworkPeerPortKey), "network.peer.port")
	require.Equal(t, string(semconv.ServerAddressKey), "server.address")
	require.Equal(t, string(semconvnew.DBNamespaceKey), "db.namespace")
	require.Equal(t, string(semconvnew.DBSystemNameKey), "db.system.name")
}

// TestServiceGraphs_defaultDatabaseAttributeOrder locks in the order in which
// database attributes are consulted, since the first match wins and reordering
// them changes the node names an existing pipeline emits. Attributes naming the
// database (db.namespace, db.name) come before those naming the DBMS product
// (db.system, db.system.name), and db.system.name is placed after the db.system
// it replaced in semconv v1.30.0 so that spans carrying the older key are
// unaffected.
func TestServiceGraphs_defaultDatabaseAttributeOrder(t *testing.T) {
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	require.Equal(t, []string{"peer.service", "db.name", "db.system", "db.system.name"}, cfg.PeerAttributes)
	require.Equal(t, []string{"db.namespace", "db.name", "db.system", "db.system.name"}, cfg.DatabaseNameAttributes)
}

func TestServiceGraphs(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"beast", "god"}
	cfg.EnableMessagingSystemLatencyHistogram = true

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	requesterToServerLabels := labels.FromMap(map[string]string{
		"client": "mythical-requester",
		"server": "mythical-server",
		"beast":  "manticore",
		"god":    "zeus",
	})
	serverToDatabaseLabels := labels.FromMap(map[string]string{
		"client":          "mythical-server",
		"server":          "postgres",
		"connection_type": "database",
	})
	requesterToRecorderLabels := labels.FromMap(map[string]string{
		"client":          "mythical-requester",
		"server":          "mythical-recorder",
		"connection_type": "messaging_system",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, requesterToServerLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, serverToDatabaseLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, serverToDatabaseLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToRecorderLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, requesterToRecorderLabels))

	// histograms
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(requesterToServerLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(requesterToServerLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, requesterToServerLabels))
	assert.InDelta(t, 0.045, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, requesterToServerLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(requesterToServerLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(requesterToServerLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_count`, requesterToServerLabels))
	assert.InDelta(t, 0.029, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, requesterToServerLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(serverToDatabaseLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(serverToDatabaseLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, serverToDatabaseLabels))
	assert.InDelta(t, 0.023, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, serverToDatabaseLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(serverToDatabaseLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(serverToDatabaseLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_count`, serverToDatabaseLabels))
	assert.InDelta(t, 0.023, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, serverToDatabaseLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(requesterToRecorderLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(requesterToRecorderLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, requesterToRecorderLabels))
	assert.InDelta(t, 0.000068, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, requesterToRecorderLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(requesterToRecorderLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(requesterToRecorderLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_count`, requesterToRecorderLabels))
	assert.InDelta(t, 0.000693, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, requesterToRecorderLabels), 0.001)

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_messaging_system_seconds_bucket`, withLe(requesterToRecorderLabels, 0.04)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_messaging_system_seconds_bucket`, withLe(requesterToRecorderLabels, math.Inf(1))))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_messaging_system_seconds_count`, requesterToRecorderLabels))
	assert.Equal(t, 0.0098816, testRegistry.Query(`traces_service_graph_request_messaging_system_seconds_sum`, requesterToRecorderLabels))
}

func TestServiceGraphs_prefixDimensions(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"beast", "god"}
	cfg.EnableClientServerPrefix = true

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	requesterToServerLabels := labels.FromMap(map[string]string{
		"client":       "mythical-requester",
		"server":       "mythical-server",
		"client_beast": "manticore",
		"server_beast": "manticore",
		"client_god":   "ares",
		"server_god":   "zeus",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServerLabels))
}

func TestServiceGraphs_MessagingSystemLatencyHistogram(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"beast", "god"}
	cfg.EnableMessagingSystemLatencyHistogram = true

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	requesterToRecorderLabels := labels.FromMap(map[string]string{
		"client":          "mythical-requester",
		"server":          "mythical-recorder",
		"connection_type": "messaging_system",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_messaging_system_seconds_count`, requesterToRecorderLabels))
}

func TestServiceGraphs_failedRequests(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-failed-requests.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	requesterToServerLabels := labels.FromMap(map[string]string{
		"client": "mythical-requester",
		"server": "mythical-server",
	})
	serverToDatabaseLabels := labels.FromMap(map[string]string{
		"client":          "mythical-server",
		"server":          "postgres",
		"connection_type": "database",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServerLabels))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_failed_total`, requesterToServerLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, serverToDatabaseLabels))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_failed_total`, serverToDatabaseLabels))
}

func TestServiceGraphs_applyFilterPolicy(t *testing.T) {
	cases := []struct {
		name                     string
		filterPolicies           []filterconfig.FilterPolicy
		expectedRequesterServer  float64
		expectedServerDatabase   float64
		expectedRequesterMessage float64
	}{
		{
			name:                     "no_filters",
			filterPolicies:           nil,
			expectedRequesterServer:  1.0,
			expectedServerDatabase:   1.0,
			expectedRequesterMessage: 1.0,
		},
		{
			name: "include_requester_only",
			filterPolicies: []filterconfig.FilterPolicy{
				{
					Include: &filterconfig.PolicyMatch{
						MatchType: filterconfig.Strict,
						Attributes: []filterconfig.MatchPolicyAttribute{
							{Key: "resource.service.name", Value: "mythical-requester"},
						},
					},
				},
			},
			expectedRequesterServer:  0.0,
			expectedServerDatabase:   0.0,
			expectedRequesterMessage: 0.0,
		},
		{
			name: "include_server_only",
			filterPolicies: []filterconfig.FilterPolicy{
				{
					Include: &filterconfig.PolicyMatch{
						MatchType: filterconfig.Strict,
						Attributes: []filterconfig.MatchPolicyAttribute{
							{Key: "resource.service.name", Value: "mythical-server"},
						},
					},
				},
			},
			expectedRequesterServer:  0.0,
			expectedServerDatabase:   1.0,
			expectedRequesterMessage: 0.0,
		},
		{
			name: "exclude_requester",
			filterPolicies: []filterconfig.FilterPolicy{
				{
					Exclude: &filterconfig.PolicyMatch{
						MatchType: filterconfig.Strict,
						Attributes: []filterconfig.MatchPolicyAttribute{
							{Key: "resource.service.name", Value: "mythical-requester"},
						},
					},
				},
			},
			expectedRequesterServer:  0.0,
			expectedServerDatabase:   1.0,
			expectedRequesterMessage: 0.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testRegistry := registry.NewTestRegistry()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.HistogramBuckets = []float64{0.04}
			cfg.EnableMessagingSystemLatencyHistogram = true
			cfg.FilterPolicies = tc.filterPolicies

			p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			request, err := loadTestData("testdata/trace-with-queue-database.json")
			require.NoError(t, err)

			p.PushSpans(context.Background(), request)

			requesterToServerLabels := labels.FromMap(map[string]string{
				"client": "mythical-requester",
				"server": "mythical-server",
			})
			serverToDatabaseLabels := labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "postgres",
				"connection_type": "database",
			})
			requesterToRecorderLabels := labels.FromMap(map[string]string{
				"client":          "mythical-requester",
				"server":          "mythical-recorder",
				"connection_type": "messaging_system",
			})

			assert.Equal(t, tc.expectedRequesterServer, testRegistry.Query(`traces_service_graph_request_total`, requesterToServerLabels))
			assert.Equal(t, tc.expectedServerDatabase, testRegistry.Query(`traces_service_graph_request_total`, serverToDatabaseLabels))
			assert.Equal(t, tc.expectedRequesterMessage, testRegistry.Query(`traces_service_graph_request_total`, requesterToRecorderLabels))
		})
	}
}

func TestServiceGraphs_invalidMaxItems(t *testing.T) {
	for _, maxItems := range []int{0, -1} {
		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.MaxItems = maxItems

		_, err := New(cfg, "test", &registry.TestRegistry{}, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.ErrorContains(t, err, "max_items must be greater than zero")
	}
}

func TestServiceGraphs_tooManySpansErr(t *testing.T) {
	testRegistry := registry.TestRegistry{}

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.MaxItems = 1
	p, err := New(cfg, "test", &testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	err = p.(*Processor).consume(request.Batches)
	var tmsErr *tooManySpansError
	assert.True(t, errors.As(err, &tmsErr))
}

func TestServiceGraphs_virtualNodes(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.0005, 0.04}
	cfg.Wait = time.Nanosecond

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-virtual-nodes.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	p.(*Processor).store.Expire()

	userToServerLabels := labels.FromMap(map[string]string{
		"client":          "user",
		"server":          "mythical-server",
		"connection_type": "virtual_node",
	})

	clientToVirtualPeerLabels := labels.FromMap(map[string]string{
		"client":          "mythical-requester",
		"server":          "external-payments-platform",
		"connection_type": "virtual_node",
	})

	virtualProducerToConsumer := labels.FromMap(map[string]string{
		"client":          "external-producer",
		"server":          "internal-consumer",
		"connection_type": "virtual_node",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, userToServerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, userToServerLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, clientToVirtualPeerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, clientToVirtualPeerLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, virtualProducerToConsumer))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, virtualProducerToConsumer))

	// The only observation for the virtual server comes from the client span.
	assert.Equal(t, 0.000705792, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, clientToVirtualPeerLabels))
	assert.Equal(t, 0.000705792, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, clientToVirtualPeerLabels))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_count`, clientToVirtualPeerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(clientToVirtualPeerLabels, 0.0005)))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(clientToVirtualPeerLabels, 0.04)))

	// A root server span supplies the duration for the virtual client.
	assert.Equal(t, 0.045834496, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, userToServerLabels))
	assert.Equal(t, 0.045834496, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, userToServerLabels))
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, userToServerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(userToServerLabels, 0.04)))

	// A root consumer span can also identify the virtual client by peer name.
	assert.Equal(t, 0.000705792, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, virtualProducerToConsumer))
	assert.Equal(t, 0.000705792, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, virtualProducerToConsumer))
}

func TestServiceGraphs_exemplarsCarryTraceID(t *testing.T) {
	completedTraceID := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f}
	rootServerTraceID := []byte{0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2a, 0x2b, 0x2c, 0x2d, 0x2e, 0x2f}
	clientSpanID := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}

	tests := []struct {
		name    string
		traceID []byte
		batches []*tracev1.ResourceSpans
		expire  bool
	}{
		{
			name:    "completed edge",
			traceID: completedTraceID,
			batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, completedTraceID, clientSpanID, nil),
				makeServiceGraphBatch("svc-b", tracev1.Span_SPAN_KIND_SERVER, completedTraceID, []byte{0x09}, clientSpanID),
			},
		},
		{
			name:    "expired root server edge",
			traceID: rootServerTraceID,
			batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("svc-b", tracev1.Span_SPAN_KIND_SERVER, rootServerTraceID, []byte{0x0a}, nil),
			},
			expire: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appender := &serviceGraphCapturingAppender{}
			managedRegistry := registry.New(&registry.Config{
				CollectionInterval: time.Hour,
				StaleDuration:      time.Hour,
			}, serviceGraphRegistryOverrides{}, "test", appender, log.NewNopLogger(), serviceGraphNoopLimiter{})
			defer managedRegistry.Close()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.HistogramBuckets = []float64{1}
			cfg.Wait = time.Nanosecond

			p, err := New(cfg, "test", managedRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: tt.batches})
			if tt.expire {
				p.(*Processor).store.Expire()
			}

			managedRegistry.CollectMetrics(context.Background())
			wantTraceID := tempo_util.TraceIDToHexString(tt.traceID)
			assertServiceGraphExemplarTraceID(t, appender, metricRequestServerSeconds+"_bucket", wantTraceID)
			assertServiceGraphExemplarTraceID(t, appender, metricRequestClientSeconds+"_bucket", wantTraceID)
		})
	}
}

func TestServiceGraphs_histogramModesEmitValuesAndExemplars(t *testing.T) {
	tests := []struct {
		name        string
		mode        registry.HistogramMode
		wantClassic bool
		wantNative  bool
	}{
		{name: "classic", mode: registry.HistogramModeClassic, wantClassic: true},
		{name: "native", mode: registry.HistogramModeNative, wantNative: true},
		{name: "both", mode: registry.HistogramModeBoth, wantClassic: true, wantNative: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appender := &serviceGraphCapturingAppender{}
			managedRegistry := registry.New(&registry.Config{
				CollectionInterval: time.Hour,
				StaleDuration:      time.Hour,
			}, serviceGraphRegistryOverrides{
				nativeHistogramBucketFactor:     1.1,
				nativeHistogramMaxBucketNumber:  100,
				nativeHistogramMinResetDuration: 15 * time.Minute,
			}, "test", appender, log.NewNopLogger(), serviceGraphNoopLimiter{})
			defer managedRegistry.Close()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.HistogramBuckets = []float64{0.04}
			cfg.HistogramOverride = tt.mode
			cfg.EnableMessagingSystemLatencyHistogram = true
			cfg.Workers = 0

			p, err := New(cfg, "test", managedRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			request := benchmarkServiceGraphRequestForKind(1, false, benchmarkServiceGraphMessagingEdge)
			p.PushSpans(context.Background(), request)
			managedRegistry.CollectMetrics(context.Background())

			seriesLabels := func(metricName, bucket string) labels.Labels {
				m := map[string]string{
					model.MetricNameLabel: metricName,
					"client":              "client",
					"server":              "server",
					"connection_type":     "messaging_system",
				}
				if bucket != "" {
					m[labels.BucketLabel] = bucket
				}
				return labels.FromMap(m)
			}

			requestSample := requireLatestServiceGraphSample(t, appender, seriesLabels(metricRequestTotal, ""))
			assert.Equal(t, 1.0, requestSample.v)

			traceID := request.Batches[0].ScopeSpans[0].Spans[0].TraceId
			wantTraceID := tempo_util.TraceIDToHexString(traceID)
			histograms := []struct {
				name              string
				sum               float64
				finiteBucketCount float64
				exemplarBucket    string
			}{
				{name: metricRequestClientSeconds, sum: 0.05, finiteBucketCount: 0, exemplarBucket: "+Inf"},
				{name: metricRequestServerSeconds, sum: 0.03, finiteBucketCount: 1, exemplarBucket: "0.04"},
				{name: metricRequestMessagingSystemSeconds, sum: 0.01, finiteBucketCount: 1, exemplarBucket: "0.04"},
			}

			for _, histogram := range histograms {
				if tt.wantClassic {
					assert.Equal(t, 1.0, requireLatestServiceGraphSample(t, appender, seriesLabels(histogram.name+"_count", "")).v)
					assert.InDelta(t, histogram.sum, requireLatestServiceGraphSample(t, appender, seriesLabels(histogram.name+"_sum", "")).v, 1e-9)
					assert.Equal(t, histogram.finiteBucketCount, requireLatestServiceGraphSample(t, appender, seriesLabels(histogram.name+"_bucket", "0.04")).v)
					assert.Equal(t, 1.0, requireLatestServiceGraphSample(t, appender, seriesLabels(histogram.name+"_bucket", "+Inf")).v)
				} else {
					assertServiceGraphMetricAbsent(t, appender, histogram.name+"_count")
					assertServiceGraphMetricAbsent(t, appender, histogram.name+"_sum")
					assertServiceGraphMetricAbsent(t, appender, histogram.name+"_bucket")
				}

				if tt.wantNative {
					native := requireLatestServiceGraphHistogram(t, appender, seriesLabels(histogram.name, ""))
					assert.Equal(t, uint64(1), native.h.Count)
					assert.InDelta(t, histogram.sum, native.h.Sum, 1e-9)
				} else {
					assertServiceGraphHistogramAbsent(t, appender, histogram.name)
				}

				exemplarMetric := histogram.name
				exemplarBucket := ""
				if tt.wantClassic {
					exemplarMetric += "_bucket"
					exemplarBucket = histogram.exemplarBucket
				}
				assertServiceGraphExemplar(t, appender, seriesLabels(exemplarMetric, exemplarBucket), wantTraceID, histogram.sum)
			}

			wantSamples := 2 // request counter initialization and current value
			if tt.wantClassic {
				wantSamples = 26
			}
			wantHistograms := 0
			if tt.wantNative {
				wantHistograms = 6 // zero and current native sample for three histograms
			}
			require.Len(t, appender.samples, wantSamples)
			require.Len(t, appender.histograms, wantHistograms)
			require.Len(t, appender.exemplars, len(histograms))
		})
	}
}

func TestServiceGraphs_virtualNodesExtraLabelsForUninstrumentedServices(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.EnableVirtualNodeLabel = true
	cfg.Wait = time.Nanosecond

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-virtual-nodes.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	p.(*Processor).store.Expire()

	userToServerLabels := labels.FromMap(map[string]string{
		"client":          "user",
		"server":          "mythical-server",
		"connection_type": "virtual_node",
		virtualNodeLabel:  "client",
	})

	clientToVirtualPeerLabels := labels.FromMap(map[string]string{
		"client":          "mythical-requester",
		"server":          "external-payments-platform",
		"connection_type": "virtual_node",
		virtualNodeLabel:  "server",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, userToServerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, userToServerLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, clientToVirtualPeerLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, clientToVirtualPeerLabels))
}

func TestServiceGraphs_virtualNodeLabelDoesNotChangeConfig(t *testing.T) {
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.EnableVirtualNodeLabel = true

	p, err := New(cfg, "test", registry.NewTestRegistry(), log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	// The instance replaces the processor whenever these differ.
	require.Equal(t, cfg, p.(*Processor).Cfg)
}

func TestServiceGraphs_expiredEdges(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.EnableVirtualNodeLabel = true
	cfg.Wait = time.Nanosecond

	const tenant = "expired-edge-test"

	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	/*
		1 unmatched edge - root span with type server
		1 matched edge - client/server spans
		1 unmatched edge - client span with a db name
		1 unmatched edge - server span. this should count as expired!
	*/
	request, err := loadTestData("testdata/trace-with-expired-edges.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	p.(*Processor).store.Expire()

	expiredEdges := prometheus_testutil.ToFloat64(metricExpiredEdges.WithLabelValues(tenant, tracev1.Span_SPAN_KIND_SERVER.String()))
	assert.Equal(t, 1.0, expiredEdges)

	totalEdges, err := test.GetCounterVecValue(metricTotalEdges, tenant)
	require.NoError(t, err)
	assert.Equal(t, 4.0, totalEdges)

	droppedSpans, err := test.GetCounterVecValue(metricDroppedSpans, tenant)
	require.NoError(t, err)
	assert.Equal(t, 0.0, droppedSpans)
}

func TestServiceGraphs_expiredEdgesByUnmatchedSpanKind(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Wait = time.Nanosecond

	const tenant = "expired-edge-span-kind-test"

	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	testCases := []struct {
		name         string
		kind         tracev1.Span_SpanKind
		parentSpanID []byte
	}{
		{name: "client", kind: tracev1.Span_SPAN_KIND_CLIENT},
		{name: "server", kind: tracev1.Span_SPAN_KIND_SERVER, parentSpanID: []byte{0x10}},
		{name: "producer", kind: tracev1.Span_SPAN_KIND_PRODUCER},
		{name: "consumer", kind: tracev1.Span_SPAN_KIND_CONSUMER, parentSpanID: []byte{0x11}},
	}

	batches := make([]*tracev1.ResourceSpans, 0, len(testCases))
	for i, tc := range testCases {
		id := byte(i + 1)
		batches = append(batches, makeServiceGraphBatch(tc.name, tc.kind, []byte{id}, []byte{id}, tc.parentSpanID))
	}

	p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: batches})
	p.(*Processor).store.Expire()

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			expiredEdges := prometheus_testutil.ToFloat64(metricExpiredEdges.WithLabelValues(tenant, tc.kind.String()))
			assert.Equal(t, 1.0, expiredEdges)
		})
	}
}

func TestServiceGraphs_droppedEdgesMetric(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	const tenant = "dropped-edge-test"

	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x01}
	spanID := []byte{0x02}
	p.(*Processor).store.AddDroppedSpanSideFromBytes(traceID, spanID, store.Server)

	request := &tempopb.PushSpansRequest{
		Batches: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-a"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								SpanId:            spanID,
								Kind:              tracev1.Span_SPAN_KIND_CLIENT,
								StartTimeUnixNano: 1,
								EndTimeUnixNano:   2,
							},
						},
					},
				},
			},
		},
	}

	p.PushSpans(context.Background(), request)

	droppedEdges, err := test.GetCounterVecValue(metricDroppedEdges, tenant)
	require.NoError(t, err)
	assert.Equal(t, 1.0, droppedEdges)
}

func TestServiceGraphs_droppedEdgesMetric_fromFilteredCounterpart(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.FilterPolicies = []filterconfig.FilterPolicy{
		{
			Exclude: &filterconfig.PolicyMatch{
				MatchType: filterconfig.Strict,
				Attributes: []filterconfig.MatchPolicyAttribute{
					{Key: "resource.service.name", Value: "svc-a"},
				},
			},
		},
	}

	const tenant = "dropped-edge-filtered-counterpart-test"

	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x01}
	clientSpanID := []byte{0x02}

	request := &tempopb.PushSpansRequest{
		Batches: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-a"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								SpanId:            clientSpanID,
								Kind:              tracev1.Span_SPAN_KIND_CLIENT,
								StartTimeUnixNano: 1,
								EndTimeUnixNano:   2,
							},
						},
					},
				},
			},
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-b"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								ParentSpanId:      clientSpanID,
								SpanId:            []byte{0x03},
								Kind:              tracev1.Span_SPAN_KIND_SERVER,
								StartTimeUnixNano: 3,
								EndTimeUnixNano:   4,
							},
						},
					},
				},
			},
		},
	}

	p.PushSpans(context.Background(), request)

	droppedEdges, err := test.GetCounterVecValue(metricDroppedEdges, tenant)
	require.NoError(t, err)
	assert.Equal(t, 1.0, droppedEdges)
}

func TestServiceGraphs_droppedEdgesMetric_whenFilteredSpanDropsBufferedCounterpart(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.FilterPolicies = []filterconfig.FilterPolicy{
		{
			Exclude: &filterconfig.PolicyMatch{
				MatchType: filterconfig.Strict,
				Attributes: []filterconfig.MatchPolicyAttribute{
					{Key: "resource.service.name", Value: "svc-a"},
				},
			},
		},
	}

	const tenant = "dropped-edge-filtered-buffered-counterpart-test"

	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x11}
	clientSpanID := []byte{0x22}

	request := &tempopb.PushSpansRequest{
		Batches: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-b"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								ParentSpanId:      clientSpanID,
								SpanId:            []byte{0x33},
								Kind:              tracev1.Span_SPAN_KIND_SERVER,
								StartTimeUnixNano: 3,
								EndTimeUnixNano:   4,
							},
						},
					},
				},
			},
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-a"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								SpanId:            clientSpanID,
								Kind:              tracev1.Span_SPAN_KIND_CLIENT,
								StartTimeUnixNano: 1,
								EndTimeUnixNano:   2,
							},
						},
					},
				},
			},
		},
	}

	p.PushSpans(context.Background(), request)

	droppedEdges, err := test.GetCounterVecValue(metricDroppedEdges, tenant)
	require.NoError(t, err)
	assert.Equal(t, 1.0, droppedEdges)
}

func TestServiceGraphs_filteredRootServerSpanDoesNotAddDroppedCounterpart(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.FilterPolicies = []filterconfig.FilterPolicy{
		{
			Exclude: &filterconfig.PolicyMatch{
				MatchType: filterconfig.Strict,
				Attributes: []filterconfig.MatchPolicyAttribute{
					{Key: "resource.service.name", Value: "svc-a"},
				},
			},
		},
	}

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x01}
	request := &tempopb.PushSpansRequest{
		Batches: []*tracev1.ResourceSpans{
			{
				Resource: &resourcev1.Resource{
					Attributes: []*v1.KeyValue{
						{
							Key: "service.name",
							Value: &v1.AnyValue{
								Value: &v1.AnyValue_StringValue{StringValue: "svc-a"},
							},
						},
					},
				},
				ScopeSpans: []*tracev1.ScopeSpans{
					{
						Spans: []*tracev1.Span{
							{
								TraceId:           traceID,
								Kind:              tracev1.Span_SPAN_KIND_SERVER,
								StartTimeUnixNano: 1,
								EndTimeUnixNano:   2,
							},
						},
					},
				},
			},
		},
	}

	p.PushSpans(context.Background(), request)

	assert.False(t, p.(*Processor).store.HasDroppedSpanSideFromBytes(traceID, nil, store.Server))
}

func TestServiceGraphs_databaseVirtualNodes(t *testing.T) {
	cases := []struct {
		name           string
		fixturePath    string
		databaseLabels labels.Labels
		total          float64
		errors         float64
	}{
		{
			name:        "virtualNodesWithoutDatabase",
			fixturePath: "testdata/trace-with-virtual-nodes.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database",
				"connection_type": "database",
			}),
			total:  0.0,
			errors: 0.0,
		},
		{
			name:        "withoutDatabaseName",
			fixturePath: "testdata/trace-without-database-name.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "semconv118",
			fixturePath: "testdata/trace-with-queue-database.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "postgres",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "semconv125",
			fixturePath: "testdata/trace-with-queue-database2.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "semconv125PeerService",
			fixturePath: "testdata/trace-with-queue-database3.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "semconv125NetworkPeerWithPort",
			fixturePath: "testdata/trace-with-queue-database4.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database:5432",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "semconv125NetworkPeerWithoutPort",
			fixturePath: "testdata/trace-with-queue-database5.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mythical-database",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "dbNamespaceAttribute",
			fixturePath: "testdata/trace-with-db-namespace.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mydb",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			name:        "bothDbNameAndNamespace",
			fixturePath: "testdata/trace-with-both-db-attributes.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "priority-db",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			// db.system was renamed to db.system.name in semconv v1.30.0. A span
			// carrying only the new name still has to be recognised as a database.
			name:        "dbSystemNameAttribute",
			fixturePath: "testdata/trace-with-db-system-name.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "postgresql",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
		{
			// v1.30.0 also changed the recognised constants, so db.system and
			// db.system.name can disagree on the same span. The older key keeps
			// winning to preserve the node name existing pipelines already emit.
			name:        "bothDbSystemAndSystemName",
			fixturePath: "testdata/trace-with-db-system-and-system-name.json",
			databaseLabels: labels.FromMap(map[string]string{
				"client":          "mythical-server",
				"server":          "mssql",
				"connection_type": "database",
			}),
			total:  1.0,
			errors: 0.0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testRegistry := registry.NewTestRegistry()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)

			cfg.HistogramBuckets = []float64{0.04}
			cfg.EnableMessagingSystemLatencyHistogram = true

			p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			request, err := loadTestData(tc.fixturePath)
			require.NoError(t, err)

			p.PushSpans(context.Background(), request)

			// counters
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_total`, tc.databaseLabels))
			assert.Equal(t, tc.errors, testRegistry.Query(`traces_service_graph_request_failed_total`, tc.databaseLabels))

			// histograms
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(tc.databaseLabels, 0.04)))
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_client_seconds_bucket`, withLe(tc.databaseLabels, math.Inf(1))))
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, tc.databaseLabels))
			// assert.InDelta(t, 0.023, testRegistry.Query(`traces_service_graph_request_client_seconds_sum`, tc.databaseLabels), 0.001)

			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(tc.databaseLabels, 0.04)))
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_server_seconds_bucket`, withLe(tc.databaseLabels, math.Inf(1))))
			assert.Equal(t, tc.total, testRegistry.Query(`traces_service_graph_request_server_seconds_count`, tc.databaseLabels))
			// assert.InDelta(t, 0.023, testRegistry.Query(`traces_service_graph_request_server_seconds_sum`, tc.databaseLabels), 0.001)
		})
	}
}

func TestServiceGraphs_prefixDimensionsAndEnableExtraLabels(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"db.system", "messaging.system"}
	cfg.EnableClientServerPrefix = true
	cfg.EnableVirtualNodeLabel = true

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	messagingSystemLabels := labels.FromMap(map[string]string{
		"client":                  "mythical-requester",
		"client_messaging_system": "rabbitmq",
		"connection_type":         "messaging_system",
		"server_messaging_system": "rabbitmq",
		"server":                  "mythical-recorder",
	})

	dbSystemSystemLabels := labels.FromMap(map[string]string{
		"client":           "mythical-server",
		"client_db_system": "postgresql",
		"connection_type":  "database",
		"server":           "postgres",
	})

	// counters
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, messagingSystemLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, messagingSystemLabels))

	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, dbSystemSystemLabels))
	assert.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_failed_total`, dbSystemSystemLabels))
}

func TestServiceGraphs_DatabaseNameAttributes(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"beast", "god"}
	cfg.DatabaseNameAttributes = []string{"db.system"}

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(t, err)

	p.PushSpans(context.Background(), request)

	// The server label should be set to the value of db.system
	labels := labels.FromMap(map[string]string{
		"client":          "mythical-server",
		"server":          "postgresql",
		"connection_type": "database",
		"beast":           "",
		"god":             "",
	})
	assert.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, labels))
}

func TestServiceGraphs_connectionInfo(t *testing.T) {
	t.Run("emits connection_info when subprocessor enabled", func(t *testing.T) {
		testRegistry := registry.NewTestRegistry()

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.HistogramBuckets = []float64{0.04}
		cfg.Subprocessors[ConnectionInfo] = true

		p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		defer p.Shutdown(context.Background())

		request, err := loadTestData("testdata/trace-with-queue-database.json")
		require.NoError(t, err)
		p.PushSpans(context.Background(), request)

		requesterToServer := labels.FromMap(map[string]string{
			"client": "mythical-requester",
			"server": "mythical-server",
		})
		serverToDatabase := labels.FromMap(map[string]string{
			"client":          "mythical-server",
			"server":          "postgres",
			"connection_type": "database",
		})
		requesterToRecorder := labels.FromMap(map[string]string{
			"client":          "mythical-requester",
			"server":          "mythical-recorder",
			"connection_type": "messaging_system",
		})

		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, requesterToServer))
		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, serverToDatabase))
		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, requesterToRecorder))

		// RED metrics still emit by default
		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServer))
	})

	t.Run("not emitted when subprocessor disabled", func(t *testing.T) {
		testRegistry := registry.NewTestRegistry()

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.HistogramBuckets = []float64{0.04}
		// ConnectionInfo defaults to false; assert that explicitly here.
		require.False(t, cfg.Subprocessors[ConnectionInfo])

		p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		defer p.Shutdown(context.Background())

		request, err := loadTestData("testdata/trace-with-queue-database.json")
		require.NoError(t, err)
		p.PushSpans(context.Background(), request)

		requesterToServer := labels.FromMap(map[string]string{
			"client": "mythical-requester",
			"server": "mythical-server",
		})
		require.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_connection_info`, requesterToServer))
	})

	t.Run("connection_info stays at 1 regardless of multiplier", func(t *testing.T) {
		testRegistry := registry.NewTestRegistry()

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.HistogramBuckets = []float64{0.04}
		cfg.Subprocessors[ConnectionInfo] = true
		cfg.SpanMultiplierKey = "sampler.param"

		p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		defer p.Shutdown(context.Background())

		request, err := loadTestData("testdata/trace-with-queue-database.json")
		require.NoError(t, err)
		// Attach sampler.param=0.5 to every span so the multiplier resolves to 2.
		for _, rs := range request.Batches {
			for _, ils := range rs.ScopeSpans {
				for _, span := range ils.Spans {
					span.Attributes = append(span.Attributes, &v1.KeyValue{
						Key:   "sampler.param",
						Value: &v1.AnyValue{Value: &v1.AnyValue_DoubleValue{DoubleValue: 0.5}},
					})
				}
			}
		}
		p.PushSpans(context.Background(), request)

		requesterToServer := labels.FromMap(map[string]string{
			"client": "mythical-requester",
			"server": "mythical-server",
		})

		// RED counter reflects the multiplier (1 * (1/0.5) = 2).
		require.Equal(t, 2.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServer))
		// connection_info is a presence gauge: always 1, never scaled.
		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, requesterToServer))
	})

	t.Run("RED disabled, connection_info only", func(t *testing.T) {
		testRegistry := registry.NewTestRegistry()

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.HistogramBuckets = []float64{0.04}
		cfg.Subprocessors[Request] = false
		cfg.Subprocessors[Latency] = false
		cfg.Subprocessors[ConnectionInfo] = true

		p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		defer p.Shutdown(context.Background())

		request, err := loadTestData("testdata/trace-with-queue-database.json")
		require.NoError(t, err)
		p.PushSpans(context.Background(), request)

		requesterToServer := labels.FromMap(map[string]string{
			"client": "mythical-requester",
			"server": "mythical-server",
		})

		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, requesterToServer))
		// RED metrics should not have any values for these labels.
		require.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_total`, requesterToServer))
		require.Equal(t, 0.0, testRegistry.Query(`traces_service_graph_request_client_seconds_count`, requesterToServer))
	})

	t.Run("virtual node connection_info", func(t *testing.T) {
		testRegistry := registry.NewTestRegistry()

		cfg := Config{}
		cfg.RegisterFlagsAndApplyDefaults("", nil)
		cfg.HistogramBuckets = []float64{0.04}
		cfg.Wait = time.Nanosecond
		cfg.Subprocessors[ConnectionInfo] = true

		p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
		require.NoError(t, err)
		defer p.Shutdown(context.Background())

		request, err := loadTestData("testdata/trace-with-virtual-nodes.json")
		require.NoError(t, err)
		p.PushSpans(context.Background(), request)

		p.(*Processor).store.Expire()

		userToServer := labels.FromMap(map[string]string{
			"client":          "user",
			"server":          "mythical-server",
			"connection_type": "virtual_node",
		})
		clientToVirtualPeer := labels.FromMap(map[string]string{
			"client":          "mythical-requester",
			"server":          "external-payments-platform",
			"connection_type": "virtual_node",
		})

		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, userToServer))
		require.Equal(t, 1.0, testRegistry.Query(`traces_service_graph_connection_info`, clientToVirtualPeer))
	})
}

func BenchmarkServiceGraphs(b *testing.B) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	cfg.HistogramBuckets = []float64{0.04}
	cfg.Dimensions = []string{"beast", "god"}

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(b, err)
	defer p.Shutdown(context.Background())

	request, err := loadTestData("testdata/trace-with-queue-database.json")
	require.NoError(b, err)

	for i := 0; i < b.N; i++ {
		p.PushSpans(context.Background(), request)
	}
}

func loadTestData(path string) (*tempopb.PushSpansRequest, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	trace := &tempopb.Trace{}
	err = jsonpb.Unmarshal(f, trace)
	return &tempopb.PushSpansRequest{Batches: trace.ResourceSpans}, err
}

func withLe(lbls labels.Labels, le float64) labels.Labels {
	lb := labels.NewBuilder(lbls)
	lb = lb.Set(labels.BucketLabel, strconv.FormatFloat(le, 'f', -1, 64))
	return lb.Labels()
}

type serviceGraphExemplarSample struct {
	l labels.Labels
	e exemplar.Exemplar
}

type serviceGraphSample struct {
	l labels.Labels
	t int64
	v float64
}

type serviceGraphHistogramSample struct {
	l labels.Labels
	t int64
	h *prom_histogram.Histogram
}

type serviceGraphCapturingAppender struct {
	samples    []serviceGraphSample
	histograms []serviceGraphHistogramSample
	exemplars  []serviceGraphExemplarSample
}

var (
	_ storage.Appendable = (*serviceGraphCapturingAppender)(nil)
	_ storage.Appender   = (*serviceGraphCapturingAppender)(nil)
)

func (c *serviceGraphCapturingAppender) Appender(context.Context) storage.Appender {
	return c
}

func (c *serviceGraphCapturingAppender) Append(ref storage.SeriesRef, lbls labels.Labels, timeMs int64, value float64) (storage.SeriesRef, error) {
	c.samples = append(c.samples, serviceGraphSample{l: lbls.Copy(), t: timeMs, v: value})
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendExemplar(ref storage.SeriesRef, lbls labels.Labels, ex exemplar.Exemplar) (storage.SeriesRef, error) {
	c.exemplars = append(c.exemplars, serviceGraphExemplarSample{
		l: lbls.Copy(),
		e: exemplar.Exemplar{
			Labels: ex.Labels.Copy(),
			Value:  ex.Value,
			Ts:     ex.Ts,
		},
	})
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendHistogram(ref storage.SeriesRef, lbls labels.Labels, timeMs int64, h *prom_histogram.Histogram, _ *prom_histogram.FloatHistogram) (storage.SeriesRef, error) {
	if h != nil {
		c.histograms = append(c.histograms, serviceGraphHistogramSample{l: lbls.Copy(), t: timeMs, h: h.Copy()})
	}
	return ref, nil
}

func (c *serviceGraphCapturingAppender) Commit() error { return nil }

func (c *serviceGraphCapturingAppender) Rollback() error { return nil }

func (c *serviceGraphCapturingAppender) SetOptions(_ *storage.AppendOptions) {}

func (c *serviceGraphCapturingAppender) UpdateMetadata(ref storage.SeriesRef, _ labels.Labels, _ metadata.Metadata) (storage.SeriesRef, error) {
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendCTZeroSample(ref storage.SeriesRef, _ labels.Labels, _, _ int64) (storage.SeriesRef, error) {
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendSTZeroSample(ref storage.SeriesRef, _ labels.Labels, _, _ int64) (storage.SeriesRef, error) {
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendHistogramCTZeroSample(ref storage.SeriesRef, _ labels.Labels, _, _ int64, _ *prom_histogram.Histogram, _ *prom_histogram.FloatHistogram) (storage.SeriesRef, error) {
	return ref, nil
}

func (c *serviceGraphCapturingAppender) AppendHistogramSTZeroSample(ref storage.SeriesRef, _ labels.Labels, _, _ int64, _ *prom_histogram.Histogram, _ *prom_histogram.FloatHistogram) (storage.SeriesRef, error) {
	return ref, nil
}

type serviceGraphNoopLimiter struct{}

var _ registry.Limiter = serviceGraphNoopLimiter{}

func (serviceGraphNoopLimiter) OnAdd(labelHash uint64, _ uint32, lbls labels.Labels) (labels.Labels, uint64) {
	return lbls, labelHash
}

func (serviceGraphNoopLimiter) OnUpdate(uint64, uint32) {}

func (serviceGraphNoopLimiter) OnDelete(uint64, uint32) {}

type serviceGraphRegistryOverrides struct {
	nativeHistogramBucketFactor     float64
	nativeHistogramMaxBucketNumber  uint32
	nativeHistogramMinResetDuration time.Duration
}

var _ registry.Overrides = serviceGraphRegistryOverrides{}

func (serviceGraphRegistryOverrides) MetricsGeneratorMaxActiveSeries(string) uint32 { return 0 }

func (serviceGraphRegistryOverrides) MetricsGeneratorMaxActiveEntities(string) uint32 { return 0 }

func (serviceGraphRegistryOverrides) MetricsGeneratorCollectionInterval(string) time.Duration {
	return time.Hour
}

func (serviceGraphRegistryOverrides) MetricsGeneratorDisableCollection(string) bool { return false }

func (serviceGraphRegistryOverrides) MetricsGeneratorGenerateNativeHistograms(string) histograms.HistogramMethod {
	return histograms.HistogramMethodClassic
}

func (serviceGraphRegistryOverrides) MetricsGeneratorTraceIDLabelName(string) string { return "" }

func (o serviceGraphRegistryOverrides) MetricsGeneratorNativeHistogramBucketFactor(string) float64 {
	return o.nativeHistogramBucketFactor
}

func (o serviceGraphRegistryOverrides) MetricsGeneratorNativeHistogramMaxBucketNumber(string) uint32 {
	return o.nativeHistogramMaxBucketNumber
}

func (o serviceGraphRegistryOverrides) MetricsGeneratorNativeHistogramMinResetDuration(string) time.Duration {
	return o.nativeHistogramMinResetDuration
}

func (serviceGraphRegistryOverrides) MetricsGeneratorSpanNameSanitization(string) string {
	return registry.SpanNameSanitizationDisabled
}

func (serviceGraphRegistryOverrides) MetricsGeneratorMaxCardinalityPerLabel(string) uint64 {
	return 0
}

func assertServiceGraphExemplarTraceID(t *testing.T, appender *serviceGraphCapturingAppender, metricName, traceID string) {
	t.Helper()

	for _, sample := range appender.exemplars {
		if sample.l.Get(model.MetricNameLabel) != metricName {
			continue
		}
		require.Equal(t, traceID, sample.e.Labels.Get("traceID"))
		return
	}

	require.Failf(t, "missing exemplar", "metric %s with traceID %s not found in %#v", metricName, traceID, appender.exemplars)
}

func requireLatestServiceGraphSample(t *testing.T, appender *serviceGraphCapturingAppender, wantLabels labels.Labels) serviceGraphSample {
	t.Helper()

	var latest serviceGraphSample
	found := false
	for _, sample := range appender.samples {
		if !labels.Equal(serviceGraphLabelsWithoutInstance(sample.l), wantLabels) {
			continue
		}
		if !found || sample.t > latest.t {
			latest = sample
			found = true
		}
	}
	require.Truef(t, found, "sample %s not found in %#v", wantLabels, appender.samples)
	return latest
}

func requireLatestServiceGraphHistogram(t *testing.T, appender *serviceGraphCapturingAppender, wantLabels labels.Labels) serviceGraphHistogramSample {
	t.Helper()

	var latest serviceGraphHistogramSample
	found := false
	for _, sample := range appender.histograms {
		if !labels.Equal(serviceGraphLabelsWithoutInstance(sample.l), wantLabels) {
			continue
		}
		if !found || sample.t > latest.t {
			latest = sample
			found = true
		}
	}
	require.Truef(t, found, "histogram %s not found in %#v", wantLabels, appender.histograms)
	return latest
}

func assertServiceGraphMetricAbsent(t *testing.T, appender *serviceGraphCapturingAppender, metricName string) {
	t.Helper()
	for _, sample := range appender.samples {
		assert.NotEqual(t, metricName, sample.l.Get(model.MetricNameLabel))
	}
}

func assertServiceGraphHistogramAbsent(t *testing.T, appender *serviceGraphCapturingAppender, metricName string) {
	t.Helper()
	for _, sample := range appender.histograms {
		assert.NotEqual(t, metricName, sample.l.Get(model.MetricNameLabel))
	}
}

func assertServiceGraphExemplar(t *testing.T, appender *serviceGraphCapturingAppender, wantLabels labels.Labels, traceID string, value float64) {
	t.Helper()

	matches := 0
	for _, sample := range appender.exemplars {
		if !labels.Equal(serviceGraphLabelsWithoutInstance(sample.l), wantLabels) {
			continue
		}
		matches++
		assert.Equal(t, traceID, sample.e.Labels.Get("traceID"))
		assert.InDelta(t, value, sample.e.Value, 1e-9)
	}
	require.Equalf(t, 1, matches, "exemplar %s with traceID %s not found exactly once in %#v", wantLabels, traceID, appender.exemplars)
}

func serviceGraphLabelsWithoutInstance(lbls labels.Labels) labels.Labels {
	lb := labels.NewBuilder(lbls)
	lb.Del("__metrics_gen_instance")
	return lb.Labels()
}

func makeServiceGraphBatch(svcName string, kind tracev1.Span_SpanKind, traceID, spanID, parentSpanID []byte, spanAttrs ...*v1.KeyValue) *tracev1.ResourceSpans {
	return &tracev1.ResourceSpans{
		Resource: &resourcev1.Resource{
			Attributes: []*v1.KeyValue{
				tempopb.MakeKeyValueStringPtr("service.name", svcName),
			},
		},
		ScopeSpans: []*tracev1.ScopeSpans{
			{
				Spans: []*tracev1.Span{
					{
						TraceId:           traceID,
						SpanId:            spanID,
						ParentSpanId:      parentSpanID,
						Kind:              kind,
						StartTimeUnixNano: 1,
						EndTimeUnixNano:   2,
						Attributes:        spanAttrs,
					},
				},
			},
		},
	}
}

// TestServiceGraphs_nonRootServerSpanPeerAttributesDoNotChangeSeries locks in
// that peer attributes on an ordinary non-root server span do not influence
// the emitted service graph series: the completed edge uses the client and
// server service names, and the peer value surfaces nowhere.
func TestServiceGraphs_nonRootServerSpanPeerAttributesDoNotChangeSeries(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Wait = time.Nanosecond

	p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x0a}
	clientSpanID := []byte{0x0b}

	peerAttr := &v1.KeyValue{
		Key: string(semconv.PeerServiceKey),
		Value: &v1.AnyValue{
			Value: &v1.AnyValue_StringValue{StringValue: "external-peer"},
		},
	}

	request := &tempopb.PushSpansRequest{
		Batches: []*tracev1.ResourceSpans{
			makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, traceID, clientSpanID, nil),
			makeServiceGraphBatch("svc-b", tracev1.Span_SPAN_KIND_SERVER, traceID, []byte{0x0c}, clientSpanID, peerAttr),
		},
	}

	p.PushSpans(context.Background(), request)
	p.(*Processor).store.Expire()

	completedLabels := labels.FromMap(map[string]string{
		"client": "svc-a",
		"server": "svc-b",
	})
	assert.Equal(t, 1.0, testRegistry.Query("traces_service_graph_request_total", completedLabels))
	assert.NotContains(t, testRegistry.String(), "external-peer")
}

func TestServiceGraphs_serverPeerSurvivesClientDatabaseUpdate(t *testing.T) {
	testRegistry := registry.NewTestRegistry()

	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults("", nil)
	cfg.Wait = time.Nanosecond

	const tenant = "server-peer-database-update-test"
	p, err := New(cfg, tenant, testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
	require.NoError(t, err)
	defer p.Shutdown(context.Background())

	traceID := []byte{0x2a}
	clientSpanID := []byte{0x2b}
	serverPeer := &v1.KeyValue{
		Key: string(semconv.PeerServiceKey),
		Value: &v1.AnyValue{
			Value: &v1.AnyValue_StringValue{StringValue: "external-peer"},
		},
	}
	databaseNamespace := &v1.KeyValue{
		Key: string(semconvnew.DBNamespaceKey),
		Value: &v1.AnyValue{
			Value: &v1.AnyValue_StringValue{StringValue: "database"},
		},
	}
	emptyServerAddress := &v1.KeyValue{
		Key: string(semconv.ServerAddressKey),
		Value: &v1.AnyValue{
			Value: &v1.AnyValue_StringValue{},
		},
	}

	p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: []*tracev1.ResourceSpans{
		makeServiceGraphBatch("svc-b", tracev1.Span_SPAN_KIND_SERVER, traceID, []byte{0x2c}, clientSpanID, serverPeer),
		makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, traceID, clientSpanID, nil, databaseNamespace, emptyServerAddress),
	}})
	p.(*Processor).store.Expire()

	virtualNodeLabels := labels.FromMap(map[string]string{
		"client":          "svc-a",
		"server":          "external-peer",
		"connection_type": "virtual_node",
	})
	assert.Equal(t, 1.0, testRegistry.Query("traces_service_graph_request_total", virtualNodeLabels))

	for _, kind := range []tracev1.Span_SpanKind{
		tracev1.Span_SPAN_KIND_CLIENT,
		tracev1.Span_SPAN_KIND_SERVER,
		tracev1.Span_SPAN_KIND_PRODUCER,
		tracev1.Span_SPAN_KIND_CONSUMER,
	} {
		expiredEdges := prometheus_testutil.ToFloat64(metricExpiredEdges.WithLabelValues(tenant, kind.String()))
		assert.Zero(t, expiredEdges)
	}
}

// TestServiceGraphs_dbSystemNamePeerAttribute covers the virtual node path: a
// client span with no server counterpart is named after the first matching peer
// attribute. db.system.name has to work here exactly like the db.system key it
// replaced in semconv v1.30.0.
func TestServiceGraphs_dbSystemNamePeerAttribute(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attrKey string
	}{
		{name: "db.system", attrKey: string(semconv.DBSystemKey)},
		{name: "db.system.name", attrKey: string(semconvnew.DBSystemNameKey)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRegistry := registry.NewTestRegistry()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.Wait = time.Nanosecond
			// Isolate the peer attribute path. Left at its default, the same
			// attribute would identify a database edge and name the server
			// before the edge ever expires.
			cfg.DatabaseNameAttributes = nil

			p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			dbAttr := &v1.KeyValue{
				Key:   tc.attrKey,
				Value: &v1.AnyValue{Value: &v1.AnyValue_StringValue{StringValue: "postgresql"}},
			}

			p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, []byte{0x3a}, []byte{0x3b}, nil, dbAttr),
			}})
			p.(*Processor).store.Expire()

			virtualNodeLabels := labels.FromMap(map[string]string{
				"client":          "svc-a",
				"server":          "postgresql",
				"connection_type": "virtual_node",
			})
			assert.Equal(t, 1.0, testRegistry.Query("traces_service_graph_request_total", virtualNodeLabels))
		})
	}
}

// TestServiceGraphs_emptyServiceNameServerSpanInfersVirtualNodeFromPeer covers
// the degenerate case where the server resource carries a present-but-empty
// service.name: ServerService stays empty, the edge never completes, and on
// expiry the server span's peer attribute names the external server service.
func TestServiceGraphs_emptyServiceNameServerSpanInfersVirtualNodeFromPeer(t *testing.T) {
	peerAttr := &v1.KeyValue{
		Key: string(semconv.PeerServiceKey),
		Value: &v1.AnyValue{
			Value: &v1.AnyValue_StringValue{StringValue: "external-peer"},
		},
	}

	traceID := []byte{0x1a}
	clientSpanID := []byte{0x1b}
	serverSpanID := []byte{0x1c}

	tests := []struct {
		name    string
		batches []*tracev1.ResourceSpans
	}{
		{
			name: "client before server",
			batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, traceID, clientSpanID, nil),
				makeServiceGraphBatch("", tracev1.Span_SPAN_KIND_SERVER, traceID, serverSpanID, clientSpanID, peerAttr),
			},
		},
		{
			name: "server before client",
			batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("", tracev1.Span_SPAN_KIND_SERVER, traceID, serverSpanID, clientSpanID, peerAttr),
				makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_CLIENT, traceID, clientSpanID, nil),
			},
		},
		{
			name: "producer and consumer messaging spans",
			batches: []*tracev1.ResourceSpans{
				makeServiceGraphBatch("svc-a", tracev1.Span_SPAN_KIND_PRODUCER, traceID, clientSpanID, nil),
				makeServiceGraphBatch("", tracev1.Span_SPAN_KIND_CONSUMER, traceID, serverSpanID, clientSpanID, peerAttr),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testRegistry := registry.NewTestRegistry()

			cfg := Config{}
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			cfg.Wait = time.Nanosecond

			p, err := New(cfg, "test", testRegistry, log.NewNopLogger(), prometheus.NewCounter(prometheus.CounterOpts{}), prometheus.NewCounter(prometheus.CounterOpts{}))
			require.NoError(t, err)
			defer p.Shutdown(context.Background())

			// A server with an empty service name still reports its own duration.
			for _, batch := range tt.batches {
				span := batch.ScopeSpans[0].Spans[0]
				if isServer(span.Kind) {
					span.EndTimeUnixNano = span.StartTimeUnixNano + uint64(29*time.Millisecond)
				}
			}
			p.PushSpans(context.Background(), &tempopb.PushSpansRequest{Batches: tt.batches})
			p.(*Processor).store.Expire()

			virtualNodeLabels := labels.FromMap(map[string]string{
				"client":          "svc-a",
				"server":          "external-peer",
				"connection_type": "virtual_node",
			})
			assert.Equal(t, 1.0, testRegistry.Query("traces_service_graph_request_total", virtualNodeLabels))
			assert.Equal(t, 0.029, testRegistry.Query("traces_service_graph_request_server_seconds_sum", virtualNodeLabels))
		})
	}
}
