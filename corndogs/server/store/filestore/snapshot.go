package filestore

import (
	"fmt"
	"os"

	bolt "go.etcd.io/bbolt"
)

// CompactSnapshot walks one consistent read transaction. The destination
// commits in bounded transactions. The caller owns the returned scratch file.
func (s *BoltStore) CompactSnapshot(txBytes int64) (file *os.File, size, lsn, epoch uint64, err error) {
	f, err := s.NewSnapshotTemp()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	defer func() {
		if err != nil {
			f.Close()
			os.Remove(f.Name())
		}
	}()
	dst, err := bolt.Open(f.Name(), 0600, &bolt.Options{NoSync: true})
	if err != nil {
		return nil, 0, 0, 0, err
	}
	defer dst.Close()
	s.dbMu.RLock()
	err = bolt.Compact(dst, s.db, txBytes)
	s.dbMu.RUnlock()
	if err != nil {
		return nil, 0, 0, 0, err
	}
	lsn, epoch, ok, err := ReadReplPosition(dst)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	if !ok {
		return nil, 0, 0, 0, fmt.Errorf("snapshot has no replication position")
	}
	// The file can have spare capacity beyond the transaction high-water mark.
	err = dst.View(func(tx *bolt.Tx) error { size = uint64(tx.Size()); return nil })
	return f, size, lsn, epoch, err
}

var keyResetPending = []byte("snapshot-log-reset")

func (s *BoltStore) PendingLogReset() (bool, error) {
	var pending bool
	err := s.view(func(tx *bolt.Tx) error { pending = tx.Bucket(bucketMeta).Get(keyResetPending) != nil; return nil })
	return pending, err
}

func (s *BoltStore) ClearLogReset() error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucketMeta).Delete(keyResetPending) })
}

func (s *BoltStore) NewSnapshotTemp() (*os.File, error) {
	return os.CreateTemp(s.cfg.DataDir, ".corndogs-snapshot-*")
}

// compactLive keeps both files locked during the atomic replacement. The
// caller closes the original handle after the copy succeeds or fails.
func (s *BoltStore) compactLive(src *bolt.DB) (*bolt.DB, error) {
	f, err := s.NewSnapshotTemp()
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return nil, err
	}
	dst, err := bolt.Open(f.Name(), 0600, &bolt.Options{NoSync: true})
	if err != nil {
		return nil, err
	}
	if err = bolt.Compact(dst, src, 16<<20); err == nil {
		err = dst.Sync()
	}
	if err == nil {
		err = os.Rename(f.Name(), src.Path())
	}
	if err != nil {
		dst.Close()
		return nil, err
	}
	dst.NoSync = src.NoSync
	return dst, nil
}
