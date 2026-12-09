package overrides

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/config"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/grafana/tempo/v3/pkg/sharedconfig"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestRuntimeConfigOverrides_loadPerTenantOverrides(t *testing.T) {
	validator := &mockValidator{}

	loader := loadPerTenantOverrides(validator, ConfigTypeNew, false, false)

	perTenantOverrides := perTenantOverrides{
		TenantLimits: map[string]*Overrides{
			"foo": {Ingestion: IngestionOverrides{TenantShardSize: 6}},
			"bar": {Ingestion: IngestionOverrides{TenantShardSize: 1}},
			"bzz": {Ingestion: IngestionOverrides{TenantShardSize: 3}},
		},
	}
	overridesBytes, err := yaml.Marshal(&perTenantOverrides)
	assert.NoError(t, err)

	// load overrides - validator should pass
	_, err = loader(bytes.NewReader(overridesBytes))
	assert.NoError(t, err)

	// load overrides - validator should reject bar
	validator.f = func(overrides *Overrides) error {
		if overrides.Ingestion.TenantShardSize == 1 {
			return errors.New("no")
		}
		return nil
	}

	_, err = loader(bytes.NewReader(overridesBytes))
	assert.ErrorContains(t, err, "validating overrides for bar failed: no")
}

func TestRuntimeConfigOverrides_ServiceGraphsMaxItems(t *testing.T) {
	maxItems := 123
	manager := runtimeConfigOverridesManager{
		defaultLimits: &Overrides{
			MetricsGenerator: MetricsGeneratorOverrides{
				Processor: ProcessorOverrides{
					ServiceGraphs: ServiceGraphsOverrides{
						MaxItems: &maxItems,
					},
				},
			},
		},
	}

	got, ok := manager.MetricsGeneratorProcessorServiceGraphsMaxItems("tenant")
	require.True(t, ok)
	require.Equal(t, maxItems, got)

	manager.defaultLimits.MetricsGenerator.Processor.ServiceGraphs.MaxItems = nil
	got, ok = manager.MetricsGeneratorProcessorServiceGraphsMaxItems("tenant")
	require.False(t, ok)
	require.Zero(t, got)
}

