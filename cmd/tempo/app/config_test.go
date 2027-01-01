package app

import (
	"testing"
	"time"

	"github.com/grafana/tempo/v3/modules/blockbuilder"
	"github.com/grafana/tempo/v3/modules/frontend"
	"github.com/grafana/tempo/v3/modules/livestore"
	"github.com/grafana/tempo/v3/tempodb/backend/s3"
	"github.com/stretchr/testify/assert"

	"github.com/grafana/tempo/v3/modules/distributor"
	"github.com/grafana/tempo/v3/modules/storage"
	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestConfig_CheckConfig(t *testing.T) {
	tt := []struct {
		name   string
		config *Config
		expect []ConfigWarning
	}{
		{
			name:   "check default cfg and expect no warnings",
			config: NewDefaultConfig(),
			expect: nil,
		},
		{
			name: "hit all except local backend warnings",
			config: &Config{
				Target: MetricsGenerator,
				StorageConfig: storage.Config{
					Trace: tempodb.Config{
						Cache:         "supercache",
						Backend:       backend.S3,
						BlocklistPoll: time.Minute,
						Block: &common.BlockConfig{
							Version: "v2",
						},
						S3: &s3.Config{
							NativeAWSAuthEnabled: true,
						},
					},
				},
				Distributor: distributor.Config{
					LogReceivedSpans: distributor.LogSpansConfig{
						Enabled: true,
					},
					LogDiscardedSpans: distributor.LogSpansConfig{
						Enabled: true,
					},
				},
				Frontend: frontend.Config{
					MCPServer: frontend.MCPServerConfig{
						Enabled: true,
					},
					TraceByID: frontend.TraceByIDConfig{
						QueryShards:      100,
						ConcurrentShards: 200,
					},
				},
				BlockBuilder: blockbuilder.Config{
					PartitionsPerInstance: 20,
					AssignedPartitionsMap: map[string][]int32{
						"foo-0": {0},
					},
				},
				LiveStore: livestore.Config{
					CompleteBlockTimeout: 30 * time.Second,
				},
			},
			expect: []ConfigWarning{
				warnCompleteBlockTimeout,
				warnBlockRetention,
				warnRetentionConcurrency,
				warnBlocklistPollConcurrency,
				warnLogReceivedTraces,
				warnLogDiscardedTraces,
				warnMCPServerEnabled,
				warnNativeAWSAuthEnabled,
				warnConfiguredLegacyCache,
				warnTraceByIDConcurrentShards,
				warnBackendSchedulerPruneAgeLessThanBlocklistPoll,
				warnPartitionAssigmentCollision,
			},
		},
		{
			name: "hit local backend warnings",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace = tempodb.Config{
					Backend:                  backend.Local,
					BlocklistPollConcurrency: 1,
					Block: &common.BlockConfig{
						Version: "v2",
					},
				}
				cfg.Target = "something"
				return cfg
			}(),
			expect: []ConfigWarning{warnStorageTraceBackendLocal},
		},
		{
			name: "trace storage conflicts with overrides storage - local",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.Local
				cfg.StorageConfig.Trace.Local.Path = "/var/tempo"
				cfg.Overrides.UserConfigurableOverridesConfig.Client.Backend = backend.Local
				cfg.Overrides.UserConfigurableOverridesConfig.Client.Local.Path = "/var/tempo"
				return cfg
			}(),
			expect: []ConfigWarning{warnTracesAndUserConfigurableOverridesStorageConflict},
		},
		{
			name: "trace storage conflicts with overrides storage - gcs",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.GCS
				cfg.StorageConfig.Trace.GCS.BucketName = "bucketname"
				cfg.StorageConfig.Trace.GCS.Prefix = "tempo"
				cfg.Overrides.UserConfigurableOverridesConfig.Client.Backend = backend.GCS
				cfg.Overrides.UserConfigurableOverridesConfig.Client.GCS.BucketName = "bucketname"
				cfg.Overrides.UserConfigurableOverridesConfig.Client.GCS.Prefix = "tempo"
				return cfg
			}(),
			expect: []ConfigWarning{warnTracesAndUserConfigurableOverridesStorageConflict},
		},
		{
			name: "trace storage conflicts with overrides storage - different backends",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.GCS
				cfg.StorageConfig.Trace.GCS.BucketName = "my-bucket"
				cfg.Overrides.UserConfigurableOverridesConfig.Client.Backend = backend.S3
				cfg.Overrides.UserConfigurableOverridesConfig.Client.S3.Bucket = "my-bucket"
				return cfg
			}(),
			expect: nil,
		},
		{
			name: "trace storage has too many dedicated columns",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Block.DedicatedColumns = backend.DedicatedColumns{
					{Name: "dedicated.resource.1", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.2", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.3", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.4", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.5", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.6", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.7", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.8", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.9", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.10", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.11", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.12", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.13", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.14", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.15", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.16", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.17", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.18", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.19", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.20", Type: "string", Scope: "resource"},
					{Name: "dedicated.resource.21", Type: "string", Scope: "resource"},
				}
				return cfg
			}(),
			expect: []ConfigWarning{
				{
					Message: (backend.WarnTooManyColumns{Type: "string", Scope: "resource", Count: 21, MaxCount: 20}).Error(),
					Explain: "Dedicated attribute column configuration contains an invalid configuration that will be ignored",
				},
			},
		},
		{
			name: "s3 backend with a directory bucket",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.S3
				cfg.StorageConfig.Trace.S3.Bucket = "tempo--euc1-ist1-az1--x-s3"
				return cfg
			}(),
			expect: []ConfigWarning{warnS3DirectoryBucket},
		},
		{
			name: "s3express backend",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.S3Express
				cfg.StorageConfig.Trace.S3Express.Bucket = "tempo--euc1-ist1-az1--x-s3"
				cfg.StorageConfig.Trace.S3Express.Region = "eu-central-1"
				return cfg
			}(),
			expect: nil,
		},
		{
			name: "s3express backend with an invalid config",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.S3Express
				cfg.StorageConfig.Trace.S3Express.Bucket = "tempo--euc1-ist1-az1--x-s3"
				cfg.StorageConfig.Trace.S3Express.Region = "eu-central-1"
				cfg.StorageConfig.Trace.S3Express.Insecure = true
				return cfg
			}(),
			expect: []ConfigWarning{
				{
					Message: "insecure isn't supported: Tempo can only sign uploads to S3 directory buckets over https",
					Explain: "Tempo will not start with an invalid storage.trace.s3express configuration",
				},
			},
		},
		{
			name: "s3express backend with an ignored option",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.S3Express
				cfg.StorageConfig.Trace.S3Express.Bucket = "tempo--euc1-ist1-az1--x-s3"
				cfg.StorageConfig.Trace.S3Express.Region = "eu-central-1"
				cfg.StorageConfig.Trace.S3Express.ListBlocksConcurrency = 3
				return cfg
			}(),
			expect: []ConfigWarning{
				{
					Message: "list_blocks_concurrency is 3, but S3 directory buckets don't list keys in order, so their blocks are listed with a single listing",
					Explain: "storage.trace.s3express contains an option that doesn't apply to S3 directory buckets and will be ignored",
				},
			},
		},
		{
			name: "trace storage conflicts with overrides storage - s3express",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Backend = backend.S3Express
				cfg.StorageConfig.Trace.S3Express.Bucket = "tempo--euc1-ist1-az1--x-s3"
				cfg.StorageConfig.Trace.S3Express.Region = "eu-central-1"
				cfg.Overrides.UserConfigurableOverridesConfig.Client.Backend = backend.S3Express
				cfg.Overrides.UserConfigurableOverridesConfig.Client.S3Express.Bucket = "tempo--euc1-ist1-az1--x-s3"
				return cfg
			}(),
			expect: []ConfigWarning{warnTracesAndUserConfigurableOverridesStorageConflict},
		},
		{
			name: "invalid trace_fingerprint_version",
			config: func() *Config {
				cfg := NewDefaultConfig()
				cfg.StorageConfig.Trace.Block.TraceFingerprintVersion = "v2"
				return cfg
			}(),
			expect: []ConfigWarning{
				{
					Message: `unsupported trace_fingerprint_version "v2", supported: v1, none`,
					Explain: "Tempo will not start with an invalid storage.trace.block.trace_fingerprint_version configuration; valid values are v1 or none",
				},
			},
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			warnings := tc.config.CheckConfig()
			assert.Equal(t, tc.expect, warnings)
		})
	}
}

