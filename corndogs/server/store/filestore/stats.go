package filestore

import (
	"os"
	"path/filepath"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/prometheus/client_golang/prometheus"
	bolt "go.etcd.io/bbolt"
)

var CommitDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
	Namespace: config.PrometheusNamespace, Name: "bolt_commit_duration_seconds",
	Help:    "Time to commit a successful file store transaction after its callback returns.",
	Buckets: prometheus.ExponentialBuckets(.00005, 2, 19),
})

func update(db *bolt.DB, fn func(*bolt.Tx) error) error {
	if !config.PrometheusEnabled {
		return db.Update(fn)
	}
	var start time.Time
	err := db.Update(func(tx *bolt.Tx) error {
		if err := fn(tx); err != nil {
			return err
		}
		start = time.Now()
		return nil
	})
	if err == nil {
		CommitDuration.Observe(time.Since(start).Seconds())
	}
	return err
}

// BoltStats holds the handle lock across both reads during snapshot replacement.
func (s *BoltStore) BoltStats() (bolt.Stats, int64, error) {
	s.dbMu.RLock()
	defer s.dbMu.RUnlock()
	stats := s.db.Stats()
	info, err := os.Stat(filepath.Join(s.cfg.DataDir, "corndogs.bolt"))
	if err != nil {
		return stats, 0, err
	}
	return stats, info.Size(), nil
}
