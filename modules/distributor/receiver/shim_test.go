package receiver

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	gokitlog "github.com/go-kit/log"
	dslog "github.com/grafana/dskit/log"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/user"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/config/configgrpc"
	"go.opentelemetry.io/collector/config/confighttp"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/config/configtls"
	"go.opentelemetry.io/collector/exporter"
	"go.opentelemetry.io/collector/exporter/otlpexporter"
	"go.opentelemetry.io/collector/exporter/otlphttpexporter"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/collector/pdata/testdata"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/grafana/tempo/v3/modules/generator"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util/log"
)

// These tests use the OpenTelemetry Collector Exporters to validate the different protocols
func TestShim_integration(t *testing.T) {
	randomTraces := testdata.GenerateTraces(5)
	var headers configopaque.MapList
	headers.Set(generator.NoGenerateMetricsContextKey, "true")

	testCases := []struct {
		name              string
		receiverCfg       map[string]interface{}
		factory           exporter.Factory
		exporterCfg       component.Config
		expectedTransport string
	}{
		{
			name: "otlpexporter",
			receiverCfg: map[string]interface{}{
				"otlp": map[string]interface{}{
					"protocols": map[string]interface{}{
						"grpc": nil,
					},
				},
			},
			factory: otlpexporter.NewFactory(),
			exporterCfg: &otlpexporter.Config{
				ClientConfig: configgrpc.ClientConfig{
					Endpoint: "127.0.0.1:4317",
					TLS: configtls.ClientConfig{
						Insecure: true,
					},
					Headers: headers,
				},
			},
			expectedTransport: "grpc",
		},
		{
			name: "otlphttpexporter - JSON encoding",
			receiverCfg: map[string]interface{}{
				"otlp": map[string]interface{}{
					"protocols": map[string]interface{}{
						"http": nil,
					},
				},
			},
			factory: otlphttpexporter.NewFactory(),
			exporterCfg: &otlphttpexporter.Config{
				ClientConfig: confighttp.ClientConfig{
					Endpoint: "http://127.0.0.1:4318",
					Headers:  headers,
				},
				Encoding: otlphttpexporter.EncodingJSON,
			},
			expectedTransport: "http",
		},
		{
			name: "otlphttpexporter - proto encoding",
			receiverCfg: map[string]interface{}{
				"otlp": map[string]interface{}{
					"protocols": map[string]interface{}{
						"http": nil,
					},
				},
			},
			factory: otlphttpexporter.NewFactory(),
			exporterCfg: &otlphttpexporter.Config{
				ClientConfig: confighttp.ClientConfig{
					Endpoint: "http://127.0.0.1:4318",
					Headers:  headers,
				},
				Encoding: otlphttpexporter.EncodingProto,
			},
			expectedTransport: "http",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			pusher := &capturingPusher{t: t}
			reg := prometheus.NewPedanticRegistry()

			stopShim := runReceiverShim(t, testCase.receiverCfg, pusher, reg)
			defer stopShim()

			exporter, stopExporter := runOTelExporter(t, testCase.factory, testCase.exporterCfg)
			defer stopExporter()

			err := exporter.ConsumeTraces(context.Background(), randomTraces)
			assert.NoError(t, err)

			receivedTraces := pusher.GetAndClearTraces()
			// We should only have received one push request
			require.Len(t, receivedTraces, 1)

			assert.Equal(t, randomTraces, receivedTraces[0])

			count, err := testutil.GatherAndCount(reg, "tempo_receiver_accepted_spans", "tempo_receiver_refused_spans")
			assert.NoError(t, err)
			assert.Equal(t, 2, count)

			expected := `
			# HELP tempo_receiver_accepted_spans Number of spans successfully pushed into the pipeline.
			# TYPE tempo_receiver_accepted_spans counter
			tempo_receiver_accepted_spans{receiver="otlp/otlp_receiver", transport="<transport>"} 5
			# HELP tempo_receiver_refused_spans Number of spans that could not be pushed into the pipeline.
			# TYPE tempo_receiver_refused_spans counter
			tempo_receiver_refused_spans{receiver="otlp/otlp_receiver", transport="<transport>"} 0
			`
			expectedWithTransport := strings.ReplaceAll(expected, "<transport>", testCase.expectedTransport)

			err = testutil.GatherAndCompare(reg, strings.NewReader(expectedWithTransport), "tempo_receiver_accepted_spans", "tempo_receiver_refused_spans")
			assert.NoError(t, err)
		})
	}
}