func TestRuntimeConfigOverrides_ServiceGraphsMaxItemsPerTenant(t *testing.T) {
	overridesFile := filepath.Join(t.TempDir(), "overrides.yaml")
	require.NoError(t, os.WriteFile(overridesFile, []byte(`
overrides:
  custom:
    metrics_generator:
      processor:
        service_graphs:
          max_items: 42
  zero:
    metrics_generator:
      processor:
        service_graphs:
          max_items: 0
`), 0o600))

	cfg := Config{
		PerTenantOverrideConfig: overridesFile,
		PerTenantOverridePeriod: model.Duration(time.Hour),
	}
	cfg.Defaults.MetricsGenerator.Processor.ServiceGraphs.MaxItems = new(100)

	o, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), o))
	t.Cleanup(func() {
		require.NoError(t, services.StopAndAwaitTerminated(context.Background(), o))
	})

	tests := []struct {
		tenant string
		want   int
	}{
		{"custom", 42}, // per-tenant value wins over the default
		{"zero", 0},    // explicit 0 is reported as set, not treated as unset
		{"other", 100}, // no per-tenant entry falls back to the default
	}
	for _, tc := range tests {
		t.Run(tc.tenant, func(t *testing.T) {
			got, ok := o.MetricsGeneratorProcessorServiceGraphsMaxItems(tc.tenant)
			require.True(t, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestUnmarshalPerTenantOverrides_ServiceGraphsMaxItems(t *testing.T) {
	overrides, err := UnmarshalPerTenantOverrides([]byte(`
overrides:
  tenant:
    metrics_generator:
      processor:
        service_graphs:
          max_items: 0
`))
	require.NoError(t, err)
	require.NotNil(t, overrides["tenant"].MetricsGenerator.Processor.ServiceGraphs.MaxItems)
	require.Zero(t, *overrides["tenant"].MetricsGenerator.Processor.ServiceGraphs.MaxItems)
}

func TestRuntimeConfigOverrides(t *testing.T) {
	tests := []struct {
		name                        string
		defaultLimits               Overrides
		perTenantOverrides          *perTenantOverrides
		expectedMaxLocalTraces      map[string]int
		expectedMaxGlobalTraces     map[string]int
		expectedMaxBytesPerTrace    map[string]int
		expectedIngestionRateSpans  map[string]int
		expectedIngestionBurstSpans map[string]int
		expectedMaxSearchDuration   map[string]int
	}{
		{
			name: "limits only",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{
					MaxGlobalTracesPerUser: 1,
					MaxLocalTracesPerUser:  2,
					BurstSizeBytes:         4,
					RateLimitBytes:         5,
				},
				Global: GlobalOverrides{
					MaxBytesPerTrace: 3,
				},
			},
			expectedMaxGlobalTraces:     map[string]int{"user1": 1, "user2": 1},
			expectedMaxLocalTraces:      map[string]int{"user1": 2, "user2": 2},
			expectedMaxBytesPerTrace:    map[string]int{"user1": 3, "user2": 3},
			expectedIngestionBurstSpans: map[string]int{"user1": 4, "user2": 4},
			expectedIngestionRateSpans:  map[string]int{"user1": 5, "user2": 5},
			expectedMaxSearchDuration:   map[string]int{"user1": 0, "user2": 0},
		},
		{
			name: "basic Overrides",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{
					MaxGlobalTracesPerUser: 1,
					MaxLocalTracesPerUser:  2,
					BurstSizeBytes:         4,
					RateLimitBytes:         5,
				},
				Global: GlobalOverrides{
					MaxBytesPerTrace: 3,
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						Ingestion: IngestionOverrides{
							MaxGlobalTracesPerUser: 6,
							MaxLocalTracesPerUser:  7,
							BurstSizeBytes:         9,
							RateLimitBytes:         10,
						},
						Global: GlobalOverrides{
							MaxBytesPerTrace: 8,
						},
						Read: ReadOverrides{
							MaxSearchDuration: model.Duration(11 * time.Second),
						},
					},
				},
			},
			expectedMaxGlobalTraces:     map[string]int{"user1": 6, "user2": 1},
			expectedMaxLocalTraces:      map[string]int{"user1": 7, "user2": 2},
			expectedMaxBytesPerTrace:    map[string]int{"user1": 8, "user2": 3},
			expectedIngestionBurstSpans: map[string]int{"user1": 9, "user2": 4},
			expectedIngestionRateSpans:  map[string]int{"user1": 10, "user2": 5},
			expectedMaxSearchDuration:   map[string]int{"user1": int(11 * time.Second), "user2": 0},
		},
		{
			name: "wildcard override",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{
					MaxGlobalTracesPerUser: 1,
					MaxLocalTracesPerUser:  2,
					BurstSizeBytes:         4,
					RateLimitBytes:         5,
				},
				Global: GlobalOverrides{
					MaxBytesPerTrace: 3,
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						Ingestion: IngestionOverrides{
							MaxGlobalTracesPerUser: 6,
							MaxLocalTracesPerUser:  7,
							BurstSizeBytes:         9,
							RateLimitBytes:         10,
						},
						Global: GlobalOverrides{
							MaxBytesPerTrace: 8,
						},
					},
					"*": {
						Ingestion: IngestionOverrides{
							MaxGlobalTracesPerUser: 11,
							MaxLocalTracesPerUser:  12,
							BurstSizeBytes:         14,
							RateLimitBytes:         15,
						},
						Global: GlobalOverrides{
							MaxBytesPerTrace: 13,
						},
						Read: ReadOverrides{
							MaxSearchDuration: model.Duration(16 * time.Second),
						},
						CostAttribution: CostAttributionOverrides{Dimensions: map[string]string{"foo": "bar"}},
					},
				},
			},
			expectedMaxGlobalTraces:     map[string]int{"user1": 6, "user2": 11},
			expectedMaxLocalTraces:      map[string]int{"user1": 7, "user2": 12},
			expectedMaxBytesPerTrace:    map[string]int{"user1": 8, "user2": 13},
			expectedIngestionBurstSpans: map[string]int{"user1": 9, "user2": 14},
			expectedIngestionRateSpans:  map[string]int{"user1": 10, "user2": 15},
			expectedMaxSearchDuration:   map[string]int{"user1": 0, "user2": int(16 * time.Second)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, toYamlBytes(t, tt.perTenantOverrides))
			defer cleanup()

			for user, expectedVal := range tt.expectedMaxLocalTraces {
				assert.Equal(t, expectedVal, overrides.MaxLocalTracesPerUser(user))
			}

			for user, expectedVal := range tt.expectedMaxGlobalTraces {
				assert.Equal(t, expectedVal, overrides.MaxGlobalTracesPerUser(user))
			}

			for user, expectedVal := range tt.expectedIngestionBurstSpans {
				assert.Equal(t, expectedVal, overrides.IngestionBurstSizeBytes(user))
			}

			for user, expectedVal := range tt.expectedIngestionRateSpans {
				assert.Equal(t, float64(expectedVal), overrides.IngestionRateLimitBytes(user))
			}

			for user, expectedVal := range tt.expectedMaxSearchDuration {
				assert.Equal(t, time.Duration(expectedVal), overrides.MaxSearchDuration(user))
			}
		})

		t.Run(fmt.Sprintf("%s (legacy)", tt.name), func(t *testing.T) {
			cfg := Config{
				Defaults:              tt.defaultLimits,
				EnableLegacyOverrides: true, // need to enable it to test
			}

			if tt.perTenantOverrides != nil {
				overridesFile := filepath.Join(t.TempDir(), "Overrides.yaml")

				legacyOverrides := &perTenantLegacyOverrides{}
				legacyOverrides.TenantLimits = make(map[string]*LegacyOverrides)
				for tenantID, limits := range tt.perTenantOverrides.TenantLimits {
					legacyLimits := limits.toLegacy()
					legacyOverrides.TenantLimits[tenantID] = &legacyLimits
				}
				buff, err := yaml.Marshal(legacyOverrides)
				require.NoError(t, err)

				err = os.WriteFile(overridesFile, buff, 0o700)
				require.NoError(t, err)

				cfg.PerTenantOverrideConfig = overridesFile
				cfg.PerTenantOverridePeriod = model.Duration(time.Hour)
			}

			prometheus.DefaultRegisterer = prometheus.NewRegistry() // have to overwrite the registry or test panics with multiple metric reg
			overrides, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.DefaultRegisterer)
			require.NoError(t, err)
			err = services.StartAndAwaitRunning(context.TODO(), overrides)
			require.NoError(t, err)

			for user, expectedVal := range tt.expectedMaxLocalTraces {
				assert.Equal(t, expectedVal, overrides.MaxLocalTracesPerUser(user))
			}

			for user, expectedVal := range tt.expectedMaxGlobalTraces {
				assert.Equal(t, expectedVal, overrides.MaxGlobalTracesPerUser(user))
			}

			for user, expectedVal := range tt.expectedIngestionBurstSpans {
				assert.Equal(t, expectedVal, overrides.IngestionBurstSizeBytes(user))
			}

			for user, expectedVal := range tt.expectedIngestionRateSpans {
				assert.Equal(t, float64(expectedVal), overrides.IngestionRateLimitBytes(user))
			}

			for user, expectedVal := range tt.expectedMaxSearchDuration {
				assert.Equal(t, time.Duration(expectedVal), overrides.MaxSearchDuration(user))
			}

			err = services.StopAndAwaitTerminated(context.TODO(), overrides)
			require.NoError(t, err)
		})
	}
}

