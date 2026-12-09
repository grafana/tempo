package jobcost

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"
)

func TestOpAndKindStrings(t *testing.T) {
	require.Equal(t, "traces", OpTraceByID.String())
	require.Equal(t, "search", OpSearch.String())
	require.Equal(t, "metadata", OpMetadata.String())
	require.Equal(t, "metrics", OpMetrics.String())
	require.Equal(t, "unknown", numOps.String())

	require.Equal(t, "none", KindNone.String())
	require.Equal(t, "block", KindBlock.String())
	require.Equal(t, "live_store", KindLiveStore.String())

	require.Equal(t, "none", SourceNone.String())
	require.Equal(t, "initial", SourceInitial.String())
	require.Equal(t, "shared", SourceShared.String())
	require.Equal(t, "shared_bounded", SourceSharedBounded.String())
	require.Equal(t, "tenant", SourceTenant.String())
	require.Equal(t, "tenant_bounded", SourceTenantBounded.String())
}

func TestEstimatorBlock(t *testing.T) {
	tests := []struct {
		name string
		op   Op
		base uint64
		want Cost
	}{
		{"trace by id is the bytes per block", OpTraceByID, 10, Cost{Kind: KindBlock, Source: SourceInitial, Base: 10, Estimate: 10 * 128 * 1024}},
		{"search is a share of the block bytes", OpSearch, 1_000_000, Cost{Kind: KindBlock, Source: SourceInitial, Base: 1_000_000, Estimate: 100_000}},
		{"metadata is a share of the block bytes", OpMetadata, 1_000_000, Cost{Kind: KindBlock, Source: SourceInitial, Base: 1_000_000, Estimate: 50_000}},
		{"metrics is a share of the block bytes", OpMetrics, 1_000_000, Cost{Kind: KindBlock, Source: SourceInitial, Base: 1_000_000, Estimate: 100_000}},
		{"no base has no bytes", OpSearch, 0, Cost{Kind: KindBlock, Source: SourceInitial}},
		{"large base does not overflow", OpSearch, 1 << 60, Cost{Kind: KindBlock, Source: SourceInitial, Base: 1 << 60, Estimate: uint64(float64(1<<60) * 0.1)}},
		{"unknown op has no cost", numOps, 1_000_000, Cost{}},
	}

	e := NewEstimator(DefaultConfig())
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, e.Block("tenant", tc.op, tc.base))
		})
	}
}

func TestEstimatorLiveStore(t *testing.T) {
	e := NewEstimator(Config{LiveStoreCost: 7})
	require.Equal(t, Cost{Kind: KindLiveStore, Estimate: 7}, e.LiveStore())

	// a cost of 0 disables the estimate
	e = NewEstimator(Config{})
	require.Equal(t, Cost{}, e.LiveStore())
}

