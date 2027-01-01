package common

import (
	"flag"
	"fmt"

	"github.com/grafana/tempo/v3/pkg/tracefingerprint"
	"github.com/grafana/tempo/v3/pkg/util"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

const (
	DefaultBloomFP              = .01
	DefaultBloomShardSizeBytes  = 100 * 1024
	DefaultIndexDownSampleBytes = 1024 * 1024
	DefaultIndexPageSizeBytes   = 250 * 1024

	// TraceFingerprintVersionNone disables trace fingerprint generation in config and CLI flags.
	TraceFingerprintVersionNone = "none"
)

const DeprecatedError = "%s is no longer supported, please use %s or later"

// BlockConfig holds configuration options for newly created blocks
type BlockConfig struct {
	BloomFP             float64 `yaml:"bloom_filter_false_positive"`
	BloomShardSizeBytes int     `yaml:"bloom_filter_shard_size_bytes"`
	Version             string  `yaml:"version"`

	// parquet fields
	RowGroupSizeBytes int                      `yaml:"parquet_row_group_size_bytes"`
	DedicatedColumns  backend.DedicatedColumns `yaml:"parquet_dedicated_columns"`

	// TraceFingerprintVersion controls trace fingerprint generation for newly
	// written vParquet5 blocks ("none" or "v1").
	TraceFingerprintVersion string `yaml:"trace_fingerprint_version"`

	// used internally. If true, the block will be created by default with the nocompact flag set.
	CreateWithNoCompactFlag bool `yaml:"-"`

	// Requires protobuf input and the minhash=v1 block option.
	ComputeTraceFingerprints bool `yaml:"-"`
}

// ValidateTraceFingerprintVersion checks whether version is an allowed
// storage.trace.block.trace_fingerprint_version value.
func ValidateTraceFingerprintVersion(version string) error {
	switch version {
	case "", TraceFingerprintVersionNone, tracefingerprint.Version:
		return nil
	default:
		return fmt.Errorf("unsupported trace_fingerprint_version %q, supported: %s, %s", version, tracefingerprint.Version, TraceFingerprintVersionNone)
	}
}

func (cfg *BlockConfig) RegisterFlagsAndApplyDefaults(prefix string, f *flag.FlagSet) {
	f.Float64Var(&cfg.BloomFP, util.PrefixConfig(prefix, "trace.block.v2-bloom-filter-false-positive"), DefaultBloomFP, "Bloom Filter False Positive.")
	f.IntVar(&cfg.BloomShardSizeBytes, util.PrefixConfig(prefix, "trace.block.v2-bloom-filter-shard-size-bytes"), DefaultBloomShardSizeBytes, "Bloom Filter Shard Size in bytes.")

	cfg.RowGroupSizeBytes = 250_000_000 // 250 MB
	cfg.DedicatedColumns = backend.DefaultDedicatedColumns()
	cfg.TraceFingerprintVersion = TraceFingerprintVersionNone
}

// ValidateConfig returns true if the config is valid
func ValidateConfig(b *BlockConfig) error {
	if b.BloomFP <= 0.0 || b.BloomFP >= 1.0 {
		return fmt.Errorf("invalid bloom filter fp rate %v", b.BloomFP)
	}

	if b.BloomShardSizeBytes <= 0 {
		return fmt.Errorf("positive value required for bloom-filter shard size")
	}

	if err := ValidateTraceFingerprintVersion(b.TraceFingerprintVersion); err != nil {
		return err
	}

	// Check for deprecated version,
	// TODO - Cyclic dependency makes this awkward to improve by using the
	// deprecation information in the encoding itself, in the versioned logic
	// in the parent folder. So we are checking raw strings here.
	/*if b.Version == "vParquet2" {
		return fmt.Errorf(DeprecatedError, "vParquet2", "vParquet3")
	}*/

	// TODO - log or pass warnings up the chain?
	_, err := b.DedicatedColumns.Validate()
	return err
}
