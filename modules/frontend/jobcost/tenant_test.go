package jobcost

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEstimatorTenantGuard(t *testing.T) {
	const base = 1_000_000

	tests := []struct {
		name    string
		queries int
		jobs    int // jobs of the tenant, spread over the queries
		tenant  bool
	}{
		{name: "no queries", tenant: false},
		{name: "queries without jobs, for example cached ones", queries: 20, tenant: false},
		{name: "enough queries but too few jobs, like a burst of small queries", queries: tenantMinQueries, jobs: tenantMinQueryJobs - 1, tenant: false},
		{name: "enough jobs but too few queries", queries: tenantMinQueries - 1, jobs: tenantMinJobs - 1, tenant: false},
		{name: "enough queries and jobs", queries: tenantMinQueries, jobs: tenantMinQueryJobs, tenant: true},
		{name: "one big query", queries: 1, jobs: tenantMinJobs, tenant: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEstimator(DefaultConfig())
			for q := range tc.queries {
				e.StartQuery(OpSearch, "tenant")
				// the jobs are spread over the queries, the remainder goes to the first one
				n := tc.jobs / tc.queries
				if q == 0 {
					n += tc.jobs % tc.queries
				}
				for range n {
					e.Observe(OpSearch, "tenant", Cost{Kind: KindBlock, Base: base}, base/5) // reads 20%
				}
			}

			cost := e.Block(OpSearch, "tenant", base)
			if !tc.tenant {
				require.Contains(t, []Source{SourceInitial, SourceShared}, cost.Source)
				return
			}
			require.Equal(t, SourceTenant, cost.Source)
			require.Equal(t, uint64(base/5), cost.Estimate)

			// other tenants and ops keep the shared factor
			require.NotEqual(t, SourceTenant, e.Block(OpSearch, "other", base).Source)
			require.NotEqual(t, SourceTenant, e.Block(OpMetrics, "tenant", base).Source)
		})
	}
}

func TestEstimatorTenantsConvergeToTheirOwnFactors(t *testing.T) {
	const base = 1_000_000
	e := NewEstimator(DefaultConfig())

	for range 20 {
		e.StartQuery(OpMetrics, "a")
		e.StartQuery(OpMetrics, "b")
		for range 20 {
			e.Observe(OpMetrics, "a", Cost{Kind: KindBlock, Base: base}, base/50) // reads 2%
			e.Observe(OpMetrics, "b", Cost{Kind: KindBlock, Base: base}, base/5)  // reads 20%
		}
	}

	// the shared factor is the byte weighted mix of both tenants, its per-job decay weighs the last jobs a bit more
	require.InDelta(t, 0.11, e.Factor(OpMetrics), 1e-3)

	a := e.Block(OpMetrics, "a", base)
	require.Equal(t, SourceTenant, a.Source)
	require.InDelta(t, base/50, a.Estimate, 1)

	b := e.Block(OpMetrics, "b", base)
	require.Equal(t, SourceTenant, b.Source)
	require.InDelta(t, base/5, b.Estimate, 1)

	// a new tenant gets the shared factor
	c := e.Block(OpMetrics, "c", base)
	require.Equal(t, SourceShared, c.Source)
	require.InDelta(t, e.Factor(OpMetrics)*base, c.Estimate, 1)
}

