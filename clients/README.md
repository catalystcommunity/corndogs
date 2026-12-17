# Corndogs clients

The directories under `clients` contain the supported Corndogs client packages.
The [`csil/corndogs.csil`](../csil/corndogs.csil) contract generates their types,
codecs, and service methods. Corndogs supplies a TCP transport and a README for
each package.

Clients are available for Go, Python, Rust, TypeScript, Java, Kotlin, C#, Dart,
Ruby, Elixir, OCaml, Zig, C, and Swift.

## Transport

Corndogs uses CSIL-RPC over a persistent TCP connection. Each frame has a 4-byte
big-endian length prefix. HTTP is not available for RPC. The server uses HTTP
only for health checks and Prometheus metrics.

Open the README in a language directory for installation and usage instructions.
For example, the Go client needs only a server address:

```go
import corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"

client := corndogs.New("corndogs.example.com:5080")
response, err := client.SubmitTask(ctx, corndogs.SubmitTaskRequest{
	Queue: "q",
})
```

Use `corndogs.NewCluster` in Go when you have multiple seed nodes.

## Authenticate a client

All fourteen clients support verified TLS and a token at connection setup.
Use the [server instructions](../docs/security.md) to create a token.
Give the client the token file. Use the system trust store or supply a trusted CA.
Reconnect clients after you change credentials.

| Client | Configuration |
|---|---|
| Go | Set `TLSConfig` and `Token func() (string, error)` on `StreamTransport` or `ClusterTransport`. Pass the transport to `NewCorndogsClient`. Return the token without a newline. |
| Rust | Enable the `tls` feature. Use `ConnectOptions::new().tls(TlsOptions::ca_file(ca)).token_file(path)` with `Transport::connect_options`. |
| Python | Use `TcpTransport(addr, token_file=path, ca_file=ca)` or `await AsyncTcpTransport.connect(addr, token_file=path, ca_file=ca)`. |
| Ruby | Use `TcpTransport.new(addr, token_file: path, ca_file: ca)`. |
| TypeScript | Use `new TcpTransport(addr, {tokenFile: path, caFile: ca})`. |
| Dart | Use `TcpTransport.connect(addr, tokenFile: path, caFile: ca)`. |
| Elixir | Use `Corndogs.Transport.connect(addr, token_file: path, ca_file: ca)`. |
| Java | Use `new TcpTransport(addr, 5000, Path.of(path), context)`. Use a trusted SSLContext or null for system trust. |
| Kotlin | Use `TcpTransport(addr, tokenFile = File(path))`. Set `tls` for a custom SSLContext. |
| C# | Use `new TcpTransport(addr, null, path)` or `AsyncTcpTransport.ConnectAsync(addr, null, path)`. Install the CA in the system trust store. |
| C | Build with `-DCORNDOGS_TLS -lssl -lcrypto`. Use `corndogs_transport_secure(addr, ca, path)`. |
| Zig | Set `pub const corndogs_tls = true;` in the root module. Link libc, ssl and crypto. Include the directory with `corndogs_tls.h`. Use `Transport.connectOptions(allocator, addr, path, ca)`. |
| Swift | Build with `CORNDOGS_BUILD_TLS=1`. Use `TcpTransport(addr, tokenFile: path, caFile: ca)`. |
| OCaml | Build with `CORNDOGS_BUILD_TLS=1`. Use `Transport.connect ~token_file:path ~ca_file:ca addr`. |

Install the OpenSSL development package for secure C, Zig, Swift and OCaml builds.
For Go and Rust clusters, list all permitted destinations as seeds. Include each advertised address.
Authenticated clients only follow redirects to those seeds.


## Resilience operations

Every client includes the resilience operations of Corndogs 0.8.0: keyed
submissions (`SubmitKeyedTask`, `LookupSubmission`) and task guards
(`ClaimGuardedTask`, `UpdateGuardedTask`, `CompleteGuardedTask`, and the other
guarded operations). The transports do not send a request again after it was
possibly sent. They report such a failure as "outcome uncertain". Each language
README shows an example. See [docs/resilience.md](../docs/resilience.md) for the
contract, the server policies, and the upgrade steps.

## Upgrade to csilgen 0.3.3

If you supply a custom transport, implement the reply method in the generated
transport interface. For a successful transport status, return the variant
name and the payload from the same response. The client uses the name to
decode the success value or the service error. See the language README for the
error type.

If you call an encoder directly, check the Go error or the Rust `Result`.
In Swift, use `try`. Handle an encoding failure before you send the request.

## Generated and maintained files

The generation script replaces generated types, codecs, and service methods.
It preserves each Corndogs TCP transport and README. Do not edit a file with a
generated-code notice. Change the CSIL contract and regenerate it.

The CSIL contract sets `emit_readme: false` because the generic quick-start uses
an HTTP carrier that the Corndogs server does not support. Use the Corndogs
README in each client package.

## Regenerate clients

Install the `csilgen` revision in [`generate.sh`](../csil/generate.sh). Then run:

```sh
./csil/generate.sh
```

## Test clients

`run-tests.sh` tests each available language client against a local Corndogs
server. It skips a language if its toolchain is not installed.

```sh
./clients/install-transport-toolchains.sh
source ~/.local/catalyst-tools/env.sh
./clients/run-tests.sh
```

Set `CORNDOGS_E2E` to the address of an existing test server. Set `LANGS` to a
space-separated list if you want to test selected languages.