func TestEstimatorCalibration(t *testing.T) {
	// observe finishes n jobs of the given kind that cover base and read actual bytes
	observe := func(e *Estimator, op Op, kind Kind, n, base, actual uint64) {
		for range n {
			e.Observe("tenant", op, Cost{Kind: kind, Base: base}, actual)
		}
	}

	tests := []struct {
		name    string
		cfg     Config
		observe func(e *Estimator)
		// factors expected after the jobs, ops that are not listed keep their initial factor
		want  map[Op]float64
		delta float64
	}{
		{
			name:    "initial factor until enough jobs finished",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, sharedCalibratorCfg.minJobs-1, 1_000_000, 500_000) },
			want:    map[Op]float64{OpSearch: initialFactors[OpSearch]},
		},
		{
			name:    "calibrated with exactly the minimum number of jobs",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, sharedCalibratorCfg.minJobs, 1_000_000, 50_000) },
			want:    map[Op]float64{OpSearch: 0.05},
			delta:   1e-9,
		},
		{
			name:    "converges to the share that is read",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, 5*sharedCalibratorCfg.minJobs, 1_000_000, 50_000) },
			want:    map[Op]float64{OpSearch: 0.05},
			delta:   1e-9,
		},
		{
			name: "big jobs weigh more than small ones",
			cfg:  DefaultConfig(),
			observe: func(e *Estimator) {
				// per round 9 small jobs reading 10% and 1 big job reading 1%, the mean of the ratios is 9.1%
				for range 200 {
					observe(e, OpSearch, KindBlock, 9, 1_000_000, 100_000)
					observe(e, OpSearch, KindBlock, 1, 10_000_000, 100_000)
				}
			},
			want:  map[Op]float64{OpSearch: 1_000_000.0 / 19_000_000},
			delta: 0.002,
		},
		{
			name:    "jobs that read nothing are samples",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, 2*sharedCalibratorCfg.minJobs, 1_000_000, 0) },
			want:    map[Op]float64{OpSearch: defaultMinFactor},
		},
		{
			name: "factor can exceed 1",
			cfg:  DefaultConfig(),
			observe: func(e *Estimator) {
				observe(e, OpSearch, KindBlock, 2*sharedCalibratorCfg.minJobs, 1_000_000, 2_000_000)
			},
			want: map[Op]float64{OpSearch: 2},
		},
		{
			name: "factor is limited upwards",
			cfg:  DefaultConfig(),
			observe: func(e *Estimator) {
				observe(e, OpSearch, KindBlock, 2*sharedCalibratorCfg.minJobs, 1_000_000, 20_000_000)
			},
			want: map[Op]float64{OpSearch: defaultMaxFactor},
		},
		{
			name: "trace by id is calibrated per block and ops are independent",
			cfg:  DefaultConfig(),
			observe: func(e *Estimator) {
				// 10 blocks per job, each read costs 256 KiB
				observe(e, OpTraceByID, KindBlock, 2*sharedCalibratorCfg.minJobs, 10, 10*256*1024)
			},
			want: map[Op]float64{OpTraceByID: 256 * 1024},
		},
		{
			name:    "disabled calibration keeps the initial factor",
			cfg:     Config{Calibration: CalibrationConfig{Enabled: false}},
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, 5*sharedCalibratorCfg.minJobs, 1_000_000, 50_000) },
			want:    map[Op]float64{OpSearch: initialFactors[OpSearch]},
		},
		{
			name:    "jobs without base are ignored",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, OpSearch, KindBlock, 5*sharedCalibratorCfg.minJobs, 0, 50_000) },
			want:    map[Op]float64{OpSearch: initialFactors[OpSearch]},
		},
		{
			name: "live store jobs do not calibrate",
			cfg:  DefaultConfig(),
			observe: func(e *Estimator) {
				observe(e, OpSearch, KindLiveStore, 5*sharedCalibratorCfg.minJobs, 1_000_000, 50_000)
			},
			want: map[Op]float64{OpSearch: initialFactors[OpSearch]},
		},
		{
			name:    "unknown op is ignored",
			cfg:     DefaultConfig(),
			observe: func(e *Estimator) { observe(e, numOps, KindBlock, 5*sharedCalibratorCfg.minJobs, 1_000_000, 50_000) },
			want:    map[Op]float64{OpSearch: initialFactors[OpSearch]},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEstimator(tc.cfg)
			tc.observe(e)

			for op := range numOps {
				want, ok := tc.want[op]
				if !ok {
					want = initialFactors[op]
				}
				require.InDelta(t, want, e.Factor(op), max(tc.delta, want*1e-9), op.String())
			}
			require.Zero(t, e.Factor(numOps))
		})
	}
}

func TestEstimatorSource(t *testing.T) {
	tests := []struct {
		name   string
		cfg    Config
		jobs   uint64
		actual uint64 // bytes each job of 1,000,000 base bytes reads
		other  bool   // the estimate is for another tenant than the one of the jobs
		want   Source
	}{
		{name: "initial before calibration", cfg: DefaultConfig(), jobs: sharedCalibratorCfg.minJobs - 1, actual: 50_000, want: SourceInitial},
		{name: "shared once calibrated", cfg: DefaultConfig(), jobs: sharedCalibratorCfg.minJobs, actual: 50_000, other: true, want: SourceShared},
		{name: "bounded above the maximum", cfg: DefaultConfig(), jobs: sharedCalibratorCfg.minJobs, actual: 20_000_000, other: true, want: SourceSharedBounded},
		{name: "bounded below the minimum", cfg: DefaultConfig(), jobs: sharedCalibratorCfg.minJobs, actual: 0, other: true, want: SourceSharedBounded},
		{name: "tenant once calibrated", cfg: DefaultConfig(), jobs: tenantCalibratorCfg.minJobs, actual: 50_000, want: SourceTenant},
		{name: "tenant bounded above the maximum", cfg: DefaultConfig(), jobs: tenantCalibratorCfg.minJobs, actual: 20_000_000, want: SourceTenantBounded},
		{name: "initial with calibration disabled", cfg: Config{}, jobs: 3 * sharedCalibratorCfg.minJobs, actual: 50_000, want: SourceInitial},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEstimator(tc.cfg)
			for range tc.jobs {
				e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1_000_000}, tc.actual)
			}
			tenant := "tenant"
			if tc.other {
				tenant = "other"
			}
			require.Equal(t, tc.want, e.Block(tenant, OpSearch, 1_000_000).Source)
		})
	}

	// live store jobs have no factor
	require.Equal(t, SourceNone, NewEstimator(DefaultConfig()).LiveStore().Source)
}

