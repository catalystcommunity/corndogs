# Secure Corndogs

The default configuration accepts RPC connections without authentication.
It uses the client clock for timeout checks. Cluster peers use TCP without TLS.
An upgrade does not change these defaults.

## Select the settings

| Variable | Default | Function |
|---|---|---|
| `CORNDOGS_AUTH_TOKEN_FILE` | Empty | Set the path to the YAML file to require RPC authentication. |
| `CORNDOGS_AUTH_RELOAD_INTERVAL` | `10s` | Set a positive interval between file checks. |
| `CORNDOGS_ALLOW_INSECURE_AUTH` | `false` | Permit tokens without TLS for isolated local tests only. |
| `CORNDOGS_TLS_CERT_FILE` | Empty | Set the path to the RPC server certificate chain. |
| `CORNDOGS_TLS_KEY_FILE` | Empty | Set the path to the RPC server private key. |
| `CORNDOGS_SWEEP_CLOCK` | `client` | Select `client`, `server` or `bounded`. |
| `CORNDOGS_SWEEP_MAX_FUTURE_SKEW` | `5s` | Set the maximum time ahead of the server for `bounded`. Use a nonnegative duration. |
| `CORNDOGS_CLUSTER_TLS_CERT_FILE` | Empty | Set the path to the member certificate chain. |
| `CORNDOGS_CLUSTER_TLS_KEY_FILE` | Empty | Set the path to the member private key. |
| `CORNDOGS_CLUSTER_TLS_CA_FILE` | Empty | Set the path to the CA certificates for peers. |

RPC authentication requires TLS. The server stops at startup if the token file is missing or invalid.
Use the insecure option only on an isolated development network. A person who obtains a bearer token can reuse it.
The supplied clients require verified TLS when you supply a token.

The operations port uses plain HTTP without authentication. Restrict network access to
`/healthz`, `/metrics` and `/cluster/status`. Metrics can contain queue names.
The cluster status can show member addresses. A successful health check does not prove that a token works.

## Create a credential

1. Use a private directory. Run these commands once for each credential.

   ```sh
   umask 077
   corndogs generate-token > token 2> digest
   ```

2. Check that the command succeeded. Give the contents of `token` to the client through a secret manager.
   The token contains 32 random bytes in hexadecimal format. The command computes SHA-256 on the 64 characters without the final newline.
3. Put the contents of `digest` in the server file. Replace the example value below.
   Keep plaintext tokens out of the server file, command arguments, logs and Helm values.

   ```yaml
   version: 1
   tokens:
     - name: coordinator-01
       sha256: "<64 hexadecimal characters from digest>"
       scopes: [client, sweeper]
   ```

4. Set the server certificate and key paths. Set `CORNDOGS_AUTH_TOKEN_FILE` to the YAML file.
   Start the server. Use a certificate with a name that matches the server address.
5. Test the credential. Use a dedicated test queue.

   ```sh
   corndogs timeout -a queue.example.org -q auth-test --tls-ca-file ca.crt --token-file token
   ```

Use a unique name and digest for each token. Specify one or more scopes.
An explicit empty list (`tokens: []`) denies all access. An invalid document does not disable authentication.

## Assign permissions

| Scope | Operations |
|---|---|
| `client` | Submit tasks, claim tasks or groups, update, complete or cancel individual tasks, and look up tasks, submissions or operations. |
| `sweeper` | Run `CleanUpTimedOut` for one queue or all queues. |
| `monitor` | List queues and read all queue and state counts. |
| `admin` | Run every application operation. |

Scopes combine. Each authenticated client can call `GetServerInfo` and send a heartbeat.
Scopes apply to all queues. A task guard checks a revision. It does not identify a user.
For a coordinator that claims work and runs sweeps, use `[client, sweeper]`.
Keep the credential on the coordinator. Workers do not need it.

The client sends a CSIL-RPC `$hello` request to `CorndogsService` with the token in `auth`.
It waits for `$authenticated` before it sends an application request.
An older server returns `$hello-ack`. The authenticated client rejects that reply.
A missing or invalid credential causes transport status 3 or a closed connection.
An operation outside the permitted scopes returns `ServiceError` code 9.
Do not retry either refusal with the same credentials.