func TestMetricsGeneratorOverrides(t *testing.T) {
	tests := []struct {
		name                                 string
		defaultLimits                        Overrides
		perTenantOverrides                   *perTenantOverrides
		expectedEnableTargetInfo             map[string]bool
		expectedDimensionMappings            map[string][]sharedconfig.DimensionMappings
		expectedTargetInfoExcludedDimensions map[string][]string
		expectedEnableInstanceLabel          map[string]bool
	}{
		{
			name: "limits only",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					Processor: ProcessorOverrides{
						SpanMetrics: SpanMetricsOverrides{
							EnableTargetInfo: boolPtr(true),
							DimensionMappings: []sharedconfig.DimensionMappings{
								{
									Name:        "test-name",
									SourceLabel: []string{"service.name"},
									Join:        "/",
								},
							},
							EnableInstanceLabel: boolPtr(false),
						},
					},
				},
			},
			expectedEnableTargetInfo: map[string]bool{"user1": true, "user2": true},
			expectedDimensionMappings: map[string][]sharedconfig.DimensionMappings{
				"user1": {
					{
						Name:        "test-name",
						SourceLabel: []string{"service.name"},
						Join:        "/",
					},
				},
				"user2": {
					{
						Name:        "test-name",
						SourceLabel: []string{"service.name"},
						Join:        "/",
					},
				},
			},
			expectedEnableInstanceLabel: map[string]bool{"user1": false, "user2": false},
		},
		{
			name:          "basic Overrides",
			defaultLimits: Overrides{},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							Processor: ProcessorOverrides{
								SpanMetrics: SpanMetricsOverrides{
									EnableTargetInfo: boolPtr(true),
									DimensionMappings: []sharedconfig.DimensionMappings{
										{
											Name:        "test-name",
											SourceLabel: []string{"service.name"},
											Join:        "/",
										},
									},
									EnableInstanceLabel: boolPtr(false),
								},
							},
						},
					},
				},
			},
			expectedEnableTargetInfo: map[string]bool{"user1": true, "user2": false},
			expectedDimensionMappings: map[string][]sharedconfig.DimensionMappings{
				"user1": {
					{
						Name:        "test-name",
						SourceLabel: []string{"service.name"},
						Join:        "/",
					},
				},
				"user2": nil,
			},
			expectedEnableInstanceLabel: map[string]bool{"user1": false, "user2": true},
		},
		{
			name: "wildcard override",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					Processor: ProcessorOverrides{
						SpanMetrics: SpanMetricsOverrides{
							EnableTargetInfo: boolPtr(false),
							DimensionMappings: []sharedconfig.DimensionMappings{
								{
									Name:        "test-name",
									SourceLabel: []string{"service.name"},
									Join:        "/",
								},
							},
						},
					},
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							Processor: ProcessorOverrides{
								SpanMetrics: SpanMetricsOverrides{
									EnableTargetInfo: boolPtr(true),
									DimensionMappings: []sharedconfig.DimensionMappings{
										{
											Name:        "another-name",
											SourceLabel: []string{"service.namespace"},
											Join:        "/",
										},
									},
									TargetInfoExcludedDimensions: []string{"some-label"},
								},
							},
						},
					},
					"*": {
						MetricsGenerator: MetricsGeneratorOverrides{
							Processor: ProcessorOverrides{
								SpanMetrics: SpanMetricsOverrides{
									EnableTargetInfo: boolPtr(false),
									DimensionMappings: []sharedconfig.DimensionMappings{
										{
											Name:        "id-name",
											SourceLabel: []string{"service.instance.id"},
											Join:        "/",
										},
										{
											Name:        "job",
											SourceLabel: []string{"service.namespace", "service.name"},
											Join:        "/",
										},
									},
								},
							},
						},
					},
				},
			},
			expectedEnableTargetInfo: map[string]bool{"user1": true, "user2": false},
			expectedDimensionMappings: map[string][]sharedconfig.DimensionMappings{
				"user1": {
					{
						Name:        "another-name",
						SourceLabel: []string{"service.namespace"},
						Join:        "/",
					},
				},
				"user2": {
					{
						Name:        "id-name",
						SourceLabel: []string{"service.instance.id"},
						Join:        "/",
					},
					{
						Name:        "job",
						SourceLabel: []string{"service.namespace", "service.name"},
						Join:        "/",
					},
				},
			},
			expectedTargetInfoExcludedDimensions: map[string][]string{
				"user1": {"some-label"},
			},
			expectedEnableInstanceLabel: map[string]bool{"user1": true, "user2": true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, toYamlBytes(t, tt.perTenantOverrides))
			defer cleanup()

			for user, expectedVal := range tt.expectedEnableTargetInfo {
				enableTargetInfoValue, _ := overrides.MetricsGeneratorProcessorSpanMetricsEnableTargetInfo(user)
				assert.Equal(t, expectedVal, enableTargetInfoValue)
			}

			for user, expectedVal := range tt.expectedDimensionMappings {
				assert.Equal(t, expectedVal, overrides.MetricsGeneratorProcessorSpanMetricsDimensionMappings(user))
			}

			for user, expectedVal := range tt.expectedTargetInfoExcludedDimensions {
				assert.Equal(t, expectedVal, overrides.MetricsGeneratorProcessorSpanMetricsTargetInfoExcludedDimensions(user))
			}

			for user, expectedVal := range tt.expectedEnableInstanceLabel {
				EnableInstanceLabelValue, _ := overrides.MetricsGeneratorProcessorSpanMetricsEnableInstanceLabel(user)
				assert.Equal(t, expectedVal, EnableInstanceLabelValue)
			}

			err := services.StopAndAwaitTerminated(context.TODO(), overrides)
			require.NoError(t, err)
		})
	}
}

