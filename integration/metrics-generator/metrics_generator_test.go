package e2e

import (
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/grafana/e2e"
	"github.com/grafana/tempo/v3/integration/util"
	thrift "github.com/jaegertracing/jaeger-idl/thrift-gen/jaeger"
	io_prometheus_client "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	configMetricsGenerator                = "config-remote-write.yaml"
	configMetricsGeneratorDirect          = "config-remote-write-direct.yaml"
	configMetricsGeneratorTargetInfo      = "config-targetinfo.yaml"
	configMetricsGeneratorMessagingSystem = "config-messaging-system.yaml"
	configMetricsGeneratorConnectionInfo  = "config-connection-info.yaml"
)

func TestMetricsGeneratorSingleBinaryPushesInProcess(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay:  configMetricsGenerator,
		DeploymentMode: util.DeploymentModeSingleBinary,
		Components:     util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		require.NoError(t, h.WriteJaegerBatch(util.MakeThriftBatch(), ""))

		tempo := h.Services[util.ServiceMetricsGenerator]
		// In single-binary mode the generator receives spans in-process and should
		// not consume from Kafka.
		require.NoError(t, tempo.WaitSumMetricsWithOptions(e2e.Equals(float64(0)), []string{"tempo_metrics_generator_enqueue_time_seconds_total"}, e2e.WaitMissingMetrics))
		require.NoError(t, tempo.WaitSumMetricsWithOptions(e2e.GreaterOrEqual(1), []string{"tempo_metrics_generator_spans_received_total"}, e2e.WaitMissingMetrics))
	})
}

func TestMetricsGeneratorRemoteWrite(t *testing.T) {
	testMetricsGeneratorRemoteWrite(t, configMetricsGenerator)
}

// TestMetricsGeneratorDirectRemoteWrite runs the same checks with the storage in
// direct mode, where metrics are remote written without going through the WAL.
func TestMetricsGeneratorDirectRemoteWrite(t *testing.T) {
	testMetricsGeneratorRemoteWrite(t, configMetricsGeneratorDirect)
}

