package clustering

import (
	"fmt"
	"io"

	zlog "github.com/rs/zerolog/log"
)

// Older leaders send one length-prefixed bbolt image. Spool it on the local
// data volume before handing it to the engine. Updated leaders never send it.
func (t *TCPTransport) receiveLegacySnapshot(r io.Reader, peer string, size int) error {
	if t.engine == nil {
		return fmt.Errorf("snapshot received before engine start")
	}
	var prefix [5]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return err
	}
	body := &io.LimitedReader{R: r, N: int64(size) - 1}
	from, err := readStr(body)
	if err != nil {
		return err
	}
	to, err := readStr(body)
	if err != nil {
		return err
	}
	if from != peer || to != t.self {
		return fmt.Errorf("legacy snapshot peer mismatch")
	}
	lsn, err := readU64(body)
	if err != nil {
		return err
	}
	n, err := readU64(body)
	if err != nil {
		return err
	}
	if n > uint64(body.N) || (uint64(body.N)-n != 0 && uint64(body.N)-n != 8) {
		return fmt.Errorf("invalid legacy snapshot length %d", n)
	}
	zlog.Info().Str("peer", peer).Msgf("receiving snapshot bytes=%d", n)
	file, err := t.engine.rep.store.NewSnapshotTemp()
	if err != nil {
		return err
	}
	defer discardFile(file)
	if _, err = io.CopyN(file, body, int64(n)); err != nil {
		return err
	}
	epoch, err := readOptionalU64(body)
	if err != nil {
		return err
	}
	if _, err = file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	req := legacyInstall{from: from, lsn: lsn, epoch: epoch, src: file, done: make(chan struct{})}
	select {
	case t.engine.legacy <- req:
		<-req.done
	case <-t.engine.stop:
	}
	return nil
}

type legacyInstall struct {
	from       string
	lsn, epoch uint64
	src        io.Reader
	done       chan struct{}
}
