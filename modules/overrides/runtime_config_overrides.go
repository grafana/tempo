package overrides

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/drone/envsubst"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/runtimeconfig"
	"github.com/grafana/dskit/services"
	"github.com/grafana/dskit/tenant"
	"github.com/prometheus/client_golang/prometheus"
	"go.yaml.in/yaml/v2"

	"github.com/grafana/tempo/v3/modules/overrides/histograms"
	"github.com/grafana/tempo/v3/pkg/sharedconfig"
	filterconfig "github.com/grafana/tempo/v3/pkg/spanfilter/config"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/pkg/util/log"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

type Validator interface {
	Validate(config *Overrides) (warnings []error, err error)
}

// perTenantOverrides represents the overrides config file
type perTenantOverrides struct {
	TenantLimits map[string]*Overrides `yaml:"overrides"`

	ConfigType ConfigType `yaml:"-"` // ConfigType is the type of overrides config we are using: legacy or new
}

func (o *perTenantOverrides) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Try to unmarshal as new format. Overrides.UnmarshalYAML calls processExtensions for each
	// tenant, which rejects unregistered extension keys — including legacy flat-key field names
	// (e.g. "max_traces_per_user"). If any tenant uses legacy fields the first-pass will error
	// and we fall through to the legacy path below.
	// If the error is an extensionError, the config is in the new format but misconfigured.
	type rawConfig perTenantOverrides
	err := unmarshal((*rawConfig)(o))
	if err == nil {
		o.ConfigType = ConfigTypeNew
		return nil
	}
	if isExtensionError(err) || !isLegacyExtensionKeyError(err) {
		return err
	}

	var legacyConfig perTenantLegacyOverrides
	if err := unmarshal(&legacyConfig); err != nil {
		return err
	}

	*o = legacyConfig.toNewOverrides()
	o.ConfigType = ConfigTypeLegacy
	return nil
}

// UnmarshalPerTenantOverrides parses a per-tenant overrides file, handling both legacy
// and new scoped formats. Returns a map of tenant ID to their overrides.
func UnmarshalPerTenantOverrides(data []byte) (map[string]*Overrides, error) {
	var o perTenantOverrides
	if err := yaml.UnmarshalStrict(data, &o); err != nil {
		return nil, err
	}
	return o.TenantLimits, nil
}

// forUser returns limits for a given tenant, or nil if there are no tenant-specific limits.
func (o *perTenantOverrides) forUser(userID string) *Overrides {
	l, ok := o.TenantLimits[userID]
	if !ok || l == nil {
		return nil
	}
	return l
}

// loadPerTenantOverrides is of type runtimeconfig.Loader
func loadPerTenantOverrides(validator Validator, typ ConfigType, expandEnv bool, enableLegacy bool) func(r io.Reader) (interface{}, error) {
	// var is outside closure to ensure it's not recreated on each call
	var lastLegacyWarn time.Time
	return func(r io.Reader) (interface{}, error) {
		overrides := &perTenantOverrides{}

		if expandEnv {
			rr := r.(*bytes.Reader)
			b, err := io.ReadAll(rr)
			if err != nil {
				return nil, err
			}

			s, err := envsubst.EvalEnv(string(b))
			if err != nil {
				return nil, fmt.Errorf("failed to expand env vars: %w", err)
			}
			r = bytes.NewReader([]byte(s))
		}

		decoder := yaml.NewDecoder(r)
		decoder.SetStrict(true)
		if err := decoder.Decode(&overrides); err != nil {
			return nil, err
		}

		if overrides.ConfigType == ConfigTypeLegacy {
			// Log periodically (every 10 mins) and not every reload, so the warning stays visible in recent logs
			// without spamming logs on every reload cycle.
			if time.Since(lastLegacyWarn) >= 10*time.Minute {
				level.Warn(log.Logger).Log(
					"msg", "DEPRECATED: legacy overrides config format is in use. per-tenant overrides file uses the legacy format. Legacy overrides are deprecated and will be removed in a future release. "+
						"Please migrate your per-tenant overrides to the new scoped format.",
				)
				lastLegacyWarn = time.Now()
			}

			if !enableLegacy {
				return nil, fmt.Errorf(
					"DEPRECATED: legacy overrides config format is in use. per-tenant overrides file uses the legacy format but legacy overrides are disabled by default. " +
						"Migrate your per-tenant overrides to the new scoped format, or set -config.enable-legacy-overrides=true (or enable_legacy_overrides: true in YAML) to continue using legacy overrides temporarily",
				)
			}
		}

		if overrides.ConfigType != typ {
			// TODO: Return error?
			level.Warn(log.Logger).Log(
				"msg", "Overrides config type mismatch",
				"err", "per-tenant overrides config type does not match static overrides config type",
				"config_type", overrides.ConfigType,
				"static_config_type", typ,
			)
		}

		for key, tenantOverrides := range overrides.TenantLimits {
			if err := validateOverridesKey(key); err != nil {
				return nil, err
			}
			if tenantOverrides == nil {
				continue
			}
			if err := tenantOverrides.Forwarder.validate(); err != nil {
				return nil, fmt.Errorf("validating overrides for %s failed: %w", key, err)
			}
		}

		if validator != nil {
			for key, tenantOverrides := range overrides.TenantLimits {
				warnings, err := validator.Validate(tenantOverrides)
				if err != nil {
					return nil, fmt.Errorf("validating overrides for %s failed: %w", key, err)
				}
				for _, warning := range warnings {
					level.Warn(log.Logger).Log("msg", "Overrides validation warning", "tenant", key, "warning", warning)
				}
			}
		}

		return overrides, nil
	}
}

