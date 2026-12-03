package app

import (
	"fmt"
	"time"

	"github.com/grafana/tempo/v3/modules/frontend/querybudget"
	"github.com/grafana/tempo/v3/modules/generator/validation"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/modules/overrides/userconfigurable/api"
	"github.com/grafana/tempo/v3/modules/overrides/userconfigurable/client"
	"github.com/grafana/tempo/v3/pkg/sharedconfig"
)

type runtimeConfigValidator struct {
	cfg *Config
}

var _ overrides.Validator = (*runtimeConfigValidator)(nil)

// newRuntimeConfigValidator validates runtime overrides
func newRuntimeConfigValidator(cfg *Config) overrides.Validator {
	return &runtimeConfigValidator{
		cfg: cfg,
	}
}

func (r *runtimeConfigValidator) Validate(config *overrides.Overrides) (warnings []error, err error) {
	if config.MetricsGenerator.GenerateNativeHistograms != "" {
		if err := validation.ValidateHistogramMode(string(config.MetricsGenerator.GenerateNativeHistograms)); err != nil {
			return warnings, err
		}
	}

	if config.MetricsGenerator.SpanNameSanitization != "" {
		if err := validation.ValidateSpanNameSanitization(config.MetricsGenerator.SpanNameSanitization); err != nil {
			return warnings, err
		}
	}

	if config.MetricsGenerator.NativeHistogramBucketFactor != 0 {
		if err := validation.ValidateNativeHistogramBucketFactor(config.MetricsGenerator.NativeHistogramBucketFactor); err != nil {
			return warnings, err
		}
	}

	if config.CostAttribution.Dimensions != nil {
		if err := validation.ValidateCostAttributionDimensions(config.CostAttribution.Dimensions); err != nil {
			return warnings, err
		}
	}

	if config.Storage.DedicatedColumns != nil {
		if dcWarnings, dcErr := config.Storage.DedicatedColumns.Validate(); dcErr != nil || len(dcWarnings) > 0 {
			warnings = append(warnings, dcWarnings...)
			if dcErr != nil {
				return warnings, dcErr
			}
		}
	}

	if maxItems := config.MetricsGenerator.Processor.ServiceGraphs.MaxItems; maxItems != nil {
		if err := validation.ValidateServiceGraphsMaxItems(*maxItems); err != nil {
			return warnings, err
		}
	}

	if maxSpans := config.MetricsGenerator.Processor.ServiceGraphs.MaxSpans; maxSpans != nil {
		if err := validation.ValidateServiceGraphsMaxSpans(*maxSpans); err != nil {
			return warnings, err
		}
	}

	serviceGraphs := config.MetricsGenerator.Processor.ServiceGraphs
	if err := validateServiceGraphEdgeStorageVersion(serviceGraphs.EnableServiceGraphEdgeStorage, r.cfg); err != nil {
		return warnings, err
	}
	services, patterns := serviceGraphPresentationDefaults(r.cfg, serviceGraphs.BypassServices, serviceGraphs.BypassServiceRegex)
	if err := sharedconfig.ValidateServiceGraphPresentation(services, patterns); err != nil {
		return warnings, err
	}

	serviceBuckets := config.MetricsGenerator.Processor.ServiceGraphs.HistogramBuckets
	if err := validation.ValidateHistogramBuckets(serviceBuckets, "metrics_generator.processor.service_graphs.histogram_buckets"); err != nil {
		return warnings, err
	}

	spanBuckets := config.MetricsGenerator.Processor.SpanMetrics.HistogramBuckets
	if err := validation.ValidateHistogramBuckets(spanBuckets, "metrics_generator.processor.span_metrics.histogram_buckets"); err != nil {
		return warnings, err
	}

	// Only values set in the same block, since each component validates against its own query_frontend config.
	if minSearch, maxSearch := config.Read.MinSearchDuration, config.Read.MaxSearchDuration; maxSearch > 0 && minSearch > maxSearch {
		return warnings, fmt.Errorf("read.min_search_duration %s is greater than read.max_search_duration %s", time.Duration(minSearch), time.Duration(maxSearch))
	}
	if minMetrics, maxMetrics := config.Read.MinMetricsDuration, config.Read.MaxMetricsDuration; maxMetrics > 0 && minMetrics > maxMetrics {
		return warnings, fmt.Errorf("read.min_metrics_duration %s is greater than read.max_metrics_duration %s", time.Duration(minMetrics), time.Duration(maxMetrics))
	}

	qb := config.Read.QueryBudget
	if err := querybudget.ValidateLimits(qb.Mode, qb.Rate, qb.Burst); err != nil {
		return warnings, err
	}

	return
}

