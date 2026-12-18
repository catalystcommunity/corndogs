package server

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/csilrpc"
	"github.com/CatalystCommunity/corndogs/corndogs/server/implementations"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func credential(name, secret, scopes string) string {
	return fmt.Sprintf("  - name: %s\n    sha256: %x\n    scopes: [%s]\n", name, sha256.Sum256([]byte(secret)), scopes)
}
func loadTestTokens(t *testing.T, a *authenticator, entries ...string) {
	t.Helper()
	content := "version: 1\ntokens:\n" + strings.Join(entries, "")
	if len(entries) == 0 {
		content = "version: 1\ntokens: []\n"
	}
	require.NoError(t, os.WriteFile(a.path, []byte(content), 0600))
	require.NoError(t, a.reload(false))
}
func TestRPCPermissions(t *testing.T) {
	routes := buildRPCRoutes(&implementations.V1Alpha1Server{})
	svc := reflect.TypeOf((*api.CorndogsService)(nil)).Elem()
	require.Len(t, routes, svc.NumMethod())
	require.Len(t, operationScopes, svc.NumMethod())
	for i := 0; i < svc.NumMethod(); i++ {
		op := svc.Method(i).Name
		require.Contains(t, routes, op)
		require.NotZero(t, operationScopes[op], op)
	}
	a := newAuthenticator(t.TempDir()+"/tokens", nil)
	for _, role := range []string{"client", "monitor", "sweeper", "admin"} {
		loadTestTokens(t, a, credential("one", "secret", role))
		for id := range *a.current.Load() {
			ctx := context.WithValue(context.Background(), sessionKey{}, &session{a, id})
			for op := range routes {
				allowed := role == "admin" || op == "GetServerInfo"
				switch op {
				case "GetQueues", "GetQueueTaskCounts", "GetTaskStateCounts", "GetQueueAndStateCounts":
					allowed = allowed || role == "monitor"
				case "CleanUpTimedOut":
					allowed = allowed || role == "sweeper"
				default:
					allowed = allowed || role == "client"
				}
				outcome, ok := authorize(ctx, op)
				require.Equal(t, allowed, ok, role+" "+op)
				if !ok {
					require.Equal(t, "ServiceError", outcome.Variant)
					e, err := api.DecodeServiceError(outcome.Payload)
					require.NoError(t, err)
					require.Equal(t, api.CodePermissionDenied, e.Code)
				}
			}
			_, ok := authorize(ctx, "unmapped")
			require.False(t, ok)
		}
	}
}

func TestTokenRotationDuringOperation(t *testing.T) {
	reg := prometheus.NewRegistry()
	a := newAuthenticator(t.TempDir()+"/tokens", reg)
	old := credential("old", "first", "client, sweeper")
	next := credential("new", "second", "admin")
	loadTestTokens(t, a, old)
	started, release := make(chan struct{}), make(chan struct{})
	routes := map[string]rpcHandlerFunc{
		"CleanUpTimedOut": func(context.Context, []byte) (string, []byte, error) {
			close(started)
			<-release
			return "CleanUpTimedOutResponse", nil, nil
		},
	}
	open := func(secret string, ok bool) net.Conn {
		t.Helper()
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close() })
		client.SetDeadline(time.Now().Add(5 * time.Second))
		go serveConn(server, routes, a)
		hello := csilrpc.NewRpcRequest(rpcServiceName, opHello, nil).WithID(0)
		if secret != "" {
			hello = hello.WithAuth(secret)
		}
		sendRequest(t, client, hello)
		ack := readReply(t, client)
		if ok {
			require.NotNil(t, ack.Variant)
			require.Equal(t, "$authenticated", *ack.Variant)
		} else {
			require.Equal(t, csilrpc.StatusUnauthenticated, ack.Status)
		}
		return client
	}
	open("", false)
	open("wrong", false)
	first := open("first", true)
	loadTestTokens(t, a, old, next)
	open("first", true)
	second := open("second", true)
	for _, bad := range []string{"", "bad: [private-value", "version: 1\ntokens: null", "version: 1\ntokens: [null]", "version: 1\ntokens:\n" + credential("bad", "token", "client, null"), "version: 1\ntokens:\n" + old + old, "version: 1\ntokens:\n" + credential("bad", "private-value", "other"), "version: 1\ntokens: []\n---\n{}"} {
		require.NoError(t, os.WriteFile(a.path, []byte(bad), 0600))
		err := a.reload(true)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "private-value")
		open("first", true)
	}
	req := csilrpc.NewRpcRequest(rpcServiceName, "CleanUpTimedOut", nil)
	sendRequest(t, first, req.WithID(1))
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	// The same connection must see the new scopes while call 1 is blocked.
	loadTestTokens(t, a, credential("old", "first", "client"), next)
	sendRequest(t, first, req.WithID(2))
	denied := readReply(t, first)
	require.Equal(t, uint64(2), *denied.ID)
	require.Equal(t, "ServiceError", *denied.Variant)
	loadTestTokens(t, a, next)
	open("first", false)
	sendRequest(t, first, req.WithID(3))
	require.Equal(t, csilrpc.StatusUnauthenticated, readReply(t, first).Status)
	close(release)
	done := readReply(t, first)
	require.Equal(t, uint64(1), *done.ID)
	require.Equal(t, "CleanUpTimedOutResponse", *done.Variant)
	loadTestTokens(t, a, old, next)
	ping := csilrpc.NewRpcRequest(rpcServiceName, opPing, nil)
	sendRequest(t, first, ping)
	require.Equal(t, csilrpc.StatusUnauthenticated, readReply(t, first).Status)
	sendRequest(t, second, ping)
	require.Equal(t, "$pong", *readReply(t, second).Variant)
	loadTestTokens(t, a)
	open("first", false)
	families, err := reg.Gather()
	require.NoError(t, err)
	require.Len(t, families, 4)
}

