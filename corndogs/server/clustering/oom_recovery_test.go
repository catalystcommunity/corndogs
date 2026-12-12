package clustering

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/cluster"
	"github.com/CatalystCommunity/corndogs/corndogs/server/csilrpc"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestRestartRepairsCommitAppendGap(t *testing.T) {
	for _, mode := range []string{"leader", "follower", "all-torn"} {
		t.Run(mode, func(t *testing.T) {
			n := newReplNet(t, 3, 1)
			l := n.requireLeader(50)
			n.run(12)
			first := n.submit(l, "acknowledged before crash")
			n.requireCommitted(l, first, 15)
			n.run(12)
			f := n.ids[(slices.Index(n.ids, l)+1)%3]
			ids := []string{l}
			switch mode {
			case "leader":
				// Replace the post-commit callback with immediate process death.
				st := n.stores[l]
				st.EnableReplication(first, func(filestore.MutationBatch) { panic("kill") })
				require.PanicsWithValue(t, "kill", func() { n.submit(l, "committed locally") })
			case "follower":
				ids = []string{f}
				var b filestore.MutationBatch
				n.submit(l, "in-flight")
				require.NoError(t, n.reps[l].log.ReadFrom(first, func(v filestore.MutationBatch) error { b = v; return nil }))
				// Stop precisely at the return of the durable follower apply.
				require.NoError(t, n.stores[f].ApplyReplicated(b))
			case "all-torn":
				ids = n.ids
				n.requireCommitted(l, n.submit(l, "quorum acknowledged"), 15)
				n.run(12)
			}
			n.inflight = nil
			for _, id := range ids {
				n.stops[id]()
				delete(n.stops, id)
				if mode == "all-torn" {
					paths, err := filepath.Glob(filepath.Join(n.dir, id, "repl", "repl-*.log"))
					require.NoError(t, err)
					require.NotEmpty(t, paths)
					path := paths[len(paths)-1]
					info, err := os.Stat(path)
					require.NoError(t, err)
					require.NoError(t, os.Truncate(path, info.Size()-7))
				}
			}
			for _, id := range ids {
				n.open(slices.Index(n.ids, id), id, 1, cluster.DefaultConfig())
				r := n.reps[id]
				require.Equal(t, first+1, r.log.LastLSN())
				require.Zero(t, r.logResets)
				require.Equal(t, uint64(1), r.log.FirstLSN())
			}
			for tick := 0; tick < 50; tick++ {
				n.step()
				l = n.leader()
				if l != "" && n.reps[l].CanCommit() {
					break
				}
			}
			require.NotEmpty(t, l)
			require.True(t, n.reps[l].CanCommit())
			n.requireCommitted(l, n.submit(l, "after restart"), 15)
			n.run(20)
			n.assertConverged(n.ids...)
			for _, id := range n.ids {
				require.NoError(t, n.stores[id].DB().View(func(tx *bolt.Tx) error {
					values := map[string]bool{}
					err := tx.Bucket([]byte("payloads")).ForEach(func(_, v []byte) error { values[string(v)] = true; return nil })
					require.True(t, values["acknowledged before crash"])
					require.True(t, values["after restart"])
					if mode == "all-torn" {
						require.True(t, values["quorum acknowledged"])
					}
					return err
				}))
			}
		})
	}
}

