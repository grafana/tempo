package work

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb/backend"
)

func TestBlockGate(t *testing.T) {
	const tenant = "tenant-a"
	day := func(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }
	window := func(from, to int) (int64, int64) { return day(from).UnixNano(), day(to).UnixNano() }

	inside := &backend.BlockMeta{StartTime: day(14), EndTime: day(16)}
	outside := &backend.BlockMeta{StartTime: day(1), EndTime: day(3)}
	noTimes := &backend.BlockMeta{} // what a block completed from a replayed WAL carries

	start, end := window(10, 20)
	cases := []struct {
		name  string
		batch *tempopb.RedactionBatch
		// want maps a block to whether the gate holds it back; nil means no gate at all.
		want map[*backend.BlockMeta]bool
	}{
		{
			name:  "windowed apply batch gates blocks overlapping the window",
			batch: &tempopb.RedactionBatch{TenantId: tenant, StartTimeUnixNano: start, EndTimeUnixNano: end},
			want:  map[*backend.BlockMeta]bool{inside: true, outside: false, noTimes: true},
		},
		{
			name:  "apply batch without a window gates every block",
			batch: &tempopb.RedactionBatch{TenantId: tenant},
			want:  map[*backend.BlockMeta]bool{inside: true, outside: true, noTimes: true},
		},
		{
			name:  "dry-run batch gates nothing",
			batch: &tempopb.RedactionBatch{TenantId: tenant, Mode: tempopb.RedactionMode_REDACTION_MODE_DRY_RUN, StartTimeUnixNano: start, EndTimeUnixNano: end},
		},
		{name: "no batch gates nothing"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := New(Config{}).(*Work)
			if tc.batch != nil {
				require.NoError(t, w.AddBatch(tc.batch))
			}

			gate := w.BlockGate(tenant)
			if tc.want == nil {
				require.Nil(t, gate)
				require.False(t, w.TenantPending(tenant))
				return
			}
			require.NotNil(t, gate)
			require.True(t, w.TenantPending(tenant), "a gate exists exactly when TenantPending is true")
			for meta, held := range tc.want {
				require.Equal(t, held, gate(meta))
			}
		})
	}

	t.Run("another tenant's batch does not gate", func(t *testing.T) {
		w := New(Config{}).(*Work)
		require.NoError(t, w.AddBatch(&tempopb.RedactionBatch{TenantId: "other"}))
		require.Nil(t, w.BlockGate(tenant))
	})

	t.Run("gate survives its batch being removed", func(t *testing.T) {
		w := New(Config{}).(*Work)
		require.NoError(t, w.AddBatch(&tempopb.RedactionBatch{TenantId: tenant, StartTimeUnixNano: start, EndTimeUnixNano: end}))
		gate := w.BlockGate(tenant)
		w.RemoveBatch(tenant)
		require.True(t, gate(inside), "a gate is a point-in-time snapshot of the window")
		require.Nil(t, w.BlockGate(tenant))
	})
}

func TestBatchSkipsJob(t *testing.T) {
	w := New(Config{}).(*Work)
	require.NoError(t, w.AddBatch(&tempopb.RedactionBatch{TenantId: "tenant-a", SkippedCompactionJobIds: []string{"j1"}}))

	require.True(t, w.BatchSkipsJob("tenant-a", "j1"))
	require.False(t, w.BatchSkipsJob("tenant-a", "j2"))
	require.False(t, w.BatchSkipsJob("tenant-b", "j1"), "a different tenant's batch does not skip it")

	w.RemoveBatch("tenant-a")
	require.False(t, w.BatchSkipsJob("tenant-a", "j1"), "no batch, nothing skipped")
}