func testMetricsGeneratorRemoteWrite(t *testing.T, configOverlay string) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configOverlay,
		Components:    util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// Send two spans that have a client-server relationship
		r := rand.New(rand.NewSource(time.Now().UnixMilli()))
		traceIDLow := r.Int63()   // nolint:gosec // G404: Use of weak random number generator
		traceIDHigh := r.Int63()  // nolint:gosec // G404: Use of weak random number generator
		parentSpanID := r.Int63() // nolint:gosec // G404: Use of weak random number generator

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "lb"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        parentSpanID,
					ParentSpanId:  0,
					OperationName: "lb-get",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(2 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("client")}},
				},
			},
		}, ""))

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "app"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "app-handle",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(1 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// also send one with 5 minutes old timestamp
		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "app"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "app-handle",
					StartTime:     time.Now().Add(-5 * time.Minute).UnixMicro(),
					Duration:      int64(1 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// also send one with a timestamp 5 minutes in the future. This is beyond the generator's
		// ingestion slack but inside the distributor's creation_grace_period (default 10m), so
		// it reaches the generator and is discarded there.
		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "app"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "app-handle",
					StartTime:     time.Now().Add(5 * time.Minute).UnixMicro(),
					Duration:      int64(1 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// also send one with an invalid label value
		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "app"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "\xff\xff",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(2 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// Fetch metrics from Prometheus once they are received
		var metricFamilies map[string]*io_prometheus_client.MetricFamily
		var err error
		for {
			metricFamilies, err = extractMetricsFromPrometheus(h.Services[util.ServicePrometheus], `{__name__=~"traces_.+"}`)
			require.NoError(t, err)
			if len(metricFamilies) > 0 {
				break
			}
			time.Sleep(time.Second)
		}

		// Print collected metrics for easier debugging
		fmt.Println()
		for key, family := range metricFamilies {
			fmt.Println(key)
			for _, metric := range family.Metric {
				fmt.Println(metric)
			}
		}
		fmt.Println()

		// Service graphs
		lbls := []string{"client", "lb", "server", "app"}
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_total", lbls))

		assert.Equal(t, 0.0, sumValues(metricFamilies, "traces_service_graph_request_client_seconds_bucket", append(lbls, "le", "1")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_client_seconds_bucket", append(lbls, "le", "2")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_client_seconds_bucket", append(lbls, "le", "+Inf")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_client_seconds_count", lbls))
		assert.Equal(t, 2.0, sumValues(metricFamilies, "traces_service_graph_request_client_seconds_sum", lbls))

		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_server_seconds_bucket", append(lbls, "le", "1")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_server_seconds_bucket", append(lbls, "le", "2")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_server_seconds_bucket", append(lbls, "le", "+Inf")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_server_seconds_count", lbls))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_request_server_seconds_sum", lbls))

		assert.Equal(t, 0.0, sumValues(metricFamilies, "traces_service_graph_request_failed_total", nil))
		assert.Equal(t, 0.0, sumValues(metricFamilies, "traces_service_graph_unpaired_spans_total", nil))
		assert.Equal(t, 0.0, sumValues(metricFamilies, "traces_service_graph_dropped_spans_total", nil))

		// Span metrics
		lbls = []string{"service", "lb", "span_name", "lb-get", "span_kind", "SPAN_KIND_CLIENT", "status_code", "STATUS_CODE_UNSET"}
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_calls_total", lbls))
		assert.NotEqual(t, 0, sumValues(metricFamilies, "traces_spanmetrics_size_total", lbls))
		assert.Equal(t, 0.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "1")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "2")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "+Inf")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_count", lbls))
		assert.Equal(t, 2.0, sumValues(metricFamilies, "traces_spanmetrics_latency_sum", lbls))

		lbls = []string{"service", "app", "span_name", "app-handle", "span_kind", "SPAN_KIND_SERVER", "status_code", "STATUS_CODE_UNSET"}
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_calls_total", lbls))
		assert.NotEqual(t, 0, sumValues(metricFamilies, "traces_spanmetrics_size_total", lbls))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "1")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "2")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_bucket", append(lbls, "le", "+Inf")))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_count", lbls))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_spanmetrics_latency_sum", lbls))

		// Verify metrics
		metricsGenerator := h.Services[util.ServiceMetricsGenerator]
		assert.NoError(t, metricsGenerator.WaitSumMetrics(e2e.Equals(5), "tempo_metrics_generator_spans_received_total"))
		assert.NoError(t, metricsGenerator.WaitSumMetrics(e2e.Equals(3), "tempo_metrics_generator_spans_discarded_total"))
		assert.NoError(t, metricsGenerator.WaitSumMetrics(e2e.Equals(25), "tempo_metrics_generator_registry_active_series"))
		assert.NoError(t, metricsGenerator.WaitSumMetrics(e2e.Equals(1000), "tempo_metrics_generator_registry_max_active_series"))
		assert.NoError(t, metricsGenerator.WaitSumMetrics(e2e.Equals(25), "tempo_metrics_generator_registry_series_added_total"))
	})
}

func TestMetricsGeneratorConnectionInfo(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configMetricsGeneratorConnectionInfo,
		Components:    util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// Send a single client/server span pair.
		r := rand.New(rand.NewSource(time.Now().UnixMilli()))
		traceIDLow := r.Int63()   // nolint:gosec // G404
		traceIDHigh := r.Int63()  // nolint:gosec // G404
		parentSpanID := r.Int63() // nolint:gosec // G404

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "lb"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        parentSpanID,
					ParentSpanId:  0,
					OperationName: "lb-get",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(2 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("client")}},
				},
			},
		}, ""))

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "app"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404
					ParentSpanId:  parentSpanID,
					OperationName: "app-handle",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(1 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// Wait for connection_info specifically — it's only present once the gauge is remote-written.
		var metricFamilies map[string]*io_prometheus_client.MetricFamily
		var err error
		for {
			metricFamilies, err = extractMetricsFromPrometheus(h.Services[util.ServicePrometheus], `traces_service_graph_connection_info`)
			require.NoError(t, err)
			if _, ok := metricFamilies["traces_service_graph_connection_info"]; ok {
				break
			}
			time.Sleep(time.Second)
		}

		lbls := []string{"client", "lb", "server", "app"}
		// Gauge held at 1 per active edge.
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_service_graph_connection_info", lbls))

		// Sanity: RED metrics also still emit (bare service-graphs + sub-name is additive).
		redMetrics, err := extractMetricsFromPrometheus(h.Services[util.ServicePrometheus], `traces_service_graph_request_total`)
		require.NoError(t, err)
		assert.Equal(t, 1.0, sumValues(redMetrics, "traces_service_graph_request_total", lbls))
	})
}

