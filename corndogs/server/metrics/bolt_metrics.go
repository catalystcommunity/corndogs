package metrics

import (
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	"github.com/prometheus/client_golang/prometheus"
)

type boltCollector struct {
	store *filestore.BoltStore
	desc  map[string]*prometheus.Desc
}

func newBoltCollector(s *filestore.BoltStore) *boltCollector {
	c := &boltCollector{s, map[string]*prometheus.Desc{}}
	for name, help := range map[string]string{
		"free_pages":           "Pages available for reuse.",
		"pending_pages":        "Pages awaiting release.",
		"free_alloc_bytes":     "Bytes in free and pending pages.",
		"freelist_inuse_bytes": "Bytes required to represent the freelist.",
		"write_seconds_total":  "Cumulative bbolt transaction write time.",
		"spill_seconds_total":  "Cumulative bbolt transaction spill time.",
		"file_bytes":           "Logical size of the live bbolt file.",
	} {
		c.desc[name] = prometheus.NewDesc(prometheus.BuildFQName(config.PrometheusNamespace, "bolt", name), help, nil, nil)
	}
	return c
}

func (c *boltCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.desc {
		ch <- d
	}
}

func (c *boltCollector) Collect(ch chan<- prometheus.Metric) {
	stats, size, err := c.store.BoltStats()
	gauge := func(name string, value int64) {
		ch <- prometheus.MustNewConstMetric(c.desc[name], prometheus.GaugeValue, float64(value))
	}
	gauge("free_pages", int64(stats.FreePageN))
	gauge("pending_pages", int64(stats.PendingPageN))
	gauge("free_alloc_bytes", int64(stats.FreeAlloc))
	gauge("freelist_inuse_bytes", int64(stats.FreelistInuse))
	if err == nil {
		gauge("file_bytes", size)
	}
	ch <- prometheus.MustNewConstMetric(c.desc["write_seconds_total"], prometheus.CounterValue, stats.TxStats.GetWriteTime().Seconds())
	ch <- prometheus.MustNewConstMetric(c.desc["spill_seconds_total"], prometheus.CounterValue, stats.TxStats.GetSpillTime().Seconds())
}

func StartBoltMetrics(s *filestore.BoltStore) {
	if s != nil {
		prometheus.MustRegister(newBoltCollector(s), filestore.CommitDuration)
	}
}
