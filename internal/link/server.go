package link

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/identity"
)

// maxPending bounds unauthenticated connections, so that a device in the LAN
// cannot tie up memory by opening sockets and staying silent.
const maxPending = 32

// pendingConns holds connections until they have authenticated. If there are
// too many, the oldest one goes: the paired PC needs only milliseconds, so it is
// the silent ones that are old.
type pendingConns struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (p *pendingConns) add(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.conns) >= maxPending {
		p.conns[0].Close()
		p.conns = slices.Delete(p.conns, 0, 1)
	}
	p.conns = append(p.conns, c)
}

func (p *pendingConns) remove(c net.Conn) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.Index(p.conns, c); i >= 0 {
		p.conns = slices.Delete(p.conns, i, i+1)
	}
}

// Server accepts connections from exactly one paired PC.
type Server struct {
	Self    *identity.Identity
	Peer    identity.ID
	Control http.Handler
	RPC     func(net.Conn) // owns the connection
}

// Serve runs until ctx is cancelled or the listener fails.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	ctl := newConnListener(ln.Addr())
	srv := &http.Server{
		Handler:           s.Control,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       time.Minute,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
	}
	go srv.Serve(ctl)
	stop := context.AfterFunc(ctx, func() { ln.Close() })
	defer func() {
		stop()
		ln.Close()
		srv.Close()
		ctl.Close()
	}()

	lan := LANOnly(ln)
	cfg := tlsConfig(s.Self, s.Peer, ProtoControl, ProtoRPC)
	var pending pendingConns
	for {
		conn, err := lan.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		pending.add(conn)
		go func() {
			tc, err := handshake(ctx, conn, cfg)
			pending.remove(conn)
			if err != nil {
				return
			}
			switch tc.ConnectionState().NegotiatedProtocol {
			case ProtoControl:
				// net/http drops *tls.Conn with an ALPN name it does not know,
				// so hide the concrete type.
				ctl.push(struct{ net.Conn }{tc})
			case ProtoRPC:
				s.RPC(tc)
			default:
				tc.Close()
			}
		}()
	}
}

func handshake(ctx context.Context, conn net.Conn, cfg *tls.Config) (*tls.Conn, error) {
	if tcp, ok := conn.(*net.TCPConn); ok {
		tcp.SetKeepAliveConfig(keepAlive)
	}
	hctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	defer cancel()
	tc := tls.Server(conn, cfg)
	err := tc.HandshakeContext(hctx)
	if err == nil {
		return tc, nil
	}
	var mismatch *PeerMismatchError
	if errors.As(err, &mismatch) {
		slog.Warn("Unbekannter PC abgewiesen", "von", conn.RemoteAddr(), "geräte_id", mismatch.Got)
	} else {
		slog.Debug("TLS-Handshake fehlgeschlagen", "von", conn.RemoteAddr(), "fehler", err)
	}
	// Read what is still in flight before closing. Otherwise the kernel sends a
	// reset that can overtake the TLS alert telling the other PC why.
	if tcp, ok := conn.(*net.TCPConn); ok && hctx.Err() == nil {
		tcp.CloseWrite()
		tcp.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, io.LimitReader(tcp, 64<<10))
	}
	conn.Close()
	return nil, err
}

// LANOnly drops connections that come from outside the local network.
func LANOnly(ln net.Listener) net.Listener { return lanListener{ln} }

type lanListener struct{ net.Listener }

func (l lanListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ap, err := netip.ParseAddrPort(c.RemoteAddr().String())
		if err == nil && IsLAN(ap.Addr()) {
			return c, nil
		}
		slog.Warn("Verbindung von außerhalb des lokalen Netzes abgewiesen", "von", c.RemoteAddr())
		c.Close()
	}
}

// connListener hands already accepted connections to an http.Server.
type connListener struct {
	addr  net.Addr
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newConnListener(addr net.Addr) *connListener {
	return &connListener{addr: addr, conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *connListener) push(c net.Conn) {
	select {
	case l.conns <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *connListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *connListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *connListener) Addr() net.Addr { return l.addr }
