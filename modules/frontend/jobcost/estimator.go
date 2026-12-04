package jobcost

import "fmt"

const (
	// defaultMinFactor and defaultMaxFactor are the default bounds of the calibrated factors of search,
	// metadata and metrics jobs. A factor above 1 means the jobs read more bytes than the blocks they cover
	// have, for example because small blocks have a large fixed overhead.
	defaultMinFactor = 0.001
	defaultMaxFactor = 10

	// maxFactorLimit is the largest allowed max_factor. A job that reads more than this many times the bytes
	// of its block range means the base of the estimate is wrong, not that the factor should follow it.
	maxFactorLimit = 100

	// traceByIDMaxDeviation limits how far calibration moves the factor of trace by id jobs away from its
	// initial value, in both directions. Its factor is the bytes read per block, not per byte of the block range.
	traceByIDMaxDeviation = 10.0
)

// Initial factors of block jobs, used on startup, until enough jobs finished and as the fallback when
// calibration is disabled. The factor of trace-by-ID is the bytes read per block, the others are the bytes
// read per byte of the block range and are moved into the configured limits if calibration is enabled.
// They are first guesses from fleet wide averages.
var initialFactors = [numOps]float64{
	OpTraceByID: 128 * 1024,
	OpSearch:    0.1,
	OpMetadata:  0.05,
	OpMetrics:   0.1,
}

// Config configures the Estimator.
type Config struct {
	// Calibration configures how the factors of block jobs are calibrated with the bytes that finished jobs read.
	Calibration CalibrationConfig `yaml:"calibration"`

	// LiveStoreCost is the estimate in bytes of a job that reads recent data from the live-stores or the
	// generators. 0 means the job has no estimate.
	LiveStoreCost uint64 `yaml:"live_store_cost"`
}

// Validate returns an error if the configuration is invalid.
func (c Config) Validate() error {
	return c.Calibration.validate()
}

// CalibrationConfig configures the calibration of the factors of block jobs.
type CalibrationConfig struct {
	// Enabled calibrates the factors with the bytes that finished jobs read. If disabled the initial factors
	// are used.
	Enabled bool `yaml:"enabled"`

	// MinFactor and MaxFactor limit the calibrated factors of search, metadata and metrics jobs, which are the
	// bytes a job reads per byte of the block range it covers, with 0 < MinFactor <= MaxFactor <= 100. A calibrated
	// factor never leaves this range, which includes the initial factor if calibration is enabled.
	MinFactor float64 `yaml:"min_factor"`
	MaxFactor float64 `yaml:"max_factor"`

	// PerTenant calibrates a factor for each tenant, used for the jobs of the tenant once it ran enough queries.
	// The factor calibrated with the jobs of all tenants is the fallback. It has no effect if Enabled is false.
	PerTenant bool `yaml:"per_tenant"`
}

func (c CalibrationConfig) validate() error {
	if !c.Enabled || c.boundsValid() {
		return nil
	}
	return fmt.Errorf("query_frontend.job_cost.calibration: min_factor (%v) and max_factor (%v) must satisfy 0 < min_factor <= max_factor <= %v", c.MinFactor, c.MaxFactor, maxFactorLimit)
}

// boundsValid is false for NaN, infinite and negative values, as every comparison with them fails.
func (c CalibrationConfig) boundsValid() bool {
	return c.MinFactor > 0 && c.MinFactor <= c.MaxFactor && c.MaxFactor <= maxFactorLimit
}

// bounds returns the limits of the calibrated factors of search, metadata and metrics jobs. Invalid limits
// are replaced by the defaults, so a zero Config works. Validate rejects invalid limits of an enabled calibration.
func (c CalibrationConfig) bounds() (minFactor, maxFactor float64) {
	if !c.boundsValid() {
		return defaultMinFactor, defaultMaxFactor
	}
	return c.MinFactor, c.MaxFactor
}