// validateOverridesKey checks that an overrides key is the wildcard, a tenant ID, or a tenant ID with
// metadata ("tenant:key=value"). Malformed metadata fails the load because the key would never match.
// An invalid plain tenant ID only logs a warning, since failing on it would break existing configs.
func validateOverridesKey(key string) error {
	if key == wildcardTenant {
		return nil
	}

	if !strings.Contains(key, ":") {
		if err := tenant.ValidTenantID(key); err != nil {
			level.Warn(log.Logger).Log("msg", "per-tenant overrides key is not a valid tenant ID and will never match a request", "key", key, "err", err)
		}
		return nil
	}

	tenantID, _, err := tenant.ParseWithMetadata(key)
	if err != nil {
		return fmt.Errorf("invalid per-tenant overrides key %q: %w", key, err)
	}
	if tenantID == wildcardTenant {
		return fmt.Errorf("invalid per-tenant overrides key %q: the wildcard tenant cannot carry metadata, use %q to match this metadata in any tenant", key, strings.TrimPrefix(key, wildcardTenant))
	}
	return nil
}

// runtimeConfigOverridesManager periodically fetch a set of per-user overrides, and provides convenience
// functions for fetching the correct value.
type runtimeConfigOverridesManager struct {
	services.Service

	defaultLimits    *Overrides
	runtimeConfigMgr *runtimeconfig.Manager

	// Manager for subservices
	subservices        *services.Manager
	subservicesWatcher *services.FailureWatcher
}

var _ Interface = (*runtimeConfigOverridesManager)(nil)

func newRuntimeConfigOverrides(cfg Config, validator Validator, registerer prometheus.Registerer) (Service, error) {
	if err := cfg.Defaults.Forwarder.validate(); err != nil {
		return nil, fmt.Errorf("validating default overrides failed: %w", err)
	}

	var manager *runtimeconfig.Manager
	subservices := []services.Service(nil)

	if validator != nil {
		warnings, err := validator.Validate(&cfg.Defaults)
		if err != nil {
			return nil, fmt.Errorf("validating overrides defaults failed: %w", err)
		}
		for _, warning := range warnings {
			level.Warn(log.Logger).Log("msg", "Overrides validation warning", "tenant", "defaults", "warning", warning)
		}
	}

	if cfg.PerTenantOverrideConfig != "" {
		runtimeCfg := runtimeconfig.Config{
			LoadPath:     []string{cfg.PerTenantOverrideConfig},
			ReloadPeriod: time.Duration(cfg.PerTenantOverridePeriod),
			Loader:       loadPerTenantOverrides(validator, cfg.ConfigType, cfg.ExpandEnv, cfg.EnableLegacyOverrides),
		}
		runtimeCfgMgr, err := runtimeconfig.New(runtimeCfg, "overrides", prometheus.WrapRegistererWithPrefix("tempo_", registerer), log.Logger)
		if err != nil {
			return nil, fmt.Errorf("failed to create runtime config manager: %w", err)
		}
		manager = runtimeCfgMgr
		subservices = append(subservices, runtimeCfgMgr)
	}

	o := &runtimeConfigOverridesManager{
		runtimeConfigMgr: manager,
		defaultLimits:    &cfg.Defaults,
	}

	if len(subservices) > 0 {
		var err error
		o.subservices, err = services.NewManager(subservices...)
		if err != nil {
			return nil, fmt.Errorf("failed to create subservices: %w", err)
		}
		o.subservicesWatcher = services.NewFailureWatcher()
		o.subservicesWatcher.WatchManager(o.subservices)
	}

	o.Service = services.NewBasicService(o.starting, o.running, o.stopping)

	return o, nil
}

func (o *runtimeConfigOverridesManager) starting(ctx context.Context) error {
	if o.subservices != nil {
		err := services.StartManagerAndAwaitHealthy(ctx, o.subservices)
		if err != nil {
			return fmt.Errorf("failed to start subservices: %w", err)
		}
	}

	return nil
}