func TestEstimatorCalibrationFollowsChanges(t *testing.T) {
	e := NewEstimator(DefaultConfig())
	cost := Cost{Kind: KindBlock, Base: 1_000_000}

	query := func(actual uint64) {
		e.StartQuery("tenant", OpMetrics)
		e.Observe("tenant", OpMetrics, cost, actual)
	}

	for range 3 * sharedCalibratorCfg.minJobs {
		query(20_000)
	}
	require.InDelta(t, 0.02, e.Factor(OpMetrics), 1e-9)

	// after the jobs change, the factor follows the last queries
	for range 10_000 {
		query(40_000)
	}
	require.InDelta(t, 0.04, e.Factor(OpMetrics), 1e-6)
}

func TestEstimatorUsesCalibratedFactor(t *testing.T) {
	e := NewEstimator(DefaultConfig())
	cost := e.Block("tenant", OpSearch, 1_000_000)
	require.Equal(t, uint64(100_000), cost.Estimate)

	for range 3 * sharedCalibratorCfg.minJobs {
		e.Observe("tenant", OpSearch, cost, 50_000)
	}

	cost = e.Block("tenant", OpSearch, 1_000_000)
	require.Equal(t, uint64(50_000), cost.Estimate)
}

func TestEstimatorConcurrent(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// half of the goroutines read 2% of the base, the other half 4%
			actual := uint64(20_000 * (1 + i%2))
			for range 1000 {
				cost := e.Block("tenant", OpSearch, 1_000_000)
				e.Observe("tenant", OpSearch, cost, actual)
				_ = e.Factor(OpSearch)
			}
		}()
	}
	wg.Wait()

	require.Greater(t, e.Factor(OpSearch), 0.02)
	require.Less(t, e.Factor(OpSearch), 0.04)
}

func TestNilEstimator(t *testing.T) {
	var e *Estimator

	require.Equal(t, Cost{}, e.Block("tenant", OpSearch, 1_000_000))
	require.Equal(t, Cost{}, e.LiveStore())
	require.Zero(t, e.Factor(OpSearch))
	require.NotPanics(t, func() { e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1}, 1) })
	require.NotPanics(t, func() { e.StartQuery("tenant", OpSearch) })

	// the zero value estimates nothing and doesn't calibrate
	e = &Estimator{}
	require.Zero(t, e.Block("tenant", OpSearch, 1_000_000).Estimate)
	require.Zero(t, e.Factor(OpSearch))
	require.NotPanics(t, func() { e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1}, 1) })
	require.NotPanics(t, func() { e.StartQuery("tenant", OpSearch) })
}