func TestConfig_TraceFingerprintVersionYAML(t *testing.T) {
	tests := []struct {
		name        string
		yamlInput   string
		wantVersion string
		wantWarn    bool
	}{
		{
			name:        "omitted uses default none",
			yamlInput:   "storage:\n  trace:\n    block: {}\n",
			wantVersion: common.TraceFingerprintVersionNone,
		},
		{
			name:        "explicit empty accepted",
			yamlInput:   "storage:\n  trace:\n    block:\n      trace_fingerprint_version: \"\"\n",
			wantVersion: "",
		},
		{
			name:        "explicit none",
			yamlInput:   "storage:\n  trace:\n    block:\n      trace_fingerprint_version: none\n",
			wantVersion: common.TraceFingerprintVersionNone,
		},
		{
			name:        "v1",
			yamlInput:   "storage:\n  trace:\n    block:\n      trace_fingerprint_version: v1\n",
			wantVersion: tracefingerprint.Version,
		},
		{
			name:        "invalid value warns and fails validation",
			yamlInput:   "storage:\n  trace:\n    block:\n      trace_fingerprint_version: v2\n",
			wantVersion: "v2",
			wantWarn:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NewDefaultConfig()
			require.NoError(t, yaml.UnmarshalStrict([]byte(tt.yamlInput), cfg))
			require.Equal(t, tt.wantVersion, cfg.StorageConfig.Trace.Block.TraceFingerprintVersion)

			warnings := cfg.CheckConfig()
			err := common.ValidateConfig(cfg.StorageConfig.Trace.Block)
			if tt.wantWarn {
				require.NotEmpty(t, warnings)
				require.Error(t, err)
				return
			}
			require.Empty(t, warnings)
			require.NoError(t, err)
		})
	}
}
