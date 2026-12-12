package clustering

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"math/rand/v2"
	"os"

	"github.com/CatalystCommunity/corndogs/corndogs/server/cluster"
	"github.com/CatalystCommunity/corndogs/corndogs/server/logging"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store/filestore"
	zlog "github.com/rs/zerolog/log"
)

const snapshotChunkSize = 256 << 10

// ChunkHeader binds each offset to one immutable image and leadership term.
// The last chunk carries the SHA-256 of all bytes in order.
type ChunkHeader struct {
	ID, Term, LSN, Epoch, Offset, Total uint64
	CRC                                 uint32
	Digest                              [sha256.Size]byte
}

type compactImage struct {
	file             *os.File
	size, lsn, epoch uint64
	err              error
}

type snapshotSend struct {
	chunkSize uint64
	building  chan compactImage
	file      *os.File
	header    ChunkHeader
	sum       hash.Hash
	next      uint64
	last      Frame
	touched   int64
}

type snapshotReceive struct {
	from   string
	header ChunkHeader
	file   *os.File
	sum    hash.Hash
	next   uint64
}

func discardFile(f *os.File) {
	if f != nil {
		f.Close()
		os.Remove(f.Name())
	}
}

func (r *Replicator) failSnapshot(peer string, err error) {
	r.snapshotCounts["failed"]++
	r.snapshotErrors[peer] = err.Error()
	zlog.Warn().Str("node", r.id).Str("peer", peer).Err(err).Msg("clustering: snapshot failed")
}

func (r *Replicator) serveSnapshot(to string) {
	if !r.IsLeader() {
		return
	}
	r.node.ForgetAck(to)
	if s := r.outgoing[to]; s != nil {
		// A new request can come from a restarted receiver. Start with offset
		// zero again. Normal chunk acknowledgements carry their own offsets.
		if s.file != nil && r.now-s.touched >= snapshotGapTicks {
			s.next = 0
			s.sum.Reset()
			r.sendChunk(to, s)
		}
		return
	}
	if last, ok := r.snapSentAt[to]; ok && r.now-last < snapshotGapTicks {
		return
	}
	r.snapSentAt[to] = r.now
	pos := r.node.Position()
	if err := filestore.StampReplPosition(r.store.DB(), pos.LSN, pos.LastEpoch); err != nil {
		r.failSnapshot(to, err)
		return
	}
	chunkSize := snapshotChunkSize
	if tr, ok := r.tr.(*TCPTransport); ok {
		overhead := frameSize(Frame{Kind: FrameSnapshotChunk, From: r.id, To: to})
		chunkSize = min(chunkSize, tr.maxFrame-overhead)
		if chunkSize <= 0 {
			r.failSnapshot(to, fmt.Errorf("frame limit %d too small for snapshot header", tr.maxFrame))
			return
		}
	}
	s := &snapshotSend{
		chunkSize: uint64(chunkSize),
		building:  make(chan compactImage, 1),
		header:    ChunkHeader{ID: rand.Uint64(), Term: r.node.Epoch()},
		sum:       sha256.New(), touched: r.now,
	}
	r.outgoing[to] = s
	delete(r.snapshotErrors, to)
	ready := s.building
	r.launch(func() {
		defer logging.LogPanic()
		f, n, lsn, ep, err := r.store.CompactSnapshot(snapshotChunkSize)
		ready <- compactImage{f, n, lsn, ep, err}
	})
}

// advanceSnapshots runs on the protocol owner. Only compaction runs off-loop.
func (r *Replicator) advanceSnapshots() {
	for peer, s := range r.outgoing {
		if s.building != nil {
			select {
			case image := <-s.building:
				s.building = nil
				if image.err != nil {
					r.failSnapshot(peer, image.err)
					delete(r.outgoing, peer)
					continue
				}
				s.file = image.file
				s.header.Total, s.header.LSN, s.header.Epoch = image.size, image.lsn, image.epoch
			default:
				continue
			}
		}
		if !r.IsLeader() || r.node.Epoch() != s.header.Term || (s.last.Snapshot != nil && r.now-s.touched > 3*snapshotGapTicks) {
			if r.IsLeader() && r.node.Epoch() == s.header.Term {
				r.failSnapshot(peer, errors.New("chunk acknowledgement timeout"))
			}
			discardFile(s.file)
			delete(r.outgoing, peer)
			continue
		}
		if s.last.Snapshot == nil {
			zlog.Info().Str("node", r.id).Str("peer", peer).Msgf("sending snapshot bytes=%d", s.header.Total)
			r.sendChunk(peer, s)
		}
	}
	if s := r.incoming; s != nil && (s.from != r.node.LeaderID() || s.header.Term != r.node.Epoch()) {
		discardFile(s.file)
		r.incoming = nil
	}
}

func (r *Replicator) closeSnapshots() {
	for _, s := range r.outgoing {
		if s.building != nil {
			img := <-s.building
			discardFile(img.file)
		} else {
			discardFile(s.file)
		}
	}
	if s := r.incoming; s != nil {
		discardFile(s.file)
	}
}

