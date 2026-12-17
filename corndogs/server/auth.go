package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/config"
	"github.com/CatalystCommunity/corndogs/corndogs/server/csilrpc"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog/log"
	"gopkg.in/yaml.v3"
)

type scope int

const (
	clientScope scope = 1 << iota
	monitorScope
	sweepScope
	adminScope
)

var operationScopes = map[string]scope{
	"SubmitTask": clientScope, "SubmitKeyedTask": clientScope,
	"GetTaskStateByID": clientScope, "GetGuardedTask": clientScope,
	"GetNextTask": clientScope, "GetNextTaskGroup": clientScope,
	"ClaimGuardedTask": clientScope, "ClaimGuardedTaskGroup": clientScope,
	"UpdateTask": clientScope, "UpdateGuardedTask": clientScope,
	"CompleteTask": clientScope, "CompleteGuardedTask": clientScope,
	"CancelTask": clientScope, "CancelGuardedTask": clientScope,
	"LookupSubmission": clientScope, "LookupOperation": clientScope,
	"GetQueues": monitorScope, "GetQueueTaskCounts": monitorScope,
	"GetTaskStateCounts": monitorScope, "GetQueueAndStateCounts": monitorScope,
	"CleanUpTimedOut": sweepScope,
	"GetServerInfo":   clientScope | monitorScope | sweepScope,
}

type tokenFile struct {
	Version int
	Tokens  []*struct {
		Name   string
		SHA256 string
		Scopes []*string
	}
}
type digest [sha256.Size]byte

// A new identity prevents a removed and later re-added token from reviving old sessions.
type identity struct{ hash digest }
type credentials map[*identity]scope
type authenticator struct {
	current                   atomic.Pointer[credentials]
	path                      string
	last                      digest // only the reload loop writes this
	attempts, reloads, denied *prometheus.CounterVec
	lastSuccess               prometheus.Gauge
}

func newAuthenticator(path string, registry prometheus.Registerer) *authenticator {
	counter := func(name, help, label string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: config.PrometheusNamespace, Name: name, Help: help}, []string{label})
	}
	a := &authenticator{path: path,
		attempts:    counter("authentication_attempts_total", "RPC authentication attempts.", "result"),
		reloads:     counter("auth_reload_total", "Token file loads.", "result"),
		denied:      counter("authorization_denials_total", "RPC scope denials.", "operation"),
		lastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{Namespace: config.PrometheusNamespace, Name: "auth_last_successful_reload_timestamp_seconds", Help: "Unix time of the last successful token file load."})}
	if registry != nil {
		registry.MustRegister(a.attempts, a.reloads, a.denied, a.lastSuccess)
	}
	return a
}

func parseCredentials(data []byte, previous *credentials) (credentials, error) {
	// Do not propagate YAML errors. They can include input values.
	var f tokenFile
	d := yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if d.Decode(&f) != nil || d.Decode(new(any)) != io.EOF || f.Version != 1 || f.Tokens == nil {
		return nil, errors.New("expected one version 1 YAML document with a tokens list")
	}
	names := map[string]bool{}
	ids := map[digest]*identity{}
	if previous != nil {
		for id := range *previous {
			ids[id.hash] = id
		}
	}
	next := credentials{}
	for i, t := range f.Tokens {
		var hash digest
		if t == nil || len(t.SHA256) != sha256.Size*2 {
			return nil, fmt.Errorf("invalid hash at token %d", i+1)
		}
		n, err := hex.Decode(hash[:], []byte(t.SHA256))
		if err != nil || n != len(hash) || strings.TrimSpace(t.Name) == "" || names[t.Name] || len(t.Scopes) == 0 {
			return nil, fmt.Errorf("invalid name, hash or scopes at token %d", i+1)
		}
		names[t.Name] = true
		id := ids[hash]
		if id == nil {
			id = &identity{hash}
			ids[hash] = id
		}
		if _, ok := next[id]; ok {
			return nil, fmt.Errorf("duplicate hash at token %d", i+1)
		}
		for _, s := range t.Scopes {
			if s == nil {
				return nil, fmt.Errorf("null scope at token %d", i+1)
			}
			bit := map[string]scope{"client": clientScope, "admin": adminScope, "sweeper": sweepScope, "monitor": monitorScope}[*s]
			if bit == 0 || next[id]&bit != 0 {
				return nil, fmt.Errorf("invalid scope at token %d", i+1)
			}
			next[id] |= bit
		}
	}
	return next, nil
}

