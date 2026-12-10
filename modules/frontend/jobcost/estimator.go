package jobcost

import "fmt"

const (
	// defaultMinFactor and defaultMaxFactor are the default limits of the factors of search, metadata and metrics
	// jobs. A factor above 1 means jobs read more than their block range, for example due to fixed overhead.
	defaultMinFactor = 0.001
	defaultMaxFactor = 10

	// maxFactorLimit is the largest allowed max_factor. Jobs that read more than that point to a wrong base.
	maxFactorLimit = 100

	// traceByIDMaxDeviation limits the factor of trace by ID jobs to this ratio around its initial value.
	traceByIDMaxDeviation = 10.0

	// tenantMinRelative and tenantMaxRelative limit a tenant factor to a range around the shared factor.
	tenantMinRelative = 0.1
	tenantMaxRelative = 20.0
)

// initialFactors are fleet wide first guesses, used until the factors are calibrated or if calibration is disabled.
// Trace by ID is the bytes read per block, the others are the bytes read per byte of the block range.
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
	// Enabled calibrates the factors with the bytes that finished jobs read, per tenant and shared by all
	// tenants. If disabled the initial factors are used.
	Enabled bool `yaml:"enabled"`

	// MinFactor and MaxFactor limit the calibrated factors of search, metadata and metrics jobs, the bytes a job
	// reads per byte of its block range: 0 < MinFactor <= MaxFactor <= 100.
	MinFactor float64 `yaml:"min_factor"`
	MaxFactor float64 `yaml:"max_factor"`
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

// bounds returns the configured limits, or the defaults if they are invalid, so a zero Config works.
func (c CalibrationConfig) bounds() (minFactor, maxFactor float64) {
	if !c.boundsValid() {
		return defaultMinFactor, defaultMaxFactor
	}
	return c.MinFactor, c.MaxFactor
}

// Estimator estimates the bytes a job reads and calibrates the estimates with finished jobs.
// It is safe for concurrent use.
type Estimator struct {
	limits    [numOps]opLimits
	shared    [numOps]calibrator
	tenants   *tenantsCalibrator // nil if calibration is disabled
	liveStore uint64
}

// NewEstimator returns an Estimator for cfg.
func NewEstimator(cfg Config) *Estimator {
	e := &Estimator{liveStore: cfg.LiveStoreCost}
	minFactor, maxFactor := cfg.Calibration.bounds()

	for op := range numOps {
		l := opLimits{initial: initialFactors[op], minFactor: minFactor, maxFactor: maxFactor}
		if op == OpTraceByID {
			l.minFactor, l.maxFactor = l.initial/traceByIDMaxDeviation, l.initial*traceByIDMaxDeviation
		}
		if cfg.Calibration.Enabled {
			l.initial = l.clamp(l.initial)
		}
		e.limits[op] = l
		e.shared[op].cfg = &sharedCalibratorCfg
	}
	if cfg.Calibration.Enabled {
		e.tenants = newTenantsCalibrator()
	}
	return e
}

// StartQuery marks the start of a query of tenant that reads blocks in the backend. Call it once per query and
// tenant, before its jobs complete.
func (e *Estimator) StartQuery(tenant string, op Op) {
	if !e.valid(op) || !e.calibrating() {
		return
	}
	e.shared[op].startQuery()
	e.tenants.startQuery(tenant, op)
}

// Block returns the cost of a job of tenant that reads blocks in the backend. See Cost.Base for base.
// An unknown op or a nil Estimator has no cost.
func (e *Estimator) Block(tenant string, op Op, base uint64) Cost {
	if !e.valid(op) {
		return Cost{}
	}
	f, source := e.sharedFactor(op)
	if e.calibrating() {
		if ratio, ok := e.tenants.ratio(tenant, op); ok {
			f, source = e.limits[op].tenantFactor(ratio, f)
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
func (e *Estimator) Observe(tenant string, op Op, cost Cost, actual uint64) {
	if !e.valid(op) || !e.calibrating() || cost.Kind != KindBlock || cost.Base == 0 {
		return
	}
	e.shared[op].observe(cost.Base, actual)
	e.tenants.observe(tenant, op, cost.Base, actual)
}

// Factor returns the shared factor of op, the bytes a job is expected to read per unit of Base. It is 0 for an
// unknown op or a nil Estimator.
func (e *Estimator) Factor(op Op) float64 {
	if !e.valid(op) {
		return 0
	}
	f, _ := e.sharedFactor(op)
	return f
}

func (e *Estimator) valid(op Op) bool {
	return e != nil && op < numOps
}

func (e *Estimator) calibrating() bool {
	return e.tenants != nil
}

// sharedFactor returns the factor calibrated with the jobs of all tenants, or the initial one until it is calibrated.
func (e *Estimator) sharedFactor(op Op) (float64, Source) {
	l := &e.limits[op]
	ratio, ok := e.shared[op].ratio()
	if !ok {
		return l.initial, SourceInitial
	}
	if f := l.clamp(ratio); f != ratio {
		return f, SourceSharedBounded
	}
	return ratio, SourceShared
}

// opLimits are the initial factor of an op and the limits of its calibrated factors.
type opLimits struct {
	initial, minFactor, maxFactor float64
}

// tenantFactor limits the ratio of a tenant to a range around the shared factor and then to the op limits.
func (l *opLimits) tenantFactor(ratio, shared float64) (float64, Source) {
	sharedMin, sharedMax := shared*tenantMinRelative, shared*tenantMaxRelative
	nearShared := min(max(ratio, sharedMin), sharedMax)
	limited := l.clamp(nearShared)
	if limited != ratio {
		return limited, SourceTenantBounded
	}
	return ratio, SourceTenant
}

// clamp limits a factor to [minFactor, maxFactor] of the op.
func (l *opLimits) clamp(f float64) float64 {
	return min(max(f, l.minFactor), l.maxFactor)
}

// DefaultConfig returns the default configuration.
func DefaultConfig() Config {
	return Config{
		Calibration: CalibrationConfig{
			Enabled:   true,
			MinFactor: defaultMinFactor,
			MaxFactor: defaultMaxFactor,
		},
		LiveStoreCost: 256 * 1024,
	}
}
