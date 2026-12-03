package work

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/tempodb"
)

func TestTenantPendingWindow(t *testing.T) {
	const tenant = "tenant-a"

	cases := []struct {
		name        string
		batch       *tempopb.RedactionBatch
		wantWindow  tempodb.RedactionWindow
		wantPending bool
	}{
		{
			name:        "apply batch with a window returns it",
			batch:       &tempopb.RedactionBatch{TenantId: tenant, StartTimeUnixNano: 100, EndTimeUnixNano: 200},
			wantWindow:  tempodb.RedactionWindow{StartNano: 100, EndNano: 200},
			wantPending: true,
		},
		{
			name:        "apply batch without a window returns the zero window",
			batch:       &tempopb.RedactionBatch{TenantId: tenant},
			wantPending: true,
		},
		{
			name:  "dry-run batch with a window gates nothing",
			batch: &tempopb.RedactionBatch{TenantId: tenant, Mode: tempopb.RedactionMode_REDACTION_MODE_DRY_RUN, StartTimeUnixNano: 100, EndTimeUnixNano: 200},
		},
		{
			name: "no batch",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := New(Config{}).(*Work)
			if tc.batch != nil {
				require.NoError(t, w.AddBatch(tc.batch))
			}

			window, pending := w.TenantPendingWindow(tenant)
			require.Equal(t, tc.wantWindow, window)
			require.Equal(t, tc.wantPending, pending)
			require.Equal(t, w.TenantPending(tenant), pending, "must agree with TenantPending")
		})
	}

	t.Run("another tenant's batch is not pending", func(t *testing.T) {
		w := New(Config{}).(*Work)
		require.NoError(t, w.AddBatch(&tempopb.RedactionBatch{TenantId: "other", StartTimeUnixNano: 1, EndTimeUnixNano: 2}))
		_, pending := w.TenantPendingWindow(tenant)
		require.False(t, pending)
	})
}
