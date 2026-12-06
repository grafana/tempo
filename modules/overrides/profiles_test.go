package overrides

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/dskit/services"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestPerTenantOverridesProfiles(t *testing.T) {
	limits, err := UnmarshalPerTenantOverrides([]byte(`
profiles:
  standard:
    ingestion:
      rate_limit_bytes: 100
      retry_info_enabled: false
    global:
      max_bytes_per_trace: 0
    metrics_generator:
      processors: [service-graphs]
overrides:
  tenant-a:
    profile: standard
  tenant-b:
    profile: standard
  standard:
    ingestion:
      rate_limit_bytes: 200
  empty: {}
  unset: null
  "*":
    profile: standard
`))
	require.NoError(t, err)
	require.Same(t, limits["tenant-a"], limits["tenant-b"])
	require.Same(t, limits["tenant-a"], limits["*"])
	require.Equal(t, 100, limits["tenant-a"].Ingestion.RateLimitBytes)
	require.NotNil(t, limits["tenant-a"].Ingestion.RetryInfoEnabled)
	require.False(t, *limits["tenant-a"].Ingestion.RetryInfoEnabled)
	require.Zero(t, limits["tenant-a"].Global.MaxBytesPerTrace)
	require.Contains(t, limits["tenant-a"].MetricsGenerator.Processors.GetMap(), "service-graphs")
	require.Equal(t, 200, limits["standard"].Ingestion.RateLimitBytes)
	require.Equal(t, &Overrides{}, limits["empty"])
	require.Nil(t, limits["unset"])
}