func (a *authenticator) reload(force bool) (err error) {
	defer func() {
		if err != nil {
			a.reloads.WithLabelValues("failure").Inc()
		}
	}()
	data, err := os.ReadFile(a.path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	if !force && sum == a.last {
		return nil
	}
	next, err := parseCredentials(data, a.current.Load())
	if err != nil {
		return err
	}
	a.current.Store(&next)
	a.last = sum
	a.reloads.WithLabelValues("success").Inc()
	a.lastSuccess.SetToCurrentTime()
	return nil
}

func (a *authenticator) watch(interval time.Duration) func() {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			force := false
			select {
			case <-stop:
				return
			case <-hup:
				force = true
			case <-ticker.C:
			}
			if err := a.reload(force); err != nil {
				log.Error().Err(err).Msg("token reload failed, keeping the last valid set")
			}
		}
	}()
	return func() { signal.Stop(hup); close(stop) }
}

type session struct {
	a  *authenticator
	id *identity
}
type sessionKey struct{}

// Finish authentication before any multiplexed request can start.
func (a *authenticator) authenticate(conn net.Conn) *session {
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	defer conn.SetDeadline(time.Time{})
	frame, err := csilrpc.ReadLengthPrefixed(conn, 4096)
	if err != nil || frame == nil {
		a.attempts.WithLabelValues("failure").Inc()
		return nil
	}
	req, err := csilrpc.DecodeRpcRequest(frame)
	var match *identity
	if err == nil && req.Service == rpcServiceName && req.Op == opHello && req.Auth != nil && *req.Auth != "" {
		hash := sha256.Sum256([]byte(*req.Auth))
		for id := range *a.current.Load() {
			if subtle.ConstantTimeCompare(hash[:], id.hash[:]) == 1 {
				match = id
			}
		}
	}
	if match == nil {
		a.attempts.WithLabelValues("failure").Inc()
		out, _ := csilrpc.NewRpcResponseTransportError(csilrpc.StatusUnauthenticated, "authentication required").WithID(req.ID).Encode()
		csilrpc.WriteLengthPrefixed(conn, out, 4096)
		return nil
	}
	out, _ := csilrpc.NewRpcResponseOk("$authenticated", nil).WithID(req.ID).Encode()
	if csilrpc.WriteLengthPrefixed(conn, out, 4096) != nil {
		return nil
	}
	a.attempts.WithLabelValues("success").Inc()
	return &session{a, match}
}

// The atomic load is the admission point. Later revocation cannot cancel this call.
func authorize(ctx context.Context, op string) (csilrpc.HandlerOutcome, bool) {
	s, _ := ctx.Value(sessionKey{}).(*session)
	if s == nil {
		return csilrpc.HandlerOutcome{}, true
	}
	granted := (*s.a.current.Load())[s.id]
	if granted == 0 {
		return csilrpc.Transport(csilrpc.StatusUnauthenticated, "credential revoked"), false
	}
	if op == opPing {
		return csilrpc.HandlerOutcome{}, true
	}
	required, known := operationScopes[op]
	if known && granted&(required|adminScope) != 0 {
		return csilrpc.HandlerOutcome{}, true
	}
	if known {
		s.a.denied.WithLabelValues(op).Inc()
	}
	payload, _ := api.EncodeServiceError(*api.NewServiceError(api.CodePermissionDenied, "permission denied"))
	return csilrpc.Reply("ServiceError", payload), false
}