type overridesValidator struct {
	runtimeOverrides overrides.Interface
	cfg              *Config

	validForwarders map[string]struct{}
}

var _ api.Validator = (*overridesValidator)(nil)

// newOverridesValidator validates user-configurable overrides
func newOverridesValidator(cfg *Config) *overridesValidator {
	validForwarders := map[string]struct{}{}
	for _, f := range cfg.Distributor.Forwarders {
		validForwarders[f.Name] = struct{}{}
	}

	return &overridesValidator{
		cfg: cfg,

		validForwarders: validForwarders,
	}
}

// Validate validates user-configurable overrides
func (v *overridesValidator) Validate(limits *client.Limits) error {
	if forwarders, ok := limits.GetForwarders(); ok {
		for _, f := range forwarders {
			if _, ok := v.validForwarders[f]; !ok {
				return fmt.Errorf("forwarder \"%s\" is not a known forwarder, contact your system administrator", f)
			}
		}
	}

	if processors, ok := limits.GetMetricsGenerator().GetProcessors(); ok {
		for p := range processors.GetMap() {
			if err := validation.ValidateProcessor(p); err != nil {
				return err
			}
		}
	}

	if filterPolicies, ok := limits.GetMetricsGenerator().GetProcessor().GetSpanMetrics().GetFilterPolicies(); ok {
		if err := validation.ValidateFilterPolicies(filterPolicies); err != nil {
			return err
		}
	}

	if collectionInterval, ok := limits.GetMetricsGenerator().GetCollectionInterval(); ok {
		if err := validation.ValidateCollectionInterval(collectionInterval); err != nil {
			return err
		}
	}

	if traceIDLabelName, ok := limits.GetMetricsGenerator().GetTraceIDLabelName(); ok {
		if err := validation.ValidateTraceIDLabelName(traceIDLabelName); err != nil {
			return err
		}
	}

	if ingestionSlack, ok := limits.GetMetricsGenerator().GetIngestionSlack(); ok {
		if err := validation.ValidateIngestionTimeRangeSlack(ingestionSlack); err != nil {
			return err
		}
	}

	if factor, ok := limits.GetMetricsGenerator().GetNativeHistogramBucketFactor(); ok {
		if err := validation.ValidateNativeHistogramBucketFactor(factor); err != nil {
			return err
		}
	}

	if buckets, ok := limits.GetMetricsGenerator().GetProcessor().GetServiceGraphs().GetHistogramBuckets(); ok {
		if err := validation.ValidateHistogramBuckets(buckets, "metrics_generator.processor.service_graphs.histogram_buckets"); err != nil {
			return err
		}
	}

	if buckets, ok := limits.GetMetricsGenerator().GetProcessor().GetSpanMetrics().GetHistogramBuckets(); ok {
		if err := validation.ValidateHistogramBuckets(buckets, "metrics_generator.processor.span_metrics.histogram_buckets"); err != nil {
			return err
		}
	}

	if dims, ok := limits.GetCostAttribution().GetDimensions(); ok {
		if err := validation.ValidateCostAttributionDimensions(dims); err != nil {
			return err
		}
	}

	if intrinsicDimensions, ok := limits.GetMetricsGenerator().GetProcessor().GetSpanMetrics().GetIntrinsicDimensions(); ok {
		if err := validation.ValidateIntrinsicDimensions(intrinsicDimensions); err != nil {
			return err
		}
	}

	if histogramMode, ok := limits.GetMetricsGenerator().GetGenerateNativeHistograms(); ok {
		if err := validation.ValidateHistogramMode(string(histogramMode)); err != nil {
			return err
		}
	}

	if spanNameSanitization, ok := limits.GetMetricsGenerator().GetSpanNameSanitization(); ok {
		if err := validation.ValidateSpanNameSanitization(spanNameSanitization); err != nil {
			return err
		}
	}

	if metricName, ok := limits.GetMetricsGenerator().GetProcessor().GetHostInfo().GetMetricName(); ok {
		if err := validation.ValidateHostInfoMetricName(metricName); err != nil {
			return err
		}
	}

	if dimensionMappings, ok := limits.GetMetricsGenerator().GetProcessor().GetSpanMetrics().GetDimensionMappings(); ok {
		if err := validation.ValidateDimensionMappings(dimensionMappings); err != nil {
			return err
		}
	}

	if dimensions, ok := limits.GetMetricsGenerator().GetProcessor().GetServiceGraphs().GetDimensions(); ok {
		if err := validation.ValidateServiceGraphsDimensions(dimensions); err != nil {
			return err
		}
	}

	serviceGraphs := limits.GetMetricsGenerator().GetProcessor().GetServiceGraphs()
	if value, set := serviceGraphs.GetEnableServiceGraphEdgeStorage(); set {
		if err := validateServiceGraphEdgeStorageVersion(&value, v.cfg); err != nil {
			return err
		}
	}
	patterns, _ := serviceGraphs.GetBypassServiceRegex()
	services, _ := serviceGraphs.GetBypassServices()
	if err := sharedconfig.ValidateServiceGraphPresentation(services, patterns); err != nil {
		return err
	}

	spanMetrics := limits.GetMetricsGenerator().GetProcessor().GetSpanMetrics()
	dimensions, _ := spanMetrics.GetDimensions()
	intrinsicDims, _ := spanMetrics.GetIntrinsicDimensions()
	dimMappings, _ := spanMetrics.GetDimensionMappings()
	if dimensions != nil || intrinsicDims != nil || dimMappings != nil {
		var enabledIntrinsicDims []string
		for dim, enabled := range intrinsicDims {
			if enabled {
				enabledIntrinsicDims = append(enabledIntrinsicDims, dim)
			}
		}
		if err := validation.ValidateDimensions(dimensions, enabledIntrinsicDims, dimMappings, validation.SanitizeLabelName); err != nil {
			return err
		}
	}

	return nil
}