func runReceiverShim(t *testing.T, receiverCfg map[string]interface{}, pusher TracesPusher, reg prometheus.Registerer) func() {
	level := dslog.Level{}
	_ = level.Set("info")

	shim, err := New(receiverCfg, pusher, FakeTenantMiddleware(), 0, level, reg)
	require.NoError(t, err)

	err = services.StartAndAwaitRunning(context.Background(), shim)
	require.NoError(t, err)

	return func() {
		err := services.StopAndAwaitTerminated(context.Background(), shim)
		if errors.Is(err, context.Canceled) {
			return
		}
		assert.NoError(t, err)
	}
}

func runOTelExporter(t *testing.T, factory exporter.Factory, cfg component.Config) (exporter.Traces, func()) {
	exporter, err := factory.CreateTraces(
		context.Background(),
		exporter.Settings{
			ID: component.MustNewID(factory.Type().String()),
			TelemetrySettings: component.TelemetrySettings{
				Logger:         zap.NewNop(),
				TracerProvider: tracenoop.NewTracerProvider(),
				MeterProvider:  metricnoop.NewMeterProvider(),
			},
		},
		cfg,
	)
	require.NoError(t, err)

	err = exporter.Start(context.Background(), &mockHost{})
	require.NoError(t, err)

	return exporter, func() {
		err = exporter.Shutdown(context.Background())
		assert.NoError(t, err, "traces exporter shutting down failed")
	}
}

type mockHost struct{}

var _ component.Host = (*mockHost)(nil)

func (m *mockHost) GetFactory(component.Kind, component.Type) component.Factory {
	return nil
}

func (m *mockHost) GetExtensions() map[component.ID]component.Component {
	return map[component.ID]component.Component{}
}

type capturingPusher struct {
	traces           []ptrace.Traces
	retryInfoEnabled bool
	t                *testing.T
}

func (p *capturingPusher) GetAndClearTraces() []ptrace.Traces {
	traces := p.traces
	p.traces = nil
	return traces
}

func (p *capturingPusher) PushTraces(ctx context.Context, t ptrace.Traces) (*tempopb.PushResponse, error) {
	p.traces = append(p.traces, t)

	// Ensure that headers from the exporter config are propagated.
	assert.True(p.t, generator.ExtractNoGenerateMetrics(ctx))

	return &tempopb.PushResponse{}, nil
}

func (p *capturingPusher) RetryInfoEnabled(_ context.Context) (bool, error) {
	return p.retryInfoEnabled, nil
}

type erroringPusher struct {
	err          error
	retryInfoErr error
}

func (p *erroringPusher) PushTraces(context.Context, ptrace.Traces) (*tempopb.PushResponse, error) {
	return nil, p.err
}

func (p *erroringPusher) RetryInfoEnabled(context.Context) (bool, error) {
	return false, p.retryInfoErr
}

