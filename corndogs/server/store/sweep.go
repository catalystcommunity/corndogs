package store

import (
	"fmt"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
)

// The local store evaluates the clock only after the leader accepts the proposal.
type sweepPolicy struct {
	mode string
	skew time.Duration
}

var sweep = sweepPolicy{mode: "client"}

func ConfigureSweep() error {
	mode := config.GetEnvOrDefault("CORNDOGS_SWEEP_CLOCK", "client")
	switch mode {
	case "client", "server", "bounded":
	default:
		return fmt.Errorf("invalid CORNDOGS_SWEEP_CLOCK")
	}
	d, err := time.ParseDuration(config.GetEnvOrDefault("CORNDOGS_SWEEP_MAX_FUTURE_SKEW", "5s"))
	if err != nil || d < 0 {
		return fmt.Errorf("invalid CORNDOGS_SWEEP_MAX_FUTURE_SKEW")
	}
	sweep = sweepPolicy{mode, d}
	return nil
}

func SweepTime(at int64) (int64, error) { return sweep.resolve(at, time.Now()) }

func (p sweepPolicy) resolve(at int64, now time.Time) (int64, error) {
	switch p.mode {
	case "server":
		return now.UnixNano(), nil
	case "bounded":
		if time.Unix(0, at).After(now.Add(p.skew)) {
			return 0, api.NewServiceError(api.CodeInvalidArgument, "at_time exceeds maximum future skew")
		}
	}
	return at, nil
}
