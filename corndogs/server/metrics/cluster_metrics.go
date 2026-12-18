package metrics

import (
	"github.com/CatalystCommunity/corndogs/corndogs/server/clustering"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/prometheus/client_golang/prometheus"
)

type clusterCollector struct {
	engine *clustering.Engine
	desc   map[string]*prometheus.Desc
}

func newClusterCollector(engine *clustering.Engine) *clusterCollector {
	c := &clusterCollector{engine: engine, desc: map[string]*prometheus.Desc{}}
	add := func(name, help string, extra ...string) {
		labels := append([]string{"node_id"}, extra...)
		c.desc[name] = prometheus.NewDesc(prometheus.BuildFQName(config.PrometheusNamespace, "cluster", name), help, labels, nil)
	}
	add("proposal_queue_depth", "Pending proposals in the engine input queue.")
	add("is_leader", "1 when this node leads.")
	add("epoch", "Current election term.")
	add("applied_lsn", "Last local replication position.")
	add("committed_lsn", "Last replication position acknowledged by the write quorum.")
	add("ack_count", "Number of follower acknowledgements required.")
	add("leader_changes_total", "Changes of leader observed after the first election.")
	add("can_commit", "1 when the leader has a write quorum.")
	add("live_followers", "Number of admitted live followers.")
	add("follower_lag", "Batches between the leader and the last admitted acknowledgement.", "peer")
	add("follower_admitted", "1 when the peer counts toward the write quorum.", "peer", "reason")
	add("no_quorum_total", "Writes refused before application because the leader had no quorum.")
	add("write_refusals_total", "Client refusals by cause.", "reason")
	add("snapshot_total", "Completed or failed snapshot transfers.", "result")
	add("snapshot_bytes", "Total snapshot chunk bytes sent or received.")
	add("log_resets_total", "Replication log resets.")
	add("peer_send_errors_total", "Failed peer sends by cause.", "peer", "reason")
	add("peer_receive_errors_total", "Failed peer receives by cause.", "peer", "reason")
	add("send_queue_drops_total", "Frames dropped at a peer send queue.", "peer")
	return c
}

func (c *clusterCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range c.desc {
		ch <- d
	}
}
func (c *clusterCollector) Collect(ch chan<- prometheus.Metric) {
	s := c.engine.Stats()
	emit := func(name string, typ prometheus.ValueType, v uint64, extra ...string) {
		ch <- prometheus.MustNewConstMetric(c.desc[name], typ, float64(v), append([]string{s.NodeID}, extra...)...)
	}
	const gauge = prometheus.GaugeValue
	const counter = prometheus.CounterValue
	emit("proposal_queue_depth", gauge, uint64(c.engine.ProposalDepth()))
	emit("is_leader", gauge, boolValue(s.IsLeader))
	emit("can_commit", gauge, boolValue(s.CanCommit))
	emit("epoch", gauge, s.Epoch)
	emit("applied_lsn", gauge, s.AppliedLSN)
	emit("committed_lsn", gauge, s.CommittedLSN)
	emit("ack_count", gauge, uint64(s.AckCount))
	emit("live_followers", gauge, uint64(s.LiveFollowers))
	emit("leader_changes_total", counter, s.LeaderChanges)
	emit("no_quorum_total", counter, s.NoQuorum)
	emit("log_resets_total", counter, s.LogResets)
	emit("snapshot_bytes", counter, s.SnapshotBytes)
	for _, result := range []string{"sent", "received", "failed"} {
		emit("snapshot_total", counter, s.Snapshots[result], result)
	}
	for reason, n := range s.Refusals {
		emit("write_refusals_total", counter, n, reason)
	}
	for id, p := range s.Peers {
		emit("follower_lag", gauge, p.Lag, id)
		reason := p.Snapshot
		if reason == "idle" {
			reason = "no_ack"
			if p.Admitted {
				reason = "admitted"
			}
		}
		emit("follower_admitted", gauge, boolValue(p.Admitted), id, reason)
		emit("send_queue_drops_total", counter, s.PeerErrors[clustering.PeerError{Peer: id, Direction: "send", Reason: "queue_full"}]+s.PeerErrors[clustering.PeerError{Peer: id, Direction: "send", Reason: "no_queue"}], id)
	}
	for key, n := range s.PeerErrors {
		emit("peer_"+key.Direction+"_errors_total", counter, n, key.Peer, key.Reason)
	}
}

func boolValue(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// StartClusterMetrics registers a collector that reads one consistent engine
// view per scrape. Counters include events that occurred between scrapes.
func StartClusterMetrics(engine *clustering.Engine) {
	prometheus.MustRegister(newClusterCollector(engine), clustering.QuorumWait)
}
