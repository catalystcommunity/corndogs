#!/usr/bin/env bash
#
# Test each installed language client against a Corndogs TCP server. Set
# CORNDOGS_E2E to use an existing server. Otherwise, the script starts a local
# file-backed server. The script skips clients with no installed toolchain.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "${HERE}/.." && pwd)"
CLIENTS="${HERE}"
WORK="$(mktemp -d)"
ALL_LANGS="go python ruby rust typescript elixir dart ocaml zig c csharp java kotlin swift"
LANGS="${LANGS:-$ALL_LANGS}"   # For example: LANGS="go python"

# Load the optional shared toolchain bundle.
CATALYST_TOOLS="${CATALYST_TOOLS:-$HOME/.local/catalyst-tools}"
[ -f "$CATALYST_TOOLS/env.sh" ] && . "$CATALYST_TOOLS/env.sh"

if [[ -n "${CD_TEST_TOKEN:-}" ]]; then export CORNDOGS_BUILD_TLS=1; fi
declare -A RESULT
have() { command -v "$1" >/dev/null 2>&1; }

cleanup() { rm -rf "$WORK"; [ -n "${SERVER_PID:-}" ] && kill "$SERVER_PID" 2>/dev/null; }
trap cleanup EXIT

# --- server ----------------------------------------------------------------
# The client transport dials a bare host:port over TCP. Accept a URL form for
# CORNDOGS_E2E (strip scheme + any path) so an http://host:5080 value still works.
ADDR="${CORNDOGS_E2E:-127.0.0.1:5080}"
ADDR="${ADDR#*://}"; ADDR="${ADDR%%/*}"
HOST="${ADDR%%:*}"; PORT="${ADDR##*:}"
export CORNDOGS_ADDR="${ADDR}"
# Each run uses new resilience queues, so the fixed submission key of a driver
# creates a new task once per run and replays after that.
export CORNDOGS_RUN="${CORNDOGS_RUN:-$(date +%s)-$$}"
# Liveness is a raw TCP connect to the RPC port (no HTTP on :5080 anymore).
server_up() { (exec 3<>"/dev/tcp/${HOST}/${PORT}") 2>/dev/null; }
if ! server_up; then
  if [ -n "${CORNDOGS_E2E:-}" ]; then echo "error: CORNDOGS_E2E=${CORNDOGS_E2E} not reachable" >&2; exit 1; fi
  echo "== starting a local file-backed corndogs server on :5080 =="
  ( cd "${ROOT}/corndogs" && go build -o "${WORK}/corndogs" . ) || { echo "server build failed" >&2; exit 1; }
  mkdir -p "${WORK}/data"
  STORAGE_BACKEND=file CORNDOGS_FILESTORE_DIR="${WORK}/data" "${WORK}/corndogs" run >"${WORK}/server.log" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 1 20); do server_up && break; sleep 0.5; done
  server_up || { echo "server failed to start; see ${WORK}/server.log" >&2; exit 1; }
fi
echo "== server (CSIL-RPC/TCP): ${ADDR} =="

pass() { RESULT[$1]="PASS"; echo "  [$1] PASS"; }
fail() { RESULT[$1]="FAIL"; echo "  [$1] FAIL"; }
skip() { RESULT[$1]="SKIP — $2"; echo "  [$1] SKIP — $2"; }

# --- per-language drivers --------------------------------------------------
# Each driver builds a minimal SubmitTask/GetNextTask round-trip using that language's
# OWN shipped TCP transport (clients/<lang>/transport.*) pointed at $CORNDOGS_ADDR, the
# same code a user runs out of the box. go/python are the CI-gated pair; the rest run
# on a dev machine via catalyst-tools. A driver skips (never fails) when its toolchain
# is absent.
run_go() {
  have go || { skip go "no go toolchain"; return; }
  local w="${WORK}/go"; mkdir -p "$w"
  cat >"$w/main.go" <<'GOEOF'
package main

import (
 "crypto/tls"
 "strings"
 "context"
	"fmt"
	"os"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
)

func main() {
	c := corndogs.New(os.Getenv("CORNDOGS_ADDR")) // CSIL-RPC over TCP, our shipped transport
	if path:=os.Getenv("CD_TEST_TOKEN");path!=""{
        c=corndogs.NewCorndogsClient(&corndogs.StreamTransport{Addr:os.Getenv("CORNDOGS_ADDR"),TLSConfig:&tls.Config{},Token:func()(string,error){
            data,err:=os.ReadFile(path);return strings.TrimSpace(string(data)),err
        }})
    }
    ctx := context.Background()
	if _, err := c.SubmitTask(ctx, corndogs.SubmitTaskRequest{
		Queue: "e2e-go", CurrentState: "s", AutoTargetState: "w", Timeout: -1, Payload: []byte("hi"),
	}); err != nil {
		fmt.Println("submit:", err)
		os.Exit(1)
	}
	r, err := c.GetNextTask(ctx, corndogs.GetNextTaskRequest{Queue: "e2e-go", CurrentState: "s"})
	if err != nil || r.Delivery == nil {
		fmt.Println("claim:", err)
		os.Exit(1)
	}

	// Resilience round trip: keyed submit twice, guarded claim, guarded complete.
	q := "e2e-res-go-" + os.Getenv("CORNDOGS_RUN")
	sub := corndogs.SubmitKeyedTaskRequest{SubmissionKey: "e2e-key", Guarded: true, Queue: q,
		CurrentState: "s", AutoTargetState: "w", Timeout: -1, Payload: []byte("res")}
	first, err := c.SubmitKeyedTask(ctx, sub)
	if err != nil {
		fmt.Println("keyed submit:", err)
		os.Exit(1)
	}
	again, err := c.SubmitKeyedTask(ctx, sub)
	if err != nil || !again.Replayed || again.Receipt.TaskUuid != first.Receipt.TaskUuid {
		fmt.Println("keyed replay:", err, again.Replayed)
		os.Exit(1)
	}
	cl, err := c.ClaimGuardedTask(ctx, corndogs.ClaimGuardedTaskRequest{OperationId: corndogs.NewOperationID(), Queue: q, CurrentState: "s"})
	if err != nil || cl.Delivery == nil || string(cl.Delivery.Payload) != "res" {
		fmt.Println("guarded claim:", err)
		os.Exit(1)
	}
	done, err := c.CompleteGuardedTask(ctx, corndogs.CompleteGuardedTaskRequest{OperationId: corndogs.NewOperationID(),
		Uuid: cl.Delivery.Task.Task.Uuid, Queue: q, ExpectedRevision: cl.Delivery.Task.Revision})
	if err != nil || !done.Task.Terminal {
		fmt.Println("guarded complete:", err)
		os.Exit(1)
	}
	_, err = c.GetGuardedTask(ctx, corndogs.GetGuardedTaskRequest{Uuid: "invalid", Queue: q})
	if code, ok := corndogs.ServiceErrorCode(err); !ok || code != corndogs.CodeInvalidArgument {
		panic(fmt.Sprintf("expected invalid argument, got %v", err))
	}
	fmt.Println("ok", r.Delivery.Task.Uuid)
}
GOEOF
  ( cd "$w"
    go mod init corndogs_rpc_test >/dev/null 2>&1
    go mod edit -replace "github.com/CatalystCommunity/corndogs/clients/corndogs=${CLIENTS}/corndogs"
    go mod tidy >/dev/null 2>&1 && go run . ) >"$w/out.log" 2>&1 && pass go || { fail go; sed 's/^/    /' "$w/out.log" | tail -8; }
}