func TestTenantCalibratorDecaysPerQuery(t *testing.T) {
	var c tenantCalibrator

	c.startQuery()
	for range 1000 {
		c.observe(100, 10)
	}
	// the jobs of one query don't decay each other
	require.InDelta(t, 1000*10.0, c.sumActual, 1e-9)
	require.InDelta(t, 1000*100.0, c.sumBase, 1e-9)

	// the next query decays all of them once
	c.startQuery()
	require.InDelta(t, tenantDecay*1000*10, c.sumActual, 1e-9)
	require.InDelta(t, tenantDecay*1000*100, c.sumBase, 1e-9)
	require.Equal(t, uint64(2), c.queries)
	require.Equal(t, uint64(1000), c.jobs)

	// decay doesn't change the ratio, jobs without base are ignored
	ratio, ok := c.ratio()
	require.True(t, ok)
	require.InDelta(t, 0.1, ratio, 1e-12)
	c.observe(0, 1000)
	require.Equal(t, uint64(1000), c.jobs)

	// the tenant follows its recent queries
	for range 100 {
		c.startQuery()
		c.observe(100_000, 50_000)
	}
	ratio, _ = c.ratio()
	require.InDelta(t, 0.5, ratio, 1e-3)
}

func TestTenantFactor(t *testing.T) {
	tests := []struct {
		name                 string
		ratio, shared        float64
		factorMin, factorMax float64
		want                 float64
		wantSource           Source
	}{
		{name: "inside the limits", ratio: 0.2, shared: 0.1, factorMin: 0.001, factorMax: 10, want: 0.2, wantSource: SourceTenant},
		{name: "on the relative limit", ratio: 2, shared: 0.1, factorMin: 0.001, factorMax: 10, want: 2, wantSource: SourceTenant},
		{name: "below the shared range", ratio: 0.001, shared: 0.1, factorMin: 0.001, factorMax: 10, want: 0.01, wantSource: SourceTenantBounded},
		{name: "above the shared range", ratio: 5, shared: 0.1, factorMin: 0.001, factorMax: 10, want: 2, wantSource: SourceTenantBounded},
		{name: "zero is limited to the shared range", ratio: 0, shared: 0.1, factorMin: 0.001, factorMax: 10, want: 0.01, wantSource: SourceTenantBounded},
		{name: "above the maximum", ratio: 50, shared: 10, factorMin: 0.001, factorMax: 10, want: 10, wantSource: SourceTenantBounded},
		{name: "below the minimum", ratio: 0.0001, shared: 0.005, factorMin: 0.001, factorMax: 10, want: 0.001, wantSource: SourceTenantBounded},
		{
			name:  "trace by id bytes per block",
			ratio: 2 << 20, shared: initialFactors[OpTraceByID],
			factorMin: initialFactors[OpTraceByID] / traceByIDMaxDeviation, factorMax: initialFactors[OpTraceByID] * traceByIDMaxDeviation,
			want: initialFactors[OpTraceByID] * traceByIDMaxDeviation, wantSource: SourceTenantBounded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, source := tenantFactor(tc.ratio, tc.shared, tc.factorMin, tc.factorMax)
			require.InDelta(t, tc.want, f, tc.want*1e-12)
			require.Equal(t, tc.wantSource, source)
		})
	}
}

func TestEstimatorObserveWithoutBaseCreatesNoTenant(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	// trace by id queries without blocks still have a block job, it looks into no block
	e.Observe(OpTraceByID, "tenant", Cost{Kind: KindBlock}, 1000)
	require.Nil(t, e.tenants.get("tenant"))
}

func TestEstimatorTenantForTraceByID(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	// one query that reads 64 KiB from each of 10 blocks per job
	e.StartQuery(OpTraceByID, "tenant")
	for range tenantMinJobs {
		e.Observe(OpTraceByID, "tenant", Cost{Kind: KindBlock, Base: 10}, 10*64*1024)
	}

	cost := e.Block(OpTraceByID, "tenant", 3)
	require.Equal(t, SourceTenant, cost.Source)
	require.Equal(t, uint64(3*64*1024), cost.Estimate)
}

