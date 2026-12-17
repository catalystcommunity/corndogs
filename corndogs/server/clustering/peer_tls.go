package clustering

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"time"
)

// A dedicated peer CA signs one DNS identity per member. Node IDs are
// independent of dial addresses (several members can share a host).
func peerTLS(s Settings) (*tls.Config, error) {
	if s.CertFile == "" && s.KeyFile == "" && s.CAFile == "" {
		return nil, nil
	}
	if s.CertFile == "" || s.KeyFile == "" || s.CAFile == "" {
		return nil, fmt.Errorf("peer mTLS requires certificate, key and CA")
	}
	seen := map[string]bool{}
	for _, id := range s.Peers {
		if id == "" || seen[id] || s.PeerAddr[id] == "" {
			return nil, fmt.Errorf("peer TLS requires unique member IDs and addresses")
		}
		seen[id] = true
	}
	pair, err := tls.LoadX509KeyPair(s.CertFile, s.KeyFile)
	if err != nil {
		return nil, err
	}
	ca, err := os.ReadFile(s.CAFile)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, fmt.Errorf("invalid peer CA")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	if err = checkIdentity(leaf, s.NodeID); err != nil {
		return nil, err
	}
	chain := x509.NewCertPool()
	for _, der := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		chain.AddCert(cert)
	}
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: chain, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
			return nil, fmt.Errorf("invalid local peer certificate: %w", err)
		}
	}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}, RootCAs: pool, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}, nil
}

func checkIdentity(cert *x509.Certificate, id string) error {
	if len(cert.DNSNames) != 1 || cert.DNSNames[0] != id || len(cert.IPAddresses) != 0 || cert.VerifyHostname(id) != nil {
		return fmt.Errorf("peer certificate needs one DNS name equal to the member ID")
	}
	return nil
}

func (t *TCPTransport) dialPeer(id, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 3 * time.Second}
	if t.secure == nil {
		return d.Dial("tcp", addr)
	}
	cfg := t.secure.Clone()
	cfg.ServerName = id
	cfg.VerifyConnection = func(state tls.ConnectionState) error { return checkIdentity(state.PeerCertificates[0], id) }
	return tls.DialWithDialer(d, "tcp", addr, cfg)
}