func (o *runtimeConfigOverridesManager) running(ctx context.Context) error {
	if o.subservices != nil {
		select {
		case <-ctx.Done():
			return nil
		case err := <-o.subservicesWatcher.Chan():
			return fmt.Errorf("overrides subservices failed: %w", err)
		}
	}
	<-ctx.Done()
	return nil
}

func (o *runtimeConfigOverridesManager) stopping(_ error) error {
	if o.subservices != nil {
		return services.StopManagerAndAwaitStopped(context.Background(), o.subservices)
	}
	return nil
}

func (o *runtimeConfigOverridesManager) tenantOverrides() *perTenantOverrides {
	if o.runtimeConfigMgr == nil {
		return nil
	}
	cfg, ok := o.runtimeConfigMgr.GetConfig().(*perTenantOverrides)
	if !ok || cfg == nil {
		return nil
	}

	return cfg
}

// statusRuntimeConfig is a struct used to print the complete runtime config (defaults + overrides)
type statusRuntimeConfig struct {
	Defaults           *Overrides         `yaml:"defaults"`
	PerTenantOverrides perTenantOverrides `yaml:",inline"`
}

func (o *runtimeConfigOverridesManager) WriteStatusRuntimeConfig(w io.Writer, r *http.Request) error {
	var tenantOverrides perTenantOverrides
	if o.tenantOverrides() != nil {
		tenantOverrides = *o.tenantOverrides()
	}
	var output interface{}
	cfg := statusRuntimeConfig{
		Defaults:           o.defaultLimits,
		PerTenantOverrides: tenantOverrides,
	}

	mode := r.URL.Query().Get("mode")
	switch mode {
	case "diff":
		// Default runtime config is just empty struct, but to make diff work,
		// we set defaultLimits for every tenant that exists in runtime config.
		defaultCfg := perTenantOverrides{TenantLimits: map[string]*Overrides{}}
		defaultCfg.TenantLimits = map[string]*Overrides{}
		for k, v := range tenantOverrides.TenantLimits {
			if v != nil {
				defaultCfg.TenantLimits[k] = o.defaultLimits
			}
		}

		cfgYaml, err := util.YAMLMarshalUnmarshal(cfg.PerTenantOverrides)
		if err != nil {
			return err
		}

		defaultCfgYaml, err := util.YAMLMarshalUnmarshal(defaultCfg)
		if err != nil {
			return err
		}

		output, err = util.DiffConfig(defaultCfgYaml, cfgYaml)
		if err != nil {
			return err
		}
	default:
		output = cfg
	}

	out, err := yaml.Marshal(output)
	if err != nil {
		return err
	}

	_, err = w.Write([]byte("---\n"))
	if err != nil {
		return err
	}

	_, err = w.Write(out)
	if err != nil {
		return err
	}

	return nil
}

func (o *runtimeConfigOverridesManager) GetTenantIDs() []string {
	tenantOverrides := o.tenantOverrides()
	if tenantOverrides == nil {
		return nil
	}

	limits := tenantOverrides.TenantLimits
	return slices.AppendSeq(make([]string, 0, len(limits)), maps.Keys(limits))
}

func (o *runtimeConfigOverridesManager) GetRuntimeOverridesFor(userID string) *Overrides {
	return o.getOverridesForUser(userID)
}

// IngestionRateStrategy returns whether the ingestion rate limit should be individually applied
// to each distributor instance (local) or evenly shared across the cluster (global).
func (o *runtimeConfigOverridesManager) IngestionRateStrategy() string {
	// The ingestion rate strategy can't be overridden on a per-tenant basis,
	// so here we are returning the defaults overrides
	return o.defaultLimits.Ingestion.RateStrategy
}

// MaxLocalTracesPerUser returns the maximum number of traces a user is allowed to store
// in a single ingester.
func (o *runtimeConfigOverridesManager) MaxLocalTracesPerUser(userID string) int {
	return o.getOverridesForUser(userID).Ingestion.MaxLocalTracesPerUser
}

// MaxGlobalTracesPerUser returns the maximum number of traces a user is allowed to store
// across the cluster.
func (o *runtimeConfigOverridesManager) MaxGlobalTracesPerUser(userID string) int {
	return o.getOverridesForUser(userID).Ingestion.MaxGlobalTracesPerUser
}

// MaxCompactionRange returns the maximum compaction window for this tenant.
func (o *runtimeConfigOverridesManager) MaxCompactionRange(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Compaction.CompactionWindow)
}

// IngestionRateLimitBytes is the number of bytes per second allowed for this limits key, see getOverridesForLimitsKey.
func (o *runtimeConfigOverridesManager) IngestionRateLimitBytes(limitsKey string) float64 {
	return float64(o.getOverridesForLimitsKey(limitsKey).Ingestion.RateLimitBytes)
}

