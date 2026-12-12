# Tier-1 clustering

Tier-1 clustering replicates the embedded file backend. It provides redundancy
and leader failover without an external database. It does not increase write
throughput because one leader performs all writes.

This feature is implemented. The Helm chart does not configure it. Configure
each node directly with environment variables.

## Architecture

Each node has a local bbolt database. One node is the leader. The leader sends
ordered physical database mutations to the followers. This method preserves
payloads, timestamps, state changes, and task order.

Followers serve local reads. A follower read can be stale. Only the leader
accepts writes. The cluster-aware Go client follows a leader redirect when it
sends a write to a follower.

Nodes use a persistent TCP connection for election and replication traffic.
Clients use CSIL-RPC over a separate persistent TCP connection. Use HTTP for
health checks, cluster status, and Prometheus metrics.

## Consistency and acknowledgements

`CORNDOGS_CLUSTER_ACK_COUNT` controls the number of followers that must apply a
write before the leader acknowledges it.

- The default is `floor(node_count / 2)`. This value permits only a partition
  with a write majority to commit data.
- A value of `0` enables asynchronous replication. Both sides of a network
  partition can then accept writes. Their data can diverge.
- `CORNDOGS_CLUSTER_ASYNC=true` also sets the effective acknowledgement count
  to `0`.

Use at least three nodes for write availability during one node failure. With
the default acknowledgement count, a two-node cluster cannot commit a write
when one node is unavailable.

## Configuration

Set these variables on each node:

| Variable | Default | Description |
| --- | --- | --- |
| `CORNDOGS_CLUSTER_ENABLED` | `false` | Enable the clustered file backend. This setting takes precedence over `STORAGE_BACKEND`. |
| `CORNDOGS_CLUSTER_NODE_ID` | none | Set the stable ID of this node. The ID must be in the peer list. |
| `CORNDOGS_CLUSTER_PEERS` | none | Set the full membership as `id=host:port` entries separated by commas. |
| `CORNDOGS_CLUSTER_LISTEN` | `0.0.0.0:5090` | Listen for cluster TCP traffic. |
| `CORNDOGS_CLUSTER_RPC_ADVERTISE` | none | Advertise the client RPC address as `host:port`. With TLS, the node certificate must be valid for this host. |
| `CORNDOGS_CLUSTER_ACK_COUNT` | `-1` | Set the required follower acknowledgements. `-1` selects the write-majority default. |
| `CORNDOGS_CLUSTER_ASYNC` | `false` | Use asynchronous replication and ignore the acknowledgement count. |
| `CORNDOGS_CLUSTER_RESYNC_ON_BOOT` | `false` | Replace local data with a leader snapshot on each start. |
| `LOGLEVEL` | `info` in a cluster | Use `info` to see snapshot sizes and recovery messages. |
| `CORNDOGS_CLUSTER_REPLLOG_CHUNK_MB` | `64` | Start a new replication log segment at this size. Use `0` for one segment. |
| `CORNDOGS_CLUSTER_HEARTBEAT_TICKS` | `10` | Set the leader heartbeat interval in 100 ms ticks. |
| `CORNDOGS_CLUSTER_FAILURE_TICKS` | `20` | Set the leader failure interval in 100 ms ticks. The value must be at least two times the heartbeat value. |
| `CORNDOGS_LISTEN` | `0.0.0.0:5080` | Listen for client CSIL-RPC TCP connections. |
| `CORNDOGS_HTTP_LISTEN` | `:8080` | Listen for HTTP health and metrics requests. |
| `CORNDOGS_FILESTORE_DIR` | `./corndogs-data` | Store the local database and replication log in this directory. |

Example for the first node in a three-node cluster:

```sh
CORNDOGS_CLUSTER_ENABLED=true \
CORNDOGS_CLUSTER_NODE_ID=n1 \
CORNDOGS_CLUSTER_PEERS=n1=host1:5090,n2=host2:5090,n3=host3:5090 \
CORNDOGS_CLUSTER_LISTEN=0.0.0.0:5090 \
CORNDOGS_CLUSTER_RPC_ADVERTISE=host1:5080 \
CORNDOGS_LISTEN=0.0.0.0:5080 \
CORNDOGS_FILESTORE_DIR=/data \
./corndogs run
```

Use different node IDs, advertised RPC addresses, and data directories for the
other nodes.

## Client configuration

The Go client can use multiple seed addresses:

```go
client := corndogs.NewCluster("host1:5080", "host2:5080", "host3:5080")
```

For the Rust client, give `Transport::connect_with` a comma-separated list
such as `"host1:5080,host2:5080,host3:5080"`. The client keeps one connection
and follows the leader address in a redirect. If a node is unavailable, it
tries the next seed.

Both clients can send a request again after a follower refuses it. If the
reply is lost, the cluster clients can send the same keyed or guarded request
again. They return an uncertain outcome for a legacy write.

The timeout sweep (`CleanUpTimedOut`) is a leader-only write. Configure the
sweeper to follow the leader so it can release expired leases after an election.

## Operations

The cluster uses these network surfaces:

| Address | Protocol | Purpose |
| --- | --- | --- |
| `CORNDOGS_LISTEN` | CSIL-RPC over TCP | Client requests |
| `CORNDOGS_CLUSTER_LISTEN` | Cluster protocol over TCP | Election, replication, and topology updates |
| `CORNDOGS_HTTP_LISTEN` | HTTP | `/healthz`, `/cluster/status`, and optional `/metrics` |

