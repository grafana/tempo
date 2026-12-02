package querybudget

import (
	"fmt"
	"slices"
)

var supportedModes = []string{ModeDisabled, ModeDryRun, ModeEnabled}

// ValidateLimits checks the query budget limits of a tenant: the mode must be one of the supported modes, and the
// burst at least the rate.
func ValidateLimits(mode string, rate, burst uint64) error {
	if !slices.Contains(supportedModes, mode) {
		return fmt.Errorf("read.query_budget.mode %q is not valid, valid values: %q", mode, supportedModes)
	}
	if rate > 0 && burst < rate {
		return fmt.Errorf("read.query_budget.burst %d is less than read.query_budget.rate %d", burst, rate)
	}
	return nil
}