// IngestionBurstSizeBytes is the burst size in bytes allowed for this limits key, see getOverridesForLimitsKey.
func (o *runtimeConfigOverridesManager) IngestionBurstSizeBytes(limitsKey string) int {
	return o.getOverridesForLimitsKey(limitsKey).Ingestion.BurstSizeBytes
}

// IngestionTenantShardSize is the shard size.
func (o *runtimeConfigOverridesManager) IngestionTenantShardSize(userID string) int {
	return o.getOverridesForUser(userID).Ingestion.TenantShardSize
}

func (o *runtimeConfigOverridesManager) IngestionMaxAttributeBytes(userID string) int {
	return o.getOverridesForUser(userID).Ingestion.MaxAttributeBytes
}

// IngestionCreationGracePeriod is how far into the future a span's start or end time may be before it is discarded. 0 disables the check.
func (o *runtimeConfigOverridesManager) IngestionCreationGracePeriod(userID string) time.Duration {
	if v := o.getOverridesForUser(userID).Ingestion.CreationGracePeriod; v != nil {
		return *v
	}
	// Tenant override exists but doesn't mention this field: fall back to the
	// cluster default instead of the zero value, which would disable the check.
	if v := o.defaultLimits.Ingestion.CreationGracePeriod; v != nil {
		return *v
	}
	return 0
}

func (o *runtimeConfigOverridesManager) IngestionArtificialDelay(userID string) (time.Duration, bool) {
	artificialDelay := o.getOverridesForUser(userID).Ingestion.ArtificialDelay
	if artificialDelay != nil {
		return *artificialDelay, true
	}
	return 0, false
}

func (o *runtimeConfigOverridesManager) IngestionRetryInfoEnabled(userID string) bool {
	if v := o.getOverridesForUser(userID).Ingestion.RetryInfoEnabled; v != nil {
		return *v
	}
	// Tenant override exists but doesn't mention this field: fall back to the
	// cluster default instead of the bool zero-value.
	if v := o.defaultLimits.Ingestion.RetryInfoEnabled; v != nil {
		return *v
	}
	return false
}

// MaxBytesPerTrace returns the maximum size of a single trace in bytes allowed for a user.
func (o *runtimeConfigOverridesManager) MaxBytesPerTrace(userID string) int {
	return o.getOverridesForUser(userID).Global.MaxBytesPerTrace
}

// Forwarders returns the list of forwarder IDs for a user.
func (o *runtimeConfigOverridesManager) Forwarders(userID string) []string {
	return o.getOverridesForUser(userID).Forwarders
}

// ForwarderQueueSize returns the per-tenant external forwarder queue size in batches.
// Zero uses the default of 100 batches.
func (o *runtimeConfigOverridesManager) ForwarderQueueSize(userID string) int {
	queueSize := o.getOverridesForUser(userID).Forwarder.QueueSize
	if queueSize == 0 {
		return defaultForwarderQueueSize
	}
	return queueSize
}

// ForwarderWorkers returns the number of workers per external forwarder queue.
// Zero uses the default of 2 workers.
func (o *runtimeConfigOverridesManager) ForwarderWorkers(userID string) int {
	workers := o.getOverridesForUser(userID).Forwarder.Workers
	if workers == 0 {
		return defaultForwarderWorkers
	}
	return workers
}

// MaxBytesPerTagValuesQuery returns the maximum size of a response to a tag-values query allowed for a user.
func (o *runtimeConfigOverridesManager) MaxBytesPerTagValuesQuery(userID string) int {
	return o.getOverridesForUser(userID).Read.MaxBytesPerTagValuesQuery
}

// MaxBlocksPerTagValuesQuery returns the maximum number of blocks to query for a tag-values query allowed for a user.
func (o *runtimeConfigOverridesManager) MaxBlocksPerTagValuesQuery(userID string) int {
	return o.getOverridesForUser(userID).Read.MaxBlocksPerTagValuesQuery
}

// MaxConditionGroupsPerTagQuery returns the maximum number of OR-expanded condition groups allowed in a tag search query.
func (o *runtimeConfigOverridesManager) MaxConditionGroupsPerTagQuery() int {
	return o.defaultLimits.Read.MaxConditionGroupsPerTagQuery
}

func (o *runtimeConfigOverridesManager) UnsafeQueryHints(userID string) bool {
	return o.getOverridesForUser(userID).Read.UnsafeQueryHints
}

func (o *runtimeConfigOverridesManager) LeftPadTraceIDs(userID string) bool {
	return o.getOverridesForUser(userID).Read.LeftPadTraceIDs
}

func (o *runtimeConfigOverridesManager) MetricsSpanOnlyFetch(userID string) *bool {
	return o.getOverridesForUser(userID).Read.MetricsSpanOnlyFetch
}