func TestPerTenantOverridesProfilesInvalid(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		err  string
	}{
		{"unknown profile", "overrides:\n  tenant:\n    profile: missing", `tenant "tenant" references unknown profile "missing"`},
		{"empty reference", "overrides:\n  tenant:\n    profile: ''", `tenant "tenant" has an empty "profile" value: profile name must not be empty`},
		{"null reference", "overrides:\n  tenant:\n    profile:", `tenant "tenant" has an empty "profile" value: profile name must not be empty`},
		{"map reference", "overrides:\n  tenant:\n    profile: {a: 1}", `tenant "tenant" has an invalid "profile" value: must be a profile name, not a map`},
		{"list reference", "overrides:\n  tenant:\n    profile: [a]", `tenant "tenant" has an invalid "profile" value: must be a profile name, not a list`},
		{"several invalid tenants", "overrides:\n  tenant-c:\n    profile: missing\n  tenant-a:\n    profile: ''\n  tenant-b:\n    profile: [a]", `tenant "tenant-a" has an empty "profile" value: profile name must not be empty`},
		{"string shorthand", "profiles:\n  standard: {}\noverrides:\n  tenant: standard", "cannot unmarshal"},
		{"null profile", "profiles:\n  standard: null\noverrides:\n  tenant:\n    profile: standard", `profile "standard" must not be null`},
		{"empty profile name", "profiles:\n  '': {}", "profile name must not be empty"},
		{"unknown top-level key", "profiles: {}\nunknown: true", "field unknown not found"},
		{"unknown profile key", "profiles:\n  standard:\n    typo: 1", `unknown extension key "typo"`},
		{"unknown nested key", "profiles:\n  standard:\n    ingestion:\n      typo: 1", "field typo not found"},
		{"duplicate profile", "profiles:\n  standard: {}\n  standard: {}", "key \"standard\" already set"},
		{"duplicate tenant", "profiles:\n  standard: {}\noverrides:\n  tenant:\n    profile: standard\n  tenant:\n    profile: standard", "key \"tenant\" already set"},
		{"legacy profile definition", "profiles:\n  standard:\n    max_traces_per_user: 1\noverrides:\n  tenant:\n    profile: standard", "profiles aren't supported in the legacy overrides format"},
		{"legacy tenant with scoped profiles", "profiles:\n  standard: {}\noverrides:\n  tenant:\n    max_traces_per_user: 1", "profiles aren't supported in the legacy overrides format"},
		{"profile inheritance", "profiles:\n  standard: other", "cannot unmarshal"},
		{"profile in profile", "profiles:\n  base: {}\n  standard:\n    profile: base", "profiles can't reference other profiles"},
		{"profile with other fields", "profiles:\n  standard: {}\noverrides:\n  tenant:\n    profile: standard\n    global:\n      max_bytes_per_trace: 1", `tenant "tenant" sets "global" in addition to "profile": a tenant entry with "profile" can't set other fields, field-level overrides on top of a profile aren't supported`},
		{"profile with field-level override first", "profiles:\n  standard: {}\noverrides:\n  tenant:\n    global:\n      max_bytes_per_trace: 1\n    profile: standard", `tenant "tenant" sets "global" in addition to "profile": a tenant entry with "profile" can't set other fields, field-level overrides on top of a profile aren't supported`},
		{"wildcard profile with other fields", "profiles:\n  standard: {}\noverrides:\n  '*':\n    profile: standard\n    ingestion:\n      rate_limit_bytes: 1", `tenant "*" sets "ingestion" in addition to "profile": a tenant entry with "profile" can't set other fields, field-level overrides on top of a profile aren't supported`},
		{"profile with several other fields", "profiles:\n  standard: {}\noverrides:\n  tenant:\n    ingestion:\n      rate_limit_bytes: 1\n    profile: [a]\n    typo: 1", `tenant "tenant" sets "ingestion", "typo" in addition to "profile": a tenant entry with "profile" can't set other fields, field-level overrides on top of a profile aren't supported`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := UnmarshalPerTenantOverrides([]byte(tc.yaml))
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestLoadPerTenantOverridesProfilesValidation(t *testing.T) {
	for _, referenced := range []bool{false, true} {
		t.Run(fmt.Sprint(referenced), func(t *testing.T) {
			input := "profiles:\n  standard:\n    forwarder:\n      workers: -1\n"
			if referenced {
				input += "overrides:\n  tenant:\n    profile: standard\n"
			}
			loader := loadPerTenantOverrides(nil, ConfigTypeNew, false, false)
			_, err := loader(strings.NewReader(input))
			require.ErrorContains(t, err, "forwarder.workers must be non-negative")
		})
	}

	calls := 0
	validator := &mockValidator{f: func(limits *Overrides) error {
		calls++
		if limits.Ingestion.RateLimitBytes == 100 {
			return errors.New("invalid rate")
		}
		return nil
	}}
	loader := loadPerTenantOverrides(validator, ConfigTypeNew, false, false)
	_, err := loader(strings.NewReader("profiles:\n  unused:\n    ingestion:\n      rate_limit_bytes: 100"))
	require.ErrorContains(t, err, "invalid rate")
	require.Equal(t, 1, calls)

	calls = 0
	_, err = loader(strings.NewReader("profiles:\n  standard: {}\noverrides:\n  tenant-a:\n    profile: standard\n  tenant-b:\n    profile: standard"))
	require.NoError(t, err)
	require.Equal(t, 1, calls, "a shared profile should be validated once per reload")
}

func TestLoadPerTenantOverridesProfilesExpandEnv(t *testing.T) {
	t.Setenv("OVERRIDES_PROFILE", "standard")
	t.Setenv("OVERRIDES_RATE", "123")
	loader := loadPerTenantOverrides(nil, ConfigTypeNew, true, false)
	loaded, err := loader(bytes.NewReader([]byte(`
profiles:
  standard:
    ingestion:
      rate_limit_bytes: ${OVERRIDES_RATE}
overrides:
  tenant:
    profile: ${OVERRIDES_PROFILE}
`)))
	require.NoError(t, err)
	require.Equal(t, 123, loaded.(*perTenantOverrides).forUser("tenant").Ingestion.RateLimitBytes)
}

func TestRuntimeConfigOverridesProfilesReload(t *testing.T) {
	overridesFile := filepath.Join(t.TempDir(), "overrides.yaml")
	writeConfig := func(input string) {
		t.Helper()
		require.NoError(t, os.WriteFile(overridesFile+".tmp", []byte(input), 0o600))
		require.NoError(t, os.Rename(overridesFile+".tmp", overridesFile))
	}
	profileConfig := func(rate int) string {
		return fmt.Sprintf("profiles:\n  standard:\n    ingestion:\n      rate_limit_bytes: %d\noverrides:\n  tenant-a:\n    profile: standard\n  tenant-b:\n    profile: standard\n  '*':\n    profile: standard\n", rate)
	}
	writeConfig(profileConfig(100))
	cfg := Config{
		ConfigType:              ConfigTypeNew,
		PerTenantOverrideConfig: overridesFile,
		PerTenantOverridePeriod: model.Duration(10 * time.Millisecond),
	}
	cfg.Defaults.Ingestion.RateLimitBytes = 300
	cfg.Defaults.Ingestion.BurstSizeBytes = 400
	registry := prometheus.NewRegistry()
	service, err := newRuntimeConfigOverrides(cfg, nil, registry)
	require.NoError(t, err)
	require.NoError(t, services.StartAndAwaitRunning(context.Background(), service))
	t.Cleanup(func() { require.NoError(t, services.StopAndAwaitTerminated(context.Background(), service)) })
	manager := service.(*runtimeConfigOverridesManager)
	first := manager.GetRuntimeOverridesFor("tenant-a")
	require.Same(t, first, manager.GetRuntimeOverridesFor("tenant-b"))
	require.Equal(t, float64(100), manager.IngestionRateLimitBytes("unlisted"))
	require.Zero(t, manager.IngestionBurstSizeBytes("tenant-a"), "profiles preserve inline override semantics")
	require.ElementsMatch(t, []string{"tenant-a", "tenant-b", "*"}, manager.GetTenantIDs())

	status := &bytes.Buffer{}
	require.NoError(t, manager.WriteStatusRuntimeConfig(status, httptest.NewRequest("GET", "/status/runtime_config", nil)))
	var resolved struct {
		Defaults  Overrides             `yaml:"defaults"`
		Overrides map[string]*Overrides `yaml:"overrides"`
	}
	require.NoError(t, yaml.UnmarshalStrict(status.Bytes(), &resolved))
	require.Equal(t, 100, resolved.Overrides["tenant-a"].Ingestion.RateLimitBytes)

	writeConfig(profileConfig(200))
	require.Eventually(t, func() bool {
		return manager.IngestionRateLimitBytes("tenant-a") == 200 && manager.IngestionRateLimitBytes("tenant-b") == 200
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 100, first.Ingestion.RateLimitBytes, "reload must not mutate an older snapshot")

	writeConfig("overrides:\n  tenant-a:\n    profile: missing\n")
	require.Eventually(t, func() bool {
		metrics, err := registry.Gather()
		if err != nil {
			return false
		}
		for _, metric := range metrics {
			if metric.GetName() == "tempo_runtime_config_last_reload_successful" {
				return metric.GetMetric()[0].GetGauge().GetValue() == 0
			}
		}
		return false
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, float64(200), manager.IngestionRateLimitBytes("tenant-a"), "invalid reload keeps previous configuration")

	writeConfig("overrides: {}")
	require.Eventually(t, func() bool { return manager.IngestionRateLimitBytes("tenant-a") == 300 }, 5*time.Second, 10*time.Millisecond)
}

func BenchmarkPerTenantOverridesProfiles(b *testing.B) {
	for _, tenants := range []int{1000, 100000} {
		for _, profiles := range []bool{false, true} {
			b.Run(fmt.Sprintf("tenants=%d/profiles=%t", tenants, profiles), func(b *testing.B) {
				var input strings.Builder
				const limits = "    ingestion:\n      rate_limit_bytes: 100\n      burst_size_bytes: 200\n    global:\n      max_bytes_per_trace: 300\n    metrics_generator:\n      processors: [service-graphs, span-metrics]\n    compaction:\n      block_retention: 24h\n"
				if profiles {
					input.WriteString("profiles:\n  standard:\n" + limits)
				}
				input.WriteString("overrides:\n")
				for i := range tenants {
					if profiles {
						fmt.Fprintf(&input, "  tenant-%d:\n    profile: standard\n", i)
					} else {
						fmt.Fprintf(&input, "  tenant-%d:\n%s", i, limits)
					}
				}
				data := []byte(input.String())
				b.ReportAllocs()
				b.ResetTimer()
				for b.Loop() {
					_, err := UnmarshalPerTenantOverrides(data)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkPerTenantOverridesLegacy(b *testing.B) {
	for _, tenants := range []int{1000, 100000} {
		b.Run(fmt.Sprintf("tenants=%d", tenants), func(b *testing.B) {
			var input strings.Builder
			input.WriteString("overrides:\n")
			for i := range tenants {
				fmt.Fprintf(&input, "  tenant-%d:\n    ingestion_rate_limit_bytes: 100\n    ingestion_burst_size_bytes: 200\n    max_bytes_per_trace: 300\n    metrics_generator_processors: [service-graphs, span-metrics]\n    block_retention: 24h\n", i)
			}
			data := []byte(input.String())
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				_, err := UnmarshalPerTenantOverrides(data)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestPerTenantOverridesProfilesExtensions(t *testing.T) {
	resetRegistryForTesting(t)
	get := RegisterExtension(&testExtension{})
	limits, err := UnmarshalPerTenantOverrides([]byte(`
profiles:
  standard:
    test_extension:
      field_a: shared
      field_b: 5
overrides:
  tenant-a:
    profile: standard
  tenant-b:
    profile: standard
`))
	require.NoError(t, err)
	require.Same(t, get(limits["tenant-a"]), get(limits["tenant-b"]))
	require.Equal(t, "shared", get(limits["tenant-a"]).FieldA)

	_, err = UnmarshalPerTenantOverrides([]byte(`
profiles:
  standard:
    test_extension:
      field_a: ""
overrides:
  tenant:
    profile: standard
`))
	require.ErrorContains(t, err, "field_a cannot be empty")
}

func TestPerTenantOverridesProfileExtensionConflicts(t *testing.T) {
	resetRegistryForTesting(t)
	RegisterExtension(&testExtension{})

	_, err := UnmarshalPerTenantOverrides([]byte(`
profiles:
  standard: {}
overrides:
  tenant:
    profile: standard
    test_extension:
      field_a: value
`))
	require.ErrorContains(t, err, `a tenant entry with "profile" can't set other fields`)

	require.PanicsWithValue(t, `overrides: extension key "profile" is reserved for profile references`, func() {
		RegisterExtension(&profileKeyExtension{})
	})
}

// profileKeyExtension reuses testExtension but claims the key reserved for profile references.
type profileKeyExtension struct{ testExtension }

func (*profileKeyExtension) Key() string { return "profile" }

func TestConfigDefaultsRejectProfile(t *testing.T) {
	var cfg Config
	err := yaml.UnmarshalStrict([]byte("defaults:\n  profile: standard\n"), &cfg)
	require.ErrorContains(t, err, `defaults can't set "profile"`)
}

// An entry with profile and other keys must fail with the same error on every decode.
// Extension keys are processed in map order, which is random, so repeat each case.
func TestProfileKeyWithOtherKeysErrorIsStable(t *testing.T) {
	resetRegistryForTesting(t)
	RegisterExtension(&testExtension{})

	const (
		iterations     = 200
		defaultsErr    = `defaults can't set "profile": profiles apply only to tenant entries in the per-tenant overrides file`
		profileDefErr  = `profile definitions can't set "profile": profiles can't reference other profiles`
		tenantErrStart = `tenant "tenant" sets "`
		tenantErrEnd   = `" in addition to "profile": a tenant entry with "profile" can't set other fields, field-level overrides on top of a profile aren't supported`
	)

	extras := []struct {
		name  string
		field string // the key extra sets, named by the tenant entry error
		extra string
	}{
		{name: "typed field", field: "ingestion", extra: "ingestion: {rate_limit_bytes: 1}"},
		{name: "legacy key", field: "max_traces_per_user", extra: "max_traces_per_user: 1"},
		{name: "extension legacy key", field: "test_extension_field_a", extra: "test_extension_field_a: x"},
		{name: "extension", field: "test_extension", extra: "test_extension: {field_a: x}"},
		{name: "invalid extension", field: "test_extension", extra: `test_extension: {field_a: ""}`},
		{name: "unknown key", field: "foo", extra: "foo: 1"},
	}

	for _, tc := range extras {
		t.Run("tenant/"+tc.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf("overrides:\n  tenant: {profile: standard, %s}\n", tc.extra))
			for range iterations {
				_, err := UnmarshalPerTenantOverrides(input)
				require.EqualError(t, err, tenantErrStart+tc.field+tenantErrEnd)
			}
		})
		t.Run("defaults/"+tc.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf("defaults: {profile: standard, %s}\n", tc.extra))
			for range iterations {
				var cfg Config
				err := yaml.UnmarshalStrict(input, &cfg)
				require.EqualError(t, err, defaultsErr)
			}
		})
		t.Run("profile definition/"+tc.name, func(t *testing.T) {
			input := []byte(fmt.Sprintf("profiles:\n  standard: {profile: other, %s}\noverrides:\n  tenant: {profile: standard}\n", tc.extra))
			for range iterations {
				_, err := UnmarshalPerTenantOverrides(input)
				require.EqualError(t, err, profileDefErr)
			}
		})
	}
}

func TestRegisterExtensionRejectsProfileLegacyKey(t *testing.T) {
	resetRegistryForTesting(t)
	require.PanicsWithValue(t, `overrides: extension "test_extension" legacy key "profile" is reserved for profile references; choose a different legacy key`, func() {
		RegisterExtension(&profileLegacyKeyExtension{})
	})
}

// profileLegacyKeyExtension reuses testExtension but declares the key reserved for profile references as a legacy key.
type profileLegacyKeyExtension struct{ testExtension }

func (*profileLegacyKeyExtension) LegacyKeys() []string { return []string{"profile"} }

func TestPerTenantOverridesProfileScalarName(t *testing.T) {
	limits, err := UnmarshalPerTenantOverrides([]byte("profiles:\n  '123':\n    global:\n      max_bytes_per_trace: 7\noverrides:\n  tenant:\n    profile: 123\n"))
	require.NoError(t, err)
	require.Equal(t, 7, limits["tenant"].Global.MaxBytesPerTrace)
}