func TestMetricsGeneratorTargetInfoEnabled(t *testing.T) {
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configMetricsGeneratorTargetInfo,
		Components:    util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// Send two spans that have a client-server relationship
		r := rand.New(rand.NewSource(time.Now().UnixMilli()))
		traceIDLow := r.Int63()   // nolint:gosec // G404: Use of weak random number generator
		traceIDHigh := r.Int63()  // nolint:gosec // G404: Use of weak random number generator
		parentSpanID := r.Int63() // nolint:gosec // G404: Use of weak random number generator

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{
				ServiceName: "lb",
				Tags:        []*thrift.Tag{{Key: "target_info", VStr: stringPtr("lb")}},
			},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        parentSpanID,
					ParentSpanId:  0,
					OperationName: "lb-get",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(2 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("client")}},
				},
			},
		}, ""))

		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{
				ServiceName: "app",
				Tags:        []*thrift.Tag{{Key: "target_info", VStr: stringPtr("app")}},
			},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "app-handle",
					StartTime:     time.Now().UnixMicro(),
					Duration:      int64(1 * time.Second / time.Microsecond),
					Tags:          []*thrift.Tag{{Key: "span.kind", VStr: stringPtr("server")}},
				},
			},
		}, ""))

		// Fetch metrics from Prometheus once they are received
		var metricFamilies map[string]*io_prometheus_client.MetricFamily
		var err error
		for {
			metricFamilies, err = extractMetricsFromPrometheus(h.Services[util.ServicePrometheus], `{__name__=~"traces_.+"}`)
			require.NoError(t, err)
			if len(metricFamilies) > 0 {
				break
			}
			time.Sleep(time.Second)
		}

		// Print collected metrics for easier debugging
		fmt.Println()
		for key, family := range metricFamilies {
			fmt.Println(key)
			for _, metric := range family.Metric {
				fmt.Println(metric)
			}
		}
		fmt.Println()

		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_target_info", []string{"job", "app", "target_info", "app", "instance", ""}))
		assert.Equal(t, 1.0, sumValues(metricFamilies, "traces_target_info", []string{"job", "lb", "target_info", "lb", "instance", ""}))
	})
}

