package storage

import (
	"flag"
	"fmt"
	"time"

	"github.com/prometheus/common/model"
	prometheus_config "github.com/prometheus/prometheus/config"
	"github.com/prometheus/prometheus/tsdb/agent"
	"github.com/prometheus/prometheus/util/compression"
)

const (
	// ModeWAL appends generated metrics to a Prometheus agent WAL which is tailed by
	// the Prometheus remote write queue managers. This is the default.
	ModeWAL = "wal"
	// ModeDirect remote writes generated metrics straight from memory, without
	// writing them to disk first. Experimental.
	ModeDirect = "direct"
)

type Config struct {
	// Mode selects how generated metrics get from the registry to remote write.
	// Either "wal" (default) or "direct". Experimental: the option and the
	// "direct" mode might change or be removed.
	Mode string `yaml:"mode,omitempty"`

	// Path to store the WAL. Each tenant will be stored in its own subdirectory.
	// Not used when mode is "direct".
	Path string `yaml:"path"`

	Wal agentOptions `yaml:"wal"`

	// How long to wait when flushing sample on shutdown
	RemoteWriteFlushDeadline time.Duration `yaml:"remote_write_flush_deadline"`

	// Add X-Scope-OrgID header in remote write requests
	RemoteWriteAddOrgIDHeader bool `yaml:"remote_write_add_org_id_header,omitempty"`

	// Prometheus remote write config
	// https://prometheus.io/docs/prometheus/latest/configuration/configuration/#remote_write
	RemoteWrite []prometheus_config.RemoteWriteConfig `yaml:"remote_write,omitempty"`
}

// Validate initializes and validates the remote write configurations. This must
// be called once at startup before any tenant storage instances are created, so
// that NameValidationScheme is set on all write relabel configs. Without this,
// relabeling panics with "Invalid name validation scheme requested: unset".
func (cfg *Config) Validate() error {
	switch cfg.Mode {
	case "", ModeWAL, ModeDirect:
	default:
		return fmt.Errorf("invalid storage mode %q, must be %q or %q", cfg.Mode, ModeWAL, ModeDirect)
	}

	for i := range cfg.RemoteWrite {
		if err := cfg.RemoteWrite[i].Validate(model.UTF8Validation); err != nil {
			return fmt.Errorf("invalid remote write config %q: %w", cfg.RemoteWrite[i].Name, err)
		}

		// Direct mode only builds remote write v1 requests.
		msg := cfg.RemoteWrite[i].ProtobufMessage
		if cfg.Mode == ModeDirect && msg != "" && msg != prometheus_config.DefaultRemoteWriteConfig.ProtobufMessage {
			return fmt.Errorf("invalid remote write config %q: protobuf_message %q is not supported when storage mode is %q", cfg.RemoteWrite[i].Name, msg, ModeDirect)
		}
	}
	return nil
}

func (cfg *Config) RegisterFlagsAndApplyDefaults(string, *flag.FlagSet) {
	cfg.Mode = ModeWAL

	cfg.Wal = agentDefaultOptions()

	cfg.RemoteWriteFlushDeadline = time.Minute

	cfg.RemoteWriteAddOrgIDHeader = true
}

// agentOptions is a copy of agent.Options but with yaml struct tags. Refer to agent.Options for
// documentation.
type agentOptions struct {
	WALSegmentSize    int              `yaml:"wal_segment_size"`
	WALCompression    compression.Type `yaml:"wal_compression"`
	StripeSize        int              `yaml:"stripe_size"`
	TruncateFrequency time.Duration    `yaml:"truncate_frequency"`
	MinWALTime        int64            `yaml:"min_wal_time"`
	MaxWALTime        int64            `yaml:"max_wal_time"`
	NoLockfile        bool             `yaml:"no_lockfile"`
}

func agentDefaultOptions() agentOptions {
	defaultOptions := agent.DefaultOptions()
	return agentOptions{
		WALSegmentSize:    defaultOptions.WALSegmentSize,
		WALCompression:    defaultOptions.WALCompression,
		StripeSize:        defaultOptions.StripeSize,
		TruncateFrequency: defaultOptions.TruncateFrequency,
		MinWALTime:        defaultOptions.MinWALTime,
		MaxWALTime:        defaultOptions.MaxWALTime,
		NoLockfile:        defaultOptions.NoLockfile,
	}
}

func (a *agentOptions) toPrometheusAgentOptions() *agent.Options {
	return &agent.Options{
		WALSegmentSize:    a.WALSegmentSize,
		WALCompression:    a.WALCompression,
		StripeSize:        a.StripeSize,
		TruncateFrequency: a.TruncateFrequency,
		MinWALTime:        a.MinWALTime,
		MaxWALTime:        a.MaxWALTime,
		NoLockfile:        a.NoLockfile,
	}
}
