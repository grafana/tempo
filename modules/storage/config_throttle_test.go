package storage

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestConfigDefaultsBlocklistPollThrottle(t *testing.T) {
	cfg := &Config{}
	cfg.RegisterFlagsAndApplyDefaults("", &flag.FlagSet{})

	assert.Equal(t, 3, cfg.Trace.BlocklistPollThrottleMaxRetries)
	assert.Equal(t, time.Second, cfg.Trace.BlocklistPollThrottleMinBackoff)
	assert.Equal(t, 15*time.Second, cfg.Trace.BlocklistPollThrottleMaxBackoff)
	assert.Equal(t, time.Minute, cfg.Trace.BlocklistPollThrottleAttemptTimeout)
}
