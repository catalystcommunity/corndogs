package store

import (
	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
)

// TimeoutResult keeps optional metric counts out of the RPC response.
type TimeoutResult struct {
	api.CleanUpTimedOutResponse
	Counts map[TimeoutGroup]int64
}

type TimeoutGroup struct {
	Queue, State string
}

func NewTimeoutResult() *TimeoutResult {
	r := &TimeoutResult{}
	if config.PrometheusEnabled && (config.PrometheusTimeoutByQueue || config.PrometheusTimeoutByState) {
		r.Counts = make(map[TimeoutGroup]int64)
	}
	return r
}

func (r *TimeoutResult) Add(queue, state string, count int64) {
	r.TimedOut += count
	if r.Counts == nil {
		return
	}
	var group TimeoutGroup
	if config.PrometheusTimeoutByQueue {
		group.Queue = queue
	}
	if config.PrometheusTimeoutByState {
		group.State = state
	}
	r.Counts[group] += count
}
