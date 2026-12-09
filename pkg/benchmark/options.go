package benchmark

import (
	"time"

	"github.com/grafana/tempo/v3/tempodb/encoding/common"
)

// DefaultTargetBytesPerRequest matches the query frontend's default, so shards
// match the jobs production would issue.
const DefaultTargetBytesPerRequest = 100 * 1024 * 1024

// DefaultSearchLimit matches the search API's default.
const DefaultSearchLimit = 20

// DefaultMaxSeries caps a metrics query's series the way a request would.
const DefaultMaxSeries = 1000

// A range query steps at max(60s, window/30), which lands about 30 points over
// the block and falls back to 60s for a short window.
const (
	minMetricsStep     = time.Minute
	metricsStepDivisor = 30
)

// RunOptions are the knobs a run holds fixed. They are recorded in the result
// because they are what an experiment varies between its groups.
type RunOptions struct {
	Repeat int `json:"repeat"`

	Cases []string `json:"cases,omitempty"`

	TargetBytesPerRequest int `json:"targetBytesPerRequest"`
	SearchLimit           int `json:"searchLimit"`
	MaxSeries             int `json:"maxSeries"`
	Exemplars             int `json:"exemplars"`
	// Tempo has no defaults for a tag-value request's limit and maxStaleValues,
	// so 0 means unlimited, as for a request without them.
	MaxTagValues        uint32 `json:"maxTagValues,omitempty"`
	StaleValueThreshold uint32 `json:"staleValueThreshold,omitempty"`

	ReadBufferSize int `json:"readBufferSize,omitempty"`

	// AttributeIndex enables the experimental vParquet5 attribute index.
	AttributeIndex bool `json:"attributeIndex,omitempty"`
	// AttributeIndexFile optionally selects a custom sidecar filename inside the block directory.
	AttributeIndexFile string `json:"attributeIndexFile,omitempty"`
	// AttributeIndexSize is discovered from the local sidecar before execution.
	AttributeIndexSize uint64 `json:"-"`

	// BackendLatency and BackendBandwidth, in bytes per second, charge every
	// backend request as an object store would. Zero leaves local reads as is.
	BackendLatency   time.Duration `json:"backendLatencyNs,omitempty"`
	BackendBandwidth int64         `json:"backendBandwidth,omitempty"`
}

func (opts *RunOptions) applyDefaults() {
	opts.Repeat = max(opts.Repeat, 1)
	if opts.TargetBytesPerRequest <= 0 {
		opts.TargetBytesPerRequest = DefaultTargetBytesPerRequest
	}
	if opts.SearchLimit <= 0 {
		opts.SearchLimit = DefaultSearchLimit
	}
	if opts.MaxSeries <= 0 {
		opts.MaxSeries = DefaultMaxSeries
	}
}

// searchOptions turns the zero-means-default knobs into storage read options.
func (opts RunOptions) searchOptions() common.SearchOptions {
	readOpts := common.DefaultSearchOptions()
	if opts.ReadBufferSize > 0 {
		readOpts.ReadBufferSize = opts.ReadBufferSize
	}
	readOpts.AttributeIndexSize = opts.AttributeIndexSize
	readOpts.AttributeIndexFile = opts.AttributeIndexFile
	return readOpts
}
