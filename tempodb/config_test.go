package tempodb

import (
	"errors"
	"testing"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/encoding/vparquet5"
	"github.com/grafana/tempo/v3/tempodb/wal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyToOptions(t *testing.T) {
	opts := common.DefaultSearchOptions()
	cfg := SearchConfig{}

	// test defaults
	cfg.ApplyToOptions(&opts)
	require.Equal(t, opts.PrefetchTraceCount, DefaultPrefetchTraceCount)
	require.Equal(t, opts.ChunkSizeBytes, uint32(DefaultSearchChunkSizeBytes))
	require.Equal(t, opts.ReadBufferCount, DefaultReadBufferCount)
	require.Equal(t, opts.ReadBufferSize, DefaultReadBufferSize)
	require.Equal(t, opts.TraceByIDReadBufferSize, DefaultTraceByIDReadBufferSize)

	// test parameter fields are left alone
	opts.StartPage = 1
	opts.TotalPages = 2
	opts.MaxBytes = 3
	cfg.ApplyToOptions(&opts)
	require.Equal(t, opts.StartPage, 1)
	require.Equal(t, opts.TotalPages, 2)
	require.Equal(t, opts.MaxBytes, 3)

	// test non defaults
	cfg.ChunkSizeBytes = 4
	cfg.PrefetchTraceCount = 5
	cfg.ReadBufferCount = 6
	cfg.ReadBufferSizeBytes = 7
	cfg.TraceByIDReadBufferSizeBytes = 8
	cfg.ApplyToOptions(&opts)
	require.Equal(t, opts.TraceByIDReadBufferSize, 8)
	require.Equal(t, cfg.ChunkSizeBytes, uint32(4))
	require.Equal(t, cfg.PrefetchTraceCount, 5)
	require.Equal(t, cfg.ReadBufferCount, 6)
	require.Equal(t, cfg.ReadBufferSizeBytes, 7)
}

func TestValidateConfig(t *testing.T) {
	tests := []struct {
		cfg            *Config
		expectedConfig *Config
		err            error
	}{
		// nil config fails
		{
			err: errors.New("config should be non-nil"),
		},
		// nil wal fails
		{
			cfg: &Config{},
			err: errors.New("wal config should be non-nil"),
		},
		// nil block fails
		{
			cfg: &Config{
				WAL: &wal.Config{},
			},
			err: errors.New("block config should be non-nil"),
		},
		// WAL version is always set to block version
		{
			cfg: &Config{
				WAL: &wal.Config{},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             vparquet5.VersionString,
				},
			},
			expectedConfig: &Config{
				WAL: &wal.Config{
					Version: vparquet5.VersionString,
				},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             vparquet5.VersionString,
				},
			},
		},
		// WAL version is always overwritten with block version, even if previously set
		{
			cfg: &Config{
				WAL: &wal.Config{
					Version: "vParquet3",
				},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             vparquet5.VersionString,
				},
			},
			expectedConfig: &Config{
				WAL: &wal.Config{
					Version: vparquet5.VersionString,
				},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             vparquet5.VersionString,
				},
			},
		},
	}

	for _, test := range tests {
		err := validateConfig(test.cfg)
		require.Equal(t, test.err, err)

		if test.expectedConfig != nil {
			require.Equal(t, test.expectedConfig, test.cfg)
		}
	}
}

func TestDeprecatedVersions(t *testing.T) {
	tests := []struct {
		cfg            *Config
		expectedConfig *Config
		err            string
	}{
		{
			cfg: &Config{
				WAL: &wal.Config{
					Version: "vParquet5-preview1", // silently overwritten with the block version
				},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             "vParquet4",
				},
			},
			expectedConfig: &Config{
				WAL: &wal.Config{
					Version: "vParquet4",
				},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             "vParquet4",
				},
			},
		},
		{
			cfg: &Config{
				WAL: &wal.Config{},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             "vParquet5-preview1",
				},
			},
			err: "vParquet5-preview1 is not a valid block version for creating blocks",
		},
		{
			cfg: &Config{
				WAL: &wal.Config{},
				Block: &common.BlockConfig{
					BloomFP:             0.01,
					BloomShardSizeBytes: 1,
					Version:             "vParquet3",
				},
			},
			err: "vParquet3 is not a valid block version",
		},
	}

	for _, test := range tests {
		err := validateConfig(test.cfg)
		if test.err == "" {
			require.Equal(t, nil, err)
		} else {
			assert.Contains(t, err.Error(), test.err)
		}

		if test.expectedConfig != nil {
			require.Equal(t, test.expectedConfig, test.cfg)
		}
	}
}

func TestValidateConfigTraceFingerprintVersion(t *testing.T) {
	tests := []struct {
		name    string
		version string
		wantErr string
	}{
		{name: "omitted", version: ""},
		{name: "none", version: common.TraceFingerprintVersionNone},
		{name: "v1", version: tracefingerprint.Version},
		{name: "invalid", version: "v2", wantErr: `block config validation failed: unsupported trace_fingerprint_version "v2", supported: v1, none`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				WAL: &wal.Config{},
				Block: &common.BlockConfig{
					BloomFP:                 0.01,
					BloomShardSizeBytes:     1,
					Version:                 vparquet5.VersionString,
					TraceFingerprintVersion: tt.version,
				},
			}
			err := validateConfig(cfg)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestValidateCompactorConfig(t *testing.T) {
	compactorConfig := CompactorConfig{
		MaxCompactionRange: 0,
	}

	expected := errors.New("compaction window can't be 0")
	actual := compactorConfig.validate()

	require.Equal(t, expected, actual)
}