func TestEstimatorPerTenantDisabled(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{name: "per tenant disabled", cfg: sharedConfig()},
		{name: "calibration disabled", cfg: Config{Calibration: CalibrationConfig{PerTenant: true}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEstimator(tc.cfg)
			require.Nil(t, e.tenants)

			for range 10 {
				e.StartQuery(OpSearch, "tenant")
				for range 50 {
					e.Observe(OpSearch, "tenant", Cost{Kind: KindBlock, Base: 1_000_000}, 500_000)
				}
			}

			cost := e.Block(OpSearch, "tenant", 1_000_000)
			require.Contains(t, []Source{SourceInitial, SourceShared}, cost.Source)
			require.Equal(t, uint64(float64(1_000_000)*e.Factor(OpSearch)), cost.Estimate)
		})
	}
}

func TestTenantsCleanup(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	ts := newTenants()
	ts.now = func() time.Time { return now }

	ts.startQuery(OpSearch, "idle")
	require.NotNil(t, ts.get("idle"))

	// within the idle timeout the tenant is kept
	now = start.Add(tenantIdleTimeout)
	ts.startQuery(OpSearch, "active")
	require.NotNil(t, ts.get("idle"))

	// past the timeout it is dropped, but only after the cleanup interval since the last cleanup
	now = now.Add(tenantCleanupInterval - time.Second)
	ts.startQuery(OpSearch, "active")
	require.NotNil(t, ts.get("idle"))

	now = now.Add(time.Second)
	ts.startQuery(OpSearch, "active")
	require.Nil(t, ts.get("idle"))
	require.NotNil(t, ts.get("active"))

	// jobs of a dropped tenant that complete later create it again
	ts.observe(OpSearch, "idle", 100, 10)
	require.NotNil(t, ts.get("idle"))
	require.Equal(t, uint64(1), ts.get("idle").ops[OpSearch].jobs)
}

func TestTenantsMaxTenants(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	ts := newTenants()
	ts.now = func() time.Time { return now }
	ts.maxTenants = 2

	start := func(tenant string) {
		now = now.Add(time.Second)
		ts.startQuery(OpSearch, tenant)
	}

	start("a")
	start("b")
	start("c")
	require.Nil(t, ts.get("a"), "the least recently seen tenant is dropped")
	require.NotNil(t, ts.get("b"))
	require.NotNil(t, ts.get("c"))

	start("b")
	start("d")
	require.Nil(t, ts.get("c"))
	require.NotNil(t, ts.get("b"))
	require.NotNil(t, ts.get("d"))
	require.Len(t, ts.states, 2)
}

func TestEstimatorTenantsConcurrent(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	// time moves fast, so the cleanup runs and drops tenants while they are used
	var clock atomic.Int64
	e.tenants.now = func() time.Time { return time.Unix(0, clock.Add(int64(time.Hour))) }
	e.tenants.maxTenants = 3

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tenant := fmt.Sprintf("tenant-%d", i%4)
			for range 200 {
				e.StartQuery(OpSearch, tenant)
				for range 5 {
					cost := e.Block(OpSearch, tenant, 1_000_000)
					e.Observe(OpSearch, tenant, cost, 200_000)
				}
			}
		}()
	}
	wg.Wait()

	e.tenants.mu.RLock()
	defer e.tenants.mu.RUnlock()
	require.LessOrEqual(t, len(e.tenants.states), 3)
}

func BenchmarkEstimatorBlock(b *testing.B) {
	for _, perTenant := range []bool{false, true} {
		b.Run(fmt.Sprintf("per_tenant=%v", perTenant), func(b *testing.B) {
			cfg := DefaultConfig()
			cfg.Calibration.PerTenant = perTenant
			e := NewEstimator(cfg)

			tenants := make([]string, 100)
			for i := range tenants {
				tenants[i] = fmt.Sprintf("tenant-%d", i)
				e.StartQuery(OpSearch, tenants[i])
				for range tenantMinJobs {
					e.Observe(OpSearch, tenants[i], Cost{Kind: KindBlock, Base: 1_000_000}, 200_000)
				}
			}

			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					_ = e.Block(OpSearch, tenants[i%len(tenants)], 1_000_000)
					i++
				}
			})
		})
	}
}
