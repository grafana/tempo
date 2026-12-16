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
		Mode:                      ModeWAL,
		Path:                      "/var/wal/tempo",
		Wal:                       walCfg,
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