func (r *Replicator) sendChunk(peer string, s *snapshotSend) {
	h := s.header
	h.Offset = s.next
	buf := make([]byte, min(s.chunkSize, h.Total-h.Offset))
	if _, err := s.file.ReadAt(buf, int64(h.Offset)); err != nil {
		r.failSnapshot(peer, err)
		discardFile(s.file)
		delete(r.outgoing, peer)
		return
	}
	h.CRC = crc32.ChecksumIEEE(buf)
	s.sum.Write(buf)
	s.next += uint64(len(buf))
	if s.next == h.Total {
		copy(h.Digest[:], s.sum.Sum(nil))
	}
	s.last = Frame{Kind: FrameSnapshotChunk, From: r.id, To: peer, Chunk: h, Snapshot: buf}
	s.touched = r.now
	r.snapshotBytes += uint64(len(buf))
	r.tr.Send(s.last)
}

func (r *Replicator) sendNext(f Frame) {
	s := r.outgoing[f.From]
	if !r.IsLeader() || f.Chunk.Term != r.node.Epoch() {
		return
	}
	if s == nil || f.Chunk.ID != s.header.ID {
		if f.Chunk.Offset < f.Chunk.Total {
			r.serveSnapshot(f.From)
		}
		return
	}
	if s.file == nil || s.header.Term != r.node.Epoch() {
		return
	}
	if f.Chunk.Offset != s.next {
		if f.Chunk.Offset == s.last.Chunk.Offset {
			r.tr.Send(s.last)
			s.touched = r.now
		}
		return
	}
	if s.next == s.header.Total {
		discardFile(s.file)
		delete(r.outgoing, f.From)
		r.snapshotCounts["sent"]++
		return
	}
	r.sendChunk(f.From, s)
}

func (r *Replicator) requestNext(s *snapshotReceive) {
	r.snapAskedAt = r.now
	h := s.header
	h.Offset = s.next
	r.tr.Send(Frame{Kind: FrameSnapshotNext, From: r.id, To: s.from, Chunk: h})
}

func (r *Replicator) receiveChunk(f Frame) {
	h := f.Chunk
	if f.From != r.node.LeaderID() || h.Term != r.node.Epoch() || r.IsLeader() {
		return
	}
	err := r.writeChunk(f)
	if err != nil {
		r.failSnapshot(f.From, err)
		r.tr.Send(Frame{Kind: FrameSnapshotFailed, From: r.id, To: f.From, Chunk: h, SnapshotError: err.Error()})
		if s := r.incoming; s != nil {
			discardFile(s.file)
			r.incoming = nil
		}
		r.needSnapshot = true
		r.requestSnapshot()
	}
}

func (r *Replicator) writeChunk(f Frame) error {
	h := f.Chunk
	n := uint64(len(f.Snapshot))
	if n == 0 || n > snapshotChunkSize || h.Offset > h.Total || n > h.Total-h.Offset || crc32.ChecksumIEEE(f.Snapshot) != h.CRC {
		return fmt.Errorf("invalid chunk at offset %d", h.Offset)
	}
	s := r.incoming
	if s == nil || s.header.ID != h.ID {
		if h.Offset != 0 {
			r.requestSnapshot()
			return nil
		}
		// A delayed transfer must never roll a healthy follower back over
		// newer committed writes from the same history.
		if !r.needSnapshot && (cluster.Position{LastEpoch: h.Epoch, LSN: h.LSN}).Less(r.node.Position()) {
			return nil
		}
		if s != nil {
			discardFile(s.file)
			r.incoming = nil
		}
		zlog.Info().Str("node", r.id).Str("peer", f.From).Msgf("receiving snapshot bytes=%d", h.Total)
		file, err := r.store.NewRestore()
		if err != nil {
			return err
		}
		s = &snapshotReceive{from: f.From, header: h, file: file, sum: sha256.New()}
		r.incoming = s
		r.needSnapshot = true
		delete(r.snapshotErrors, f.From)
	}
	if h.Total != s.header.Total || h.LSN != s.header.LSN || h.Epoch != s.header.Epoch {
		return errors.New("snapshot position changed")
	}
	if h.Offset != s.next {
		r.requestNext(s)
		return nil
	}
	if _, err := s.file.Write(f.Snapshot); err != nil {
		return err
	}
	s.sum.Write(f.Snapshot)
	s.next += n
	r.snapshotBytes += n
	if s.next == h.Total {
		if !bytes.Equal(h.Digest[:], s.sum.Sum(nil)) {
			return errors.New("snapshot checksum mismatch")
		}
		if err := s.file.Close(); err != nil {
			return err
		}
		if err := r.store.InstallReplica(h.LSN, h.Epoch); err != nil {
			return err
		}
		r.incoming = nil
		if err := r.finishRestore(h.LSN, h.Epoch); err != nil {
			return err
		}
		r.requestNext(s)
		r.snapshotCounts["received"]++
		return nil
	}
	r.requestNext(s)
	return nil
}

func (r *Replicator) truncateLog() {
	if !r.IsLeader() {
		return
	}
	floor := r.log.LastLSN()
	live := r.node.LiveFollowers()
	if len(live) == 0 && r.ackCount != 0 {
		return
	}
	for _, peer := range live {
		lsn, _, _ := r.node.FollowerAck(peer)
		floor = min(floor, lsn)
	}
	// Retain the batches that follow every image in flight.
	for _, s := range r.outgoing {
		if s.building != nil {
			return
		}
		floor = min(floor, s.header.LSN)
	}
	if floor > r.log.FirstLSN() {
		if err := r.log.Truncate(floor); err != nil {
			zlog.Warn().Err(err).Str("node", r.id).Msg("clustering: log truncation failed")
		}
	}
}
