package overrides

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/drone/envsubst"
	"github.com/go-kit/log/level"
	"github.com/grafana/dskit/runtimeconfig"
	"github.com/grafana/dskit/services"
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

	profiles map[string]*Overrides
}

func (o *perTenantOverrides) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Try to unmarshal as new format. Overrides.UnmarshalYAML calls processExtensions for each
	// tenant, which rejects unregistered extension keys — including legacy flat-key field names
	// (e.g. "max_traces_per_user"). If any tenant uses legacy fields the first-pass will error
	// and we fall through to the legacy path below.
	// If the error is an extensionError, the config is in the new format but misconfigured.
	var rawConfig struct {
		Profiles     map[string]*Overrides      `yaml:"profiles"`
		TenantLimits map[string]runtimeOverride `yaml:"overrides"`
	}
	err := unmarshal(&rawConfig)
	if isProfileKeyError(err) {
		// Tenant entries handle the profile key themselves, so this one came from a profile definition.
		return fmt.Errorf("profile definitions can't set %q: profiles can't reference other profiles", profileKey)
	}
	if err == nil {
		for name, profile := range rawConfig.Profiles {
			if name == "" {
				return fmt.Errorf("profile name must not be empty")
			}
			if profile == nil {
				return fmt.Errorf("profile %q must not be null", name)
			}
		}
		var limits map[string]*Overrides
		if rawConfig.TenantLimits != nil {
			limits = make(map[string]*Overrides, len(rawConfig.TenantLimits))
		}
		// Collect errors by tenant and report the first tenant in sorted order, so the
		// error doesn't depend on map iteration order when several tenants are invalid.
		var tenantErrs map[string]error
		for tenant, entry := range rawConfig.TenantLimits {
			if entry.err != nil {
				tenantErrs = addTenantError(tenantErrs, tenant, entry.err)
				continue
			}
			if entry.profile == "" {
				limits[tenant] = entry.overrides
				continue
			}
			profile, ok := rawConfig.Profiles[entry.profile]
			if !ok {
				tenantErrs = addTenantError(tenantErrs, tenant, fmt.Errorf("references unknown profile %q", entry.profile))
				continue
			}
			// Profiles are immutable and shared by all their tenants. Resolve each
			// reload independently so readers can keep using the previous snapshot.
			limits[tenant] = profile
		}
		if len(tenantErrs) > 0 {
			tenant := slices.Min(slices.Collect(maps.Keys(tenantErrs)))
			return fmt.Errorf("tenant %q %w", tenant, tenantErrs[tenant])
		}
		*o = perTenantOverrides{
			TenantLimits: limits,
			ConfigType:   ConfigTypeNew,
			profiles:     rawConfig.Profiles,
		}
		return nil
	}
	if isExtensionError(err) || !isLegacyExtensionKeyError(err) {
		return err
	}

	// The legacy format has no profiles. Detect the key during the legacy decode, without
	// decoding its value, and report it instead of the strict decoder's unknown field error.
	var legacyConfig struct {
		perTenantLegacyOverrides `yaml:",inline"`
		Profiles                 keyPresence `yaml:"profiles"`
	}
	err = unmarshal(&legacyConfig)
	if legacyConfig.Profiles {
		return fmt.Errorf("profiles aren't supported in the legacy overrides format: convert the overrides to the scoped format to use profiles")
	}
	if err != nil {
		return err
	}

	*o = legacyConfig.toNewOverrides()
	o.ConfigType = ConfigTypeLegacy
	return nil
}

// keyPresence records that a YAML key is present without decoding its value.
type keyPresence bool

func (p *keyPresence) UnmarshalYAML(func(any) error) error {
	*p = true
	return nil
}

// runtimeOverride accepts either an inline overrides block or a profile reference of the
// form {profile: name}. A profile reference can't set any other field yet.
type runtimeOverride struct {
	profile   string
	overrides *Overrides
	// err is an invalid profile reference. perTenantOverrides reports it with the tenant ID,
	// which isn't known here.
	err error
}