## Rotate credentials

1. Add the new entry. Keep the old entry. Replace the complete file atomically.
2. Wait for each server to load the file. To request an immediate reload, send SIGHUP to each server with authentication enabled.
3. Check a new connection with each credential. Update the clients and open new connections.
   A change to a client file does not change an open connection.
4. Remove the old entry. Replace the file again. Check that each server rejects the old credential.

A failed reload leaves the previous set active. Check the error log and correct the file.
The server checks permissions when it admits each RPC. An admitted operation can finish.
A revoked connection receives status 3 on subsequent requests. Close it and connect with a valid token.
A reduction in scope applies to the next operation on the same connection.
Adding a removed digest again does not restore an old connection.

When Prometheus and authentication are enabled, check these metrics.

| Metric | Meaning |
|---|---|
| `corndogs_authentication_attempts_total{result}` | Successful and failed handshakes. |
| `corndogs_authorization_denials_total{operation}` | Requests refused because of scope. |
| `corndogs_auth_reload_total{result}` | Successful and failed loads, including startup. |
| `corndogs_auth_last_successful_reload_timestamp_seconds` | Unix time of the last successful load. |

## Select the sweep clock

The coordinator must continue to call `CleanUpTimedOut`. These settings do not start a timer.

- `client` uses the supplied `at_time` in Unix nanoseconds.
- `server` ignores `at_time`. Use this setting to prevent early release by a caller with a fast clock.
- `bounded` accepts a timestamp up to and including the skew limit. A later timestamp returns code 1 without a change.
  This mode permits early release within the limit. It also accepts past timestamps.

In a cluster, the leader checks the clock after it accepts the proposal. Use the same policy on every member.
Synchronize the clocks of all servers.

## Authenticate cluster members

Use a dedicated peer CA. Issue a separate certificate to each node.
Give the certificate exactly one DNS subject alternative name equal to the node ID.
Use a DNS name for each ID. Include both server and client authentication usages.
Set all three cluster TLS paths on every member. Cluster TLS uses mutual authentication and TLS 1.3.
It is independent of RPC TLS and token authentication.

Upgrade the binaries with these settings off first. Stop all members before you change the peer protocol.
Configure all members and restart them together. A plaintext member cannot communicate with a TLS member.
Check the peer error log and verify quorum and replication at `/cluster/status`.
Restart a member to load a replacement peer certificate. Maintain a quorum during certificate rotation.
Use a CA bundle with both roots during a CA change.

## Use Helm

Use existing Secrets. Mount the complete token Secret so that Kubernetes can replace the file.
Allow time for the volume update before you check the reload.

```yaml
tls:
  enabled: true
  secretName: rpc-server
  caKey: ca.crt
auth:
  secretName: rpc-hashes
  reloadInterval: 10s
  timeoutSecretName: rpc-sweeper
sweep:
  clock: server
```

Store `tokens.yaml` in `rpc-hashes`. The optional timeout CronJob needs a separate Secret with a `token` key.
Grant that credential the `sweeper` scope. The job uses the RPC CA certificate and the client credential.

Disable the timeout CronJob for a cluster. It cannot follow a leader change.
Run sweeps from the coordinator with a cluster client.
For peer TLS, use one release per file store member. Use a separate persistent volume for each member.
Set `storage.backend=file` and `postgresql.enabled=false`. Use the same ordered peer list in all releases.
For example, use these values for the first release.

```yaml
peerTLS:
  secretName: n1-peer
  nodeID: n1
  peers: "n1=n1-corndogs-peer:5090,n2=n2-corndogs-peer:5090,n3=n3-corndogs-peer:5090"
  rpcAdvertise: n1-corndogs:5080
```

Each peer Secret needs `tls.crt`, `tls.key` and `ca.crt`. Use the actual Service names of your releases.
Restrict access to port 5090 to the members.