run_python() {
  have python3 || { skip python "no python3"; return; }
  local w="${WORK}/python"; mkdir -p "$w"
  cat >"$w/main.py" <<'PYEOF'
import os
from corndogs import CorndogsClient, SubmitTaskRequest, GetNextTaskRequest
from corndogs.transport import TcpTransport  # our shipped CSIL-RPC/TCP transport

import asyncio
from corndogs.transport_async import AsyncTcpTransport
async def check_async():
    transport = await AsyncTcpTransport.connect(os.environ["CORNDOGS_ADDR"],
        token_file=os.getenv("CD_TEST_TOKEN"), ca_file=os.getenv("CD_TEST_CA"))
    await transport.ping()
    await transport.close()
asyncio.run(check_async())
tr = TcpTransport(os.environ["CORNDOGS_ADDR"], token_file=os.getenv("CD_TEST_TOKEN"), ca_file=os.getenv("CD_TEST_CA"))
client = CorndogsClient(tr)
client.submit_task(SubmitTaskRequest(
    queue="e2e-py", current_state="s", auto_target_state="w",
    timeout=-1, payload=b"hi", priority=0))
delivery = client.get_next_task(GetNextTaskRequest(
    queue="e2e-py", current_state="s",
    override_timeout=0, override_current_state="", override_auto_target_state="")).delivery
assert delivery is not None, "no task claimed"

# Resilience round trip: keyed submit twice, guarded claim, guarded complete.
from corndogs import SubmitKeyedTaskRequest, ClaimGuardedTaskRequest, CompleteGuardedTaskRequest
q = "e2e-res-py-" + os.environ["CORNDOGS_RUN"]
sub = SubmitKeyedTaskRequest(submission_key="e2e-key", guarded=True, queue=q, current_state="s",
                             auto_target_state="w", timeout=-1, payload=b"res", priority=0)
first = client.submit_keyed_task(sub)
again = client.submit_keyed_task(sub)
assert again.replayed and again.receipt.task_uuid == first.receipt.task_uuid, "no replay"
cl = client.claim_guarded_task(ClaimGuardedTaskRequest(
    operation_id="e2e-claim-" + q, queue=q, current_state="s",
    override_timeout=0, override_current_state="", override_auto_target_state="")).delivery
assert cl is not None and cl.payload == b"res", "guarded claim failed"
done = client.complete_guarded_task(CompleteGuardedTaskRequest(
    operation_id="e2e-done-" + q, uuid=cl.task.task.uuid, queue=q, expected_revision=cl.task.revision))
assert done.task.terminal, "not terminal"
from corndogs import GetGuardedTaskRequest, ServiceErrorRefusal
try:
    client.get_guarded_task(GetGuardedTaskRequest(uuid="invalid", queue=q))
except ServiceErrorRefusal as exc:
    assert exc.value.code == 1
else:
    raise AssertionError("expected invalid argument")
print("ok")
PYEOF
  PYTHONPATH="${CLIENTS}/python" python3 "$w/main.py" >"$w/out.log" 2>&1 && pass python || { fail python; sed 's/^/    /' "$w/out.log" | tail -8; }
}

run_ruby() {
  have ruby || { skip ruby "no ruby"; return; }
  local w="${WORK}/ruby"; mkdir -p "$w"
  cat >"$w/main.rb" <<'RBEOF'
require "corndogs"
require "transport"

tr = TcpTransport.new(ENV.fetch("CORNDOGS_ADDR"), token_file: ENV["CD_TEST_TOKEN"], ca_file: ENV["CD_TEST_CA"])
client = CorndogsClient.new(tr)

client.submit_task(SubmitTaskRequest.new(
  queue: "e2e-ruby", current_state: "s", auto_target_state: "w",
  timeout: -1, payload: "hi".b, priority: 0
))
delivery = client.get_next_task(GetNextTaskRequest.new(
  queue: "e2e-ruby", current_state: "s",
  override_timeout: 0, override_current_state: "", override_auto_target_state: ""
)).delivery
raise "no task claimed" if delivery.nil?

# Resilience round trip: keyed submit twice, guarded claim, guarded complete.
q = "e2e-res-ruby-#{ENV.fetch("CORNDOGS_RUN")}"
sub = SubmitKeyedTaskRequest.new(
  submission_key: "e2e-key", guarded: true, queue: q, current_state: "s",
  auto_target_state: "w", timeout: -1, payload: "res".b, priority: 0
)
first = client.submit_keyed_task(sub)
again = client.submit_keyed_task(sub)
raise "no replay" unless again.replayed && again.receipt.task_uuid == first.receipt.task_uuid
cl = client.claim_guarded_task(ClaimGuardedTaskRequest.new(
  operation_id: "e2e-claim-#{q}", queue: q, current_state: "s",
  override_timeout: 0, override_current_state: "", override_auto_target_state: ""
)).delivery
raise "guarded claim failed" if cl.nil? || cl.payload != "res".b
done = client.complete_guarded_task(CompleteGuardedTaskRequest.new(
  operation_id: "e2e-done-#{q}", uuid: cl.task.task.uuid, queue: q, expected_revision: cl.task.revision
))
raise "not terminal" unless done.task.terminal

begin
  client.get_guarded_task(GetGuardedTaskRequest.new(uuid: "invalid", queue: q))
  raise "expected invalid argument"
rescue CsilCbor::ServiceErrorRefusal => e
  raise unless e.value.code == 1
end
puts "ok"
RBEOF
  ruby -I"${CLIENTS}/ruby/lib" "$w/main.rb" >"$w/out.log" 2>&1 && pass ruby || { fail ruby; sed 's/^/    /' "$w/out.log" | tail -8; }
}