func (l *runtimeOverride) UnmarshalYAML(unmarshal func(interface{}) error) error {
	// Decode as an inline block first so inline tenants only decode once. The profile key isn't
	// an overrides field, so it surfaces as an unknown extension key.
	err := unmarshal(&l.overrides)
	if err == nil {
		return nil
	}
	if !isProfileKeyError(err) {
		return err
	}
	l.overrides = nil

	// Valid references decode into this struct, so the common case stays a single extra decode.
	// It fails on other keys or a non-scalar value: the slower path below explains why.
	var ref struct {
		Profile string `yaml:"profile"`
	}
	if err := unmarshal(&ref); err != nil {
		l.err = invalidProfileReference(unmarshal, err)
		return nil
	}
	if ref.Profile == "" {
		l.err = fmt.Errorf("has an empty %q value: profile name must not be empty", profileKey)
		return nil
	}
	l.profile = ref.Profile
	return nil
}

// invalidProfileReference describes why a profile reference failed to decode into a name. It
// decodes the keys in file order, so the error can name the other fields the entry sets.
func invalidProfileReference(unmarshal func(interface{}) error, refErr error) error {
	var entry yaml.MapSlice
	if err := unmarshal(&entry); err != nil {
		return err
	}
	var value any
	var otherKeys []string
	for _, item := range entry {
		key := fmt.Sprint(item.Key)
		if key == profileKey {
			value = item.Value
			continue
		}
		otherKeys = append(otherKeys, strconv.Quote(key))
	}
	if len(otherKeys) > 0 {
		return fmt.Errorf("sets %s in addition to %q: a tenant entry with %q can't set other fields, field-level overrides on top of a profile aren't supported",
			strings.Join(otherKeys, ", "), profileKey, profileKey)
	}
	switch value.(type) {
	case []any:
		return fmt.Errorf("has an invalid %q value: must be a profile name, not a list", profileKey)
	case yaml.MapSlice, map[any]any:
		return fmt.Errorf("has an invalid %q value: must be a profile name, not a map", profileKey)
	}
	return fmt.Errorf("has an invalid %q value: %w", profileKey, refErr)
}

// addTenantError records err for tenant, allocating errs on first use.
func addTenantError(errs map[string]error, tenant string, err error) map[string]error {
	if errs == nil {
		errs = map[string]error{}
	}
	errs[tenant] = err
	return errs
}

// UnmarshalPerTenantOverrides parses a per-tenant overrides file, handling both legacy
// and new scoped formats. Returns a map of tenant ID to their overrides.
// Profile-backed entries share pointers and must be treated as read-only.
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

		profileLimits := make(map[*Overrides]struct{}, len(overrides.profiles))
		for name, profile := range overrides.profiles {
			if err := validateRuntimeOverrides(validator, "profile", name, profile); err != nil {
				return nil, err
			}
			profileLimits[profile] = struct{}{}
		}
		for tenant, tenantOverrides := range overrides.TenantLimits {
			if _, shared := profileLimits[tenantOverrides]; shared {
				continue
			}
			if err := validateRuntimeOverrides(validator, "tenant", tenant, tenantOverrides); err != nil {
				return nil, err
			}
		}

		return overrides, nil
	}
}

// validateRuntimeOverrides validates the overrides of one tenant or profile. kind is "tenant" or
// "profile" and is used as the log key for name, so profile names are never logged as tenants.
func validateRuntimeOverrides(validator Validator, kind, name string, limits *Overrides) error {
	if limits == nil {
		return nil
	}
	subject := name
	if kind != "tenant" {
		subject = kind + " " + name
	}
	if err := limits.Forwarder.validate(); err != nil {
		return fmt.Errorf("validating overrides for %s failed: %w", subject, err)
	}
	if validator == nil {
		return nil
	}
	warnings, err := validator.Validate(limits)
	if err != nil {
		return fmt.Errorf("validating overrides for %s failed: %w", subject, err)
	}
	for _, warning := range warnings {
		level.Warn(log.Logger).Log("msg", "Overrides validation warning", kind, name, "warning", warning)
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

// IngestionRateLimitBytes is the number of spans per second allowed for this tenant.
func (o *runtimeConfigOverridesManager) IngestionRateLimitBytes(userID string) float64 {
	return float64(o.getOverridesForUser(userID).Ingestion.RateLimitBytes)
}

// IngestionBurstSizeBytes is the burst size in spans allowed for this tenant.
func (o *runtimeConfigOverridesManager) IngestionBurstSizeBytes(userID string) int {
	return o.getOverridesForUser(userID).Ingestion.BurstSizeBytes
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

func (o *runtimeConfigOverridesManager) ArrayFetch(userID string) *bool {
	return o.getOverridesForUser(userID).Read.ArrayFetch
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

func (o *runtimeConfigOverridesManager) getOverridesForUser(userID string) *Overrides {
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
