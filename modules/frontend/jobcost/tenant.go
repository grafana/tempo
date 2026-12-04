package jobcost

import (
	"math"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// tenantDecay is applied to the samples of a tenant with every query it starts, so a tenant factor follows
	// the last ~20 queries, independent of how many jobs they have. The error of an estimate varies between
	// queries much more than between the jobs of one query.
	tenantDecay = 0.95

	// A tenant factor is used once the tenant started tenantMinQueries queries and completed tenantMinQueryJobs
	// block jobs, or completed tenantMinJobs block jobs, so big queries calibrate their tenant right away.
	tenantMinQueries   = 5
	tenantMinQueryJobs = 10
	tenantMinJobs      = 100

	// tenantMinRelative and tenantMaxRelative limit a tenant factor to a range around the shared factor.
	tenantMinRelative = 0.1
	tenantMaxRelative = 20.0

	// tenantIdleTimeout is how long a tenant that starts no query is kept, checked every tenantCleanupInterval.
	tenantIdleTimeout     = 6 * time.Hour
	tenantCleanupInterval = time.Minute

	// tenantCap limits the number of tenants with a factor, the least recently seen is dropped first.
	tenantCap = 10_000
)

// tenantCalibrator tracks the factor of the block jobs of one tenant and op. Its samples decay per query, not per job.
type tenantCalibrator struct {
	ratioBits atomic.Uint64 // float64 bits of sumActual/sumBase, valid once ready
	ready     atomic.Bool   // set after ratioBits, never reset

	mu        sync.Mutex
	sumActual float64
	sumBase   float64
	queries   uint64
	jobs      uint64
}

// startQuery decays the samples seen so far. Both sums decay alike, so the ratio doesn't change. Queries whose jobs
// are all cached or fail decay the samples too, so after a long series of them the next jobs weigh more.
func (c *tenantCalibrator) startQuery() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.sumActual *= tenantDecay
	c.sumBase *= tenantDecay
	c.queries++
	c.publish()
}

// observe adds a finished job. Jobs that read nothing are valid samples, jobs without a Base are ignored.
func (c *tenantCalibrator) observe(base, actual uint64) {
	if base == 0 {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.sumActual += float64(actual)
	c.sumBase += float64(base)
	c.jobs++
	c.publish()
}

// ratio returns the calibrated ratio and if the tenant saw enough queries and jobs to use it.
func (c *tenantCalibrator) ratio() (float64, bool) {
	if !c.ready.Load() {
		return 0, false
	}
	return math.Float64frombits(c.ratioBits.Load()), true
}

// publish must be called with mu held.
func (c *tenantCalibrator) publish() {
	if c.jobs < tenantMinJobs && (c.queries < tenantMinQueries || c.jobs < tenantMinQueryJobs) {
		return
	}
	// sumBase only reaches 0 if decay underflows it, then the last ratio is kept
	if c.sumBase > 0 {
		c.ratioBits.Store(math.Float64bits(c.sumActual / c.sumBase))
	}
	c.ready.Store(true)
}

// tenantState holds the calibrators of all ops of a tenant.
type tenantState struct {
	ops      [numOps]tenantCalibrator
	lastSeen atomic.Int64 // unix nanos of the last query the tenant started
}

// tenants tracks the tenantState of all tenants. It is safe for concurrent use.
type tenants struct {
	now        func() time.Time
	maxTenants int

	lastCleanup atomic.Int64 // unix nanos

	mu     sync.RWMutex
	states map[string]*tenantState
}

func newTenants() *tenants {
	return &tenants{
		now:        time.Now,
		maxTenants: tenantCap,
		states:     map[string]*tenantState{},
	}
}

// startQuery decays the samples of op of tenant, and drops idle tenants at most once per tenantCleanupInterval.
func (t *tenants) startQuery(op Op, tenant string) {
	now := t.now().UnixNano()
	t.cleanup(now)

	s := t.getOrCreate(tenant, now)
	s.lastSeen.Store(now)
	s.ops[op].startQuery()
}

// observe adds a finished job of op of tenant.
func (t *tenants) observe(op Op, tenant string, base, actual uint64) {
	s := t.get(tenant)
	if s == nil {
		// the tenant was dropped while its query was running, or the job is not part of a started query
		s = t.getOrCreate(tenant, t.now().UnixNano())
	}
	s.ops[op].observe(base, actual)
}

// ratio returns the ratio of op of tenant and if it can be used.
func (t *tenants) ratio(op Op, tenant string) (float64, bool) {
	s := t.get(tenant)
	if s == nil {
		return 0, false
	}
	return s.ops[op].ratio()
}

func (t *tenants) get(tenant string) *tenantState {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.states[tenant]
}

// getOrCreate returns the state of tenant, a new state is seen at now.
func (t *tenants) getOrCreate(tenant string, now int64) *tenantState {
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
	s := &tenantState{}
	s.lastSeen.Store(now)
	t.states[tenant] = s
	return s
}

// cleanup drops tenants that started no query for tenantIdleTimeout.
func (t *tenants) cleanup(now int64) {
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
func (t *tenants) dropLeastRecentlySeen() {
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

// tenantFactor limits the ratio of a tenant to a range around the shared factor and then to [factorMin, factorMax].
func tenantFactor(ratio, shared, factorMin, factorMax float64) (float64, Source) {
	f := min(max(ratio, shared*tenantMinRelative), shared*tenantMaxRelative)
	f = min(max(f, factorMin), factorMax)
	if f == ratio {
		return f, SourceTenant
	}
	return f, SourceTenantBounded
}
