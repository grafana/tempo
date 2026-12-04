package jobcost

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// tenantIdleTimeout is how long a tenant that starts no query is kept, checked every tenantCleanupInterval.
	tenantIdleTimeout     = 6 * time.Hour
	tenantCleanupInterval = time.Minute

	// tenantCap limits the number of tenants with a factor, the least recently seen is dropped first.
	tenantCap = 10_000
)

var (
	// sharedCalibratorCfg calibrates the factor of all tenants over the last ~1000 jobs.
	sharedCalibratorCfg = calibratorCfg{
		jobDecay:   0.999,
		queryDecay: 1,
		minJobs:    100,
		minQueries: math.MaxUint64,
	}

	// tenantCalibratorCfg calibrates the factor of a tenant over its last ~20 queries, however many jobs they have:
	// the error of an estimate varies between queries much more than between the jobs of one query. Big queries
	// calibrate their tenant right away.
	tenantCalibratorCfg = calibratorCfg{
		jobDecay:     1,
		queryDecay:   0.95,
		minJobs:      100,
		minQueries:   5,
		minQueryJobs: 10,
	}
)

// calibratorCfg sets how a calibrator weighs its samples and when its ratio is used.
type calibratorCfg struct {
	// jobDecay and queryDecay are applied to the samples seen so far with every job and every query.
	jobDecay, queryDecay float64

	// The ratio is used after minJobs jobs, or after minQueries queries with at least minQueryJobs jobs.
	minJobs, minQueries, minQueryJobs uint64
}

// tenantState holds the calibrators of all ops of a tenant.
type tenantState struct {
	ops      [numOps]calibrator
	lastSeen atomic.Int64 // unix nanos of the last query the tenant started
}

func newTenantState(now int64) *tenantState {
	s := &tenantState{}
	for op := range s.ops {
		s.ops[op].cfg = &tenantCalibratorCfg
	}
	s.lastSeen.Store(now)
	return s
}

// calibrator tracks the ratio of the decayed sums of the bytes jobs read and their Base, so big jobs weigh more.
// Its cfg must be set before use.
type calibrator struct {
	cfg *calibratorCfg

	ratioBits atomic.Uint64 // float64 bits of sumActual/sumBase, valid once ready
	ready     atomic.Bool   // set after ratioBits, never reset

	mu        sync.Mutex
	sumActual float64
	sumBase   float64
	queries   uint64
	jobs      uint64
}

// ratio returns the calibrated ratio and if it can be used.
func (c *calibrator) ratio() (float64, bool) {
	if !c.ready.Load() {
		return 0, false
	}
	return math.Float64frombits(c.ratioBits.Load()), true
}

// startQuery decays the samples, which doesn't change the ratio. Queries whose jobs are all cached decay them too.
func (c *calibrator) startQuery() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sumActual *= c.cfg.queryDecay
	c.sumBase *= c.cfg.queryDecay
	c.queries++
	c.publish()
}

// observe adds a finished job. Jobs that read nothing count, jobs without a base are ignored.
func (c *calibrator) observe(base, actual uint64) {
	if base == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.sumActual = c.sumActual*c.cfg.jobDecay + float64(actual)
	c.sumBase = c.sumBase*c.cfg.jobDecay + float64(base)
	c.jobs++
	c.publish()
}

// publish must be called with mu held.
func (c *calibrator) publish() {
	if c.jobs < c.cfg.minJobs && (c.queries < c.cfg.minQueries || c.jobs < c.cfg.minQueryJobs) {
		return
	}
	// sumBase only reaches 0 if decay underflows it, then the last ratio is kept
	if c.sumBase > 0 {
		c.ratioBits.Store(math.Float64bits(c.sumActual / c.sumBase))
	}
	c.ready.Store(true)
}

// tenantsCalibrator calibrates the ops of each tenant. Tenants are dropped when idle or when there are too many.
// It is safe for concurrent use.
type tenantsCalibrator struct {
	now        func() time.Time
	maxTenants int

	lastCleanup atomic.Int64 // unix nanos

	mu     sync.RWMutex
	states map[string]*tenantState
}

func newTenantsCalibrator() *tenantsCalibrator {
	return &tenantsCalibrator{
		now:        time.Now,
		maxTenants: tenantCap,
		states:     map[string]*tenantState{},
	}
}

// startQuery decays the samples of op of tenant and drops idle tenants.
func (t *tenantsCalibrator) startQuery(tenant string, op Op) {
	now := t.now().UnixNano()
	t.cleanup(now)

	s := t.getOrCreate(tenant)
	s.lastSeen.Store(now)
	s.ops[op].startQuery()
}

// observe adds a finished job of op of tenant. A tenant dropped while its query ran is added again.
func (t *tenantsCalibrator) observe(tenant string, op Op, base, actual uint64) {
	t.getOrCreate(tenant).ops[op].observe(base, actual)
}

// ratio returns the ratio of op of tenant and if it can be used.
func (t *tenantsCalibrator) ratio(tenant string, op Op) (float64, bool) {
	s := t.get(tenant)
	if s == nil {
		return 0, false
	}
	return s.ops[op].ratio()
}

func (t *tenantsCalibrator) get(tenant string) *tenantState {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.states[tenant]
}

func (t *tenantsCalibrator) getOrCreate(tenant string) *tenantState {
	if s := t.get(tenant); s != nil {
		return s
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if s, ok := t.states[tenant]; ok {
		return s
	}
	if len(t.states) >= t.maxTenants {
		t.dropLeastRecentlySeen()
	}
	s := newTenantState(t.now().UnixNano())
	t.states[tenant] = s
	return s
}

// cleanup drops tenants that started no query for tenantIdleTimeout, at most once per tenantCleanupInterval.
func (t *tenantsCalibrator) cleanup(now int64) {
	last := t.lastCleanup.Load()
	if now-last < int64(tenantCleanupInterval) || !t.lastCleanup.CompareAndSwap(last, now) {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	for tenant, s := range t.states {
		if now-s.lastSeen.Load() > int64(tenantIdleTimeout) {
			delete(t.states, tenant)
		}
	}
}

// dropLeastRecentlySeen must be called with mu held.
func (t *tenantsCalibrator) dropLeastRecentlySeen() {
	var (
		oldest   string
		oldestNs int64 = math.MaxInt64
	)
	for tenant, s := range t.states {
		if seen := s.lastSeen.Load(); seen < oldestNs {
			oldest, oldestNs = tenant, seen
		}
	}
	delete(t.states, oldest)
}
