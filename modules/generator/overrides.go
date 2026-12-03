package generator

import (
	"time"

	"github.com/grafana/tempo/v3/modules/generator/registry"
	"github.com/grafana/tempo/v3/modules/generator/storage"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/modules/overrides/histograms"
	"github.com/grafana/tempo/v3/pkg/sharedconfig"
	filterconfig "github.com/grafana/tempo/v3/pkg/spanfilter/config"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

type metricsGeneratorOverrides interface {
	registry.Overrides
	storage.Overrides

	MetricsGeneratorGenerateNativeHistograms(userID string) histograms.HistogramMethod
	MetricsGeneratorIngestionSlack(userID string) time.Duration
	MetricsGeneratorProcessors(userID string) map[string]struct{}
	MetricsGeneratorProcessorServiceGraphsHistogramBuckets(userID string) []float64
	MetricsGeneratorProcessorServiceGraphsDimensions(userID string) []string
	MetricsGeneratorProcessorServiceGraphsEnableServiceGraphEdgeStorage(userID string) (bool, bool)
	MetricsGeneratorProcessorServiceGraphsPeerAttributes(userID string) []string
	MetricsGeneratorProcessorServiceGraphsFilterPolicies(userID string) []filterconfig.FilterPolicy
	MetricsGeneratorProcessorSpanMetricsHistogramBuckets(userID string) []float64
	MetricsGeneratorProcessorSpanMetricsDimensions(userID string) []string
	MetricsGeneratorProcessorSpanMetricsIntrinsicDimensions(userID string) map[string]bool
	MetricsGeneratorProcessorSpanMetricsFilterPolicies(userID string) []filterconfig.FilterPolicy
	MetricsGeneratorProcessorSpanMetricsDimensionMappings(userID string) []sharedconfig.DimensionMappings
	MetricsGeneratorProcessorSpanMetricsEnableTargetInfo(userID string) (bool, bool)
	MetricsGeneratorProcessorServiceGraphsEnableClientServerPrefix(userID string) bool
	MetricsGeneratorProcessorServiceGraphsEnableMessagingSystemLatencyHistogram(userID string) (bool, bool)
	MetricsGeneratorProcessorServiceGraphsEnableVirtualNodeLabel(userID string) (bool, bool)
	MetricsGeneratorProcessorSpanMetricsTargetInfoExcludedDimensions(userID string) []string
	MetricsGeneratorProcessorSpanMetricsEnableInstanceLabel(userID string) (bool, bool)
	MetricsGeneratorProcessorHostInfoHostIdentifiers(userID string) []string
	MetricsGeneratorProcessorHostInfoMetricName(userID string) string
	MetricsGeneratorProcessorServiceGraphsMaxItems(userID string) (int, bool)
	MetricsGeneratorProcessorServiceGraphsMaxSpans(userID string) (int, bool)
	MetricsGeneratorProcessorServiceGraphsSpanMultiplierKey(userID string) string
	MetricsGeneratorProcessorServiceGraphsEnableTraceStateSpanMultiplier(userID string) (bool, bool)
	MetricsGeneratorProcessorSpanMetricsSpanMultiplierKey(userID string) string
	MetricsGeneratorProcessorSpanMetricsEnableTraceStateSpanMultiplier(userID string) (bool, bool)
	DedicatedColumns(userID string) backend.DedicatedColumns
	MaxLocalTracesPerUser(userID string) int
	MaxBytesPerTrace(userID string) int
	UnsafeQueryHints(userID string) bool
}

var _ metricsGeneratorOverrides = overrides.Interface(nil)