func TestConfigYAML(t *testing.T) {
	cfg := DefaultConfig()
	err := yaml.UnmarshalStrict([]byte(`
calibration:
  enabled: false
  min_factor: 0.002
  max_factor: 0.9
live_store_cost: 100
`), &cfg)
	require.NoError(t, err)

	require.Equal(t, CalibrationConfig{Enabled: false, MinFactor: 0.002, MaxFactor: 0.9}, cfg.Calibration)
	require.Equal(t, uint64(100), cfg.LiveStoreCost)

	require.Equal(t, CalibrationConfig{Enabled: true, MinFactor: 0.001, MaxFactor: 10}, DefaultConfig().Calibration)

	// the flat key of earlier versions is not accepted
	require.Error(t, yaml.UnmarshalStrict([]byte("calibration_enabled: true\n"), &cfg))
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		cfg     CalibrationConfig
		wantErr bool
	}{
		{name: "defaults", cfg: DefaultConfig().Calibration},
		{name: "custom range", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.0001, MaxFactor: 0.9}},
		{name: "full share of the block", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.5, MaxFactor: 1}},
		{name: "equal bounds", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.5, MaxFactor: 0.5}},
		{name: "bounds are not checked when disabled", cfg: CalibrationConfig{}},
		{name: "min is zero", cfg: CalibrationConfig{Enabled: true, MaxFactor: 0.1}, wantErr: true},
		{name: "max is zero", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.001}, wantErr: true},
		{name: "min is negative", cfg: CalibrationConfig{Enabled: true, MinFactor: -1, MaxFactor: 0.1}, wantErr: true},
		{name: "min is greater than max", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.5, MaxFactor: 0.1}, wantErr: true},
		{name: "factors above 1", cfg: CalibrationConfig{Enabled: true, MinFactor: 2, MaxFactor: 3}},
		{name: "max at the limit", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.001, MaxFactor: 100}},
		{name: "max above the limit", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.001, MaxFactor: 101}, wantErr: true},
		{name: "min above the limit", cfg: CalibrationConfig{Enabled: true, MinFactor: 200, MaxFactor: 300}, wantErr: true},
		{name: "max is infinite", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.001, MaxFactor: math.Inf(1)}, wantErr: true},
		{name: "max is not a number", cfg: CalibrationConfig{Enabled: true, MinFactor: 0.001, MaxFactor: math.NaN()}, wantErr: true},
		{name: "min is not a number", cfg: CalibrationConfig{Enabled: true, MinFactor: math.NaN(), MaxFactor: 0.1}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Config{Calibration: tc.cfg}.Validate()
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestEstimatorCalibrationBounds(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Calibration.MinFactor = 0.2
	cfg.Calibration.MaxFactor = 2

	t.Run("factor is limited by the configured range", func(t *testing.T) {
		e := NewEstimator(cfg)
		for range 3 * sharedCalibratorCfg.minJobs {
			e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1_000_000}, 1_500_000) // reads 1.5 times the base
			e.Observe("tenant", OpMetrics, Cost{Kind: KindBlock, Base: 1_000_000}, 1_000)    // reads 0.1%, below the minimum
			e.Observe("tenant", OpMetadata, Cost{Kind: KindBlock, Base: 1_000_000}, 5_000_000)
		}

		require.InDelta(t, 1.5, e.Factor(OpSearch), 1e-9)
		require.InDelta(t, 0.2, e.Factor(OpMetrics), 1e-12)
		require.InDelta(t, 2, e.Factor(OpMetadata), 1e-12)
	})

	t.Run("initial factor is moved into the range", func(t *testing.T) {
		e := NewEstimator(cfg)
		for _, op := range []Op{OpSearch, OpMetadata, OpMetrics} {
			require.InDelta(t, 0.2, e.Factor(op), 1e-12, op.String())
		}

		c := cfg
		c.Calibration.MinFactor = 0.0001
		c.Calibration.MaxFactor = 0.005
		e = NewEstimator(c)
		for _, op := range []Op{OpSearch, OpMetadata, OpMetrics} {
			require.InDelta(t, 0.005, e.Factor(op), 1e-12, op.String())
		}
	})

	t.Run("disabled calibration keeps the initial factor", func(t *testing.T) {
		for _, bounds := range [][2]float64{{0.2, 2}, {0.0001, 0.005}} {
			c := cfg
			c.Calibration.Enabled = false
			c.Calibration.MinFactor, c.Calibration.MaxFactor = bounds[0], bounds[1]

			e := NewEstimator(c)
			for range 3 * sharedCalibratorCfg.minJobs {
				for _, op := range []Op{OpSearch, OpMetadata, OpMetrics} {
					e.Observe("tenant", op, Cost{Kind: KindBlock, Base: 1_000_000}, 800_000)
				}
			}

			for _, op := range []Op{OpSearch, OpMetadata, OpMetrics} {
				require.InDelta(t, initialFactors[op], e.Factor(op), 1e-12, "%s with bounds %v", op, bounds)
			}
		}
	})

	t.Run("trace by id keeps its own limits", func(t *testing.T) {
		e := NewEstimator(cfg)
		require.Equal(t, initialFactors[OpTraceByID], e.Factor(OpTraceByID))

		for range 3 * sharedCalibratorCfg.minJobs {
			e.Observe("tenant", OpTraceByID, Cost{Kind: KindBlock, Base: 10}, 10*100*1024*1024) // 100 MiB per block
		}
		require.Equal(t, initialFactors[OpTraceByID]*traceByIDMaxDeviation, e.Factor(OpTraceByID))
	})

	t.Run("invalid limits fall back to the defaults", func(t *testing.T) {
		for _, c := range []CalibrationConfig{
			{Enabled: true},
			{Enabled: true, MinFactor: 0.5, MaxFactor: 0.1},
			{Enabled: true, MinFactor: 0.001, MaxFactor: math.Inf(1)},
		} {
			e := NewEstimator(Config{Calibration: c})
			require.InDelta(t, initialFactors[OpSearch], e.Factor(OpSearch), 1e-12)

			for range 3 * sharedCalibratorCfg.minJobs {
				e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1_000_000}, 20_000_000)
			}
			require.InDelta(t, defaultMaxFactor, e.Factor(OpSearch), 1e-12)
		}
	})
}

