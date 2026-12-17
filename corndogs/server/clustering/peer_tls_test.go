package clustering

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	api "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/CatalystCommunity/corndogs/corndogs/server/store"
	"github.com/stretchr/testify/require"
)

func testPeerCerts(t *testing.T) func(*Settings) {
	dir := t.TempDir()
	write := func(path, kind string, der []byte) string {
		path = dir + "/" + path
		require.NoError(t, os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0600))
		return path
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	require.NoError(t, err)
	path := write("ca", "CERTIFICATE", der)
	serial := int64(1)
	return func(s *Settings) {
		serial++
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, DNSNames: []string{s.NodeID}, KeyUsage: x509.KeyUsageDigitalSignature}
		der, err := x509.CreateCertificate(rand.Reader, cert, ca, &k.PublicKey, key)
		require.NoError(t, err)
		s.CAFile = path
		s.CertFile = write(s.NodeID+".crt", "CERTIFICATE", der)
		der, err = x509.MarshalECPrivateKey(k)
		require.NoError(t, err)
		s.KeyFile = write(s.NodeID+".key", "EC PRIVATE KEY", der)
	}
}

func TestPeerTLSAndSweep(t *testing.T) {
	_, err := peerTLS(Settings{CAFile: "incomplete"})
	require.Error(t, err)
	for _, mode := range []string{"plain", "mtls"} {
		t.Run(mode, func(t *testing.T) {
			c := newRestartCluster(t)
			if mode == "mtls" {
				c.configure = testPeerCerts(t)
			}
			for _, id := range c.ids {
				c.start(id)
			}
			leader := c.leader()
			if mode == "mtls" {
				secure := c.nodes[leader].tr.secure
				// TLS 1.3 can deliver the rejection on the first read.
				for _, cfg := range []*tls.Config{nil, {RootCAs: secure.RootCAs, ServerName: leader}} {
					conn, err := net.DialTimeout("tcp", c.addr[leader], time.Second)
					require.NoError(t, err)
					conn.SetDeadline(time.Now().Add(3 * time.Second))
					if cfg != nil {
						conn = tls.Client(conn, cfg)
					}
					_, _ = conn.Write([]byte{0, 0, 0, 1, byte(FrameSubscribe)})
					_, err = conn.Read(make([]byte, 1))
					require.Error(t, err)
					require.False(t, os.IsTimeout(err))
					conn.Close()
				}
				s := Settings{NodeID: "n1"}
				c.configure(&s)
				s.NodeID = "n2"
				_, err := peerTLS(s)
				require.Error(t, err)
			}
			task, err := c.submit("test-clock", "task")
			require.NoError(t, err)
			_, err = c.claim("test-clock")
			require.NoError(t, err)
			c.converged([]string{task.Uuid})
			req := &api.CleanUpTimedOutRequest{AtTime: time.Now().Add(time.Hour).UnixNano()}
			for _, clock := range []string{"server", "bounded", "client"} {
				t.Run(clock, func(t *testing.T) {
					t.Setenv("CORNDOGS_SWEEP_CLOCK", clock)
					require.NoError(t, store.ConfigureSweep())
					for id, n := range c.nodes {
						cs := NewClusteredStore(n.store, n.engine, n.tr, nil)
						result, err := cs.CleanUpTimedOut(ctxBg(), req)
						if id != leader {
							require.ErrorIs(t, err, ErrNotLeader)
							continue
						}
						if clock == "bounded" {
							require.Error(t, err)
							continue
						}
						require.NoError(t, err)
						if clock == "client" {
							require.Equal(t, int64(1), result.TimedOut)
						} else {
							require.Zero(t, result.TimedOut)
						}
					}
					c.converged([]string{task.Uuid})
					expected := "working"
					if clock == "client" {
						expected = "ready"
					}
					require.Equal(t, expected, c.state(leader, task.Uuid).CurrentState)
				})
			}
		})
	}
}