func TestTempoDBOverrides(t *testing.T) {
	tests := []struct {
		name                     string
		defaultLimits            Overrides
		perTenantOverrides       string
		expectedDedicatedColumns map[string]backend.DedicatedColumns
	}{
		{
			name: "limits",
			defaultLimits: Overrides{
				Storage: StorageOverrides{
					DedicatedColumns: backend.DedicatedColumns{
						{Scope: "resource", Name: "namespace", Type: "string"},
					},
				},
			},
			expectedDedicatedColumns: map[string]backend.DedicatedColumns{
				"user1": {{Scope: "resource", Name: "namespace", Type: "string"}},
				"user2": {{Scope: "resource", Name: "namespace", Type: "string"}},
			},
		},
		{
			name: "basic overrides",
			defaultLimits: Overrides{
				Storage: StorageOverrides{
					DedicatedColumns: backend.DedicatedColumns{
						{Scope: "resource", Name: "namespace", Type: "string"},
					},
				},
			},
			perTenantOverrides: `
overrides:
  user2:
    storage:
      parquet_dedicated_columns:
        - scope: "span"
          name: "http.status"
          type: "int"
`,
			expectedDedicatedColumns: map[string]backend.DedicatedColumns{
				"user1": {{Scope: "resource", Name: "namespace", Type: "string"}},
				"user2": {{Scope: "span", Name: "http.status", Type: "int"}},
			},
		},
		{
			name: "empty dedicated columns override global cfg",
			defaultLimits: Overrides{
				Storage: StorageOverrides{
					DedicatedColumns: backend.DedicatedColumns{
						{Scope: "resource", Name: "namespace", Type: "string"},
					},
				},
			},
			perTenantOverrides: `
overrides:
  user1:
  user2:
    storage:
      parquet_dedicated_columns: []
`,
			expectedDedicatedColumns: map[string]backend.DedicatedColumns{
				"user1": {{Scope: "resource", Name: "namespace", Type: "string"}},
				"user2": {},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tc.defaultLimits, []byte(tc.perTenantOverrides))
			defer cleanup()

			for user, expected := range tc.expectedDedicatedColumns {
				assert.Equal(t, expected, overrides.DedicatedColumns(user))
			}
		})
	}
}

func TestRemoteWriteHeaders(t *testing.T) {
	cfg := Config{
		Defaults: Overrides{
			MetricsGenerator: MetricsGeneratorOverrides{
				RemoteWriteHeaders: map[string]config.Secret{
					"Authorization": "Bearer secret-token",
				},
			},
		},
	}

	overrides, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.TODO(), overrides))

	buff := bytes.NewBuffer(nil)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	require.NoError(t, overrides.WriteStatusRuntimeConfig(buff, req))

	// Verify the YAML output can be unmarshalled back
	var runtimeConfig struct {
		Defaults           Overrides          `yaml:"defaults"`
		PerTenantOverrides perTenantOverrides `yaml:",inline"`
	}
	require.NoError(t, yaml.UnmarshalStrict(buff.Bytes(), &runtimeConfig))

	assert.Equal(t, "<secret>", string(runtimeConfig.Defaults.MetricsGenerator.RemoteWriteHeaders["Authorization"]))

	fmt.Println(buff.String())
}

func TestExpandEnvOverrides(t *testing.T) {
	const envVar = "TOKEN"
	cfg := Config{
		Defaults: Overrides{
			MetricsGenerator: MetricsGeneratorOverrides{
				RemoteWriteHeaders: map[string]config.Secret{
					"Authorization": "Bearer token",
				},
			},
		},
		ExpandEnv: true,
	}
	// Set the ORG_ID env var
	require.NoError(t, os.Setenv(envVar, "super-secret-token"))
	t.Cleanup(func() {
		require.NoError(t, os.Unsetenv(envVar))
	})

	perTenantOverrides := fmt.Sprintf(`
overrides:
  user1:
    metrics_generator:
      remote_write_headers:
        Authorization: Bearer ${%s}
`, envVar)

	overridesFile := filepath.Join(t.TempDir(), "Overrides.yaml")

	require.NoError(t, os.WriteFile(overridesFile, []byte(perTenantOverrides), 0o700))

	cfg.PerTenantOverrideConfig = overridesFile
	cfg.PerTenantOverridePeriod = model.Duration(time.Hour)

	overrides, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.TODO(), overrides))

	expectedRemoteWriteHeaders := map[string]map[string]string{
		"user1": {"Authorization": "Bearer super-secret-token"},
		"user2": {"Authorization": "Bearer token"},
	}
	for user, expected := range expectedRemoteWriteHeaders {
		assert.Equal(t, expected, overrides.MetricsGeneratorRemoteWriteHeaders(user))
	}

	require.NoError(t, services.StopAndAwaitTerminated(context.Background(), overrides))
}