func TestChunkSnapshotMemoryAndRetry(t *testing.T) {
	n := newReplNet(t, 2, 1)
	l := n.requireLeader(50)
	n.run(12)
	f := n.ids[1-slices.Index(n.ids, l)]
	// Keep the active image much larger than both the carrier and heap bounds.
	// Add then delete a bucket to leave additional free pages on the source.
	db := n.stores[l].DB()
	value := bytes.Repeat([]byte{73}, 8<<10)
	batches := 128
	if raw := os.Getenv("CORNDOGS_TEST_SNAPSHOT_MIB"); raw != "" {
		mib, err := strconv.Atoi(raw)
		require.NoError(t, err)
		require.GreaterOrEqual(t, mib, 64)
		batches = 2 * mib
	}
	for _, bucket := range []string{"payloads", "scratch"} {
		for batch := 0; batch < batches; batch++ {
			require.NoError(t, db.Update(func(tx *bolt.Tx) error {
				b, err := tx.CreateBucketIfNotExists([]byte(bucket))
				if err != nil {
					return err
				}
				for i := 0; i < 64; i++ {
					if err := b.Put(binary.BigEndian.AppendUint64(nil, uint64(batch*64+i)), value); err != nil {
						return err
					}
				}
				return nil
			}))
		}
	}
	require.NoError(t, db.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("scratch")) }))
	info, err := os.Stat(db.Path())
	require.NoError(t, err)
	n.submit(l, "snapshot tail")
	n.run(12)
	const capBytes = snapshotChunkSize + 1024
	var total uint64
	var lostChunk, lostAck bool
	wire := transportFunc(func(fr Frame) {
		if fr.Kind == FrameSnapshotChunk {
			total = fr.Chunk.Total
			if !lostChunk && fr.Chunk.Offset > 0 {
				lostChunk = true
				return
			}
		}
		if fr.Kind == FrameSnapshotNext && fr.Chunk.Offset > 2*snapshotChunkSize && !lostAck {
			lostAck = true
			return
		}
		var stream bytes.Buffer
		carrier, err := csilrpc.NewStreamCarrierWithMaxFrame(&stream, capBytes)
		require.NoError(t, err)
		encoded, err := MarshalFrame(fr)
		require.NoError(t, err)
		require.NoError(t, carrier.SendFrame(encoded))
		payload, err := carrier.RecvFrame()
		require.NoError(t, err)
		decoded, err := DecodeFrame(bytes.NewReader(payload))
		require.NoError(t, err)
		n.send(decoded)
	})
	for _, r := range n.reps {
		r.tr = wire
	}
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	stop := make(chan struct{})
	peak := make(chan uint64, 1)
	go func() {
		var maxHeap uint64
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				peak <- maxHeap
				return
			case <-ticker.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				maxHeap = max(maxHeap, m.HeapAlloc)
			}
		}
	}()
	n.reps[f].RequestRollback()
	for i := 0; i < 100*batches && n.reps[f].snapshotCounts["received"] == 0; i++ {
		n.step()
	}
	close(stop)
	high := <-peak
	require.Equal(t, uint64(1), n.reps[f].snapshotCounts["received"])
	require.True(t, lostChunk && lostAck)
	require.Greater(t, total, uint64(capBytes))
	require.Less(t, total, uint64(info.Size())*3/4)
	require.Less(t, high, base.HeapAlloc+32<<20, "combined sender and receiver peak heap")
	t.Logf("source=%d compact=%d peak_extra_heap=%d", info.Size(), total, int64(high)-int64(base.HeapAlloc))
	require.NoError(t, n.stores[f].DB().View(func(tx *bolt.Tx) error {
		require.Equal(t, value, tx.Bucket([]byte("payloads")).Get(binary.BigEndian.AppendUint64(nil, 8191)))
		return nil
	}))
}

func TestPeerErrorLogAndStatus(t *testing.T) {
	n := newReplNet(t, 3, 1)
	l := n.requireLeader(50)
	n.run(12)
	n.part[l] = 1
	n.run(40)
	tr := NewTCPTransport(l, "", map[string]string{"peer": "unused"}, "")
	r := n.reps[l]
	r.tr = tr
	e := NewEngine(r, Settings{NodeID: l, Peers: n.ids, AckCount: 1, Election: cluster.DefaultConfig()}, time.Millisecond*100)
	var output bytes.Buffer
	logger := zerolog.New(&output)
	tr.diagnostics.logger = &logger
	c, err := csilrpc.NewStreamCarrierWithMaxFrame(&bytes.Buffer{}, 1024)
	require.NoError(t, err)
	err = tr.sendFrame(c, Frame{Kind: FrameSnapshotChunk, From: l, To: "peer", Snapshot: make([]byte, 2048)})
	var large csilrpc.ErrFrameTooLarge
	require.ErrorAs(t, err, &large)
	require.Contains(t, output.String(), "frame_too_large")
	p := proposal{done: make(chan error, 1)}
	e.handleProposal(p)
	require.ErrorIs(t, <-p.done, ErrNoQuorum)
	e.now = n.now
	e.refreshStats()
	w := httptest.NewRecorder()
	e.ServeStatus(w, httptest.NewRequest("GET", "/cluster/status", nil))
	var st Stats
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &st))
	require.False(t, st.CanCommit)
	require.Zero(t, st.LiveFollowers)
	require.Len(t, st.Peers, 2)
	for _, peer := range st.Peers {
		require.False(t, peer.Admitted)
		require.Contains(t, peer.Reason, "no ack")
	}
	require.Equal(t, uint64(1), e.Stats().PeerErrors[PeerError{"peer", "send", "frame_too_large"}])
	require.Equal(t, uint64(1), e.Stats().NoQuorum)
}

