package jobcost

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCalibratorDecaysPerQuery(t *testing.T) {
	tests := []struct {
		name string
		cfg  *calibratorCfg
		// queries after which the ratio follows the new jobs
		followQueries int
	}{
		{name: "shared", cfg: &sharedCalibratorCfg, followQueries: 10_000},
		{name: "tenant", cfg: &tenantCalibratorCfg, followQueries: 100},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := &calibrator{cfg: tc.cfg}

			c.startQuery()
			for range 1000 {
				c.observe(100, 10)
			}
			// the jobs of one query don't decay each other
			require.InDelta(t, 1000*10.0, c.sumActual, 1e-9)
			require.InDelta(t, 1000*100.0, c.sumBase, 1e-9)

			// the next query decays all of them once
			c.startQuery()
			require.InDelta(t, tc.cfg.queryDecay*1000*10, c.sumActual, 1e-9)
			require.InDelta(t, tc.cfg.queryDecay*1000*100, c.sumBase, 1e-9)
			require.Equal(t, uint64(2), c.queries)
			require.Equal(t, uint64(1000), c.jobs)

			// decay doesn't change the ratio, jobs without base are ignored
			ratio, ok := c.ratio()
			require.True(t, ok)
			require.InDelta(t, 0.1, ratio, 1e-12)
			c.observe(0, 1000)
			require.Equal(t, uint64(1000), c.jobs)

			// the calibrator follows the recent queries
			for range tc.followQueries {
				c.startQuery()
				c.observe(100_000, 50_000)
			}
			ratio, _ = c.ratio()
			require.InDelta(t, 0.5, ratio, 1e-3)
		})
	}
}

func TestTenantsCalibratorCleanup(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	now := start
	ts := newTenantsCalibrator()
	ts.now = func() time.Time { return now }

	ts.startQuery("idle", OpSearch)
	require.NotNil(t, ts.get("idle"))

	// within the idle timeout the tenant is kept
	now = start.Add(tenantIdleTimeout)
	ts.startQuery("active", OpSearch)
	require.NotNil(t, ts.get("idle"))

	// past the timeout it is dropped, but only after the cleanup interval since the last cleanup
	now = now.Add(tenantCleanupInterval - time.Second)
	ts.startQuery("active", OpSearch)
	require.NotNil(t, ts.get("idle"))

	now = now.Add(time.Second)
	ts.startQuery("active", OpSearch)
	require.Nil(t, ts.get("idle"))
	require.NotNil(t, ts.get("active"))

	// jobs of a dropped tenant that complete later create it again
	ts.observe("idle", OpSearch, 100, 10)
	require.NotNil(t, ts.get("idle"))
	require.Equal(t, uint64(1), ts.get("idle").ops[OpSearch].jobs)
}

func TestTenantsCalibratorMaxTenants(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	ts := newTenantsCalibrator()
	ts.now = func() time.Time { return now }
	ts.maxTenants = 2

	start := func(tenant string) {
		now = now.Add(time.Second)
		ts.startQuery(tenant, OpSearch)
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
