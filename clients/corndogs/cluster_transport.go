// Cluster-aware transport for the corndogs Go client: leader-following for a
// Tier-1 clustered deployment (docs/clustering-tier1.md). Single-node clients use
// New(addr); clustered clients use NewCluster(seeds...) where seeds are nodes'
// CSIL-RPC TCP addresses (host:port).
//
// It needs no separate discovery channel: a write that lands on a follower returns
// a "not-leader leader=<addr>" redirect, so the client learns the leader and caches
// it; on a connection failure it rotates to the next seed. A not-leader response
// means the write was rejected before it executed, so retrying is safe. Other
// failures are retried only as Call describes. It keeps a persistent, multiplexed
// StreamTransport per node it talks to.
package corndogs

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// ClusterTransport implements Transport with leader-following over a set of seed
// node TCP addresses.
type ClusterTransport struct {
	Seeds []string
	// TLSConfig, when set, is used for every node connection. Each node's
	// certificate must be valid for the address that node advertises.
	TLSConfig *tls.Config
	Token     func() (string, error)

	mu         sync.Mutex
	transports map[string]*StreamTransport // addr -> persistent connection
	leader     string
	seedIdx    int
}

// NewCluster returns a CorndogsClient that follows leadership across the given seed
// node TCP addresses (e.g. "host1:5080", "host2:5080").
func NewCluster(seeds ...string) *CorndogsClient {
	return NewCorndogsClient(&ClusterTransport{Seeds: seeds, transports: map[string]*StreamTransport{}})
}

// NewClusterTLS is NewCluster with TLS on every node connection. A nil cfg
// verifies each node against the system roots.
func NewClusterTLS(cfg *tls.Config, seeds ...string) *CorndogsClient {
	if cfg == nil {
		cfg = &tls.Config{}
	}
	return NewCorndogsClient(&ClusterTransport{Seeds: seeds, TLSConfig: cfg, transports: map[string]*StreamTransport{}})
}

// A leader redirect cannot expand the destinations that receive a credential.
func (t *ClusterTransport) allowedTarget(addr string) bool {
	if t.Token == nil {
		return true
	}
	for _, seed := range t.Seeds {
		if dialAddr(seed) == dialAddr(addr) {
			return true
		}
	}
	return false
}

// transportFor returns (creating if needed) the persistent transport for addr.
func (t *ClusterTransport) transportFor(addr string) *StreamTransport {
	addr = dialAddr(addr)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.transports == nil {
		t.transports = map[string]*StreamTransport{}
	}
	tr := t.transports[addr]
	if tr == nil {
		tr = &StreamTransport{Addr: addr, TLSConfig: t.TLSConfig, Token: t.Token}
		t.transports[addr] = tr
	}
	return tr
}

// dialAddr normalizes an advertised address to a dialable host:port. The server
// advertises a bare host:port (see CORNDOGS_CLUSTER_RPC_ADVERTISE), but if an
// operator configures a URL form ("tcp://host:5080" or "http://host:5080") we strip
// the scheme (and any path) rather than fail every dial on it.
func dialAddr(addr string) string {
	if i := strings.Index(addr, "://"); i >= 0 {
		addr = addr[i+len("://"):]
	}
	if sl := strings.Index(addr, "/"); sl >= 0 {
		addr = addr[:sl]
	}
	return addr
}

// target returns the address to try next: the cached leader if known, else the
// next seed in rotation.
func (t *ClusterTransport) target() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.leader != "" {
		return t.leader
	}
	if len(t.Seeds) == 0 {
		return ""
	}
	a := t.Seeds[t.seedIdx%len(t.Seeds)]
	t.seedIdx++
	return a
}

func (t *ClusterTransport) setLeader(a string) { t.mu.Lock(); t.leader = a; t.mu.Unlock() }
func (t *ClusterTransport) clearLeader()       { t.mu.Lock(); t.leader = ""; t.mu.Unlock() }

// Call sends the request to the current leader, following not-leader redirects
// and rotating seeds when a node is unreachable.
//
// It retries only when that is safe (see retryable): a redirect or a failure
// before the request was sent, for every operation; an uncertain outcome only
// for the operations in ReplaySafe, with the same bytes (same submission_key or
// operation_id). An uncertain legacy mutation returns ErrOutcomeUncertain and
// is never replayed, because a replay could run it twice. A commit timeout of a
// cluster write is uncertain too: the leader applied it before the timeout.
func (t *ClusterTransport) Call(ctx context.Context, service, op string, req []byte) ([]byte, error) {
	return replyPayload(t.CallReply(ctx, service, op, req))
}

// CallReply returns the variant and payload from the same response.
func (t *ClusterTransport) CallReply(ctx context.Context, service, op string, req []byte) (WireReply, error) {
	attempts := len(t.Seeds) + 5
	var lastErr error
	for i := 0; i < attempts; i++ {
		addr := t.target()
		if addr == "" {
			return WireReply{}, &ClientError{Err: fmt.Errorf("cluster: no seeds configured")}
		}
		resp, err := t.transportFor(addr).callOnce(ctx, service, op, req)
		if err == nil {
			t.setLeader(addr)
			return resp, nil
		}
		lastErr = err
		if redir, ok := redirectLeader(err); ok {
			if !t.allowedTarget(redir) {
				redir = ""
			}
			if redir != "" {
				t.setLeader(redir)
			} else {
				t.clearLeader()
			}
			continue
		}
		if !retryable(op, err) {
			return WireReply{}, err
		}
		t.clearLeader() // connection/transport failure — rotate to a seed
		if !sleepBackoff(ctx, i) {
			break
		}
	}
	if lastErr == nil {
		lastErr = &ClientError{Err: fmt.Errorf("cluster: exhausted retries")}
	}
	return WireReply{}, lastErr
}

// Close closes every persistent connection the cluster transport opened.
func (t *ClusterTransport) Close() error {
	t.mu.Lock()
	trs := t.transports
	t.transports = map[string]*StreamTransport{}
	t.mu.Unlock()
	for _, tr := range trs {
		_ = tr.Close()
	}
	return nil
}

// redirectLeader detects a "not-leader leader=<addr>" redirect and extracts the
// leader address (which may be empty if the follower didn't know it yet).
func redirectLeader(err error) (string, bool) {
	var status *TransportStatusError
	if !errors.As(err, &status) {
		return "", false
	}
	return status.redirectLeader()
}

func (e *TransportStatusError) redirectLeader() (string, bool) {
	if e.Status != statusUnavailable && e.Status != statusInternal {
		return "", false
	}
	return strings.CutPrefix(e.Message, "not-leader leader=")
}

// sleepBackoff waits before the next attempt. It returns false when ctx ends
// first.
func sleepBackoff(ctx context.Context, attempt int) bool {
	d := time.Duration(50*(attempt+1)) * time.Millisecond
	if d > 500*time.Millisecond {
		d = 500 * time.Millisecond
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