// Estimator estimates the bytes a job reads and calibrates the estimates with finished jobs.
// It is safe for concurrent use.
type Estimator struct {
	block     [numOps]*calibrator
	tenants   *tenants // nil if per-tenant calibration is disabled
	liveStore uint64
}

// NewEstimator returns an Estimator for cfg.
func NewEstimator(cfg Config) *Estimator {
	e := &Estimator{liveStore: cfg.LiveStoreCost}
	minFactor, maxFactor := cfg.Calibration.bounds()

	for op := range numOps {
		lo, hi := minFactor, maxFactor
		if op == OpTraceByID {
			lo, hi = initialFactors[op]/traceByIDMaxDeviation, initialFactors[op]*traceByIDMaxDeviation
		}
		e.block[op] = newCalibrator(initialFactors[op], lo, hi, cfg.Calibration.Enabled)
	}
	if cfg.Calibration.Enabled && cfg.Calibration.PerTenant {
		e.tenants = newTenants()
	}
	return e
}

// StartQuery marks the start of a query of tenant that reads blocks in the backend. Call it once per query and
// tenant, before the jobs of the query complete. The calibration of a tenant forgets older queries as new ones
// start, independent of the number of jobs they have.
func (e *Estimator) StartQuery(op Op, tenant string) {
	if e.calibrator(op) == nil || e.tenants == nil {
		return
	}
	e.tenants.startQuery(op, tenant)
}

// Block returns the cost of a job of tenant that reads blocks in the backend. See Cost.Base for base.
// An unknown op or a nil Estimator has no cost.
func (e *Estimator) Block(op Op, tenant string, base uint64) Cost {
	c := e.calibrator(op)
	if c == nil {
		return Cost{}
	}
	f, source := c.factorAndSource()
	if e.tenants != nil {
		if ratio, ok := e.tenants.ratio(op, tenant); ok {
			f, source = tenantFactor(ratio, f, c.factorMin, c.factorMax)
		}
	}
	return Cost{
		Kind:     KindBlock,
		Source:   source,
		Base:     base,
		Estimate: uint64(float64(base) * f),
	}
}

// LiveStore returns the cost of a job that reads recent data. A nil Estimator or a configured cost of 0
// has no cost.
func (e *Estimator) LiveStore() Cost {
	if e == nil || e.liveStore == 0 {
		return Cost{}
	}
	return Cost{Kind: KindLiveStore, Estimate: e.liveStore}
}

// Observe adds a finished job of tenant with the bytes it actually read. Only block jobs calibrate the factors.
func (e *Estimator) Observe(op Op, tenant string, cost Cost, actual uint64) {
	c := e.calibrator(op)
	if c == nil || cost.Kind != KindBlock || cost.Base == 0 {
		return
	}
	c.observe(cost.Base, actual)
	if e.tenants != nil {
		e.tenants.observe(op, tenant, cost.Base, actual)
	}
}

// Factor returns the shared factor in use for the block jobs of op, calibrated with the jobs of all tenants.
// It is the bytes a job is expected to read per unit of Base (Estimate = Base * Factor): the bytes per block
// for OpTraceByID and the bytes read per byte of the block range a job covers for the other ops.
// It is 0 for an unknown op or a nil Estimator.
func (e *Estimator) Factor(op Op) float64 {
	c := e.calibrator(op)
	if c == nil {
		return 0
	}
	return c.factor()
}

func (e *Estimator) calibrator(op Op) *calibrator {
	if e == nil || op >= numOps {
		return nil
	}
	return e.block[op]
}

// DefaultConfig returns the default configuration.
func DefaultConfig() Config {
	return Config{
		Calibration: CalibrationConfig{
			Enabled:   true,
			MinFactor: defaultMinFactor,
			MaxFactor: defaultMaxFactor,
			PerTenant: true,
		},
		LiveStoreCost: 256 * 1024,
	}
}