func TestNativeHistogramOverrides(t *testing.T) {
	tests := []struct {
		name                            string
		defaultLimits                   Overrides
		perTenantOverrides              *perTenantOverrides
		nativeHistogramBucketFactor     float64
		nativeHistogramMaxBucketNumber  uint32
		nativeHistogramMinResetDuration time.Duration
	}{
		{
			name: "defaults only",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					NativeHistogramBucketFactor:     1.5,
					NativeHistogramMaxBucketNumber:  20,
					NativeHistogramMinResetDuration: 5 * time.Minute,
				},
			},
			nativeHistogramBucketFactor:     1.5,
			nativeHistogramMaxBucketNumber:  20,
			nativeHistogramMinResetDuration: 5 * time.Minute,
		},
		{
			name: "defaults only",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					NativeHistogramBucketFactor:     1.5,
					NativeHistogramMaxBucketNumber:  20,
					NativeHistogramMinResetDuration: 5 * time.Minute,
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							NativeHistogramBucketFactor:     2.0,
							NativeHistogramMaxBucketNumber:  30,
							NativeHistogramMinResetDuration: 10 * time.Minute,
						},
					},
				},
			},
			nativeHistogramBucketFactor:     2.0,
			nativeHistogramMaxBucketNumber:  30,
			nativeHistogramMinResetDuration: 10 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, toYamlBytes(t, tt.perTenantOverrides))
			defer cleanup()

			assert.Equal(t, tt.nativeHistogramBucketFactor, overrides.MetricsGeneratorNativeHistogramBucketFactor("user1"))
			assert.Equal(t, tt.nativeHistogramMaxBucketNumber, overrides.MetricsGeneratorNativeHistogramMaxBucketNumber("user1"))
			assert.Equal(t, tt.nativeHistogramMinResetDuration, overrides.MetricsGeneratorNativeHistogramMinResetDuration("user1"))

			err := services.StopAndAwaitTerminated(context.TODO(), overrides)
			require.NoError(t, err)
		})
	}
}

func TestIngestionRetryInfoEnabled(t *testing.T) {
	tests := []struct {
		name               string
		defaultLimits      Overrides
		perTenantOverrides *perTenantOverrides
		expected           bool
	}{
		{
			name: "no tenant override: cluster default wins",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{RetryInfoEnabled: new(true)},
			},
			expected: true,
		},
		{
			name: "tenant override explicitly disables it",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{RetryInfoEnabled: new(true)},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {Ingestion: IngestionOverrides{RetryInfoEnabled: new(false)}},
				},
			},
			expected: false,
		},
		{
			name: "tenant override exists but doesn't mention retry info: falls back to cluster default",
			defaultLimits: Overrides{
				Ingestion: IngestionOverrides{RetryInfoEnabled: new(true)},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {Ingestion: IngestionOverrides{RateLimitBytes: 600_000_000}},
				},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A nil perTenantOverrides marshals to a literal "null" document; writing that as
			// the runtime overrides file makes the loader decode a nil *perTenantOverrides and
			// panic. Pass a nil []byte instead so no runtime overrides file is created at all.
			var perTenantBytes []byte
			if tt.perTenantOverrides != nil {
				perTenantBytes = toYamlBytes(t, tt.perTenantOverrides)
			}
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, perTenantBytes)
			defer cleanup()

			assert.Equal(t, tt.expected, overrides.IngestionRetryInfoEnabled("user1"))

			err := services.StopAndAwaitTerminated(context.TODO(), overrides)
			require.NoError(t, err)
		})
	}
}

func TestMetricsGeneratorMaxCardinalityPerLabel(t *testing.T) {
	tests := []struct {
		name               string
		defaultLimits      Overrides
		perTenantOverrides *perTenantOverrides
		expected           map[string]uint64
	}{
		{
			name: "default enabled, no tenant override",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					MaxCardinalityPerLabel: 100,
				},
			},
			expected: map[string]uint64{"user1": 100, "user2": 100},
		},
		{
			name:          "default disabled, tenant enables",
			defaultLimits: Overrides{},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							MaxCardinalityPerLabel: 50,
						},
					},
				},
			},
			expected: map[string]uint64{"user1": 50, "user2": 0},
		},
		{
			name: "default enabled, tenant disables with 0",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					MaxCardinalityPerLabel: 100,
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							MaxCardinalityPerLabel: 0,
						},
					},
				},
			},
			expected: map[string]uint64{"user1": 0, "user2": 100},
		},
		{
			name: "default enabled, tenant overrides with higher value",
			defaultLimits: Overrides{
				MetricsGenerator: MetricsGeneratorOverrides{
					MaxCardinalityPerLabel: 100,
				},
			},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {
						MetricsGenerator: MetricsGeneratorOverrides{
							MaxCardinalityPerLabel: 500,
						},
					},
				},
			},
			expected: map[string]uint64{"user1": 500, "user2": 100},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, toYamlBytes(t, tt.perTenantOverrides))
			defer cleanup()

			for user, expected := range tt.expected {
				require.Equal(t, expected, overrides.MetricsGeneratorMaxCardinalityPerLabel(user), "user: %s", user)
			}
		})
	}
}

func TestScannedBytesLimitOverrides(t *testing.T) {
	limits := func(scannedBytes uint64, minDuration time.Duration) ReadOverrides {
		return ReadOverrides{
			MaxMetricsScannedBytes: scannedBytes,
			MinMetricsDuration:     model.Duration(minDuration),
			MaxSearchScannedBytes:  scannedBytes * 10,
			MinSearchDuration:      model.Duration(minDuration * 2),
		}
	}

	tests := []struct {
		name               string
		defaultLimits      Overrides
		perTenantOverrides *perTenantOverrides
		expected           map[string]ReadOverrides
	}{
		{
			name:     "unset",
			expected: map[string]ReadOverrides{"user1": {}, "user2": {}},
		},
		{
			name:          "default only",
			defaultLimits: Overrides{Read: limits(1000, time.Hour)},
			expected:      map[string]ReadOverrides{"user1": limits(1000, time.Hour), "user2": limits(1000, time.Hour)},
		},
		{
			name:          "tenant override",
			defaultLimits: Overrides{Read: limits(1000, time.Hour)},
			perTenantOverrides: &perTenantOverrides{
				TenantLimits: map[string]*Overrides{
					"user1": {Read: limits(5000, 24*time.Hour)},
				},
			},
			expected: map[string]ReadOverrides{"user1": limits(5000, 24*time.Hour), "user2": limits(1000, time.Hour)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaultLimits, toYamlBytes(t, tt.perTenantOverrides))
			defer cleanup()

			for user, expected := range tt.expected {
				require.Equal(t, expected.MaxMetricsScannedBytes, overrides.MaxMetricsScannedBytes(user), "user: %s", user)
				require.Equal(t, time.Duration(expected.MinMetricsDuration), overrides.MinMetricsDuration(user), "user: %s", user)
				require.Equal(t, expected.MaxSearchScannedBytes, overrides.MaxSearchScannedBytes(user), "user: %s", user)
				require.Equal(t, time.Duration(expected.MinSearchDuration), overrides.MinSearchDuration(user), "user: %s", user)
			}
		})
	}
}

