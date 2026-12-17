package store

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSweepClock(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p := sweepPolicy{"bounded", 5 * time.Second}
	bound := now.Add(5 * time.Second).UnixNano()
	for _, at := range []int64{math.MinInt64, 0, bound} {
		actual, err := p.resolve(at, now)
		require.NoError(t, err)
		require.Equal(t, at, actual)
	}
	for _, at := range []int64{bound + 1, math.MaxInt64} {
		_, err := p.resolve(at, now)
		require.Error(t, err)
	}
	t.Setenv("CORNDOGS_SWEEP_CLOCK", "invalid")
	require.Error(t, ConfigureSweep())
	t.Setenv("CORNDOGS_SWEEP_CLOCK", "bounded")
	t.Setenv("CORNDOGS_SWEEP_MAX_FUTURE_SKEW", "-1s")
	require.Error(t, ConfigureSweep())
}