func validateServiceGraphEdgeStorageVersion(enabled *bool, cfg *Config) error {
	if enabled == nil || !*enabled || cfg == nil || cfg.StorageConfig.Trace.Block == nil {
		return nil
	}
	version := cfg.StorageConfig.Trace.Block.Version
	if version != "" && version != "vParquet4" && version != "vParquet5" {
		return fmt.Errorf("enable_service_graph_edge_storage requires vParquet4 or vParquet5, configured %q", version)
	}
	return nil
}

// serviceGraphPresentationDefaults resolves each list separately. Nil inherits;
// an explicitly empty slice disables that list instead of restoring defaults.
func serviceGraphPresentationDefaults(cfg *Config, services, patterns []string) ([]string, []string) {
	if cfg == nil {
		return services, patterns
	}
	defaults := cfg.Overrides.Defaults.MetricsGenerator.Processor.ServiceGraphs
	if services == nil {
		services = defaults.BypassServices
		if services == nil {
			services = cfg.Generator.Processor.ServiceGraphs.BypassServices
		}
	}
	if patterns == nil {
		patterns = defaults.BypassServiceRegex
		if patterns == nil {
			patterns = cfg.Generator.Processor.ServiceGraphs.BypassServiceRegex
		}
	}
	return services, patterns
}

// ValidateForTenant checks the effective lists before storing a replacement or
// patch. Inherited rules come from runtime settings, never previous API values.
func (v *overridesValidator) ValidateForTenant(tenant string, limits *client.Limits) error {
	if err := v.Validate(limits); err != nil {
		return err
	}
	var services, patterns []string
	if v.runtimeOverrides != nil {
		runtime := v.runtimeOverrides.GetRuntimeOverridesFor(tenant).MetricsGenerator.Processor.ServiceGraphs
		services, patterns = runtime.BypassServices, runtime.BypassServiceRegex
	}
	services, patterns = serviceGraphPresentationDefaults(v.cfg, services, patterns)
	sg := limits.GetMetricsGenerator().GetProcessor().GetServiceGraphs()
	if values, set := sg.GetBypassServices(); set {
		services = values
	}
	if values, set := sg.GetBypassServiceRegex(); set {
		patterns = values
	}
	return sharedconfig.ValidateServiceGraphPresentation(services, patterns)
}