func (o *runtimeConfigOverridesManager) MetricsExtrapolate(userID string) *bool {
	return o.getOverridesForUser(userID).Read.MetricsExtrapolate
}

func (o *runtimeConfigOverridesManager) SpanPruningAwareness(userID string) bool {
	return o.getOverridesForUser(userID).Read.SpanPruningAwareness
}

// EngineBytesTracking returns whether the engine bytes watcher is enabled for the tenant, or nil
// if not set for the tenant or in the cluster-wide default.
func (o *runtimeConfigOverridesManager) EngineBytesTracking(userID string) *bool {
	if v := o.getOverridesForUser(userID).Read.EngineBytesTracking; v != nil {
		return v
	}
	return o.defaultLimits.Read.EngineBytesTracking
}

func (o *runtimeConfigOverridesManager) SpanPruningEnabled(userID string) *bool {
	return o.getOverridesForUser(userID).Read.SpanPruningEnabled
}

// QueryBudgetMode is the mode of the tenant's query budget: "" (disabled), "dry_run" or "enabled".
func (o *runtimeConfigOverridesManager) QueryBudgetMode(userID string) string {
	return o.getOverridesForUser(userID).Read.QueryBudget.Mode
}

// QueryBudgetRate is the number of query budget units per second the tenant's bucket refills with in each
// query-frontend. 0 means the tenant has no bucket.
func (o *runtimeConfigOverridesManager) QueryBudgetRate(userID string) uint64 {
	return o.getOverridesForUser(userID).Read.QueryBudget.Rate
}

// QueryBudgetBurst is the capacity of the tenant's query budget bucket in each query-frontend.
func (o *runtimeConfigOverridesManager) QueryBudgetBurst(userID string) uint64 {
	return o.getOverridesForUser(userID).Read.QueryBudget.Burst
}

func (o *runtimeConfigOverridesManager) CostAttributionMaxCardinality(userID string) uint64 {
	return o.getOverridesForUser(userID).CostAttribution.MaxCardinality
}

func (o *runtimeConfigOverridesManager) CostAttributionDimensions(userID string) map[string]string {
	return o.getOverridesForUser(userID).CostAttribution.Dimensions
}

// MaxSearchDuration is the duration of the max search duration for this tenant.
func (o *runtimeConfigOverridesManager) MaxSearchDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Read.MaxSearchDuration)
}

func (o *runtimeConfigOverridesManager) MaxMetricsDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Read.MaxMetricsDuration)
}

// MaxMetricsScannedBytes is the byte budget of backend blocks a metrics query may scan for this tenant.
func (o *runtimeConfigOverridesManager) MaxMetricsScannedBytes(userID string) uint64 {
	return o.getOverridesForUser(userID).Read.MaxMetricsScannedBytes
}

// MinMetricsDuration is the metrics query range always allowed for this tenant, even over the scanned bytes budget, unless max_duration is lower.
func (o *runtimeConfigOverridesManager) MinMetricsDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Read.MinMetricsDuration)
}

// MaxSearchScannedBytes is the byte budget of backend blocks a search may scan for this tenant.
func (o *runtimeConfigOverridesManager) MaxSearchScannedBytes(userID string) uint64 {
	return o.getOverridesForUser(userID).Read.MaxSearchScannedBytes
}

// MinSearchDuration is the search range always allowed for this tenant, even over the scanned bytes budget, unless max_duration is lower.
func (o *runtimeConfigOverridesManager) MinSearchDuration(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Read.MinSearchDuration)
}

// MetricsGeneratorIngestionSlack is the max amount of time passed since a span's end time
// for the span to be considered in metrics generation
func (o *runtimeConfigOverridesManager) MetricsGeneratorIngestionSlack(userID string) time.Duration {
	return o.getOverridesForUser(userID).MetricsGenerator.IngestionSlack
}

// MetricsGeneratorRemoteWriteHeaders returns the custom remote write headers for this tenant.
func (o *runtimeConfigOverridesManager) MetricsGeneratorRemoteWriteHeaders(userID string) map[string]string {
	return o.getOverridesForUser(userID).MetricsGenerator.RemoteWriteHeaders.toStringStringMap()
}

// MetricsGeneratorRingSize is the desired size of the metrics-generator ring for this tenant.
// Using shuffle sharding, a tenant can use a smaller ring than the entire ring.
func (o *runtimeConfigOverridesManager) MetricsGeneratorRingSize(userID string) int {
	return o.getOverridesForUser(userID).MetricsGenerator.RingSize
}

// MetricsGeneratorProcessors returns the metrics-generator processors enabled for this tenant.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessors(userID string) map[string]struct{} {
	return o.getOverridesForUser(userID).MetricsGenerator.Processors.GetMap()
}