Set `PROMETHEUS_ENABLED=true` on each node to serve `/metrics` at
`CORNDOGS_HTTP_LISTEN`. The default is `false`. Inspect these metrics:

- `corndogs_cluster_is_leader`
- `corndogs_cluster_epoch`
- `corndogs_cluster_applied_lsn`
- `corndogs_cluster_committed_lsn`
- `corndogs_cluster_ack_count`
- `corndogs_cluster_leader_changes_total`

A healthy cluster has one leader. Follower `applied_lsn` values must follow the
leader `committed_lsn` value.

If a node rejoins with stale or divergent data, it catches up from the
replication log or restores a leader snapshot. This operation does not require
operator action.

## Restart and recovery

Each node records a replication position with its data. A position is a batch
LSN and a history tag. The tag identifies the epoch and the leader that wrote
the batch.

Each node keeps its last 64 batches in the same bbolt transactions as the
data and its position. At start, the node removes a partial log record and
replays missing batches from the journal. A history gap outside the journal
requires a log reset. The warning gives the data position and the log position.
The leader removes old log segments after all live followers have passed them.
Followers use the retention position from the leader to remove their old segments.

The election prefers the node with the newest position. The random bid only
breaks a tie. Thus, after a restart of all nodes, a node with all retained
history becomes the leader.

The leader compares the position of each follower with its own history before
it counts an acknowledgement or sends log batches:

- If the follower holds a prefix of the leader history, the follower catches up
  from the log.
- If the follower history differs, or the log no longer holds the batches that
  the follower needs, the leader sends a snapshot. The follower replaces its
  data with the snapshot.
- If the follower holds newer history, the leader steps down. The next election
  selects the node with the newer history.

A node with task data but no recorded position cannot trust LSN 0. This occurs
on a follower from a release before this recovery change. The node does not
stand for election. It waits for a leader snapshot.

Write errors:

| Error | Meaning |
| --- | --- |
| `clustering: no write quorum; write not applied` | The leader rejected the write before it changed data. Retry the same request. |
| `clustering: write not committed to quorum in time; outcome uncertain` | The leader applied the write, but too few followers acknowledged it in time. The write can still become durable. Do not treat this error as proof that nothing changed. |

The regression test `TestFullClusterRestartRecovers` in
`corndogs/server/clustering/restart_test.go` covers these steps: stop all nodes
without a graceful shutdown, restart them on their existing storage, claim
retained tasks, fail over, rejoin a node, and lose and restore the write
majority.

## Upgrade

Stop all nodes of a cluster, upgrade them, then start them. Mixed releases in
one cluster are not supported. On the first start after an upgrade from a
release before this recovery change, followers receive a snapshot from the
leader. The earlier release buffered its replication log and did not write it
at shutdown. Thus, the leader can start with a log position that is older than
its data.

## Limitations

- The cluster has one writer and does not scale write throughput.
- Follower reads are eventually consistent.
- Asynchronous replication can cause divergent data during a network partition.
- The Helm chart supports only the single-replica file backend and does not
  create a Tier-1 cluster.
- The replication log is not fsynced on each append. A host power loss can
  make the leader log older than its data. Process kills are covered.
- A leader writes a batch to its database before it writes the batch to its
  log. If the process stops between these two writes, the unacknowledged write
  stays in the leader data without a log entry.
- These tests do not establish arbitrary network-partition or power-loss
  guarantees.

## Restore one member from the leader

1. Verify that a different member has the correct data and can lead.
2. Set `CORNDOGS_CLUSTER_RESYNC_ON_BOOT=true` on the member that needs repair.
3. Restart that member with its usual data volume. It waits for a leader and
   requests a snapshot. It cannot stand for election during this operation.
4. Read `GET /cluster/status` on the leader. Wait for the member to show
   `admitted: true` and `lag: 0`.
5. Remove the setting. If you keep it, the member requests a new snapshot on
   each start.

Allow space on the leader volume for one compact file per follower that needs
a snapshot. Allow space on the follower volume for the live database and the
incoming file. The follower writes to `corndogs.bolt.restore`. It checks the
CRC of each chunk and the SHA-256 checksum of the complete file before it
replaces the live database. If a connection closes, the follower requests the
next offset again. If the image has expired, the leader starts a new transfer.
The messages `sending snapshot bytes=<n>` and `receiving snapshot bytes=<n>`
give the size of the compact file.

## Diagnose a write refusal

Read `GET /cluster/status` on each node at `CORNDOGS_HTTP_LISTEN`. The
response gives the role, leader, epoch, and write quorum state. On the
leader, check each peer's admission state, acknowledged LSN, lag in batches,
age of the last acknowledgement in seconds, snapshot state, and last error.
The age is null until the first acknowledgement. The leader logs a loss of
write quorum and reports the peer states every 30 seconds until it recovers.
Use `/healthz` for process liveness.

| Metric suffix under `corndogs_cluster_` | Meaning |
| --- | --- |
| `can_commit`, `live_followers` | Write quorum state and number of admitted followers |
| `follower_lag{peer}`, `follower_admitted{peer,reason}` | Lag in batches and current admission state |
| `no_quorum_total`, `write_refusals_total{reason}` | Writes refused without a quorum and refusals by cause |
| `snapshot_total{result}`, `snapshot_bytes` | Transfers sent, received, or failed, and chunk bytes processed |
| `log_resets_total` | Replication log resets after a history gap or snapshot installation |
| `peer_send_errors_total{peer,reason}`, `peer_receive_errors_total{peer,reason}` | Transport errors by peer and cause |
| `send_queue_drops_total{peer}` | Frames dropped before transmission |