func TestQueryBudgetLimitMetrics(t *testing.T) {
	budget := func(mode string, rate, burst uint64) *Overrides {
		return &Overrides{Read: ReadOverrides{QueryBudget: QueryBudgetOverrides{Mode: mode, Rate: rate, Burst: burst}}}
	}

	tests := []struct {
		name     string
		defaults *Overrides
		tenants  map[string]*Overrides

		expectedDefaults  map[string]float64 // by limit_name
		expectedOverrides map[string]float64 // by user and limit_name
	}{
		{
			name:     "no mode",
			defaults: budget("", 10, 20),
			tenants:  map[string]*Overrides{"user1": budget("", 10, 20)},
		},
		{
			name:              "rate 0 is reported",
			defaults:          budget("dry_run", 0, 0),
			tenants:           map[string]*Overrides{"user1": budget("dry_run", 0, 0)},
			expectedDefaults:  map[string]float64{MetricQueryBudgetRate: 0, MetricQueryBudgetBurst: 0},
			expectedOverrides: map[string]float64{"user1/" + MetricQueryBudgetRate: 0, "user1/" + MetricQueryBudgetBurst: 0},
		},
		{
			name:     "only tenants with a mode",
			defaults: budget("enabled", 10, 20),
			tenants: map[string]*Overrides{
				"user1": budget("enabled", 100, 200),
				"user2": budget("", 100, 200),
			},
			expectedDefaults:  map[string]float64{MetricQueryBudgetRate: 10, MetricQueryBudgetBurst: 20},
			expectedOverrides: map[string]float64{"user1/" + MetricQueryBudgetRate: 100, "user1/" + MetricQueryBudgetBurst: 200},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Defaults: *tt.defaults}
			require.Equal(t, tt.expectedDefaults, queryBudgetLimits(t, &cfg))

			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, *tt.defaults, toYamlBytes(t, &perTenantOverrides{TenantLimits: tt.tenants}))
			defer cleanup()
			require.Equal(t, tt.expectedOverrides, queryBudgetLimits(t, overrides))
		})
	}
}

// queryBudgetLimits returns the query budget limits c reports, by limit_name, prefixed with the user and a slash if
// the limit is per user.
func queryBudgetLimits(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()

	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(c))
	families, err := reg.Gather()
	require.NoError(t, err)

	var limits map[string]float64
	for _, family := range families {
		for _, m := range family.GetMetric() {
			var name, user string
			for _, l := range m.GetLabel() {
				switch l.GetName() {
				case "limit_name":
					name = l.GetValue()
				case "user":
					user = l.GetValue() + "/"
				}
			}
			if name != MetricQueryBudgetRate && name != MetricQueryBudgetBurst {
				continue
			}
			if limits == nil {
				limits = map[string]float64{}
			}
			limits[user+name] = m.GetGauge().GetValue()
		}
	}
	return limits
}

func createAndInitializeRuntimeOverridesManager(t *testing.T, defaultLimits Overrides, perTenantOverrides []byte) (Service, func()) {
	cfg := Config{
		Defaults: defaultLimits,
	}

	if perTenantOverrides != nil {
		overridesFile := filepath.Join(t.TempDir(), "Overrides.yaml")

		err := os.WriteFile(overridesFile, perTenantOverrides, 0o700)
		require.NoError(t, err)

		cfg.PerTenantOverrideConfig = overridesFile
		cfg.PerTenantOverridePeriod = model.Duration(time.Hour)
	}

	prometheus.DefaultRegisterer = prometheus.NewRegistry() // have to overwrite the registry or test panics with multiple metric reg
	overrides, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	err = services.StartAndAwaitRunning(context.TODO(), overrides)
	require.NoError(t, err)

	return overrides, func() {
		err := services.StopAndAwaitTerminated(context.TODO(), overrides)
		require.NoError(t, err)
	}
}

func toYamlBytes(t *testing.T, perTenantOverrides *perTenantOverrides) []byte {
	buff, err := yaml.Marshal(perTenantOverrides)
	require.NoError(t, err)
	return buff
}

type mockValidator struct {
	f func(*Overrides) error
}

func (m mockValidator) Validate(config *Overrides) (warnings []error, err error) {
	if m.f != nil {
		return nil, m.f(config)
	}
	return nil, nil
}

func TestIngestionCreationGracePeriod(t *testing.T) {
	// The cluster default as registered by the config flags.
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})
	require.NotNil(t, cfg.Defaults.Ingestion.CreationGracePeriod)
	require.Equal(t, 10*time.Minute, *cfg.Defaults.Ingestion.CreationGracePeriod)

	tests := []struct {
		name         string
		defaults     Overrides
		perTenantYML string
		expected     time.Duration
	}{
		{
			name:     "flag default is 10m",
			defaults: cfg.Defaults,
			expected: 10 * time.Minute,
		},
		{
			name:         "tenant override mentioning other fields keeps the cluster default",
			defaults:     cfg.Defaults,
			perTenantYML: "overrides:\n  user1:\n    ingestion:\n      rate_limit_bytes: 600000000\n",
			expected:     10 * time.Minute,
		},
		{
			name:         "tenant sets a longer period",
			defaults:     cfg.Defaults,
			perTenantYML: "overrides:\n  user1:\n    ingestion:\n      creation_grace_period: 2h\n",
			expected:     2 * time.Hour,
		},
		{
			name:         "tenant explicitly disables the check with 0",
			defaults:     cfg.Defaults,
			perTenantYML: "overrides:\n  user1:\n    ingestion:\n      creation_grace_period: 0s\n",
			expected:     0,
		},
		{
			name:         "other tenant is not affected",
			defaults:     cfg.Defaults,
			perTenantYML: "overrides:\n  user2:\n    ingestion:\n      creation_grace_period: 2h\n",
			expected:     10 * time.Minute,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var perTenantBytes []byte
			if tt.perTenantYML != "" {
				perTenantBytes = []byte(tt.perTenantYML)
			}
			overrides, cleanup := createAndInitializeRuntimeOverridesManager(t, tt.defaults, perTenantBytes)
			defer cleanup()

			assert.Equal(t, tt.expected, overrides.IngestionCreationGracePeriod("user1"))

			err := services.StopAndAwaitTerminated(context.TODO(), overrides)
			require.NoError(t, err)
		})
	}
}

