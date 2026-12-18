package clustering

import (
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// Run with -benchtime=1x -timeout=0 and a disk-backed TMPDIR.
// CORNDOGS_DRAIN_TASKS selects a smaller smoke test.
func BenchmarkClusterDrain(b *testing.B) {
	if os.Getenv("FILESTORE_BENCH") == "" {
		b.Skip("set FILESTORE_BENCH=1 to run the large cluster benchmark")
	}
	n := 500000
	if raw := os.Getenv("CORNDOGS_DRAIN_TASKS"); raw != "" {
		var err error
		n, err = strconv.Atoi(raw)
		require.NoError(b, err)
		require.Positive(b, n)
	}
	for iteration := 0; iteration < b.N; iteration++ {
		b.StopTimer()
		c := newRestartCluster(b)
		c.tick = 100 * time.Millisecond // Production election timing.
		for _, id := range c.ids {
			c.start(id)
		}
		node := c.nodes[c.leader()]
		require.Eventually(b, func() bool { return node.engine.Stats().CanCommit }, 10*time.Second, 10*time.Millisecond)
		leader := NewClusteredStore(node.store, node.engine, node.tr, nil)
		ctx := b.Context()
		const q = "ingest:github"
		payload := make([]byte, 10<<10)
		ro := store.ReceiptOptions{Retention: time.Hour}
		parallel := func(lo, hi int, fn func(int) error) {
			var wg sync.WaitGroup
			for worker := 0; worker < 32; worker++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := lo + worker; i < hi; i += 32 {
						if err := fn(i); err != nil {
							b.Error(err)
							return
						}
					}
				}()
			}
			wg.Wait()
			if b.Failed() {
				b.FailNow()
			}
		}
		parallel(0, n, func(i int) error {
			_, err := leader.SubmitKeyedTask(ctx, &api.SubmitKeyedTaskRequest{Queue: q, SubmissionKey: strconv.Itoa(i), Guarded: true, CurrentState: "ready", AutoTargetState: "working", Payload: payload, Timeout: -1}, ro)
			return err
		})
		db := node.store.DB()
		// With all workers idle, transaction IDs count commits. bbolt writes
		// every allocated page plus one metadata page per successful commit.
		sample := func() (int, int64) {
			var id int
			require.NoError(b, db.View(func(tx *bolt.Tx) error { id = tx.ID(); return nil }))
			stats := db.Stats()
			return id, stats.TxStats.GetPageAlloc()
		}
		b.StartTimer()
		for lo := 0; lo < n; {
			hi := min(n, lo+max(1, n/10))
			id, bytes := sample()
			start := time.Now()
			parallel(lo, hi, func(i int) error {
				claim, err := leader.ClaimGuardedTask(ctx, &api.ClaimGuardedTaskGroupRequest{Queues: []string{q}, CurrentState: "ready", OverrideCurrentState: "working", OperationId: fmt.Sprintf("claim-%d", i)}, ro)
				if err != nil {
					return err
				}
				if claim.Delivery == nil {
					return fmt.Errorf("empty claim at %d", i)
				}
				task := claim.Delivery.Task
				_, err = leader.FinishGuardedTask(ctx, &api.CompleteGuardedTaskRequest{Queue: q, Uuid: task.Task.Uuid, ExpectedRevision: task.Revision, OperationId: fmt.Sprintf("finish-%d", i)}, store.OpComplete, ro)
				return err
			})
			elapsed := time.Since(start)
			end, total := sample()
			commits := float64(end - id)
			require.Positive(b, commits)
			b.Logf("drained=%d commits/s=%.1f bolt_bytes/commit=%.1f", hi, commits/elapsed.Seconds(), float64(total-bytes)/commits+float64(db.Info().PageSize))
			lo = hi
		}
		b.StopTimer()
		for _, id := range c.ids {
			c.kill(id)
		}
	}
}
