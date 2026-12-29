package storage

import (
	"net/url"
	"testing"
	"time"

	prometheus_common_config "github.com/prometheus/common/config"
	prometheus_config "github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/util/compression"
	"github.com/stretchr/testify/assert"
	"go.yaml.in/yaml/v2"
)

func TestConfig(t *testing.T) {
	cfgStr := `
path: /var/wal/tempo
wal:
  wal_compression: "snappy"
remote_write_flush_deadline: 5m
remote_write:
  - url: http://prometheus/api/prom/push
    headers:
      foo: bar
`

	var cfg Config
	cfg.RegisterFlagsAndApplyDefaults("", nil)

	err := yaml.UnmarshalStrict([]byte(cfgStr), &cfg)
	assert.NoError(t, err)

	walCfg := agentDefaultOptions()
	walCfg.WALCompression = compression.Snappy

	remoteWriteConfig := prometheus_config.DefaultRemoteWriteConfig
	prometheusURL, err := url.Parse("http://prometheus/api/prom/push")
	assert.NoError(t, err)
	remoteWriteConfig.URL = &prometheus_common_config.URL{URL: prometheusURL}
	remoteWriteConfig.Headers = map[string]string{
		"foo": "bar",
	}

	expectedCfg := Config{
		Mode: ModeWAL,
		Path: "/var/wal/tempo",
		Wal:  walCfg,
		Direct: DirectConfig{
			MaxAge:                5 * time.Minute,
			MaxConcurrentRequests: 200,
			MaxSamplesPerRequest:  2000,
			MinBackoff:            30 * time.Millisecond,
			MaxBackoff:            5 * time.Second,
		},
		RemoteWriteFlushDeadline:  5 * time.Minute,
		RemoteWriteAddOrgIDHeader: true,
		RemoteWrite: []prometheus_config.RemoteWriteConfig{
			remoteWriteConfig,
		},
	}
	assert.Equal(t, expectedCfg, cfg)
}

func TestConfig_Validate(t *testing.T) {
	tests := []struct {
		name string
		cfg  string
		err  string
	}{
		{name: "default mode", cfg: "remote_write:\n  - url: http://prometheus/api/prom/push\n"},
		{name: "wal mode", cfg: "mode: wal\n"},
		{name: "direct mode", cfg: "mode: direct\nremote_write:\n  - url: http://prometheus/api/prom/push\n"},
		{name: "unknown mode", cfg: "mode: memory\n", err: `invalid storage mode "memory"`},
		{name: "direct settings", cfg: "mode: direct\ndirect:\n  max_age: 1m\n  max_concurrent_requests: 200\n  max_samples_per_request: 500\n  min_backoff: 1s\n  max_backoff: 1s\n  retry_on_rate_limit: true\n"},
		{name: "direct without max_age", cfg: "mode: direct\ndirect:\n  max_age: 0s\n", err: "max_age must be greater than 0"},
		{name: "direct without concurrency", cfg: "mode: direct\ndirect:\n  max_concurrent_requests: 0\n", err: "max_concurrent_requests must be greater than 0"},
		{name: "direct without request size", cfg: "mode: direct\ndirect:\n  max_samples_per_request: 0\n", err: "max_samples_per_request must be greater than 0"},
		{name: "direct without min_backoff", cfg: "mode: direct\ndirect:\n  min_backoff: 0s\n", err: "min_backoff must be greater than 0"},
		{name: "direct with max_backoff below min_backoff", cfg: "mode: direct\ndirect:\n  min_backoff: 2s\n  max_backoff: 1s\n", err: "max_backoff must not be less than min_backoff"},
		{name: "direct settings are not validated in wal mode", cfg: "direct:\n  max_age: 0s\n"},
		{
			name: "remote write v2 in wal mode",
			cfg:  "remote_write:\n  - url: http://prometheus/api/prom/push\n    protobuf_message: io.prometheus.write.v2.Request\n",
		},
		{
			name: "remote write v2 in direct mode",
			cfg:  "mode: direct\nremote_write:\n  - url: http://prometheus/api/prom/push\n    protobuf_message: io.prometheus.write.v2.Request\n",
			err:  "is not supported when storage mode is",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			assert.NoError(t, yaml.UnmarshalStrict([]byte(tt.cfg), &cfg))

			err := cfg.Validate()
			if tt.err == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.err)
		})
	}
}

func TestConfig_IgnoresQueueConfig(t *testing.T) {
	const (
		endpoint        = "remote_write:\n  - url: http://prometheus/api/prom/push\n"
		withQueueConfig = endpoint + "    queue_config:\n      sample_age_limit: 5m\n"
	)

	tests := []struct {
		name     string
		cfg      string
		expected bool
	}{
		{name: "wal mode with queue_config", cfg: withQueueConfig},
		{name: "direct mode without endpoints", cfg: "mode: direct\n"},
		{name: "direct mode with default queue_config", cfg: "mode: direct\n" + endpoint},
		{name: "direct mode with queue_config", cfg: "mode: direct\n" + withQueueConfig, expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cfg Config
			cfg.RegisterFlagsAndApplyDefaults("", nil)
			assert.NoError(t, yaml.UnmarshalStrict([]byte(tt.cfg), &cfg))
			assert.NoError(t, cfg.Validate())

			assert.Equal(t, tt.expected, cfg.IgnoresQueueConfig())
		})
	}
}