func TestResyncAndInterruptedSnapshot(t *testing.T) {
	for _, fault := range []string{"crc", "checksum", "expired image"} {
		t.Run(fault, func(t *testing.T) {
			n := newReplNet(t, 3, 1)
			l := n.requireLeader(50)
			n.run(12)
			f := n.ids[(slices.Index(n.ids, l)+1)%3]
			n.submit(l, strings.Repeat("a", 2*snapshotChunkSize))
			n.run(12)
			n.stops[f]()
			delete(n.stops, f)
			dir := filepath.Join(n.dir, f)
			st := filestore.NewBoltStore(filestore.Config{DataDir: dir, AuditDir: dir, Sync: filestore.SyncAlways})
			cleanup, err := st.Initialize()
			require.NoError(t, err)
			// This old volume has a term above that of the active leader.
			require.NoError(t, filestore.StampReplPosition(st.DB(), 1, cluster.HistoryTag(100, 2)))
			t.Setenv("CORNDOGS_CLUSTER_RESYNC_ON_BOOT", "true")
			settings := LoadSettings()
			settings.Enabled = true
			settings.NodeID = f
			settings.Peers = n.ids
			rep, err := Build(settings, st, dir, transportFunc(n.send), 42)
			require.NoError(t, err)
			require.Equal(t, cluster.RoleJoining, rep.node.Role())
			n.stores[f], n.reps[f] = st, rep
			rep.launch = func(fn func()) { fn() }
			n.stops[f] = func() { rep.closeSnapshots(); rep.log.Close(); cleanup() }
			var injected bool
			n.reps[l].tr = transportFunc(func(fr Frame) {
				if fr.To == f && fr.Kind == FrameSnapshotChunk && !injected {
					switch fault {
					case "crc":
						fr.Chunk.CRC++
						injected = true
					case "checksum":
						if fr.Chunk.Offset+uint64(len(fr.Snapshot)) == fr.Chunk.Total {
							fr.Chunk.Digest[0]++
							injected = true
						}
					case "expired image":
						if fr.Chunk.Offset > 0 {
							n.part[f] = 1
							injected = true
						}
					}
				}
				n.send(fr)
			})
			for i := 0; i < 200 && !injected; i++ {
				n.step()
			}
			require.True(t, injected)
			if fault == "expired image" {
				n.run(100)
				n.part[f] = 0
			}
			for i := 0; i < 250 && rep.snapshotCounts["received"] == 0; i++ {
				n.step()
			}
			require.Equal(t, uint64(1), rep.snapshotCounts["received"])
			require.False(t, rep.needSnapshot)
			if fault != "expired image" {
				require.Positive(t, rep.snapshotCounts["failed"])
			}
			n.run(20)
			n.assertConverged(n.ids...)
		})
	}
}

func TestInstalledImageFinishesLogResetOnBoot(t *testing.T) {
	n := newReplNet(t, 3, 1)
	l := n.requireLeader(50)
	n.run(12)
	f := n.ids[(slices.Index(n.ids, l)+1)%3]
	n.requireCommitted(l, n.submit(l, "retained"), 15)
	n.run(12)
	r := n.reps[l]
	file, _, lsn, tag, err := r.store.CompactSnapshot(snapshotChunkSize)
	require.NoError(t, err)
	defer discardFile(file)
	require.NoError(t, n.stores[f].RestoreReplica(file, lsn, tag))
	// Kill after rename, before resetting an old log with the same head.
	n.stops[f]()
	n.open(slices.Index(n.ids, f), f, 1, cluster.DefaultConfig())
	r = n.reps[f]
	require.Equal(t, lsn+1, r.log.FirstLSN())
	require.Equal(t, lsn, r.LastLSN())
	pending, err := r.store.PendingLogReset()
	require.NoError(t, err)
	require.False(t, pending)
}

// A pre-journal volume can contain the only complete copy of a local
// history. Both peers are connected but behind its reset base. The protocol
// must initiate the snapshots without a client write or operator request.
func TestResetLeaderRecoversBehindFollowers(t *testing.T) {
	n := newReplNet(t, 3, 1)
	leader := n.requireLeader(50)
	n.run(12)
	n.requireCommitted(leader, n.submit(leader, "shared"), 10)
	n.run(12)
	n.part[leader] = 1
	n.submit(leader, "leader tail")
	n.inflight = nil
	r := n.reps[leader]
	pos := r.node.Position()
	require.NoError(t, r.log.Reset(pos.LSN+1, pos.LastEpoch))
	n.run(25)
	require.False(t, r.CanCommit())
	n.part[leader] = 0
	for i := 0; i < 100; i++ {
		n.step()
		if n.leader() == leader && len(r.node.LiveFollowers()) == 2 && r.snapshotCounts["sent"] >= 2 {
			break
		}
	}
	require.Equal(t, leader, n.leader())
	require.True(t, r.CanCommit())
	require.Equal(t, uint64(2), r.snapshotCounts["sent"])
	n.requireCommitted(leader, n.submit(leader, "new quorum"), 10)
	n.run(12)
	n.assertConverged(n.ids...)
}

func TestTruncateAfterLiveFollowersAdvance(t *testing.T) {
	n := newReplNet(t, 3, 1)
	leader := n.requireLeader(50)
	n.run(12)
	for i := 0; i < 5; i++ {
		n.requireCommitted(leader, n.submit(leader, strings.Repeat("x", 350<<10)), 10)
	}
	n.run(25)
	for _, r := range n.reps {
		require.Greater(t, r.log.FirstLSN(), uint64(1))
	}
}
