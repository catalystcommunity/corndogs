package metrics

import (
	"context"
	"net/http"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/logging"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"
)

var TasksTotal prometheus.Counter
var CompletedTasksTotal prometheus.Counter
var CanceledTasksTotal prometheus.Counter
var TimedOutTasksTotal *prometheus.CounterVec
var CleanupTimedOutCallsTotal prometheus.Counter
var TasksInQueue *prometheus.GaugeVec

// StartMetricsEndpoint registers /metrics on the default mux and serves it (with
// anything else on the default mux, e.g. /healthz) on addr.
func StartMetricsEndpoint(addr string) {
	http.Handle("/metrics", promhttp.Handler())
	go func() {
		defer logging.LogPanic()
		if err := http.ListenAndServe(addr, nil); err != nil {
			log.Error().Err(err).Msg("ops HTTP listener stopped")
		}
	}()
}

func InitializeMetrics() {
	TasksTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "tasks_total",
		Help:      "The total tasks that have ever been in the system",
	})
	CompletedTasksTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "completed_tasks_total",
		Help:      "The total tasks that have been completed",
	})
	CanceledTasksTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "canceled_tasks_total",
		Help:      "The total tasks that have been canceled",
	})
	CleanupTimedOutCallsTotal = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "cleanup_timed_out_calls_total",
		Help:      "The total number of successful CleanUpTimedOut calls",
	})
	var labels []string
	if config.PrometheusTimeoutByQueue {
		labels = append(labels, "queue")
	}
	if config.PrometheusTimeoutByState {
		labels = append(labels, "current_state")
	}
	TimedOutTasksTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "timed_out_tasks_total",
		Help:      "The total tasks that have been timed out",
	}, labels)
	if len(labels) == 0 {
		TimedOutTasksTotal.WithLabelValues()
	}

	TasksInQueue = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: config.PrometheusNamespace,
		Name:      "tasks_in_queue",
		Help:      "The total tasks that are currently in the queue",
	}, []string{"queue", "current_state"})
	initResilienceMetrics()
}

// RecordTimeouts counts a successful sweep, including an empty sweep.
func RecordTimeouts(result *store.TimeoutResult) {
	CleanupTimedOutCallsTotal.Inc()
	if result.Counts == nil {
		TimedOutTasksTotal.WithLabelValues().Add(float64(result.TimedOut))
		return
	}
	for group, count := range result.Counts {
		labels := prometheus.Labels{}
		if config.PrometheusTimeoutByQueue {
			labels["queue"] = group.Queue
		}
		if config.PrometheusTimeoutByState {
			labels["current_state"] = group.State
		}
		TimedOutTasksTotal.With(labels).Add(float64(count))
	}
}

// StartQueueSizeMetric starts a goroutine that will periodically query the
// database for the number of tasks in each queue and in each state, and update
// the tasks_in_queue metric
func StartQueueSizeMetric(interval time.Duration, queryTimeout time.Duration) {
	go func() {
		defer logging.LogPanic()

		ticker := time.NewTicker(interval)
		for range ticker.C {
			response, err := getQueueAndStateCounts(queryTimeout)
			if err != nil {
				log.Err(err).Msg("failed to get queue and state counts for metrics")
				continue
			}

			for queue, stateCounts := range response.QueueAndStateCounts {
				for state, count := range stateCounts.StateCounts {
					TasksInQueue.With(prometheus.Labels{
						"queue":         queue,
						"current_state": state,
					}).Set(float64(count))
				}
			}
		}
	}()
}

func getQueueAndStateCounts(timeout time.Duration) (*api.GetQueueAndStateCountsResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return store.AppStore.GetQueueAndStateCounts(ctx, &api.GetQueueAndStateCountsRequest{})
}
