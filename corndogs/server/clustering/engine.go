package clustering

import (
	"errors"
	"sync"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/logging"
	"github.com/prometheus/client_golang/prometheus"
)

// ErrNotLeader lets the RPC layer return a leader redirect.
var ErrNotLeader = errors.New("not-leader")

// ErrCommitTimeout means that the write was applied on the leader but did not
// reach the required followers in time. Its outcome is uncertain: the write can
// still become durable if a follower later receives it, or be discarded by a
// rollback. A caller must not treat it as proof that nothing changed.
var ErrCommitTimeout = errors.New("clustering: write not committed to quorum in time; outcome uncertain")

// ErrNoQuorum means that the leader rejected the write before it applied it,
// because too few followers are live to commit it. Nothing changed, so the
// caller can retry the same request.
var ErrNoQuorum = errors.New("clustering: no write quorum; write not applied")

// Engine serializes protocol state on one goroutine because Node and Replicator
// are not safe for concurrent use.
type Engine struct {
	quorumShort             bool
	quorumLogged            time.Time
	noQuorum, leaderChanges uint64
	lastLeader              string
	refusals                map[string]uint64
	rep                     *Replicator
	settings                Settings
	tickDur                 time.Duration

	legacy    chan legacyInstall
	frames    chan Frame
	proposals chan proposal
	stop      chan struct{}
	stopped   chan struct{}

	// commitWaiters: leader-side client writes blocked until their LSN reaches the
	// semi-sync commit point.
	waiters []commitWaiter
	now     int64

	// A new leader needs time to receive the first follower acknowledgements.
	waitForAcksUntil int64
	wasLeader        bool

	// The RPC and metrics goroutines read these snapshots.
	mu    sync.RWMutex
	topo  Topology
	stats Stats

	// watch subscribers get signaled on any topology change.
	watchers map[chan struct{}]struct{}
}

type proposal struct {
	fn   func() error // performs the store write on the engine goroutine
	lsn0 uint64       // filled in-loop
	done chan error
}

// ProposalDepth counts queued requests, excluding requests waiting for quorum.
func (e *Engine) ProposalDepth() int { return len(e.proposals) }

var QuorumWait = prometheus.NewHistogram(prometheus.HistogramOpts{
	Namespace: config.PrometheusNamespace, Name: "cluster_quorum_wait_duration_seconds",
	Help:    "Time from local proposal completion to quorum, timeout or leadership loss.",
	Buckets: prometheus.ExponentialBuckets(.00005, 2, 21),
})

func (w commitWaiter) finish(err error) {
	if !w.start.IsZero() {
		QuorumWait.Observe(time.Since(w.start).Seconds())
	}
	w.done <- err
}

type commitWaiter struct {
	start    time.Time
	lsn      uint64
	deadline int64
	done     chan error
}

// Topology is the cluster view: the current leader id and the epoch that stamps
// it. The leader's client RPC address is filled in by the transport (which learns
// peer RPC URLs) when it pushes this to a client.
type Topology struct {
	Epoch    uint64 `json:"epoch"`
	LeaderID string `json:"leader_id"`
}

func NewEngine(rep *Replicator, settings Settings, tickDur time.Duration) *Engine {
	if tickDur <= 0 {
		tickDur = 100 * time.Millisecond
	}
	return &Engine{
		rep:       rep,
		refusals:  map[string]uint64{},
		settings:  settings,
		tickDur:   tickDur,
		legacy:    make(chan legacyInstall),
		frames:    make(chan Frame, 1024),
		proposals: make(chan proposal, 256),
		stop:      make(chan struct{}),
		stopped:   make(chan struct{}),
		watchers:  map[chan struct{}]struct{}{},
	}
}

// Deliver hands an inbound frame to the engine (called by the network receiver).
// A full inbound queue applies backpressure to the TCP reader.
func (e *Engine) Deliver(f Frame) {
	select {
	case e.frames <- f:
	case <-e.stop:
	}
}

