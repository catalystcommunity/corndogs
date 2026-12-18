package metrics

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func TestBoltCollector(t *testing.T) {
	dir := t.TempDir()
	s := filestore.NewBoltStore(filestore.Config{DataDir: dir, AuditDir: dir, Sync: filestore.SyncAlways, CompactOnStartup: true})
	closeStore, err := s.Initialize()
	require.NoError(t, err)
	defer closeStore()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(newBoltCollector(s))
	families, err := reg.Gather()
	require.NoError(t, err)
	values := map[string]float64{}
	for _, f := range families {
		m := f.Metric[0]
		values[f.GetName()] = m.GetGauge().GetValue() + m.GetCounter().GetValue()
	}
	for _, name := range []string{"file_bytes", "free_pages", "pending_pages", "free_alloc_bytes", "freelist_inuse_bytes", "write_seconds_total", "spill_seconds_total"} {
		require.Contains(t, values, prometheus.BuildFQName(config.PrometheusNamespace, "bolt", name))
	}
	info, err := os.Stat(filepath.Join(dir, "corndogs.bolt"))
	require.NoError(t, err)
	require.Equal(t, float64(info.Size()), values[prometheus.BuildFQName(config.PrometheusNamespace, "bolt", "file_bytes")])
}