// MetricsGeneratorMaxActiveSeries is the maximum amount of active series in the metrics-generator
// registry for this tenant. Note this is a local limit enforced in every instance separately.
// Requires the generator's limiter type to be set to "series".
func (o *runtimeConfigOverridesManager) MetricsGeneratorMaxActiveSeries(userID string) uint32 {
	return o.getOverridesForUser(userID).MetricsGenerator.MaxActiveSeries
}

// MetricsGeneratorMaxActiveEntities is the maximum number of entities in the metrics-generator registry
// for this tenant. Note this is a local limit enforced in every instance separately.
// Requires the generator's limiter type to be set to "entity".
func (o *runtimeConfigOverridesManager) MetricsGeneratorMaxActiveEntities(userID string) uint32 {
	return o.getOverridesForUser(userID).MetricsGenerator.MaxActiveEntities
}

// MetricsGeneratorCollectionInterval is the collection interval of the metrics-generator registry
// for this tenant.
func (o *runtimeConfigOverridesManager) MetricsGeneratorCollectionInterval(userID string) time.Duration {
	return o.getOverridesForUser(userID).MetricsGenerator.CollectionInterval
}

// MetricsGeneratorDisableCollection controls whether metrics are remote written for this tenant.
func (o *runtimeConfigOverridesManager) MetricsGeneratorDisableCollection(userID string) bool {
	return o.getOverridesForUser(userID).MetricsGenerator.DisableCollection
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorGenerateNativeHistograms(userID string) histograms.HistogramMethod {
	return o.getOverridesForUser(userID).MetricsGenerator.GenerateNativeHistograms
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorNativeHistogramBucketFactor(userID string) float64 {
	if factor := o.getOverridesForUser(userID).MetricsGenerator.NativeHistogramBucketFactor; factor != 0.0 {
		return factor
	}
	return o.defaultLimits.MetricsGenerator.NativeHistogramBucketFactor
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorNativeHistogramMaxBucketNumber(userID string) uint32 {
	if num := o.getOverridesForUser(userID).MetricsGenerator.NativeHistogramMaxBucketNumber; num != 0 {
		return num
	}
	return o.defaultLimits.MetricsGenerator.NativeHistogramMaxBucketNumber
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorNativeHistogramMinResetDuration(userID string) time.Duration {
	if dur := o.getOverridesForUser(userID).MetricsGenerator.NativeHistogramMinResetDuration; dur != 0 {
		return dur
	}
	return o.defaultLimits.MetricsGenerator.NativeHistogramMinResetDuration
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorSpanNameSanitization(userID string) string {
	if mode := o.getOverridesForUser(userID).MetricsGenerator.SpanNameSanitization; mode != "" {
		return mode
	}
	return o.defaultLimits.MetricsGenerator.SpanNameSanitization
}

// MetricsGeneratorMaxCardinalityPerLabel is the maximum number of distinct values any single
// label can have before values are replaced with __cardinality_overflow__.
// 0 disables the limit.
func (o *runtimeConfigOverridesManager) MetricsGeneratorMaxCardinalityPerLabel(userID string) uint64 {
	return o.getOverridesForUser(userID).MetricsGenerator.MaxCardinalityPerLabel
}

// MetricsGeneratorTraceIDLabelName is the label name used for the trace ID in metrics.
// "TraceID" is used if no value is provided.
func (o *runtimeConfigOverridesManager) MetricsGeneratorTraceIDLabelName(userID string) string {
	return o.getOverridesForUser(userID).MetricsGenerator.TraceIDLabelName
}

// MetricsGeneratorForwarderQueueSize is the size of the buffer of requests to send to the metrics-generator
// from the distributor for this tenant.
func (o *runtimeConfigOverridesManager) MetricsGeneratorForwarderQueueSize(userID string) int {
	return o.getOverridesForUser(userID).MetricsGenerator.Forwarder.QueueSize
}

// MetricsGeneratorForwarderWorkers is the number of workers to send metrics to the metrics-generator
func (o *runtimeConfigOverridesManager) MetricsGeneratorForwarderWorkers(userID string) int {
	return o.getOverridesForUser(userID).MetricsGenerator.Forwarder.Workers
}

// MetricsGeneratorProcessorServiceGraphsMaxItems is the maximum number of items (edges) for the service graphs processor
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsMaxItems(userID string) (int, bool) {
	maxItems := o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.MaxItems
	if maxItems != nil {
		return *maxItems, true
	}
	return 0, false
}

// MetricsGeneratorProcessorServiceGraphsHistogramBuckets controls the histogram buckets to be used
// by the service graphs processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsHistogramBuckets(userID string) []float64 {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.HistogramBuckets
}

// MetricsGeneratorProcessorServiceGraphsDimensions controls the dimensions that are added to the
// service graphs processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsDimensions(userID string) []string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.Dimensions
}

// MetricsGeneratorProcessorServiceGraphsPeerAttributes controls the attributes that are used to build virtual nodes
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsPeerAttributes(userID string) []string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.PeerAttributes
}

// MetricsGeneratorProcessorServiceGraphsFilterPolicies controls the filter policies that are added to the servicegraphs processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsFilterPolicies(userID string) []filterconfig.FilterPolicy {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.FilterPolicies
}

// MetricsGeneratorProcessorServiceGraphsEnableClientServerPrefix enables "client" and "server" prefix
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsEnableClientServerPrefix(userID string) bool {
	EnableClientServerPrefix := o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.EnableClientServerPrefix
	if EnableClientServerPrefix != nil {
		return *EnableClientServerPrefix
	}
	return false
}

// MetricsGeneratorProcessorServiceGraphsEnableMessagingSystemLatencyHistogram enables this metric
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsEnableMessagingSystemLatencyHistogram(userID string) (bool, bool) {
	enableMessagingSystemLatencyHistogram := o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.EnableMessagingSystemLatencyHistogram
	if enableMessagingSystemLatencyHistogram != nil {
		return *enableMessagingSystemLatencyHistogram, true
	}
	return false, false
}

// MetricsGeneratorProcessorServiceGraphsEnableVirtualNodeLabel adds the "virtual_node" label
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsEnableVirtualNodeLabel(userID string) (bool, bool) {
	enableVirtualNodeLabel := o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.EnableVirtualNodeLabel
	if enableVirtualNodeLabel != nil {
		return *enableVirtualNodeLabel, true
	}
	return false, false
}

// MetricsGeneratorProcessorSpanMetricsHistogramBuckets controls the histogram buckets to be used
// by the span metrics processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsHistogramBuckets(userID string) []float64 {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.HistogramBuckets
}