// Legacy format overrides that don't mention the limit must keep the cluster default,
// not silently disable the check.
func TestIngestionCreationGracePeriod_LegacyFormat(t *testing.T) {
	cfg := Config{}
	cfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	cfg.EnableLegacyOverrides = true
	cfg.PerTenantOverrideConfig = filepath.Join(t.TempDir(), "overrides.yaml")
	cfg.PerTenantOverridePeriod = model.Duration(time.Hour)
	legacy := []byte("overrides:\n  user1:\n    ingestion_rate_limit_bytes: 600000000\n  user2:\n    ingestion_creation_grace_period: 1h\n  user3:\n    ingestion_creation_grace_period: 0s\n")
	require.NoError(t, os.WriteFile(cfg.PerTenantOverrideConfig, legacy, 0o700))

	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	overrides, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.TODO(), overrides))

	assert.Equal(t, 10*time.Minute, overrides.IngestionCreationGracePeriod("user1"))
	assert.Equal(t, time.Hour, overrides.IngestionCreationGracePeriod("user2"))
	assert.Equal(t, time.Duration(0), overrides.IngestionCreationGracePeriod("user3"))
	assert.Equal(t, 10*time.Minute, overrides.IngestionCreationGracePeriod("unknown-tenant"))

	require.NoError(t, services.StopAndAwaitTerminated(context.TODO(), overrides))
}

func TestNewRuntimeConfigOverrides_ValidatesDefaults(t *testing.T) {
	cfg := Config{}
	cfg.Defaults.MetricsGenerator.Processor.ServiceGraphs.MaxItems = new(0)

	validator := &mockValidator{f: func(o *Overrides) error {
		if m := o.MetricsGenerator.Processor.ServiceGraphs.MaxItems; m != nil && *m <= 0 {
			return errors.New("invalid max_items")
		}
		return nil
	}}

	_, err := newRuntimeConfigOverrides(cfg, validator, prometheus.NewRegistry())
	require.ErrorContains(t, err, "validating overrides defaults failed: invalid max_items")
}

func TestRuntimeConfigOverrides_IngestionLimitsForLimitsKey(t *testing.T) {
	const withWildcard = `
overrides:
  t1:
    ingestion:
      rate_limit_bytes: 200
      burst_size_bytes: 20
      max_traces_per_user: 7
  ":source=x":
    ingestion:
      rate_limit_bytes: 300
  "t1:source=x":
    ingestion:
      burst_size_bytes: 30
  "t1:env=prod:source=x":
    ingestion:
      rate_limit_bytes: 400
  "t1:env=dev":
    ingestion:
      rate_limit_bytes: 600
  "*":
    ingestion:
      rate_limit_bytes: 500
      burst_size_bytes: 50
`
	const withoutWildcard = `
overrides:
  t1:
    ingestion:
      rate_limit_bytes: 200
      burst_size_bytes: 20
  ":source=x":
    ingestion:
      rate_limit_bytes: 300
`
	const edgeCases = `
overrides:
  t1:
    ingestion:
      rate_limit_bytes: 200
      burst_size_bytes: 20
  "t1:source=zero":
    ingestion:
      rate_limit_bytes: 0
      burst_size_bytes: 0
  ":a=1":
    ingestion:
      rate_limit_bytes: 700
      burst_size_bytes: 70
  ":b=2":
    ingestion:
      rate_limit_bytes: 800
`

	tcs := []struct {
		name      string
		overrides string
		limitsKey string
		wantRate  float64
		wantBurst int
	}{
		{name: "tenant", overrides: withWildcard, limitsKey: "t1", wantRate: 200, wantBurst: 20},
		{name: "metadata without override inherits the tenant", overrides: withWildcard, limitsKey: "t1:source=y", wantRate: 200, wantBurst: 20},
		{name: "placeholder and tenant metadata overlays", overrides: withWildcard, limitsKey: "t1:source=x", wantRate: 300, wantBurst: 30},
		{name: "full key wins over single pair overlays", overrides: withWildcard, limitsKey: "t1:env=prod:source=x", wantRate: 400, wantBurst: 30},
		{name: "tenant metadata overlays win over later placeholders", overrides: withWildcard, limitsKey: "t1:env=dev:source=x", wantRate: 600, wantBurst: 30},
		{name: "wildcard is the base for unknown tenants", overrides: withWildcard, limitsKey: "t2:source=y", wantRate: 500, wantBurst: 50},
		{name: "placeholder overlays the wildcard base", overrides: withWildcard, limitsKey: "t2:source=x", wantRate: 300, wantBurst: 50},
		{name: "zero in a metadata entry does not override the tenant", overrides: edgeCases, limitsKey: "t1:source=zero", wantRate: 200, wantBurst: 20},
		{name: "later sorted key wins between two pairs", overrides: edgeCases, limitsKey: "t1:a=1:b=2", wantRate: 800, wantBurst: 70},
		{name: "later sorted key wins between two placeholders", overrides: edgeCases, limitsKey: "t2:a=1:b=2", wantRate: 800, wantBurst: 70},
		{name: "malformed metadata falls back to the tenant", overrides: withWildcard, limitsKey: "t1:garbage", wantRate: 200, wantBurst: 20},
		{name: "defaults are the base without wildcard", overrides: withoutWildcard, limitsKey: "t2:source=y", wantRate: 100, wantBurst: 10},
		{name: "placeholder overlays the defaults", overrides: withoutWildcard, limitsKey: "t2:source=x", wantRate: 300, wantBurst: 10},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestRuntimeOverrides(t, tc.overrides)

			assert.Equal(t, tc.wantRate, o.IngestionRateLimitBytes(tc.limitsKey))
			assert.Equal(t, tc.wantBurst, o.IngestionBurstSizeBytes(tc.limitsKey))

			// resolving a limits key must not modify the tenant's shared overrides
			assert.Equal(t, float64(200), o.IngestionRateLimitBytes("t1"))
			assert.Equal(t, 20, o.IngestionBurstSizeBytes("t1"))
		})
	}

	t.Run("other getters ignore metadata", func(t *testing.T) {
		o := newTestRuntimeOverrides(t, withWildcard)
		assert.Equal(t, 7, o.MaxLocalTracesPerUser("t1"))
		assert.Equal(t, 7, o.MaxLocalTracesPerUser("t1:source=x"))
		assert.Equal(t, 7, o.MaxLocalTracesPerUser("t1:env=prod:source=x"))
	})
}

