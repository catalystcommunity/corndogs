package clustering

import (
	"hash/fnv"
	"path/filepath"
	"time"

	"github.com/CatalystCommunity/corndogs/corndogs/server/cluster"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	zlog "github.com/rs/zerolog/log"
)

// Build marks the local node as caught up when its data has a known replication
// position (see New). Replication catch-up or rollback corrects its state after
// it connects to the leader.
func Build(s Settings, store *filestore.BoltStore, dataDir string, tr Transport, seed int64) (*Replicator, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	log, err := filestore.OpenReplLog(filepath.Join(dataDir, "repl"), s.ReplLogChunkMB, false)
	if err != nil {
		return nil, err
	}
	node := cluster.NewNode(s.NodeID, s.Peers, s.Election, seed, store.ReplLSN())
	node.MarkCaughtUp()
	rep := New(s.NodeID, node, store, log, tr, s.DurabilityAckCount())
	if s.ResyncOnBoot {
		rep.needSnapshot = true
		node.ResyncOnBoot()
		zlog.Warn().Str("node", s.NodeID).Msg("clustering: resync requested on boot; waiting for leader snapshot")
	}
	return rep, nil
}

// Setup creates a clustered file store. Its replication log is in DataDir/repl.
func Setup(s Settings, fsCfg filestore.Config) (*ClusteredStore, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	secure, err := peerTLS(s)
	if err != nil {
		return nil, err
	}
	local := filestore.NewBoltStore(fsCfg)
	localCleanup, err := local.Initialize()
	if err != nil {
		return nil, err
	}
	tr := NewTCPTransport(s.NodeID, s.Listen, s.PeerAddr, s.RPCAdvertise)
	tr.secure = secure
	rep, err := Build(s, local, fsCfg.DataDir, tr, seedFromID(s.NodeID))
	if err != nil {
		tr.Close()
		localCleanup()
		return nil, err
	}
	engine := NewEngine(rep, s, 100*time.Millisecond)
	tr.Bind(engine)
	// The engine and transport stop before this runs, so no append can follow.
	cleanup := func() {
		_ = rep.log.Close()
		localCleanup()
	}
	return NewClusteredStore(local, engine, tr, cleanup), nil
}

func seedFromID(id string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(id))
	return int64(h.Sum64())
}