func sendRequest(t *testing.T, c net.Conn, req csilrpc.RpcRequest) {
	t.Helper()
	b, err := req.Encode()
	require.NoError(t, err)
	require.NoError(t, csilrpc.WriteLengthPrefixed(c, b, 4096))
}
func readReply(t *testing.T, c net.Conn) csilrpc.RpcResponse {
	t.Helper()
	b, err := csilrpc.ReadLengthPrefixed(c, 4096)
	require.NoError(t, err)
	resp, err := csilrpc.DecodeRpcResponse(b)
	require.NoError(t, err)
	return resp
}

func TestAuthenticatedTLS(t *testing.T) {
	ca := newTestCA(t)
	dir := t.TempDir()
	ca.issue(t, dir, 2)
	cert, err := tls.LoadX509KeyPair(dir+"/tls.crt", dir+"/tls.key")
	require.NoError(t, err)
	for _, enabled := range []bool{true, false} {
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
		require.NoError(t, err)
		defer ln.Close()
		var a *authenticator
		if enabled {
			a = newAuthenticator(dir+"/tokens", nil)
			loadTestTokens(t, a, credential("one", "good", "client"))
		}
		go serveRPC(ln, &implementations.V1Alpha1Server{}, a)
		tr := &api.StreamTransport{Addr: ln.Addr().String(), TLSConfig: &tls.Config{RootCAs: ca.pool}, Token: func() (string, error) { return "good", nil }}
		defer tr.Close()
		client := api.NewCorndogsClient(tr)
		_, err = client.GetServerInfo(context.Background(), api.GetServerInfoRequest{})
		if !enabled {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		_, err = client.CleanUpTimedOut(context.Background(), api.CleanUpTimedOutRequest{})
		code, ok := api.ServiceErrorCode(err)
		require.True(t, ok)
		require.Equal(t, api.CodePermissionDenied, code)
		_, err = client.CancelTask(context.Background(), api.CancelTaskRequest{})
		code, ok = api.ServiceErrorCode(err)
		require.True(t, ok)
		require.Equal(t, api.CodeInvalidArgument, code)
		loadTestTokens(t, a)
		_, err = client.GetServerInfo(context.Background(), api.GetServerInfoRequest{})
		require.ErrorIs(t, err, api.ErrNotApplied)
		require.NotErrorIs(t, err, api.ErrOutcomeUncertain)
	}
}

func TestAuthStartupAndPolling(t *testing.T) {
	// Each simulated server start has its own metrics registry.
	previous := prometheus.DefaultRegisterer
	defer func() { prometheus.DefaultRegisterer = previous }()
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	t.Setenv("CORNDOGS_AUTH_TOKEN_FILE", "")
	t.Setenv("CORNDOGS_ALLOW_INSECURE_AUTH", "false")
	a, stop, err := startAuthentication(false)
	require.NoError(t, err)
	require.Nil(t, a)
	stop()
	path := t.TempDir() + "/tokens"
	t.Setenv("CORNDOGS_AUTH_TOKEN_FILE", path)
	t.Setenv("CORNDOGS_AUTH_RELOAD_INTERVAL", "5ms")
	_, _, err = startAuthentication(true)
	require.Error(t, err)
	require.NoError(t, os.WriteFile(path, []byte("version: 1\ntokens: []"), 0600))
	_, _, err = startAuthentication(false)
	require.ErrorContains(t, err, "requires RPC TLS")
	t.Setenv("CORNDOGS_ALLOW_INSECURE_AUTH", "true")
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	a, stop, err = startAuthentication(false)
	require.NoError(t, err)
	defer stop()
	require.NoError(t, os.WriteFile(path+".next", []byte("version: 1\ntokens:\n"+credential("new", "secret", "admin")), 0600))
	require.NoError(t, os.Rename(path+".next", path))
	require.Eventually(t, func() bool { return len(*a.current.Load()) == 1 }, time.Second, 5*time.Millisecond)
}
