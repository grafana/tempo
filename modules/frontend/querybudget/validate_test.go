package querybudget

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateLimits(t *testing.T) {
	tests := []struct {
		name        string
		mode        string
		rate, burst uint64
		expErrText  string
	}{
		{name: "not configured"},
		{name: "dry run without rate", mode: ModeDryRun},
		{name: "enabled without rate and burst", mode: ModeEnabled},
		{name: "enabled", mode: ModeEnabled, rate: 10, burst: 10},
		{name: "enabled with max rate and burst", mode: ModeEnabled, rate: math.MaxUint64, burst: math.MaxUint64},
		{name: "burst without rate", mode: ModeEnabled, burst: math.MaxUint64},
		{name: "disabled is not a mode, the empty string is", mode: "disabled", expErrText: `read.query_budget.mode "disabled" is not valid`},
		{name: "burst below rate", mode: ModeEnabled, rate: 10, burst: 5, expErrText: "read.query_budget.burst 5 is less than read.query_budget.rate 10"},
		{name: "max rate without burst", mode: ModeEnabled, rate: math.MaxUint64, expErrText: "read.query_budget.burst 0 is less than read.query_budget.rate 18446744073709551615"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateLimits(tt.mode, tt.rate, tt.burst)
			if tt.expErrText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.expErrText)
		})
	}
}