// newTestRuntimeOverrides returns a running overrides service with defaults of 100 bytes/s and a 10 byte burst.
func newTestRuntimeOverrides(t *testing.T, perTenantYAML string) Service {
	t.Helper()

	f := filepath.Join(t.TempDir(), "overrides.yaml")
	require.NoError(t, os.WriteFile(f, []byte(perTenantYAML), 0o600))

	cfg := Config{
		Defaults: Overrides{
			Ingestion: IngestionOverrides{
				RateLimitBytes: 100,
				BurstSizeBytes: 10,
			},
		},
		PerTenantOverrideConfig: f,
		PerTenantOverridePeriod: model.Duration(time.Hour),
	}

	o, err := newRuntimeConfigOverrides(cfg, &mockValidator{}, prometheus.NewRegistry())
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), o))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), o)) })
	return o
}

func TestMergeIngestionLimits(t *testing.T) {
	base := func() *Overrides {
		return &Overrides{Ingestion: IngestionOverrides{RateLimitBytes: 100, BurstSizeBytes: 10, MaxLocalTracesPerUser: 7}}
	}

	t.Run("nil overlay leaves dst unchanged", func(t *testing.T) {
		dst := base()
		assert.Equal(t, base(), mergeIngestionLimits(dst, nil))
	})

	t.Run("zero fields are not applied", func(t *testing.T) {
		dst := base()
		assert.Equal(t, base(), mergeIngestionLimits(dst, &Overrides{}))
	})

	t.Run("only ingestion rate limit fields are applied", func(t *testing.T) {
		dst := mergeIngestionLimits(base(), &Overrides{Ingestion: IngestionOverrides{RateLimitBytes: 200, MaxLocalTracesPerUser: 99}})
		assert.Equal(t, 200, dst.Ingestion.RateLimitBytes)
		assert.Equal(t, 10, dst.Ingestion.BurstSizeBytes)
		assert.Equal(t, 7, dst.Ingestion.MaxLocalTracesPerUser)

		dst = mergeIngestionLimits(dst, &Overrides{Ingestion: IngestionOverrides{BurstSizeBytes: 30}})
		assert.Equal(t, 200, dst.Ingestion.RateLimitBytes)
		assert.Equal(t, 30, dst.Ingestion.BurstSizeBytes)
	})

	t.Run("copy does not alias the source", func(t *testing.T) {
		src := base()
		cp := copyOverridesForMerge(src)
		mergeIngestionLimits(cp, &Overrides{Ingestion: IngestionOverrides{RateLimitBytes: 200}})
		assert.Equal(t, 100, src.Ingestion.RateLimitBytes)
	})
}

func TestValidateOverridesKey(t *testing.T) {
	for _, key := range []string{"foo", "*", ":source=x", "t:source=x", "t:a=1:b=2"} {
		t.Run("valid "+key, func(t *testing.T) {
			require.NoError(t, validateOverridesKey(key))
		})
	}

	for _, key := range []string{"not a tenant id", "t:garbage", "t:b=1:a=2", "t:a=1:a=2", "t:source=a/b", "*:source=x"} {
		t.Run("invalid "+key, func(t *testing.T) {
			require.Error(t, validateOverridesKey(key))
		})
	}
}

// A key that never matches a request only logs a warning. Failing the load would stop every
// other override from reloading, including in configs that predate tenant metadata.
func TestLoadPerTenantOverrides_InvalidKeyDoesNotFailLoad(t *testing.T) {
	for _, key := range []string{"not a tenant id", "t:garbage", "t:b=1:a=2", "t:a=1:a=2", "t:source=a/b", "*:source=x"} {
		t.Run(key, func(t *testing.T) {
			o := newTestRuntimeOverrides(t, fmt.Sprintf(`
overrides:
  %q:
    ingestion:
      rate_limit_bytes: 1
  t:
    ingestion:
      rate_limit_bytes: 200
  "t:source=x":
    ingestion:
      rate_limit_bytes: 300
`, key))

			// the other entries still apply
			assert.Equal(t, float64(200), o.IngestionRateLimitBytes("t"))
			assert.Equal(t, float64(300), o.IngestionRateLimitBytes("t:source=x"))
			assert.Equal(t, float64(200), o.IngestionRateLimitBytes("t:source=y"))
		})
	}
}