run_rust() {
  have cargo || { skip rust "no cargo"; return; }
  local w="${WORK}/rust"; mkdir -p "$w/src"
  cat >"$w/src/main.rs" <<'RUSTEOF'
use corndogs::{CorndogsClient, SubmitTaskRequest, GetNextTaskRequest};
use corndogs::transport::Transport;

fn main() {
    let addr = std::env::var("CORNDOGS_ADDR").expect("CORNDOGS_ADDR not set");
    let tr = if let Ok(path) = std::env::var("CD_TEST_TOKEN") {
        use corndogs::transport::{ConnectOptions, TlsOptions};
        Transport::connect_options(addr, ConnectOptions::new().token_file(path)
            .tls(TlsOptions::ca_file(std::env::var("CD_TEST_CA").unwrap())))
    } else { Transport::connect(addr) }.expect("connect"); // our shipped CSIL-RPC/TCP transport
    let client = CorndogsClient::new(tr);

    client.submit_task(SubmitTaskRequest {
        queue: "e2e-rust".into(), current_state: "s".into(),
        auto_target_state: "w".into(), timeout: -1, payload: b"hi".to_vec(), priority: 0,
    }).expect("submit_task");

    let got = client.get_next_task(GetNextTaskRequest {
        queue: "e2e-rust".into(), current_state: "s".into(),
        override_timeout: 0, override_current_state: String::new(), override_auto_target_state: String::new(),
    }).expect("get_next_task");

    if got.delivery.is_none() {
        eprintln!("claim: no task returned");
        std::process::exit(1);
    }

    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    let q = format!("e2e-res-rust-{}", std::env::var("CORNDOGS_RUN").expect("CORNDOGS_RUN"));
    let sub = corndogs::SubmitKeyedTaskRequest {
        submission_key: "e2e-key".into(), guarded: true, queue: q.clone(), current_state: "s".into(),
        auto_target_state: "w".into(), timeout: -1, payload: b"res".to_vec(), priority: 0,
    };
    let first = client.submit_keyed_task(sub.clone()).expect("submit_keyed_task");
    let again = client.submit_keyed_task(sub).expect("submit_keyed_task replay");
    assert!(again.replayed && again.receipt.task_uuid == first.receipt.task_uuid, "no replay");
    let cl = client.claim_guarded_task(corndogs::ClaimGuardedTaskRequest {
        operation_id: format!("e2e-claim-{q}"), queue: q.clone(), current_state: "s".into(),
        override_timeout: 0, override_current_state: String::new(), override_auto_target_state: String::new(),
    }).expect("claim_guarded_task").delivery.expect("no guarded delivery");
    assert_eq!(cl.payload, b"res".to_vec());
    let done = client.complete_guarded_task(corndogs::CompleteGuardedTaskRequest {
        operation_id: format!("e2e-done-{q}"), uuid: cl.task.task.uuid.clone(), queue: q,
        expected_revision: cl.task.revision, expected_state: None,
    }).expect("complete_guarded_task");
    assert!(done.task.terminal, "not terminal");

    let refusal = client.get_guarded_task(corndogs::GetGuardedTaskRequest {
        uuid: "invalid".into(), queue: "q".into(),
    });
    assert!(matches!(refusal, Err(corndogs::ClientError::ApplicationServiceError(e)) if e.code == 1));
    println!("ok");
}
RUSTEOF
  cat >"$w/Cargo.toml" <<EOF
[package]
name = "corndogs_rpc_test"
version = "0.0.0"
edition = "2021"
[dependencies]
corndogs = { path = "${CLIENTS}/rust", features = ["tls"] }
EOF
  ( cd "$w" && cargo run -q ) >"$w/out.log" 2>&1 && pass rust || { fail rust; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_c() {
  have cc || { skip c "no c compiler"; return; }
  local w="${WORK}/c"; mkdir -p "$w"
  cat >"$w/main.c" <<'CEOF'
#include "client.gen.h"
#include "transport.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

int main(void) {
    const char *addr = getenv("CORNDOGS_ADDR");
    if (!addr) { fprintf(stderr, "CORNDOGS_ADDR not set\n"); return 1; }

#ifdef CORNDOGS_TLS
    corndogs_transport_t *tr = getenv("CD_TEST_TOKEN")
        ? corndogs_transport_secure(addr, getenv("CD_TEST_CA"), getenv("CD_TEST_TOKEN"))
        : corndogs_transport_connect(addr, 0);
#else
    corndogs_transport_t *tr = corndogs_transport_connect(addr, 0);
#endif
    if (!tr) { fprintf(stderr, "connect failed\n"); return 1; }
    CsilgenTransport client = corndogs_transport_seam(tr);

    SubmitTaskRequest sub = {
        .queue = "e2e-c", .current_state = "s", .auto_target_state = "w",
        .timeout = -1, .payload = {0}, .priority = 0,
    };
    CorndogsServiceSubmitTaskReply sub_resp;
    CsilCodecArena *owner = NULL;
    if (csil_corndogs_submit_task(&client, &sub, &sub_resp, &owner) != 0 ||
        sub_resp.kind != CorndogsServiceSubmitTaskReply_as_submit_task_response) {
        fprintf(stderr, "submit_task failed: %s\n", corndogs_transport_last_error(tr));
        corndogs_transport_close(tr);
        return 1;
    }
    csil_codec_arena_free(owner);

    GetNextTaskRequest next = {
        .queue = "e2e-c", .current_state = "s",
        .override_timeout = 0, .override_current_state = "", .override_auto_target_state = "",
    };
    CorndogsServiceGetNextTaskReply next_resp;
    owner = NULL;
    if (csil_corndogs_get_next_task(&client, &next, &next_resp, &owner) != 0 ||
        next_resp.kind != CorndogsServiceGetNextTaskReply_as_get_next_task_response) {
        fprintf(stderr, "get_next_task failed: %s\n", corndogs_transport_last_error(tr));
        corndogs_transport_close(tr);
        return 1;
    }
    if (!next_resp.value.as_get_next_task_response.delivery) {
        fprintf(stderr, "get_next_task returned no task\n");
        csil_codec_arena_free(owner);
        corndogs_transport_close(tr);
        return 1;
    }
    csil_codec_arena_free(owner);

    /* Resilience round trip: keyed submit twice, guarded claim, guarded complete. */
    const char *run = getenv("CORNDOGS_RUN");
    char q[128], claim_op[160], done_op[160];
    snprintf(q, sizeof q, "e2e-res-c-%s", run ? run : "x");
    snprintf(claim_op, sizeof claim_op, "e2e-claim-%s", q);
    snprintf(done_op, sizeof done_op, "e2e-done-%s", q);
    SubmitKeyedTaskRequest ks = {
        .submission_key = "e2e-key", .guarded = true, .queue = q, .current_state = "s",
        .auto_target_state = "w", .timeout = -1, .payload = {(uint8_t *)"res", 3}, .priority = 0,
    };
    CorndogsServiceSubmitKeyedTaskReply first, again;
    CsilCodecArena *o1 = NULL, *o2 = NULL, *o3 = NULL, *o4 = NULL;
    if (csil_corndogs_submit_keyed_task(&client, &ks, &first, &o1) != 0 ||
        csil_corndogs_submit_keyed_task(&client, &ks, &again, &o2) != 0) {
        fprintf(stderr, "submit_keyed_task failed: %s\n", corndogs_transport_last_error(tr));
        return 1;
    }
    if (first.kind != CorndogsServiceSubmitKeyedTaskReply_as_submit_keyed_task_response ||
        again.kind != CorndogsServiceSubmitKeyedTaskReply_as_submit_keyed_task_response) return 1;
    SubmitKeyedTaskResponse replay = again.value.as_submit_keyed_task_response;
    if (!replay.replayed || strcmp(replay.receipt.task_uuid, first.value.as_submit_keyed_task_response.receipt.task_uuid) != 0) {
        fprintf(stderr, "submit_keyed_task: no replay\n");
        return 1;
    }
    ClaimGuardedTaskRequest cr = {
        .operation_id = claim_op, .queue = q, .current_state = "s",
        .override_timeout = 0, .override_current_state = "", .override_auto_target_state = "",
    };
    CorndogsServiceClaimGuardedTaskReply cl;
    if (csil_corndogs_claim_guarded_task(&client, &cr, &cl, &o3) != 0 ||
        cl.kind != CorndogsServiceClaimGuardedTaskReply_as_claim_guarded_task_response) return 1;
    GuardedDelivery *delivery = cl.value.as_claim_guarded_task_response.delivery;
    if (!delivery || delivery->payload.len != 3 || memcmp(delivery->payload.data, "res", 3) != 0) {
        fprintf(stderr, "claim_guarded_task failed: %s\n", corndogs_transport_last_error(tr));
        return 1;
    }
    CompleteGuardedTaskRequest fr = {
        .operation_id = done_op, .uuid = delivery->task.task.uuid, .queue = q,
        .expected_revision = delivery->task.revision, .expected_state = NULL,
    };
    CorndogsServiceCompleteGuardedTaskReply done;
    if (csil_corndogs_complete_guarded_task(&client, &fr, &done, &o4) != 0 ||
        done.kind != CorndogsServiceCompleteGuardedTaskReply_as_complete_guarded_task_response || !done.value.as_complete_guarded_task_response.task.terminal) {
        fprintf(stderr, "complete_guarded_task failed: %s\n", corndogs_transport_last_error(tr));
        return 1;
    }
    csil_codec_arena_free(o1);
    csil_codec_arena_free(o2);
    csil_codec_arena_free(o3);
    csil_codec_arena_free(o4);

    GetGuardedTaskRequest invalid = {.uuid = "invalid", .queue = q};
    CorndogsServiceGetGuardedTaskReply refused;
    owner = NULL;
    if (csil_corndogs_get_guarded_task(&client, &invalid, &refused, &owner) != 0 ||
        refused.kind != CorndogsServiceGetGuardedTaskReply_as_service_error ||
        refused.value.as_service_error.code != 1) return 1;
    csil_codec_arena_free(owner);
    printf("ok\n");
    corndogs_transport_close(tr);
    return 0;
}
CEOF
  cc -std=c11 -o "$w/test" "$w/main.c" "${CLIENTS}/c/transport.c" -I"${CLIENTS}/c" -pthread ${CD_TEST_TOKEN:+-DCORNDOGS_TLS -lssl -lcrypto} \
    >"$w/out.log" 2>&1 && "$w/test" >>"$w/out.log" 2>&1 && pass c || { fail c; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_dart() {
  have dart || { skip dart "no dart"; return; }
  local w="${WORK}/dart"; mkdir -p "$w/bin"
  cat >"$w/bin/main.dart" <<'DARTEOF'
import 'dart:io';
import 'dart:typed_data';

import 'package:corndogs/corndogs.dart';
import 'package:corndogs/transport.dart'; // our shipped CSIL-RPC/TCP transport

Future<void> main() async {
  final addr = Platform.environment['CORNDOGS_ADDR']!;
  final tr = await TcpTransport.connect(addr, tokenFile: Platform.environment['CD_TEST_TOKEN'], caFile: Platform.environment['CD_TEST_CA']);
  tr.startHeartbeat();
  final client = CorndogsAsyncClient(tr);
  try {
    await client.submitTask(SubmitTaskRequest(
      queue: 'e2e-dart', currentState: 's', autoTargetState: 'w',
      timeout: -1, payload: Uint8List(0), priority: 0,
    ));
    final got = await client.getNextTask(GetNextTaskRequest(
      queue: 'e2e-dart', currentState: 's',
      overrideTimeout: 0, overrideCurrentState: '', overrideAutoTargetState: '',
    ));
    if (got.delivery == null) {
      stderr.writeln('claim: no task returned');
      await tr.close();
      exit(1);
    }
    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    final q = 'e2e-res-dart-${Platform.environment['CORNDOGS_RUN']}';
    final sub = SubmitKeyedTaskRequest(
      submissionKey: 'e2e-key', guarded: true, queue: q, currentState: 's',
      autoTargetState: 'w', timeout: -1, payload: Uint8List.fromList('res'.codeUnits), priority: 0,
    );
    final first = await client.submitKeyedTask(sub);
    final again = await client.submitKeyedTask(sub);
    if (!again.replayed || again.receipt.taskUuid != first.receipt.taskUuid) {
      throw StateError('no replay');
    }
    final cl = (await client.claimGuardedTask(ClaimGuardedTaskRequest(
      operationId: 'e2e-claim-$q', queue: q, currentState: 's',
      overrideTimeout: 0, overrideCurrentState: '', overrideAutoTargetState: '',
    ))).delivery;
    if (cl == null || String.fromCharCodes(cl.payload) != 'res') {
      throw StateError('guarded claim failed');
    }
    final done = await client.completeGuardedTask(CompleteGuardedTaskRequest(
      operationId: 'e2e-done-$q', uuid: cl.task.task.uuid, queue: q, expectedRevision: cl.task.revision,
    ));
    if (!done.task.terminal) throw StateError('not terminal');
    try {
      await client.getGuardedTask(GetGuardedTaskRequest(uuid: 'invalid', queue: q));
      throw StateError('expected invalid argument');
    } on ServiceErrorRefusal catch (e) {
      if (e.value.code != 1) rethrow;
    }
    print('ok');
  } catch (e) {
    stderr.writeln('error: $e');
    await tr.close();
    exit(1);
  }
  await tr.close();
}
DARTEOF
  cat >"$w/pubspec.yaml" <<EOF
name: corndogs_rpc_test
environment:
  sdk: '>=3.0.0 <4.0.0'
dependencies:
  corndogs:
    path: ${CLIENTS}/dart
EOF
  ( cd "$w" && dart pub get >/dev/null 2>&1 && dart run bin/main.dart ) >"$w/out.log" 2>&1 && pass dart || { fail dart; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_csharp() {
  have dotnet || { skip csharp "no dotnet"; return; }
  local w="${WORK}/csharp"; mkdir -p "$w"
  cat >"$w/Program.cs" <<'CSEOF'
using System;
using System.Text;
using corndogs;

var addr = Environment.GetEnvironmentVariable("CORNDOGS_ADDR")
    ?? throw new InvalidOperationException("CORNDOGS_ADDR not set");
await using (var tr = await AsyncTcpTransport.ConnectAsync(addr, null, Environment.GetEnvironmentVariable("CD_TEST_TOKEN")))
    await tr.PingAsync();
var client = new CorndogsClient(new TcpTransport(addr, null, tokenFile: Environment.GetEnvironmentVariable("CD_TEST_TOKEN"))); // our shipped CSIL-RPC/TCP transport (Transport.cs)

client.SubmitTask(new SubmitTaskRequest
{
    Queue = "e2e-csharp", CurrentState = "s", AutoTargetState = "w",
    Timeout = -1, Payload = Encoding.UTF8.GetBytes("hi"), Priority = 0,
});
var delivery = client.GetNextTask(new GetNextTaskRequest
{
    Queue = "e2e-csharp", CurrentState = "s",
    OverrideTimeout = 0, OverrideCurrentState = "", OverrideAutoTargetState = "",
}).Delivery;
if (delivery is null)
{
    Console.WriteLine("claim: no task returned");
    Environment.Exit(1);
}

// Resilience round trip: keyed submit twice, guarded claim, guarded complete.
var q = "e2e-res-csharp-" + Environment.GetEnvironmentVariable("CORNDOGS_RUN");
var sub = new SubmitKeyedTaskRequest
{
    SubmissionKey = "e2e-key", Guarded = true, Queue = q, CurrentState = "s", AutoTargetState = "w",
    Timeout = -1, Payload = Encoding.UTF8.GetBytes("res"), Priority = 0,
};
var first = client.SubmitKeyedTask(sub);
var again = client.SubmitKeyedTask(sub);
if (!again.Replayed || again.Receipt.TaskUuid != first.Receipt.TaskUuid) throw new Exception("no replay");
var cl = client.ClaimGuardedTask(new ClaimGuardedTaskRequest
{
    OperationId = "e2e-claim-" + q, Queue = q, CurrentState = "s",
    OverrideTimeout = 0, OverrideCurrentState = "", OverrideAutoTargetState = "",
}).Delivery ?? throw new Exception("no guarded delivery");
if (Encoding.UTF8.GetString(cl.Payload) != "res") throw new Exception("wrong payload");
var done = client.CompleteGuardedTask(new CompleteGuardedTaskRequest
{
    OperationId = "e2e-done-" + q, Uuid = cl.Task.Task.Uuid, Queue = q, ExpectedRevision = cl.Task.Revision,
});
if (!done.Task.Terminal) throw new Exception("not terminal");
try
{
    client.GetGuardedTask(new GetGuardedTaskRequest { Uuid = "invalid", Queue = q });
    throw new Exception("expected invalid argument");
}
catch (Codec.ServiceErrorRefusal e) when (e.Value.Code == 1) {}
Console.WriteLine("ok");
CSEOF
  cat >"$w/test.csproj" <<EOF
<Project Sdk="Microsoft.NET.Sdk">
  <PropertyGroup>
    <OutputType>Exe</OutputType>
    <TargetFramework>net8.0</TargetFramework>
    <Nullable>enable</Nullable>
    <ImplicitUsings>disable</ImplicitUsings>
    <LangVersion>latest</LangVersion>
  </PropertyGroup>
  <ItemGroup>
    <ProjectReference Include="${CLIENTS}/csharp/corndogs.csproj" />
  </ItemGroup>
</Project>
EOF
  ( cd "$w" && dotnet run ) >"$w/out.log" 2>&1 && pass csharp || { fail csharp; sed 's/^/    /' "$w/out.log" | tail -12; }
}

run_elixir() {
  have mix || { skip elixir "no elixir/mix"; return; }
  local w="${WORK}/elixir"; mkdir -p "$w"
  # A real mix project (not Mix.install in the script): mix compiles the path dep
  # first, so the generated structs exist when the driver script is compiled+run.
  # Drives Corndogs' OWN shipped TCP transport (gen_tcp-based, no :inets/:ssl needed,
  # so no extra_applications and no ${T}/elixir csilgen transport dep).
  cat >"$w/mix.exs" <<EOF
defmodule CorndogsRpcTest.MixProject do
  use Mix.Project
  def project, do: [app: :corndogs_rpc_test, version: "0.0.0", elixir: "~> 1.14", deps: deps()]
  defp deps, do: [{:corndogs, path: "${CLIENTS}/elixir"}]
end
EOF
  cat >"$w/run.exs" <<'EXEOF'
transport = Corndogs.Transport.connect(System.get_env("CORNDOGS_ADDR"), token_file: System.get_env("CD_TEST_TOKEN"), ca_file: System.get_env("CD_TEST_CA"))
client = Csilgen.Generated.CorndogsClient.new(transport)

Csilgen.Generated.CorndogsClient.submit_task(client, %Csilgen.Generated.SubmitTaskRequest{
  queue: "e2e-elixir",
  current_state: "s",
  auto_target_state: "w",
  timeout: -1,
  payload: "hi",
  priority: 0
})

resp =
  Csilgen.Generated.CorndogsClient.get_next_task(client, %Csilgen.Generated.GetNextTaskRequest{
    queue: "e2e-elixir",
    current_state: "s",
    override_timeout: 0,
    override_current_state: "",
    override_auto_target_state: ""
  })

if is_nil(resp.delivery) do
  IO.puts("claim: no task returned")
  System.halt(1)
end

# Resilience round trip: keyed submit twice, guarded claim, guarded complete.
alias Csilgen.Generated.CorndogsClient, as: C
q = "e2e-res-elixir-" <> System.get_env("CORNDOGS_RUN")

sub = %Csilgen.Generated.SubmitKeyedTaskRequest{
  submission_key: "e2e-key",
  guarded: true,
  queue: q,
  current_state: "s",
  auto_target_state: "w",
  timeout: -1,
  payload: "res",
  priority: 0
}

first = C.submit_keyed_task(client, sub)
again = C.submit_keyed_task(client, sub)
true = again.replayed and again.receipt.task_uuid == first.receipt.task_uuid

cl =
  C.claim_guarded_task(client, %Csilgen.Generated.ClaimGuardedTaskRequest{
    operation_id: "e2e-claim-" <> q,
    queue: q,
    current_state: "s",
    override_timeout: 0,
    override_current_state: "",
    override_auto_target_state: ""
  }).delivery

"res" = cl.payload

done =
  C.complete_guarded_task(client, %Csilgen.Generated.CompleteGuardedTaskRequest{
    operation_id: "e2e-done-" <> q,
    uuid: cl.task.task.uuid,
    queue: q,
    expected_revision: cl.task.revision
  })

true = done.task.terminal

try do
  C.get_guarded_task(client, %Csilgen.Generated.GetGuardedTaskRequest{uuid: "invalid", queue: q})
  raise "expected invalid argument"
rescue
  e in Csilgen.Generated.ServiceErrorRefusal -> 1 = e.value.code
end
IO.puts("ok")
EXEOF
  ( cd "$w" && mix deps.get >/dev/null 2>&1 && mix run run.exs ) >"$w/out.log" 2>&1 && pass elixir || { fail elixir; sed 's/^/    /' "$w/out.log" | tail -12; }
}

run_zig() {
  have zig || { skip zig "no zig"; return; }
  local w="${WORK}/zig"; mkdir -p "$w"
  cp "${CLIENTS}"/zig/*.gen.zig "${CLIENTS}/zig/transport.zig" "${CLIENTS}/zig/corndogs_tls.h" "$w/"   # self-contained: gen files + shipped transport (relative @imports)
  cat >"$w/main.zig" <<'ZIGEOF'
const std = @import("std");
const client = @import("client.gen.zig");
const types = @import("types.gen.zig");
const transport = @import("transport.zig");
pub const corndogs_tls = @import("builtin").link_libc;

pub fn main() !void {
    var gpa = std.heap.GeneralPurposeAllocator(.{}){};
    defer _ = gpa.deinit();
    const alloc = gpa.allocator();

    const addr = try std.process.getEnvVarOwned(alloc, "CORNDOGS_ADDR");
    defer alloc.free(addr);

    var tr = transport.Transport.connectOptions(alloc, addr, std.posix.getenv("CD_TEST_TOKEN"), std.posix.getenv("CD_TEST_CA")) catch |err| {
        std.debug.print("connect: {}\n", .{err});
        std.process.exit(1);
    };
    defer tr.close();
    const svc = client.CorndogsClient.init(tr.asCsilgenTransport());

    var arena = std.heap.ArenaAllocator.init(alloc);
    defer arena.deinit();
    const a = arena.allocator();

    var submitted: types.CorndogsServiceSubmitTaskReply = undefined;
    svc.submit_task(a, &types.SubmitTaskRequest{
        .queue = "e2e-zig", .current_state = "s", .auto_target_state = "w",
        .timeout = -1, .payload = "hi", .priority = 0,
    }, &submitted) catch |err| {
        std.debug.print("submit: {}\n", .{err});
        std.process.exit(1);
    };
    if (submitted == .service_error) return error.ServiceRefused;

    var next: types.CorndogsServiceGetNextTaskReply = undefined;
    svc.get_next_task(a, &types.GetNextTaskRequest{
        .queue = "e2e-zig", .current_state = "s",
        .override_timeout = 0, .override_current_state = "", .override_auto_target_state = "",
    }, &next) catch |err| {
        std.debug.print("claim: {}\n", .{err});
        std.process.exit(1);
    };
    if (next == .service_error) return error.ServiceRefused;
    if (next.get_next_task_response.delivery == null) {
        std.debug.print("claim: no task returned\n", .{});
        std.process.exit(1);
    }

    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    const run = try std.process.getEnvVarOwned(a, "CORNDOGS_RUN");
    const q = try std.fmt.allocPrint(a, "e2e-res-zig-{s}", .{run});
    const sub = types.SubmitKeyedTaskRequest{
        .submission_key = "e2e-key", .guarded = true, .queue = q, .current_state = "s",
        .auto_target_state = "w", .timeout = -1, .payload = "res", .priority = 0,
    };
    var first: types.CorndogsServiceSubmitKeyedTaskReply = undefined;
    var again: types.CorndogsServiceSubmitKeyedTaskReply = undefined;
    svc.submit_keyed_task(a, &sub, &first) catch |err| {
        std.debug.print("submit_keyed_task: {}\n", .{err});
        std.process.exit(1);
    };
    if (first == .service_error) return error.ServiceRefused;
    svc.submit_keyed_task(a, &sub, &again) catch |err| {
        std.debug.print("submit_keyed_task replay: {}\n", .{err});
        std.process.exit(1);
    };
    if (again == .service_error) return error.ServiceRefused;
    if (!again.submit_keyed_task_response.replayed or !std.mem.eql(u8, again.submit_keyed_task_response.receipt.task_uuid, first.submit_keyed_task_response.receipt.task_uuid)) {
        std.debug.print("keyed submit: no replay\n", .{});
        std.process.exit(1);
    }
    var claimed: types.CorndogsServiceClaimGuardedTaskReply = undefined;
    svc.claim_guarded_task(a, &types.ClaimGuardedTaskRequest{
        .operation_id = try std.fmt.allocPrint(a, "e2e-claim-{s}", .{q}), .queue = q, .current_state = "s",
        .override_timeout = 0, .override_current_state = "", .override_auto_target_state = "",
    }, &claimed) catch |err| {
        std.debug.print("claim_guarded_task: {}\n", .{err});
        std.process.exit(1);
    };
    if (claimed == .service_error) return error.ServiceRefused;
    const cl = claimed.claim_guarded_task_response.delivery orelse {
        std.debug.print("claim_guarded_task: no task\n", .{});
        std.process.exit(1);
    };
    if (!std.mem.eql(u8, cl.payload, "res")) {
        std.debug.print("claim_guarded_task: wrong payload\n", .{});
        std.process.exit(1);
    }
    var done: types.CorndogsServiceCompleteGuardedTaskReply = undefined;
    svc.complete_guarded_task(a, &types.CompleteGuardedTaskRequest{
        .operation_id = try std.fmt.allocPrint(a, "e2e-done-{s}", .{q}), .uuid = cl.task.task.uuid,
        .queue = q, .expected_revision = cl.task.revision,
    }, &done) catch |err| {
        std.debug.print("complete_guarded_task: {}\n", .{err});
        std.process.exit(1);
    };
    if (done == .service_error) return error.ServiceRefused;
    if (!done.complete_guarded_task_response.task.terminal) {
        std.debug.print("complete_guarded_task: not terminal\n", .{});
        std.process.exit(1);
    }

    var refused: types.CorndogsServiceGetGuardedTaskReply = undefined;
    try svc.get_guarded_task(a, &types.GetGuardedTaskRequest{ .uuid = "invalid", .queue = q }, &refused);
    if (refused != .service_error or refused.service_error.code != 1) return error.ExpectedInvalidArgument;
    std.debug.print("ok\n", .{});
}
ZIGEOF
  ( cd "$w" && zig build-exe ${CD_TEST_TOKEN:+-lc -lssl -lcrypto -I.} --name test -Mroot=main.zig && ./test ) >"$w/out.log" 2>&1 && pass zig || { fail zig; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_ocaml() {
  have dune || { skip ocaml "no dune"; return; }
  local w="${WORK}/ocaml"; mkdir -p "$w/bin"
  echo '(lang dune 3.0)' >"$w/dune-project"
  cp -r "${CLIENTS}/ocaml/lib" "$w/corndogs_src"          # dune: (name corndogs), libraries unix + threads.posix
  touch "$w/corndogs.opam"                                # satisfy the lib's (public_name ...)
  cat >"$w/bin/main.ml" <<'OCAMLEOF'
open Corndogs

let error_message = function
  | `Service_error (e : Types.service_error) -> Printf.sprintf "%Ld: %s" e.code e.message
  | `Decode msg | `Transport msg -> msg

let () =
  let addr = Sys.getenv "CORNDOGS_ADDR" in
  let tr = Transport.connect ?token_file:(Sys.getenv_opt "CD_TEST_TOKEN") ?ca_file:(Sys.getenv_opt "CD_TEST_CA") addr in                      (* our shipped CSIL-RPC/TCP transport *)
  let client = Transport.client tr in
  let submit_req : Types.submit_task_request =
    { queue = "e2e-ocaml"; current_state = "s"; auto_target_state = "w";
      timeout = -1L; payload = Bytes.of_string "hi"; priority = 0L }
  in
  match Client.Corndogs_service.submit_task client submit_req with
  | Error e -> Printf.eprintf "submit: %s\n" (error_message e); exit 1
  | Ok _ ->
    let next_req : Types.get_next_task_request =
      { queue = "e2e-ocaml"; current_state = "s";
        override_timeout = 0L; override_current_state = ""; override_auto_target_state = "" }
    in
    (match Client.Corndogs_service.get_next_task client next_req with
     | Error e -> Printf.eprintf "claim: %s\n" (error_message e); exit 1
     | Ok { delivery = None } -> Printf.eprintf "claim: no task\n"; exit 1
     | Ok { delivery = Some _ } ->
       (* Resilience round trip: keyed submit twice, guarded claim, guarded complete. *)
       let q = "e2e-res-ocaml-" ^ Sys.getenv "CORNDOGS_RUN" in
       let fail what e = Printf.eprintf "%s: %s\n" what e; exit 1 in
       let sub : Types.submit_keyed_task_request =
         { submission_key = "e2e-key"; guarded = true; queue = q; current_state = "s";
           auto_target_state = "w"; timeout = -1L; payload = Bytes.of_string "res"; priority = 0L }
       in
       let submit () : Types.submit_keyed_task_response =
         match Client.Corndogs_service.submit_keyed_task client sub with
         | Ok r -> r | Error e -> fail "submit_keyed_task" (error_message e)
       in
       let first = submit () in
       let again = submit () in
       if not (again.replayed && again.receipt.task_uuid = first.receipt.task_uuid) then fail "replay" "no replay";
       let claim_req : Types.claim_guarded_task_request =
         { operation_id = "e2e-claim-" ^ q; queue = q; current_state = "s";
           override_timeout = 0L; override_current_state = ""; override_auto_target_state = "" }
       in
       let (cl : Types.guarded_delivery) =
         match Client.Corndogs_service.claim_guarded_task client claim_req with
         | Ok { delivery = Some d; _ } -> d
         | Ok _ -> fail "claim_guarded_task" "no task"
         | Error e -> fail "claim_guarded_task" (error_message e)
       in
       if Bytes.to_string cl.payload <> "res" then fail "claim_guarded_task" "payload";
       let done_req : Types.complete_guarded_task_request =
         { operation_id = "e2e-done-" ^ q; uuid = cl.task.task.uuid; queue = q;
           expected_revision = cl.task.revision; expected_state = None }
       in
       (match Client.Corndogs_service.complete_guarded_task client done_req with
        | Ok { task = { terminal = true; _ }; _ } -> ()
        | Ok _ -> fail "complete_guarded_task" "not terminal"
        | Error e -> fail "complete_guarded_task" (error_message e));
       (match Client.Corndogs_service.get_guarded_task client { uuid = "invalid"; queue = q } with
        | Error (`Service_error { code = 1L; _ }) -> ()
        | _ -> fail "get_guarded_task" "expected invalid argument");
       Transport.close tr;
       print_endline "ok")
OCAMLEOF
  echo '(executable (name main) (libraries corndogs))' >"$w/bin/dune"
  ( cd "$w" && dune exec bin/main.exe ) >"$w/out.log" 2>&1 && pass ocaml || { fail ocaml; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_typescript() {
  have node && have npm || { skip typescript "no node/npm"; return; }
  local w="${WORK}/typescript"; mkdir -p "$w"
  # Build the shipped package (tsc -> dist), then a CJS test project depending on it.
  ( cd "${CLIENTS}/typescript" && npm install --no-audit --no-fund >/dev/null 2>&1 && npm run build >/dev/null 2>&1 )
  cat >"$w/main.ts" <<'TSEOF'
import { AsyncApiClient, ServiceErrorRefusal } from "corndogs";
import { TcpTransport } from "corndogs/transport";

async function main() {
  const tr = new TcpTransport(process.env.CORNDOGS_ADDR!, {tokenFile: process.env.CD_TEST_TOKEN, caFile: process.env.CD_TEST_CA}); // our shipped CSIL-RPC/TCP transport
  const client = new AsyncApiClient(tr);
  try {
    await client.corndogs.submitTask({
      queue: "e2e-typescript", currentState: "s", autoTargetState: "w",
      timeout: -1, payload: new TextEncoder().encode("hi"), priority: 0,
    });
    const { delivery } = await client.corndogs.getNextTask({
      queue: "e2e-typescript", currentState: "s",
      overrideTimeout: 0, overrideCurrentState: "", overrideAutoTargetState: "",
    });
    if (!delivery) {
      console.error("claim: no task returned");
      process.exit(1);
    }
    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    const q = "e2e-res-ts-" + process.env.CORNDOGS_RUN;
    const sub = {
      submissionKey: "e2e-key", guarded: true, queue: q, currentState: "s", autoTargetState: "w",
      timeout: -1, payload: new TextEncoder().encode("res"), priority: 0,
    };
    const first = await client.corndogs.submitKeyedTask(sub);
    const again = await client.corndogs.submitKeyedTask(sub);
    if (!again.replayed || again.receipt.taskUuid !== first.receipt.taskUuid) throw new Error("no replay");
    const cl = (await client.corndogs.claimGuardedTask({
      operationId: "e2e-claim-" + q, queue: q, currentState: "s",
      overrideTimeout: 0, overrideCurrentState: "", overrideAutoTargetState: "",
    })).delivery;
    if (!cl || new TextDecoder().decode(cl.payload) !== "res") throw new Error("guarded claim failed");
    const done = await client.corndogs.completeGuardedTask({
      operationId: "e2e-done-" + q, uuid: cl.task.task.uuid, queue: q, expectedRevision: cl.task.revision,
    });
    if (!done.task.terminal) throw new Error("not terminal");
    try {
      await client.corndogs.getGuardedTask({ uuid: "invalid", queue: q });
      throw new Error("expected invalid argument");
    } catch (e) {
      if (!(e instanceof ServiceErrorRefusal) || e.value.code !== 1) throw e;
    }
    console.log("ok");
  } finally {
    await tr.close(); // let node exit
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
TSEOF
  ( cd "$w"
    npm init -y >/dev/null 2>&1
    npm install --no-audit --no-fund "file:${CLIENTS}/typescript" typescript @types/node >/dev/null 2>&1
    npx tsc main.ts --module nodenext --moduleResolution nodenext --target es2022 --skipLibCheck --esModuleInterop --types node >/dev/null 2>&1
    node main.js ) >"$w/out.log" 2>&1 && pass typescript || { fail typescript; sed 's/^/    /' "$w/out.log" | tail -12; }
}

run_java() {
  have javac || { skip java "no javac"; return; }
  local w="${WORK}/java"; mkdir -p "$w/out"
  cat >"$w/RpcExample.java" <<'JAVAEOF'
package csilgen.generated;

public class RpcExample {
    public static void main(String[] args) throws Exception {
        String path = System.getenv("CD_TEST_TOKEN");
        try (TcpTransport tr = new TcpTransport(System.getenv("CORNDOGS_ADDR"), 5000,
                path == null ? null : java.nio.file.Path.of(path), null)) {
            CorndogsClient client = new CorndogsClient(tr);
            client.submitTask(new SubmitTaskRequest(
                "e2e-java", "s", "w", -1L, "hi".getBytes(), 0L));
            GetNextTaskResponse got = client.getNextTask(new GetNextTaskRequest(
                "e2e-java", "s", 0L, "", ""));
            if (got.delivery() == null) {
                System.out.println("claim: no task");
                System.exit(1);
            }
            // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
            String q = "e2e-res-java-" + System.getenv("CORNDOGS_RUN");
            SubmitKeyedTaskRequest sub = new SubmitKeyedTaskRequest(
                "e2e-key", true, q, "s", "w", -1L, "res".getBytes(), 0L);
            SubmitKeyedTaskResponse first = client.submitKeyedTask(sub);
            SubmitKeyedTaskResponse again = client.submitKeyedTask(sub);
            if (!again.replayed() || !again.receipt().taskUuid().equals(first.receipt().taskUuid())) {
                throw new IllegalStateException("no replay");
            }
            GuardedDelivery cl = client.claimGuardedTask(new ClaimGuardedTaskRequest(
                "e2e-claim-" + q, q, "s", 0L, "", "")).delivery();
            if (cl == null || !new String(cl.payload()).equals("res")) {
                throw new IllegalStateException("guarded claim failed");
            }
            CompleteGuardedTaskResponse done = client.completeGuardedTask(new CompleteGuardedTaskRequest(
                "e2e-done-" + q, cl.task().task().uuid(), q, cl.task().revision(), null));
            if (!done.task().terminal()) throw new IllegalStateException("not terminal");
            try {
                client.getGuardedTask(new GetGuardedTaskRequest("invalid", q));
                throw new IllegalStateException("expected invalid argument");
            } catch (CsilCbor.ServiceErrorRefusal e) {
                if (e.value.code() != 1L) throw e;
            }
            System.out.println("ok");
        } catch (Exception e) {
            e.printStackTrace();
            System.exit(1);
        }
    }
}
JAVAEOF
  find "${CLIENTS}/java/src/main/java" -name '*.java' >"$w/srcs"
  echo "$w/RpcExample.java" >>"$w/srcs"
  ( javac -d "$w/out" @"$w/srcs" && java -cp "$w/out" csilgen.generated.RpcExample ) >"$w/out.log" 2>&1 && pass java || { fail java; sed 's/^/    /' "$w/out.log" | tail -10; }
}

run_kotlin() {
  have gradle || { skip kotlin "no gradle (catalyst-tools)"; return; }
  local w="${WORK}/kotlin"; mkdir -p "$w/test-src"
  cat >"$w/test-src/Main.kt" <<'KTEOF'
package community.catalyst.csilgen.generated

fun main() {
    val addr = System.getenv("CORNDOGS_ADDR") ?: error("CORNDOGS_ADDR not set")
    val tr = TcpTransport(addr, tokenFile = System.getenv("CD_TEST_TOKEN")?.let { java.io.File(it) })        // shipped CSIL-RPC/TCP transport, with heartbeat
    tr.startHeartbeat()
    val client = CorndogsClient(tr)

    client.submitTask(SubmitTaskRequest(
        queue = "e2e-kotlin", currentState = "s", autoTargetState = "w",
        timeout = -1, payload = "hi".toByteArray(), priority = 0,
    ))
    val delivery = client.getNextTask(GetNextTaskRequest(
        queue = "e2e-kotlin", currentState = "s",
        overrideTimeout = 0, overrideCurrentState = "", overrideAutoTargetState = "",
    )).delivery
    if (delivery == null) {
        System.err.println("claim: no task returned")
        kotlin.system.exitProcess(1)
    }

    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    val q = "e2e-res-kotlin-" + System.getenv("CORNDOGS_RUN")
    val sub = SubmitKeyedTaskRequest(
        submissionKey = "e2e-key", guarded = true, queue = q, currentState = "s",
        autoTargetState = "w", timeout = -1, payload = "res".toByteArray(), priority = 0,
    )
    val first = client.submitKeyedTask(sub)
    val again = client.submitKeyedTask(sub)
    check(again.replayed && again.receipt.taskUuid == first.receipt.taskUuid) { "no replay" }
    val cl = client.claimGuardedTask(ClaimGuardedTaskRequest(
        operationId = "e2e-claim-$q", queue = q, currentState = "s",
        overrideTimeout = 0, overrideCurrentState = "", overrideAutoTargetState = "",
    )).delivery ?: error("no guarded delivery")
    check(String(cl.payload) == "res") { "wrong payload" }
    val done = client.completeGuardedTask(CompleteGuardedTaskRequest(
        operationId = "e2e-done-$q", uuid = cl.task.task.uuid, queue = q, expectedRevision = cl.task.revision,
    ))
    check(done.task.terminal) { "not terminal" }
    try {
        client.getGuardedTask(GetGuardedTaskRequest(uuid = "invalid", queue = q))
        error("expected invalid argument")
    } catch (e: ServiceErrorRefusal) {
        check(e.value.code == 1uL)
    }
    println("ok")
}
KTEOF
  echo 'rootProject.name = "corndogs_rpc_test"' >"$w/settings.gradle.kts"
  cat >"$w/build.gradle.kts" <<EOF
plugins { kotlin("jvm") version "2.0.21"; application }
repositories { mavenCentral() }
kotlin { jvmToolchain(17) }
sourceSets.main {
  kotlin.srcDir("${CLIENTS}/kotlin/src/main/kotlin")  // includes shipped TcpTransport.kt
  kotlin.srcDir("$w/test-src")
}
application { mainClass.set("community.catalyst.csilgen.generated.MainKt") }
EOF
  ( cd "$w" && gradle -q --console=plain --no-daemon run ) >"$w/out.log" 2>&1 && pass kotlin || { fail kotlin; sed 's/^/    /' "$w/out.log" | tail -14; }
}

run_swift() {
  have swiftc || { skip swift "no swiftc"; return; }
  local w="${WORK}/swift-runner"; mkdir -p "$w/Sources/CorndogsRpcTest"
  cat >"$w/Package.swift" <<EOF
// swift-tools-version:5.9
import PackageDescription
let package = Package(
    name: "corndogs_rpc_test",
    dependencies: [
        .package(path: "${CLIENTS}/swift")
    ],
    targets: [
        .executableTarget(
            name: "CorndogsRpcTest",
            dependencies: [.product(name: "corndogs", package: "swift")]
        )
    ]
)
EOF
  cat >"$w/Sources/CorndogsRpcTest/main.swift" <<'SWIFTEOF'
import Foundation
import Corndogs

guard let addr = ProcessInfo.processInfo.environment["CORNDOGS_ADDR"] else {
    print("CORNDOGS_ADDR not set"); exit(1)
}

let tr = TcpTransport(addr, tokenFile: ProcessInfo.processInfo.environment["CD_TEST_TOKEN"], caFile: ProcessInfo.processInfo.environment["CD_TEST_CA"])   // our shipped CSIL-RPC/TCP transport
let client = CorndogsClient(transport: tr)

do {
    _ = try client.submitTask(SubmitTaskRequest(
        queue: "e2e-swift", currentState: "s", autoTargetState: "w",
        timeout: -1, payload: Array("hi".utf8), priority: 0))

    let next = try client.getNextTask(GetNextTaskRequest(
        queue: "e2e-swift", currentState: "s",
        overrideTimeout: 0, overrideCurrentState: "", overrideAutoTargetState: ""))

    guard next.delivery != nil else {
        print("claim: no task returned"); exit(1)
    }

    // Resilience round trip: keyed submit twice, guarded claim, guarded complete.
    let q = "e2e-res-swift-" + (ProcessInfo.processInfo.environment["CORNDOGS_RUN"] ?? "x")
    let sub = SubmitKeyedTaskRequest(
        submissionKey: "e2e-key", guarded: true, queue: q, currentState: "s",
        autoTargetState: "w", timeout: -1, payload: Array("res".utf8), priority: 0)
    let first = try client.submitKeyedTask(sub)
    let again = try client.submitKeyedTask(sub)
    guard again.replayed, again.receipt.taskUuid == first.receipt.taskUuid else {
        print("keyed submit: no replay"); exit(1)
    }
    guard let cl = try client.claimGuardedTask(ClaimGuardedTaskRequest(
        operationId: "e2e-claim-" + q, queue: q, currentState: "s",
        overrideTimeout: 0, overrideCurrentState: "", overrideAutoTargetState: "")).delivery,
        cl.payload == Array("res".utf8) else {
        print("guarded claim failed"); exit(1)
    }
    let done = try client.completeGuardedTask(CompleteGuardedTaskRequest(
        operationId: "e2e-done-" + q, uuid: cl.task.task.uuid, queue: q, expectedRevision: cl.task.revision))
    guard done.task.terminal else { print("not terminal"); exit(1) }
    do {
        _ = try client.getGuardedTask(GetGuardedTaskRequest(uuid: "invalid", queue: q))
        print("expected invalid argument"); exit(1)
    } catch let e as ServiceErrorRefusal {
        guard e.value.code == 1 else { throw e }
    }
    print("ok")
} catch {
    print("error: \(error)"); exit(1)
}
SWIFTEOF
  ( cd "$w" && swift run ) >"$w/out.log" 2>&1 && pass swift || { fail swift; sed 's/^/    /' "$w/out.log" | tail -10; }
}

echo "== running client E2E (work dir ${WORK}) =="
for lang in $LANGS; do
  echo "-- ${lang} --"
  case "$lang" in
    go) run_go;; python) run_python;; ruby) run_ruby;; rust) run_rust;;
    c) run_c;; dart) run_dart;; csharp) run_csharp;; elixir) run_elixir;;
    zig) run_zig;; ocaml) run_ocaml;; typescript) run_typescript;;
    java) run_java;; kotlin) run_kotlin;; swift) run_swift;;
    *) skip "$lang" "driver not yet implemented";;
  esac
done

# --- summary ---------------------------------------------------------------
echo; echo "== summary =="
fails=0
for lang in $LANGS; do
  printf "  %-11s %s\n" "$lang" "${RESULT[$lang]:-?}"
  case "${RESULT[$lang]:-}" in FAIL) fails=$((fails+1));; esac
done
[ "$fails" -eq 0 ] && echo "OK" || { echo "${fails} language(s) failed"; exit 1; }