// MetricsGeneratorProcessorSpanMetricsDimensions controls the dimensions that are added to the
// span metrics processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsDimensions(userID string) []string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.Dimensions
}

// MetricsGeneratorProcessorSpanMetricsIntrinsicDimensions controls the intrinsic dimensions such as service, span_kind, or
// span_name that are activated or deactivated on the span metrics processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsIntrinsicDimensions(userID string) map[string]bool {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.IntrinsicDimensions
}

// MetricsGeneratorProcessorSpanMetricsFilterPolicies controls the filter policies that are added to the spanmetrics processor.
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsFilterPolicies(userID string) []filterconfig.FilterPolicy {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.FilterPolicies
}

// MetricsGeneratorProcessorSpanMetricsDimensionMappings controls custom dimension mapping
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsDimensionMappings(userID string) []sharedconfig.DimensionMappings {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.DimensionMappings
}

// MetricsGeneratorProcessorSpanMetricsEnableTargetInfo enables target_info metrics
func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsEnableTargetInfo(userID string) (bool, bool) {
	enableTargetInfo := o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.EnableTargetInfo
	if enableTargetInfo != nil {
		return *enableTargetInfo, true
	}
	return false, false
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsTargetInfoExcludedDimensions(userID string) []string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.TargetInfoExcludedDimensions
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsEnableInstanceLabel(userID string) (bool, bool) {
	EnableInstanceLabel := o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.EnableInstanceLabel
	if EnableInstanceLabel != nil {
		return *EnableInstanceLabel, true
	}
	return true, false // default to true
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorHostInfoHostIdentifiers(userID string) []string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.HostInfo.HostIdentifiers
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorHostInfoMetricName(userID string) string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.HostInfo.MetricName
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsSpanMultiplierKey(userID string) string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.SpanMultiplierKey
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorServiceGraphsEnableTraceStateSpanMultiplier(userID string) (bool, bool) {
	enableTraceStateSpanMultiplier := o.getOverridesForUser(userID).MetricsGenerator.Processor.ServiceGraphs.EnableTraceStateSpanMultiplier
	if enableTraceStateSpanMultiplier != nil {
		return *enableTraceStateSpanMultiplier, true
	}
	return false, false
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsSpanMultiplierKey(userID string) string {
	return o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.SpanMultiplierKey
}

func (o *runtimeConfigOverridesManager) MetricsGeneratorProcessorSpanMetricsEnableTraceStateSpanMultiplier(userID string) (bool, bool) {
	enableTraceStateSpanMultiplier := o.getOverridesForUser(userID).MetricsGenerator.Processor.SpanMetrics.EnableTraceStateSpanMultiplier
	if enableTraceStateSpanMultiplier != nil {
		return *enableTraceStateSpanMultiplier, true
	}
	return false, false
}

// BlockRetention is the duration of the block retention for this tenant.
func (o *runtimeConfigOverridesManager) BlockRetention(userID string) time.Duration {
	return time.Duration(o.getOverridesForUser(userID).Compaction.BlockRetention)
}

// CompactionDisabled will not compact tenants which have this enabled.
func (o *runtimeConfigOverridesManager) CompactionDisabled(userID string) bool {
	return o.getOverridesForUser(userID).Compaction.CompactionDisabled
}

func (o *runtimeConfigOverridesManager) DedicatedColumns(userID string) backend.DedicatedColumns {
	return o.getOverridesForUser(userID).Storage.DedicatedColumns
}

// getOverridesForUser returns the tenant's own entry, else the wildcard entry, else the defaults.
// Tenant metadata in the user ID ("tenant:key=value") is ignored.
func (o *runtimeConfigOverridesManager) getOverridesForUser(userID string) *Overrides {
	userID = tenant.TrimMetadata(userID)

	if tenantOverrides := o.tenantOverrides(); tenantOverrides != nil {
		l := tenantOverrides.forUser(userID)
		if l != nil {
			return l
		}

		l = tenantOverrides.forUser(wildcardTenant)
		if l != nil {
			return l
		}
	}

	return o.defaultLimits
}

// getOverridesForLimitsKey returns the overrides for a tenant ID with optional metadata ("tenant:key=value").
// With metadata, a copy of the tenant's overrides (see getOverridesForUser) gets the ingestion rate limits
// overlaid from the entry ":key=value" of every pair, then from "tenant:key=value" of every pair, then from
// the full key, so a tenant-specific entry always wins over a placeholder.
// Later entries win and only non-zero fields apply, see mergeIngestionLimits. "*:key=value" is not supported.
func (o *runtimeConfigOverridesManager) getOverridesForLimitsKey(limitsKey string) *Overrides {
	tenantOverrides := o.tenantOverrides()
	if tenantOverrides == nil {
		return o.getOverridesForUser(limitsKey)
	}

	tenantID, md, err := tenant.ParseWithMetadata(limitsKey)
	if err != nil || md.IsEmpty() {
		return o.getOverridesForUser(limitsKey)
	}

	dst := copyOverridesForMerge(o.getOverridesForUser(tenantID))
	for kv := range md.Divide() {
		dst = mergeIngestionLimits(dst, tenantOverrides.forUser(kv.Encode()))
	}
	for kv := range md.Divide() {
		dst = mergeIngestionLimits(dst, tenantOverrides.forUser(kv.WithTenant(tenantID)))
	}
	return mergeIngestionLimits(dst, tenantOverrides.forUser(limitsKey))
}

// copyOverridesForMerge returns a shallow copy for mergeIngestionLimits to mutate. Maps, slices and
// pointers are still shared with src, so only the ingestion rate limit fields may be assigned.
func copyOverridesForMerge(src *Overrides) *Overrides {
	cp := *src
	return &cp
}

// mergeIngestionLimits overlays the non-zero ingestion rate limit fields of overlay onto dst, which must be a private copy.
func mergeIngestionLimits(dst, overlay *Overrides) *Overrides {
	if overlay == nil {
		return dst
	}
	if overlay.Ingestion.RateLimitBytes > 0 {
		dst.Ingestion.RateLimitBytes = overlay.Ingestion.RateLimitBytes
	}
	if overlay.Ingestion.BurstSizeBytes > 0 {
		dst.Ingestion.BurstSizeBytes = overlay.Ingestion.BurstSizeBytes
	}
	return dst
}

func (o *runtimeConfigOverridesManager) Describe(ch chan<- *prometheus.Desc) {
	ch <- metricOverridesLimitsDesc
}

func (o *runtimeConfigOverridesManager) Collect(ch chan<- prometheus.Metric) {
	overrides := o.tenantOverrides()
	if overrides == nil {
		return
	}

	for tenant, limits := range overrides.TenantLimits {
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Ingestion.MaxLocalTracesPerUser), MetricMaxLocalTracesPerUser, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Ingestion.MaxGlobalTracesPerUser), MetricMaxGlobalTracesPerUser, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Ingestion.RateLimitBytes), MetricIngestionRateLimitBytes, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Ingestion.BurstSizeBytes), MetricIngestionBurstSizeBytes, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Global.MaxBytesPerTrace), MetricMaxBytesPerTrace, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Compaction.BlockRetention), MetricBlockRetention, tenant)
		ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.MetricsGenerator.MaxActiveSeries), MetricMetricsGeneratorMaxActiveSeries, tenant)
		// only tenants with a query budget mode, so that the experimental feature doesn't add series for every tenant.
		if limits.Read.QueryBudget.Mode != "" {
			ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Read.QueryBudget.Rate), MetricQueryBudgetRate, tenant)
			ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(limits.Read.QueryBudget.Burst), MetricQueryBudgetBurst, tenant)
		}

		if limits.MetricsGenerator.DisableCollection {
			ch <- prometheus.MustNewConstMetric(metricOverridesLimitsDesc, prometheus.GaugeValue, float64(1), MetricsGeneratorDryRunEnabled, tenant)
		}
	}
}