func TestEstimatorTenantGuard(t *testing.T) {
	const base = 1_000_000

	tests := []struct {
		name    string
		queries uint64
		jobs    uint64 // jobs of the tenant, spread over the queries
		tenant  bool
	}{
		{name: "no queries", tenant: false},
		{name: "queries without jobs, for example cached ones", queries: 20, tenant: false},
		{name: "enough queries but too few jobs, like a burst of small queries", queries: tenantCalibratorCfg.minQueries, jobs: tenantCalibratorCfg.minQueryJobs - 1, tenant: false},
		{name: "enough jobs but too few queries", queries: tenantCalibratorCfg.minQueries - 1, jobs: tenantCalibratorCfg.minJobs - 1, tenant: false},
		{name: "enough queries and jobs", queries: tenantCalibratorCfg.minQueries, jobs: tenantCalibratorCfg.minQueryJobs, tenant: true},
		{name: "one big query", queries: 1, jobs: tenantCalibratorCfg.minJobs, tenant: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewEstimator(DefaultConfig())
			for q := range tc.queries {
				e.StartQuery("tenant", OpSearch)
				// the jobs are spread over the queries, the remainder goes to the first one
				n := tc.jobs / tc.queries
				if q == 0 {
					n += tc.jobs % tc.queries
				}
				for range n {
					e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: base}, base/5) // reads 20%
				}
			}

			cost := e.Block("tenant", OpSearch, base)
			if !tc.tenant {
				require.Contains(t, []Source{SourceInitial, SourceShared}, cost.Source)
				return
			}
			require.Equal(t, SourceTenant, cost.Source)
			require.Equal(t, uint64(base/5), cost.Estimate)

			// other tenants and ops keep the shared factor
			require.NotEqual(t, SourceTenant, e.Block("other", OpSearch, base).Source)
			require.NotEqual(t, SourceTenant, e.Block("tenant", OpMetrics, base).Source)
		})
	}
}

func TestEstimatorTenantsConvergeToTheirOwnFactors(t *testing.T) {
	const base = 1_000_000
	e := NewEstimator(DefaultConfig())

	for range 20 {
		e.StartQuery("a", OpMetrics)
		e.StartQuery("b", OpMetrics)
		for range 20 {
			e.Observe("a", OpMetrics, Cost{Kind: KindBlock, Base: base}, base/50) // reads 2%
			e.Observe("b", OpMetrics, Cost{Kind: KindBlock, Base: base}, base/5)  // reads 20%
		}
	}

	// the shared factor is the byte weighted mix of both tenants
	require.InDelta(t, 0.11, e.Factor(OpMetrics), 1e-3)

	a := e.Block("a", OpMetrics, base)
	require.Equal(t, SourceTenant, a.Source)
	require.InDelta(t, base/50, a.Estimate, 1)

	b := e.Block("b", OpMetrics, base)
	require.Equal(t, SourceTenant, b.Source)
	require.InDelta(t, base/5, b.Estimate, 1)

	// a new tenant gets the shared factor
	c := e.Block("c", OpMetrics, base)
	require.Equal(t, SourceShared, c.Source)
	require.InDelta(t, e.Factor(OpMetrics)*base, c.Estimate, 1)
}

