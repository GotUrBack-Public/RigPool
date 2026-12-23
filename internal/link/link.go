// Package link connects two paired PCs. Everything between them runs over one
// TLS 1.3 port on which both sides must present the key the other one expects.
package link

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/identity"
)

// Protocols spoken on the agent port, chosen during the TLS handshake.
const (
	ProtoControl = "rigpool-ctl/1"
	ProtoRPC     = "rigpool-rpc/1"
)

const (
	dialTimeout      = 3 * time.Second
	handshakeTimeout = 5 * time.Second
)

var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 5 * time.Second, Interval: 2 * time.Second, Count: 3}

// PeerMismatchError reports a device that is not the paired one.
type PeerMismatchError struct{ Want, Got identity.ID }

func (e *PeerMismatchError) Error() string {
	return fmt.Sprintf("falsche Geräte-ID: erwartet %s, gemeldet hat sich %s", e.Want, e.Got)
}

// IsRejection reports whether the other PC refused our own ID.
func IsRejection(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "remote error"
}

// clientConn keeps the refusal of the other PC for a write that fails because
// of it.
type clientConn struct {
	*tls.Conn
	rejection atomic.Pointer[error]
}

func (c *clientConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if IsRejection(err) {
		c.rejection.Store(&err)
	}
	return n, err
}

func (c *clientConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if r := c.rejection.Load(); err != nil && r != nil {
		err = *r
	}
	return n, err
}

// tlsConfig pins the peer's public key. There is no CA, so the standard chain
// check is replaced (not merely disabled) by VerifyConnection.
func tlsConfig(self *identity.Identity, peer identity.ID, protos ...string) *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{self.Cert},
		NextProtos:             protos,
		ClientAuth:             tls.RequireAnyClientCert,
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return verifyPeer(cs.PeerCertificates, peer)
		},
	}
}

func verifyPeer(certs []*x509.Certificate, want identity.ID) error {
	if len(certs) == 0 {
		return errors.New("die Gegenseite hat keinen Geräteschlüssel vorgelegt")
	}
	if got := identity.IDOf(certs[0]); want == "" || got != want {
		return &PeerMismatchError{Want: want, Got: got}
	}
	return nil
}

// IsLAN reports whether an address can only belong to this PC or a local network.
func IsLAN(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}

// Dial opens an authenticated connection to a paired PC in the LAN.
//
// In TLS 1.3 the server checks our certificate after the client side has
// finished, so a refusal of our ID only shows on the first read (IsRejection).
func Dial(ctx context.Context, addr string, self *identity.Identity, peer identity.ID, proto string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("Adresse %q ist ungültig, erwartet wird IP:Port", addr)
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("Adresse %q lässt sich nicht auflösen: %w", host, err)
	}
	lastErr := fmt.Errorf("%s ist keine Adresse im lokalen Netz, RigPool verbindet sich nicht ins Internet", host)
	for _, ip := range ips {
		if !IsLAN(ip) {
			continue
		}
		d := net.Dialer{Timeout: dialTimeout, KeepAliveConfig: keepAlive}
		raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.Unmap().String(), port))
		if err != nil {
			lastErr = err
			continue
		}
		conn := tls.Client(raw, tlsConfig(self, peer, proto))
		hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
		err = conn.HandshakeContext(hctx)
		cancel()
		if err != nil {
			raw.Close()
			return nil, err
		}
		return &clientConn{Conn: conn}, nil
	}
	return nil, lastErr
}
