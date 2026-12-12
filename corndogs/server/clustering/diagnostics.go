package clustering

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/csilrpc"
	"github.com/rs/zerolog"
	zlog "github.com/rs/zerolog/log"
)

type PeerStatus struct {
	Admitted   bool     `json:"admitted"`
	AckLSN     uint64   `json:"ack_lsn"`
	Lag        uint64   `json:"lag"`
	LastAckAge *float64 `json:"last_ack_age"` // seconds, nil before the first ack
	Snapshot   string   `json:"snapshot_state"`
	Reason     string   `json:"reason"`
	LastError  string   `json:"last_error"`
}

type transportErrors struct {
	logger  *zerolog.Logger
	mu      sync.Mutex
	counts  map[PeerError]uint64
	lastLog map[PeerError]time.Time
	last    map[string]string
}
type PeerError struct{ Peer, Direction, Reason string }

func (t *TCPTransport) report(peer, direction, reason string, kind int, size int, err error) {
	if _, ok := t.peerAddr[peer]; !ok {
		peer = "unknown"
	}
	var large csilrpc.ErrFrameTooLarge
	if errors.As(err, &large) {
		reason = "frame_too_large"
		size = large.Got
	}
	key := PeerError{peer, direction, reason}
	d := &t.diagnostics
	d.mu.Lock()
	if d.counts == nil {
		d.counts = map[PeerError]uint64{}
		d.lastLog = map[PeerError]time.Time{}
		d.last = map[string]string{}
	}
	d.counts[key]++
	d.last[peer] = err.Error()
	logNow := time.Since(d.lastLog[key]) >= 30*time.Second
	if logNow {
		d.lastLog[key] = time.Now()
	}
	d.mu.Unlock()
	if logNow {
		logger := d.logger
		if logger == nil {
			logger = &zlog.Logger
		}
		logger.Warn().Str("peer", peer).Str("direction", direction).Int("frame_kind", kind).Int("size", size).Str("reason", reason).Err(err).Msg("clustering: peer transport error")
	}
}

func (e *Engine) status(s *Stats) {
	r := e.rep
	live := r.node.LiveFollowers()
	s.CanCommit = s.IsLeader && r.CanCommit()
	s.LiveFollowers = len(live)
	s.Peers = make(map[string]PeerStatus, len(e.settings.Peers))
	s.LogResets = r.logResets
	s.SnapshotBytes = r.snapshotBytes
	s.Snapshots = maps.Clone(r.snapshotCounts)
	s.NoQuorum = e.noQuorum
	s.Refusals = maps.Clone(e.refusals)
	s.LeaderChanges = e.leaderChanges
	var last map[string]string
	if tr, ok := r.tr.(*TCPTransport); ok {
		d := &tr.diagnostics
		d.mu.Lock()
		s.PeerErrors = maps.Clone(d.counts)
		last = maps.Clone(d.last)
		d.mu.Unlock()
	}
	for _, id := range e.settings.Peers {
		if id == r.id {
			continue
		}
		p := PeerStatus{Snapshot: "idle", LastError: last[id]}
		lsn, at, seen := r.node.FollowerAck(id)
		if s.IsLeader {
			p.Admitted = slices.Contains(live, id)
			p.AckLSN = lsn
			if s.AppliedLSN > lsn {
				p.Lag = s.AppliedLSN - lsn
			}
			if seen {
				age := (time.Duration(e.now-at) * e.tickDur).Seconds()
				p.LastAckAge = &age
				if !p.Admitted {
					p.Reason = fmt.Sprintf("no ack since %s", time.Now().Add(-time.Duration(e.now-at)*e.tickDur).UTC().Format(time.RFC3339))
				}
			} else {
				p.Reason = "no ack since election"
			}
		}
		if out := r.outgoing[id]; out != nil {
			p.Snapshot = "sending"
			if out.building != nil {
				p.Snapshot = "compacting"
			}
			p.Reason = "needs snapshot"
		}
		if r.needSnapshot && id == s.LeaderID {
			p.Snapshot = "requested"
			if r.incoming != nil {
				p.Snapshot = "receiving"
			}
			p.Reason = "needs snapshot"
		}
		if err := r.snapshotErrors[id]; err != "" {
			p.LastError = err
			p.Snapshot = "failed"
			p.Reason = "snapshot failed: " + err
		}
		old := e.stats.Peers[id]
		if s.IsLeader && !p.Admitted && (old.Admitted || !e.stats.IsLeader || old.Snapshot != p.Snapshot) {
			zlog.Warn().Str("node", r.id).Str("peer", id).Str("reason", p.Reason).Str("last_error", p.LastError).Msg("clustering: follower not admitted")
		}
		s.Peers[id] = p
	}
	short := s.IsLeader && !s.CanCommit
	if short && (!e.quorumShort || time.Since(e.quorumLogged) >= 30*time.Second) {
		zlog.Warn().Str("node", r.id).Int("ack_count", s.AckCount).Interface("followers", s.Peers).Msg("clustering: no write quorum")
		e.quorumLogged = time.Now()
	} else if e.quorumShort && !short {
		zlog.Info().Str("node", r.id).Str("role", s.Role).Bool("can_commit", s.CanCommit).Interface("followers", s.Peers).Msg("clustering: write quorum state changed")
	}
	e.quorumShort = short
}

func (e *Engine) ServeStatus(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s := e.Stats()
	if err := json.NewEncoder(w).Encode(struct {
		Stats
		Leader string `json:"leader"`
	}{s, s.LeaderID}); err != nil {
		zlog.Warn().Err(err).Msg("clustering: status response failed")
	}
}