// Run drives the engine until Stop. It is the only goroutine that touches the
// Replicator.
func (e *Engine) Run() {
	defer logging.LogPanic()
	defer close(e.stopped)
	defer e.rep.closeSnapshots()
	ticker := time.NewTicker(e.tickDur)
	defer ticker.Stop()
	e.publishTopology()
	e.refreshStats()
	for {
		proposals := e.proposals
		// Let the first acknowledgements establish a shared history before a
		// new leader assigns a history tag to any client write.
		if e.rep.IsLeader() && !e.rep.CanCommit() && e.now < e.waitForAcksUntil {
			proposals = nil
		}
		select {
		case <-e.stop:
			e.failAllWaiters(ErrCommitTimeout)
			return
		case req := <-e.legacy:
			e.rep.restoreLegacy(req.from, req.src, req.lsn, req.epoch)
			close(req.done)
			e.afterStep()
		case f := <-e.frames:
			e.rep.Recv(e.now, f)
			e.afterStep()
		case p := <-proposals:
			e.handleProposal(p)
			e.afterStep()
		case <-ticker.C:
			e.now++
			e.rep.Tick(e.now)
			e.afterStep()
		}
	}
}

// Stop shuts the engine down and waits for the loop to exit.
func (e *Engine) Stop() {
	select {
	case <-e.stop:
	default:
		close(e.stop)
	}
	<-e.stopped
}

func (e *Engine) handleProposal(p proposal) {
	if !e.rep.IsLeader() {
		e.refusals["not_leader"]++
		p.done <- ErrNotLeader
		return
	}
	if !e.rep.CanCommit() {
		// Reject before the local write so that the client can safely retry it.
		e.noQuorum++
		e.refusals["no_quorum"]++
		p.done <- ErrNoQuorum
		return
	}
	before := e.rep.LastLSN()
	if err := p.fn(); err != nil {
		p.done <- err
		return
	}
	lsn := e.rep.LastLSN()
	if lsn == before && e.rep.Committed(lsn) {
		// An empty claim or a leader read has no write to replicate.
		p.done <- nil
		return
	}
	// A proposal without its own write (a replayed receipt or a leader read)
	// can report data that an earlier write applied but has not committed yet.
	// It waits for that write, so the caller never sees an uncommitted result.
	var start time.Time
	if config.PrometheusEnabled {
		start = time.Now()
	}
	e.waiters = append(e.waiters, commitWaiter{
		start:    start,
		lsn:      lsn,
		deadline: e.now + e.commitTimeoutTicks(),
		done:     p.done,
	})
}

// commitTimeoutTicks bounds how long a write waits for quorum before failing — a
// few failure-timeouts, long enough to ride out a normal election but short enough
// that a partitioned minority write returns an error rather than hanging.
func (e *Engine) commitTimeoutTicks() int64 {
	return 3 * e.settings.Election.FailureTimeout
}

// afterStep releases any commit waiters the latest step satisfied (or timed out)
// and republishes topology if it changed.
func (e *Engine) afterStep() {
	// Track the leader-role edge so proposals can wait for the first acks from
	// the moment this node becomes leader.
	if isLeader := e.rep.IsLeader(); isLeader && !e.wasLeader {
		e.waitForAcksUntil = e.now + e.settings.Election.FailureTimeout
		e.wasLeader = true
	} else if !isLeader {
		e.wasLeader = false
	}

	if e.rep.CanCommit() {
		e.waitForAcksUntil = 0
	}
	committed := e.rep.CommittedLSN()
	kept := e.waiters[:0]
	for _, w := range e.waiters {
		switch {
		case e.rep.IsLeader() && committed >= w.lsn:
			w.finish(nil)
		case e.now >= w.deadline || !e.rep.IsLeader():
			// Timed out, or we lost leadership before committing → the client must
			// retry (against the new leader).
			e.refusals["commit_timeout"]++
			w.finish(ErrCommitTimeout)
		default:
			kept = append(kept, w)
		}
	}
	e.waiters = kept
	e.publishTopology()
	e.refreshStats()
}

func (e *Engine) failAllWaiters(err error) {
	for _, w := range e.waiters {
		w.finish(err)
	}
	e.waiters = nil
}

