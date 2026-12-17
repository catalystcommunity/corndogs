package implementations

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/metrics"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/postgresstore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestTimeoutMetrics(t *testing.T) {
	t.Run("bolt", func(t *testing.T) {
		s := filestore.NewBoltStore(filestore.Config{DataDir: t.TempDir(), Sync: filestore.SyncAlways})
		closeStore, err := s.Initialize()
		require.NoError(t, err)
		t.Cleanup(closeStore)
		checkTimeoutMetrics(t, s)
		checkSweepClock(t, s)
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("CORNDOGS_TEST_POSTGRES") != "1" {
			t.Skip("set CORNDOGS_TEST_POSTGRES=1 with a test database")
		}
		s := postgresstore.PostgresStore{}
		closeStore, err := s.Initialize()
		require.NoError(t, err)
		t.Cleanup(closeStore)
		// Isolate all-queue sweeps from concurrent integration tests.
		db := postgresstore.DB
		tx := db.Begin()
		require.NoError(t, tx.Error)
		t.Cleanup(func() { tx.Rollback(); postgresstore.DB = db })
		require.NoError(t, tx.Exec("CREATE TEMP TABLE tasks (LIKE public.tasks INCLUDING ALL)").Error)
		postgresstore.DB = tx
		checkTimeoutMetrics(t, s)
		checkSweepClock(t, s)
	})
}

func checkTimeoutMetrics(t *testing.T, s store.Store) {
	oldStore, oldRegistry := store.AppStore, prometheus.DefaultRegisterer
	enabled, queue, state := config.PrometheusEnabled, config.PrometheusTimeoutByQueue, config.PrometheusTimeoutByState
	t.Cleanup(func() {
		store.AppStore, prometheus.DefaultRegisterer = oldStore, oldRegistry
		config.PrometheusEnabled, config.PrometheusTimeoutByQueue, config.PrometheusTimeoutByState = enabled, queue, state
	})
	store.AppStore = s
	config.PrometheusEnabled = true
	for _, tc := range []struct {
		name         string
		queue, state bool
		want         map[string]float64
	}{
		{"default", false, false, map[string]float64{"": 4}},
		{"queue", true, false, map[string]float64{"queue=a": 2, "queue=b": 2}},
		{"state", false, true, map[string]float64{"current_state=leased": 3, "current_state=backoff": 1}},
		{"both", true, true, map[string]float64{"current_state=leased queue=a": 2, "current_state=leased queue=b": 1, "current_state=backoff queue=b": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config.PrometheusTimeoutByQueue, config.PrometheusTimeoutByState = tc.queue, tc.state
			registry := prometheus.NewRegistry()
			prometheus.DefaultRegisterer = registry
			metrics.InitializeMetrics()
			ctx := context.Background()
			for _, group := range []store.TimeoutGroup{
				{Queue: "a", State: "leased"},
				{Queue: "a", State: "leased"},
				{Queue: "b", State: "leased"},
				{Queue: "b", State: "backoff"},
			} {
				_, err := s.SubmitTask(ctx, &api.SubmitTaskRequest{Queue: group.Queue, CurrentState: group.State, AutoTargetState: "ready", Timeout: 1})
				require.NoError(t, err)
			}
			server := &V1Alpha1Server{}
			for i, want := range []int64{4, 0} {
				resp, err := server.CleanUpTimedOut(ctx, api.CleanUpTimedOutRequest{AtTime: time.Now().Add(time.Hour).UnixNano()})
				require.NoError(t, err)
				require.Equal(t, want, resp.TimedOut)
				calls, tasks := readTimeoutMetrics(t, registry)
				require.Equal(t, float64(i+1), calls)
				require.Equal(t, tc.want, tasks)
			}
		})
	}
}

func readTimeoutMetrics(t *testing.T, registry *prometheus.Registry) (float64, map[string]float64) {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	tasks := map[string]float64{}
	var calls float64
	for _, family := range families {
		switch family.GetName() {
		case config.PrometheusNamespace + "_cleanup_timed_out_calls_total":
			require.Len(t, family.Metric, 1)
			require.Empty(t, family.Metric[0].Label)
			calls = family.Metric[0].GetCounter().GetValue()
		case config.PrometheusNamespace + "_timed_out_tasks_total":
			require.Equal(t, "The total tasks that have been timed out", family.GetHelp())
			for _, m := range family.Metric {
				var labels []string
				for _, l := range m.Label {
					labels = append(labels, l.GetName()+"="+l.GetValue())
				}
				tasks[strings.Join(labels, " ")] = m.GetCounter().GetValue()
			}
		}
	}
	return calls, tasks
}

func checkSweepClock(t *testing.T, s store.Store) {
	t.Run("clock", func(t *testing.T) {
		defer func() { require.NoError(t, store.ConfigureSweep()) }()
		for _, mode := range []string{"server", "bounded", "client"} {
			t.Run(mode, func(t *testing.T) {
				t.Setenv("CORNDOGS_SWEEP_CLOCK", mode)
				require.NoError(t, store.ConfigureSweep())
				ctx := context.Background()
				_, err := s.SubmitTask(ctx, &api.SubmitTaskRequest{Queue: mode, CurrentState: "leased", AutoTargetState: "ready", Timeout: 3600})
				require.NoError(t, err)
				out, err := s.CleanUpTimedOut(ctx, &api.CleanUpTimedOutRequest{Queue: mode, AtTime: time.Now().Add(2 * time.Hour).UnixNano()})
				switch mode {
				case "bounded":
					require.Error(t, err)
				case "server":
					require.NoError(t, err)
					require.Zero(t, out.TimedOut)
				case "client":
					require.NoError(t, err)
					require.Equal(t, int64(1), out.TimedOut)
				}
			})
		}
	})
}
