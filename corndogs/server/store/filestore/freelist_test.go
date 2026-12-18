package filestore

import (
	"path/filepath"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestEmptyWritesKeepTransactionID(t *testing.T) {
	for _, mode := range []string{"always", "group", "replicated"} {
		t.Run(mode, func(t *testing.T) {
			sync := SyncAlways
			if mode == "group" {
				sync = SyncGroup
			}
			st, closeStore := newStore(t, "bolt", sync)
			defer closeStore()
			s := st.(*BoltStore)
			if mode == "replicated" {
				s.EnableReplication(0, func(MutationBatch) {})
			}
			id := func() int {
				var n int
				require.NoError(t, s.view(func(tx *bolt.Tx) error { n = tx.ID(); return nil }))
				return n
			}
			before := id()
			claim, err := s.ClaimGuardedTask(ctx(), claimReq("poll", "q"), ro("d", time.Hour))
			require.NoError(t, err)
			require.Nil(t, claim.Delivery)
			_, err = s.GetNextTask(ctx(), &api.GetNextTaskRequest{Queue: "q"})
			require.NoError(t, err)
			_, err = s.CleanUpTimedOut(ctx(), &api.CleanUpTimedOutRequest{})
			require.NoError(t, err)
			_, err = s.PurgeArchivedTasks(ctx(), nowNano(), 100)
			require.NoError(t, err)
			_, err = s.PurgeExpiredReceipts(ctx(), nowNano(), 100)
			require.NoError(t, err)
			require.Equal(t, before, id())
			require.Zero(t, s.ReplLSN())
			for i := 0; i < 2; i++ {
				out, err := s.SubmitKeyedTask(ctx(), keyedReq("q", "k"), ro("d", time.Hour))
				require.NoError(t, err)
				require.Equal(t, i == 1, out.Replayed)
				require.Equal(t, before+1, id())
			}
			if mode == "replicated" {
				require.EqualValues(t, 1, s.ReplLSN())
			}
		})
	}
}

func TestFreelistDefaultOptionsReopen(t *testing.T) {
	dir := t.TempDir()
	s := NewBoltStore(Config{DataDir: dir, AuditDir: dir, Sync: SyncAlways, CompactOnStartup: true})
	closeStore, err := s.Initialize()
	require.NoError(t, err)
	require.True(t, s.db.NoFreelistSync)
	require.Equal(t, bolt.FreelistMapType, s.db.FreelistType)
	require.False(t, s.db.NoSync)
	_, err = s.SubmitKeyedTask(ctx(), keyedReq("q", "k"), ro("d", time.Hour))
	closeStore()
	require.NoError(t, err)
	// The previous server uses bbolt v1.5.0 with default freelist options.
	old, err := bolt.Open(filepath.Join(dir, "corndogs.bolt"), 0600, nil)
	require.NoError(t, err)
	require.NoError(t, old.Update(func(tx *bolt.Tx) error {
		if k, _ := tx.Bucket(bucketSubmissions).Cursor().First(); k == nil {
			t.Error("missing submission")
		}
		return tx.Bucket(bucketMeta).Put([]byte("old"), []byte("ok"))
	}))
	require.NoError(t, old.Close())
	db, err := bolt.Open(filepath.Join(dir, "corndogs.bolt"), 0600, boltOptions(false))
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		require.Equal(t, "ok", string(tx.Bucket(bucketMeta).Get([]byte("old"))))
		for err := range tx.Check() {
			require.NoError(t, err)
		}
		return nil
	}))
}