func TestTenantFactor(t *testing.T) {
	tests := []struct {
		name                 string
		ratio, shared        float64
		minFactor, maxFactor float64
		want                 float64
		wantSource           Source
	}{
		{name: "inside the limits", ratio: 0.2, shared: 0.1, minFactor: 0.001, maxFactor: 10, want: 0.2, wantSource: SourceTenant},
		{name: "on the relative limit", ratio: 2, shared: 0.1, minFactor: 0.001, maxFactor: 10, want: 2, wantSource: SourceTenant},
		{name: "below the shared range", ratio: 0.001, shared: 0.1, minFactor: 0.001, maxFactor: 10, want: 0.01, wantSource: SourceTenantBounded},
		{name: "above the shared range", ratio: 5, shared: 0.1, minFactor: 0.001, maxFactor: 10, want: 2, wantSource: SourceTenantBounded},
		{name: "zero is limited to the shared range", ratio: 0, shared: 0.1, minFactor: 0.001, maxFactor: 10, want: 0.01, wantSource: SourceTenantBounded},
		{name: "above the maximum", ratio: 50, shared: 10, minFactor: 0.001, maxFactor: 10, want: 10, wantSource: SourceTenantBounded},
		{name: "below the minimum", ratio: 0.0001, shared: 0.005, minFactor: 0.001, maxFactor: 10, want: 0.001, wantSource: SourceTenantBounded},
		{
			name:  "trace by id bytes per block",
			ratio: 2 << 20, shared: initialFactors[OpTraceByID],
			minFactor: initialFactors[OpTraceByID] / traceByIDMaxDeviation, maxFactor: initialFactors[OpTraceByID] * traceByIDMaxDeviation,
			want: initialFactors[OpTraceByID] * traceByIDMaxDeviation, wantSource: SourceTenantBounded,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l := opLimits{minFactor: tc.minFactor, maxFactor: tc.maxFactor}
			f, source := l.tenantFactor(tc.ratio, tc.shared)
			require.InDelta(t, tc.want, f, tc.want*1e-12)
			require.Equal(t, tc.wantSource, source)
		})
	}
}

func TestEstimatorObserveWithoutBaseCreatesNoTenant(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	// trace by id queries without blocks still have a block job, it looks into no block
	e.Observe("tenant", OpTraceByID, Cost{Kind: KindBlock}, 1000)
	require.Nil(t, e.tenants.get("tenant"))
}

func TestEstimatorTenantForTraceByID(t *testing.T) {
	e := NewEstimator(DefaultConfig())

	// one query that reads 64 KiB from each of 10 blocks per job
	e.StartQuery("tenant", OpTraceByID)
	for range tenantCalibratorCfg.minJobs {
		e.Observe("tenant", OpTraceByID, Cost{Kind: KindBlock, Base: 10}, 10*64*1024)
	}

	cost := e.Block("tenant", OpTraceByID, 3)
	require.Equal(t, SourceTenant, cost.Source)
	require.Equal(t, uint64(3*64*1024), cost.Estimate)
}

func TestEstimatorCalibrationDisabledHasNoTenants(t *testing.T) {
	e := NewEstimator(Config{Calibration: CalibrationConfig{MinFactor: 0.001, MaxFactor: 10}})
	require.Nil(t, e.tenants)

	for range 10 {
		e.StartQuery("tenant", OpSearch)
		for range 50 {
			e.Observe("tenant", OpSearch, Cost{Kind: KindBlock, Base: 1_000_000}, 500_000)
		}
	}

	require.Equal(t, Cost{Kind: KindBlock, Source: SourceInitial, Base: 1_000_000, Estimate: 100_000}, e.Block("tenant", OpSearch, 1_000_000))
}

func TestEstimatorTenantsConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := NewEstimator(DefaultConfig())

		// the goroutines wake up together after their tenants became idle, so the first query of a round drops the
		// tenants while the other goroutines use them
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				tenant := fmt.Sprintf("tenant-%d", i%4)
				for range 200 {
					time.Sleep(tenantIdleTimeout + tenantCleanupInterval)
					e.StartQuery(tenant, OpSearch)
					for range 5 {
						cost := e.Block(tenant, OpSearch, 1_000_000)
						e.Observe(tenant, OpSearch, cost, 200_000)
					}
				}
			})
		}
		wg.Wait()

		// the next query after all tenants became idle drops them
		time.Sleep(tenantIdleTimeout + tenantCleanupInterval)
		e.StartQuery("other", OpSearch)

		e.tenants.mu.RLock()
		defer e.tenants.mu.RUnlock()
		require.Equal(t, []string{"other"}, slices.Collect(maps.Keys(e.tenants.states)))
	})
}

func BenchmarkEstimatorBlock(b *testing.B) {
	e := NewEstimator(DefaultConfig())

	calibrated := make([]string, 100)
	for i := range calibrated {
		calibrated[i] = fmt.Sprintf("tenant-%d", i)
		e.StartQuery(calibrated[i], OpSearch)
		for range tenantCalibratorCfg.minJobs {
			e.Observe(calibrated[i], OpSearch, Cost{Kind: KindBlock, Base: 1_000_000}, 200_000)
		}
	}
	unknown := []string{"unknown"}

	for name, tenants := range map[string][]string{"tenant factor": calibrated, "shared factor": unknown} {
		b.Run(name, func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					_ = e.Block(tenants[i%len(tenants)], OpSearch, 1_000_000)
					i++
				}
			})
		})
	}
}