func TestMetricsGeneratorMessagingSystemLatencyHistogramEnabled(t *testing.T) {
	// Use a config that enables the messaging system latency histogram
	util.RunIntegrationTests(t, util.TestHarnessConfig{
		ConfigOverlay: configMetricsGeneratorMessagingSystem,
		Components:    util.ComponentsMetricsGeneration,
	}, func(h *util.TempoHarness) {
		h.WaitTracesWritable(t)

		// Send a pair of spans with a messaging system relationship (producer -> consumer)
		// ignore the gosec linter because we are using a random number generator to create trace IDs
		// and span IDs, which is not a security risk in this context.
		// #nosec G404 -- nosemgrep: math-random-used
		r := rand.New(rand.NewSource(time.Now().UnixMilli()))
		traceIDLow := r.Int63()   // nolint:gosec // G404: Use of weak random number generator
		traceIDHigh := r.Int63()  // nolint:gosec // G404: Use of weak random number generator
		parentSpanID := r.Int63() // nolint:gosec // G404: Use of weak random number generator

		// Set explicit times to ensure producer ends before consumer starts
		now := time.Now()
		producerStart := now
		producerDuration := 2 * time.Second
		producerEnd := producerStart.Add(producerDuration)
		consumerStart := producerEnd.Add(1 * time.Second) // ensure consumer starts after producer ends
		consumerDuration := 2 * time.Second

		// Producer span
		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "producer"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        parentSpanID,
					ParentSpanId:  0,
					OperationName: "produce-message",
					StartTime:     producerStart.UnixMicro(),
					Duration:      int64(producerDuration / time.Microsecond),
					Tags: []*thrift.Tag{
						{Key: "span.kind", VStr: stringPtr("producer")},
						{Key: "messaging.system", VStr: stringPtr("kafka")},
					},
				},
			},
		}, ""))

		// Consumer span
		require.NoError(t, h.WriteJaegerBatch(&thrift.Batch{
			Process: &thrift.Process{ServiceName: "consumer"},
			Spans: []*thrift.Span{
				{
					TraceIdLow:    traceIDLow,
					TraceIdHigh:   traceIDHigh,
					SpanId:        r.Int63(), // nolint:gosec // G404: Use of weak random number generator
					ParentSpanId:  parentSpanID,
					OperationName: "consume-message",
					StartTime:     consumerStart.UnixMicro(),
					Duration:      int64(consumerDuration / time.Microsecond),
					Tags: []*thrift.Tag{
						{Key: "span.kind", VStr: stringPtr("consumer")},
						{Key: "messaging.system", VStr: stringPtr("kafka")},
					},
				},
			},
		}, ""))

		// Wait for the metric to be produced
		var metricFamilies map[string]*io_prometheus_client.MetricFamily
		var err error
		for {
			metricFamilies, err = extractMetricsFromPrometheus(h.Services[util.ServicePrometheus], `{__name__=~"traces_.+"}`)
			require.NoError(t, err)
			if _, ok := metricFamilies["traces_service_graph_request_messaging_system_seconds_bucket"]; ok {
				break
			}
			time.Sleep(time.Second)
		}

		// Check that the metric exists and has a non-zero count
		lbls := []string{"client", "producer", "server", "consumer", "connection_type", "messaging_system"}
		assert.NotEqual(t, 0.0, sumValues(metricFamilies, "traces_service_graph_request_messaging_system_seconds_count", lbls))
		assert.NotEqual(t, 0.0, sumValues(metricFamilies, "traces_service_graph_request_messaging_system_seconds_sum", lbls))
	})
}

// extractMetricsFromPrometheus extracts metrics stored in Prometheus using the /federate endpoint.
func extractMetricsFromPrometheus(prometheus *e2e.HTTPService, matcher string) (map[string]*io_prometheus_client.MetricFamily, error) {
	url := fmt.Sprintf("http://%s/federate?match[]=%s", prometheus.HTTPEndpoint(), url.QueryEscape(matcher))

	res, err := http.Get(url)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("unexpected status code %d while fetching federate metrics", res.StatusCode)
	}

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}

	tp := expfmt.NewTextParser(model.UTF8Validation)
	return tp.TextToMetricFamilies(strings.NewReader(string(body)))
}

// sumValues calculates the sum of all metrics in the metricFamily that contain the given labels.
// filterLabels must be key-value pairs.
func sumValues(metricFamily map[string]*io_prometheus_client.MetricFamily, metric string, filterLabels []string) float64 {
	if len(filterLabels)%2 != 0 {
		panic(fmt.Sprintf("filterLabels must be pairs: %v", filterLabels))
	}
	filterLabelsMap := map[string]string{}
	for i := 0; i < len(filterLabels); i += 2 {
		filterLabelsMap[filterLabels[i]] = filterLabels[i+1]
	}

	sum := 0.0

outer:
	for _, metric := range metricFamily[metric].GetMetric() {
		labelMap := map[string]string{}
		for _, label := range metric.GetLabel() {
			labelMap[label.GetName()] = label.GetValue()
		}

		for key, expectedValue := range filterLabelsMap {
			value, ok := labelMap[key]
			if !ok || value != expectedValue {
				continue outer
			}
		}

		// since we fetch metrics using /federate they are all untyped
		sum += metric.GetUntyped().GetValue()
	}

	return sum
}

func stringPtr(s string) *string {
	return &s
}