// Propose runs a store write through the engine goroutine and blocks until it is
// committed to the semi-sync quorum, returns ErrNotLeader, or times out. fn is the
// actual store operation (it executes on the engine goroutine, so its replication
// capture is race-free).
func (e *Engine) Propose(fn func() error) error {
	done := make(chan error, 1)
	select {
	case e.proposals <- proposal{fn: fn, done: done}:
	case <-e.stop:
		return ErrNoQuorum // the engine stopped before it received the write
	}
	select {
	case err := <-done:
		return err
	case <-e.stopped:
		select {
		case err := <-done:
			return err
		default:
			return ErrNoQuorum
		}
	}
}

// --- topology (read off-goroutine by the RPC/watch layer) ------------------

func (e *Engine) publishTopology() {
	leaderID, epoch := e.rep.Node().Leader()
	topo := Topology{Epoch: epoch, LeaderID: leaderID}
	e.mu.Lock()
	if leaderID != "" && leaderID != e.lastLeader {
		if e.lastLeader != "" {
			e.leaderChanges++
		}
		e.lastLeader = leaderID
	}
	changed := topo.Epoch != e.topo.Epoch || topo.LeaderID != e.topo.LeaderID
	e.topo = topo
	if changed {
		for ch := range e.watchers {
			close(ch)
		}
		e.watchers = map[chan struct{}]struct{}{}
	}
	e.mu.Unlock()
}

// Topology returns the current cluster view.
func (e *Engine) Topology() Topology {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.topo
}

// IsLeader reports whether this node currently leads (safe to call off-goroutine;
// derived from the published topology).
func (e *Engine) IsLeader() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.topo.LeaderID == e.settings.NodeID
}

// WatchTopology returns a channel that closes when the topology (leader/epoch)
// next changes — the long-poll primitive behind the client's "leader changed"
// notification. The caller selects on it plus its own timeout.
func (e *Engine) WatchTopology() <-chan struct{} {
	ch := make(chan struct{})
	e.mu.Lock()
	e.watchers[ch] = struct{}{}
	e.mu.Unlock()
	return ch
}

// Stats is a point-in-time snapshot of this node's cluster state for operators /
// metrics. It is captured on the engine goroutine (via a proposal-style hop) so it
// reads the protocol state without a data race.
type Stats struct {
	CanCommit                                         bool                  `json:"can_commit"`
	LiveFollowers                                     int                   `json:"live_followers"`
	Peers                                             map[string]PeerStatus `json:"peers"`
	NoQuorum, LogResets, SnapshotBytes, LeaderChanges uint64                `json:"-"`
	Snapshots, Refusals                               map[string]uint64     `json:"-"`
	PeerErrors                                        map[PeerError]uint64  `json:"-"`

	NodeID       string `json:"node_id"`
	Role         string `json:"role"`
	IsLeader     bool   `json:"is_leader"`
	Epoch        uint64 `json:"epoch"`
	LeaderID     string `json:"leader_id"`
	AppliedLSN   uint64 `json:"applied_lsn"`
	CommittedLSN uint64 `json:"committed_lsn"`
	AckCount     int    `json:"ack_count"`
}

// Stats returns the latest snapshot, refreshed on the engine goroutine after every
// step (so it never races the protocol state).
func (e *Engine) Stats() Stats {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.stats
}

// refreshStats runs on the engine goroutine (from afterStep) and stores a race-free
// snapshot for off-goroutine readers.
func (e *Engine) refreshStats() {
	s := Stats{
		NodeID:       e.settings.NodeID,
		Role:         e.rep.Node().Role().String(),
		IsLeader:     e.rep.IsLeader(),
		Epoch:        e.rep.Node().Epoch(),
		LeaderID:     e.rep.Node().LeaderID(),
		AppliedLSN:   e.rep.LastLSN(),
		CommittedLSN: e.rep.CommittedLSN(),
		AckCount:     e.settings.DurabilityAckCount(),
	}
	e.status(&s)
	e.mu.Lock()
	e.stats = s
	e.mu.Unlock()
}