// A failed RetryInfoEnabled lookup must not replace the push error. The OTLP receiver maps an
// error without a gRPC status to Unavailable, which clients retry.
func TestConsumeTraces_KeepsPushErrorWhenRetryInfoFails(t *testing.T) {
	t.Cleanup(func() {
		metricPushDuration.Reset()
	})

	pushErr := status.Error(codes.InvalidArgument, "invalid tenant ID")
	shim := &receiversShim{
		logger: log.NewRateLimitedLogger(1, gokitlog.NewNopLogger()),
		pusher: &erroringPusher{err: pushErr, retryInfoErr: errors.New("tenant ID lookup failed")},
	}

	err := shim.ConsumeTraces(user.InjectOrgID(context.Background(), "bad tenant"), testdata.GenerateTraces(1))
	require.Equal(t, pushErr, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestConsumeTraces_RecordsPerTenantPushDuration(t *testing.T) {
	t.Cleanup(func() {
		metricPushDuration.Reset()
	})

	tenant := "test"
	ctx := user.InjectOrgID(context.Background(), tenant)

	shim := &receiversShim{pusher: &erroringPusher{}}

	require.NoError(t, shim.ConsumeTraces(ctx, testdata.GenerateTraces(1)))

	m := &dto.Metric{}
	require.NoError(t, metricPushDuration.WithLabelValues(tenant).(prometheus.Histogram).Write(m))
	assert.Equal(t, uint64(1), m.Histogram.GetSampleCount())
}

func TestConsumeTraces_SkipsPushDurationForInvalidTenant(t *testing.T) {
	metricPushDuration.Reset()
	t.Cleanup(func() {
		metricPushDuration.Reset()
	})

	// MultiTenancyMiddleware injects the org ID header value into the context
	// unvalidated. A malformed value here must not create a new label series.
	invalidTenant := "not a/valid tenant"
	ctx := user.InjectOrgID(context.Background(), invalidTenant)

	shim := &receiversShim{pusher: &erroringPusher{}}

	require.NoError(t, shim.ConsumeTraces(ctx, testdata.GenerateTraces(1)))

	assert.Equal(t, 0, testutil.CollectAndCount(metricPushDuration))
}

func TestKafkaWriteTimeoutHTTPStatus(t *testing.T) {
	receiverCfg := map[string]interface{}{
		"otlp": map[string]interface{}{
			"protocols": map[string]interface{}{
				"http": nil,
			},
		},
	}

	pusher := &erroringPusher{err: kgo.ErrRecordTimeout}
	reg := prometheus.NewPedanticRegistry()

	stopShim := runReceiverShim(t, receiverCfg, pusher, reg)
	defer stopShim()

	req := ptraceotlp.NewExportRequestFromTraces(testdata.GenerateTraces(1))
	body, err := req.MarshalProto()
	require.NoError(t, err)

	httpClient := &http.Client{Timeout: 1 * time.Second}

	var resp *http.Response
	require.Eventually(t, func() bool {
		httpReq, reqErr := http.NewRequest(http.MethodPost, "http://127.0.0.1:4318/v1/traces", bytes.NewReader(body))
		if reqErr != nil {
			return false
		}
		httpReq.Header.Set("Content-Type", "application/x-protobuf")
		resp, reqErr = httpClient.Do(httpReq)
		return reqErr == nil
	}, 5*time.Second, 50*time.Millisecond)
	defer resp.Body.Close()

	t.Logf("Kafka write timeout (kgo.ErrRecordTimeout) -> HTTP %d", resp.StatusCode)
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode,
		"expected a retryable 503 for a Kafka write timeout, got %d", resp.StatusCode)
}

func TestKafkaWriteTimeoutGRPCStatus(t *testing.T) {
	receiverCfg := map[string]interface{}{
		"otlp": map[string]interface{}{
			"protocols": map[string]interface{}{
				"grpc": nil,
			},
		},
	}

	pusher := &erroringPusher{err: kgo.ErrRecordTimeout}
	reg := prometheus.NewPedanticRegistry()

	stopShim := runReceiverShim(t, receiverCfg, pusher, reg)
	defer stopShim()

	conn, err := grpc.NewClient("127.0.0.1:4317", grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	client := ptraceotlp.NewGRPCClient(conn)
	req := ptraceotlp.NewExportRequestFromTraces(testdata.GenerateTraces(1))

	var st *status.Status
	require.Eventually(t, func() bool {
		_, e := client.Export(context.Background(), req)
		if e == nil {
			return false
		}
		s, ok := status.FromError(e)
		if !ok || !strings.Contains(s.Message(), "records have timed out") {
			return false
		}
		st = s
		return true
	}, 5*time.Second, 50*time.Millisecond)

	t.Logf("Kafka write timeout (kgo.ErrRecordTimeout) -> gRPC code %s", st.Code())
	require.Equal(t, codes.Unavailable, st.Code(),
		"expected retryable Unavailable, got %s (Unknown here would mean the raw error escaped without status conversion)", st.Code())
}

// TestWrapRetryableError confirms that errors are wrapped as expected
func TestWrapRetryableError(t *testing.T) {
	// no wrapping b/c not a grpc error
	err := errors.New("test error")
	wrapped := wrapErrorIfRetryable(err, nil, false)
	require.Equal(t, err, wrapped)
	require.False(t, isRetryable(wrapped))

	// no wrapping b/c not a resource exhausted grpc error
	err = status.Error(codes.FailedPrecondition, "failed precondition")
	wrapped = wrapErrorIfRetryable(err, nil, false)
	require.Equal(t, err, wrapped)
	require.False(t, isRetryable(wrapped))

	// no wrapping b/c no configured duration
	err = status.Error(codes.ResourceExhausted, "res exhausted")
	wrapped = wrapErrorIfRetryable(err, nil, false)
	require.Equal(t, err, wrapped)
	require.False(t, isRetryable(wrapped))

	// no wrapping b/c this is a resource exhausted grpc error but retry info is disabled
	err = status.Error(codes.ResourceExhausted, "res exhausted")
	wrapped = wrapErrorIfRetryable(err, durationpb.New(time.Second), false)
	require.Equal(t, err, wrapped)
	require.False(t, isRetryable(wrapped))

	// wrapping b/c this is a resource exhausted grpc error with retry info enabled
	err = status.Error(codes.ResourceExhausted, "res exhausted")
	wrapped = wrapErrorIfRetryable(err, durationpb.New(time.Second), true)
	require.NotEqual(t, err, wrapped)
	require.True(t, isRetryable(wrapped))
}

func isRetryable(err error) bool {
	st, ok := status.FromError(err)

	if !ok {
		return false
	}

	for _, detail := range st.Details() {
		if _, ok := detail.(*errdetails.RetryInfo); ok {
			return true
		}
	}
	return false
}
