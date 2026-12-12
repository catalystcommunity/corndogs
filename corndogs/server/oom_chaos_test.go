package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/clustering"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// A child runs the same entry point as corndogs run. The parent owns the
// client acknowledgements, ports, volumes and process lifetimes.
func TestClusterKillStorm(t *testing.T) {
	if os.Getenv("CORNDOGS_TEST_KILL_STORM_CHILD") == "1" {
		SetupAndRun()
		return
	}
	if testing.Short() {
		t.Skip("60-second process test")
	}
	dir := t.TempDir()
	var peer, rpc, ops [3]string
	var listeners []net.Listener
	for _, group := range []*[3]string{&peer, &rpc, &ops} {
		for i := range group {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			group[i] = ln.Addr().String()
			listeners = append(listeners, ln)
		}
	}
	for _, ln := range listeners {
		ln.Close()
	}
	var members []string
	for i, addr := range peer {
		members = append(members, fmt.Sprintf("n%d=%s", i, addr))
	}
	var children [3]*exec.Cmd
	start := func(i int) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestClusterKillStorm$")
		id := fmt.Sprintf("n%d", i)
		cmd.Env = append(os.Environ(),
			"CORNDOGS_TEST_KILL_STORM_CHILD=1",
			"CORNDOGS_CLUSTER_ENABLED=true",
			"CORNDOGS_CLUSTER_NODE_ID="+id,
			"CORNDOGS_CLUSTER_PEERS="+strings.Join(members, ","),
			"CORNDOGS_CLUSTER_LISTEN="+peer[i],
			"CORNDOGS_CLUSTER_RPC_ADVERTISE="+rpc[i],
			"CORNDOGS_LISTEN="+rpc[i],
			"CORNDOGS_HTTP_LISTEN="+ops[i],
			"CORNDOGS_FILESTORE_DIR="+filepath.Join(dir, id),
			"CORNDOGS_FILESTORE_AUDIT_ENABLED=false",
			"CORNDOGS_CLUSTER_RESYNC_ON_BOOT=false",
			"PROMETHEUS_ENABLED=true",
			"PROMETHEUS_NAMESPACE=corndogs",
			"CORNDOGS_TASK_GUARD_POLICY=compatibility",
			"CORNDOGS_SUBMISSION_KEY_POLICY=compatibility",
		)
		log, err := os.OpenFile(filepath.Join(dir, id+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		require.NoError(t, err)
		cmd.Stdout, cmd.Stderr = log, log
		err = cmd.Start()
		log.Close()
		require.NoError(t, err)
		children[i] = cmd
	}
	stop := func(i int) {
		if cmd := children[i]; cmd != nil {
			cmd.Process.Kill()
			_ = cmd.Wait()
			children[i] = nil
		}
	}
	t.Cleanup(func() {
		for i := range children {
			stop(i)
			b, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("n%d.log", i)))
			if bytes.Contains(b, []byte("WARNING: DATA RACE")) || bytes.Contains(b, []byte("unhandled panic")) {
				t.Errorf("node %d reported a race or panic", i)
			}
			if t.Failed() {
				t.Logf("node %d log tail %s", i, b[max(0, len(b)-4000):])
			}
		}
	})
	for i := range children {
		start(i)
	}
	client := api.NewCluster(rpc[:]...)
	submit := func(payload string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		result, err := client.SubmitTask(ctx, api.SubmitTaskRequest{Queue: "chaos", CurrentState: "ready", AutoTargetState: "working", Timeout: -1, Payload: []byte(payload)})
		if err != nil {
			return "", err
		}
		return result.Task.Uuid, nil
	}
	acknowledged := map[string]string{}
	require.Eventually(t, func() bool {
		id, err := submit("before storm")
		if err != nil {
			return false
		}
		acknowledged[id] = "before storm"
		return true
	}, 10*time.Second, 100*time.Millisecond)
	rng := rand.New(rand.NewSource(83217))
	stopWriter := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for seq := 0; ; seq++ {
			select {
			case <-stopWriter:
				return
			default:
			}
			payload := fmt.Sprintf("task-%d", seq)
			if id, err := submit(payload); err == nil {
				acknowledged[id] = payload
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	end := time.Now().Add(time.Minute)
	func() {
		defer func() { close(stopWriter); <-done }()
		for time.Now().Before(end) {
			time.Sleep(min(time.Until(end), time.Duration(2+rng.Intn(3))*time.Second))
			i := rng.Intn(len(children))
			stop(i)
			start(i)
		}
	}()
	require.Greater(t, len(acknowledged), 10)
	httpClient := http.Client{Timeout: 500 * time.Millisecond}
	status := func(i int) (clustering.Stats, bool) {
		var s clustering.Stats
		resp, err := httpClient.Get("http://" + ops[i] + "/cluster/status")
		if err != nil {
			return s, false
		}
		defer resp.Body.Close()
		err = json.NewDecoder(resp.Body).Decode(&s)
		return s, err == nil
	}
	require.Eventually(t, func() bool {
		for i := range children {
			if s, ok := status(i); ok && s.CanCommit {
				id, err := submit("after storm")
				if err == nil {
					acknowledged[id] = "after storm"
					return true
				}
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		var head uint64
		for i := range children {
			s, ok := status(i)
			if !ok || s.AppliedLSN == 0 || i > 0 && head != s.AppliedLSN {
				return false
			}
			head = s.AppliedLSN
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
	// Check both operator surfaces on a live leader without an admitted peer.
	leader := -1
	for i := range children {
		if s, ok := status(i); ok && s.CanCommit {
			leader = i
			break
		}
	}
	require.NotEqual(t, -1, leader)
	for i := range children {
		if i != leader {
			stop(i)
		}
	}
	require.Eventually(t, func() bool {
		s, ok := status(leader)
		if !ok || !s.IsLeader || s.CanCommit || s.LiveFollowers != 0 {
			return false
		}
		for _, p := range s.Peers {
			if p.Admitted || p.Reason == "" {
				return false
			}
		}
		return true
	}, 5*time.Second, 50*time.Millisecond)
	id := fmt.Sprintf("n%d", leader)
	resp, err := httpClient.Get("http://" + ops[leader] + "/metrics")
	require.NoError(t, err)
	metrics, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	require.NoError(t, err)
	for _, name := range []string{"can_commit", "live_followers"} {
		require.Contains(t, string(metrics), fmt.Sprintf("corndogs_cluster_%s{node_id=%q} 0", name, id))
	}
	require.Contains(t, string(metrics), "reason=\"no_ack\"")
	stop(leader)
	// Compare every durable application bucket, including uncertain writes.
	var want []byte
	for i := range children {
		db, err := bolt.Open(filepath.Join(dir, fmt.Sprintf("n%d", i), "corndogs.bolt"), 0600, &bolt.Options{ReadOnly: true})
		require.NoError(t, err)
		hash := sha256.New()
		require.NoError(t, db.View(func(tx *bolt.Tx) error {
			for id, v := range acknowledged {
				if got := tx.Bucket([]byte("payloads")).Get([]byte(id)); !bytes.Equal(got, []byte(v)) {
					return fmt.Errorf("lost acknowledged task %s on node %d", id, i)
				}
			}
			return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
				if string(name) == "repl-journal" {
					return nil
				}
				io.WriteString(hash, string(name))
				return b.ForEach(func(k, v []byte) error {
					for _, field := range [][]byte{k, v} {
						hash.Write(binary.BigEndian.AppendUint64(nil, uint64(len(field))))
						hash.Write(field)
					}
					return nil
				})
			})
		}))
		require.NoError(t, db.Close())
		if i == 0 {
			want = hash.Sum(nil)
		} else {
			require.Equal(t, want, hash.Sum(nil))
		}
	}
}
