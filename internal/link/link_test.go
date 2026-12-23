package link

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/identity"
)

func newID(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// startServer runs a worker-side server whose RPC side echoes.
func startServer(t *testing.T, self *identity.Identity, peer identity.ID) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Self: self, Peer: peer,
		Control: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "hallo") }),
		RPC:     func(c net.Conn) { defer c.Close(); io.Copy(c, c) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
	return ln.Addr().String()
}

func controlGet(addr string, self *identity.Identity, peer identity.ID) (string, error) {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return Dial(ctx, addr, self, peer, ProtoControl)
		}}}
	resp, err := c.Get("https://worker/")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

func TestPairedPCsCanTalk(t *testing.T) {
	main, worker := newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	if got, err := controlGet(addr, main, worker.ID); err != nil || got != "hallo" {
		t.Fatalf("control: %q, %v", got, err)
	}
	c, err := Dial(context.Background(), addr, main, worker.ID, ProtoRPC)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "ping")
	buf := make([]byte, 4)
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("rpc: %q, %v", buf, err)
	}
}

func TestStrangerIsRejectedByWorker(t *testing.T) {
	main, worker, stranger := newID(t), newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	for range 20 { // the alert must arrive reliably, not only when timing is lucky
		if got, err := controlGet(addr, stranger, worker.ID); err == nil {
			t.Fatalf("stranger got an answer: %q", got)
		} else if !IsRejection(err) {
			t.Fatalf("rejection not recognisable: %v", err)
		}
	}
	c, err := Dial(context.Background(), addr, stranger, worker.ID, ProtoRPC)
	if err == nil {
		defer c.Close()
		io.WriteString(c, "ping")
		if n, err := c.Read(make([]byte, 4)); err == nil {
			t.Fatalf("stranger received %d bytes over RPC", n)
		}
	}
}

// net/http reads and writes at the same time. If the refusal is read first, it
// closes the connection, and the failed write is what the caller gets to see.
func TestRejectionIsNotLostWhenWritingFails(t *testing.T) {
	main, worker, stranger := newID(t), newID(t), newID(t)
	c, err := Dial(t.Context(), startServer(t, worker, main.ID), stranger, worker.ID, ProtoControl)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(make([]byte, 1)); !IsRejection(err) {
		t.Fatalf("read: %v", err)
	}
	c.Close()
	if _, err := c.Write([]byte("x")); !IsRejection(err) {
		t.Fatalf("write: %v", err)
	}
}

func TestFakeWorkerIsRejectedByMain(t *testing.T) {
	main, worker, fake := newID(t), newID(t), newID(t)
	addr := startServer(t, fake, main.ID)
	_, err := Dial(context.Background(), addr, main, worker.ID, ProtoRPC)
	var mismatch *PeerMismatchError
	if !errors.As(err, &mismatch) || mismatch.Got != fake.ID {
		t.Fatalf("want PeerMismatchError naming the fake, got %v", err)
	}
}

func TestClientsWithoutKeyOrOldTLSAreRejected(t *testing.T) {
	main, worker := newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	configs := map[string]*tls.Config{
		"no certificate": {InsecureSkipVerify: true, NextProtos: []string{ProtoRPC}},
		"TLS 1.2":        {InsecureSkipVerify: true, NextProtos: []string{ProtoRPC}, MaxVersion: tls.VersionTLS12, Certificates: []tls.Certificate{main.Cert}},
		"no protocol":    {InsecureSkipVerify: true, Certificates: []tls.Certificate{main.Cert}},
	}
	for name, cfg := range configs {
		c, err := tls.Dial("tcp", addr, cfg)
		if err != nil {
			continue
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(c, "ping")
		if n, err := c.Read(make([]byte, 4)); err == nil {
			t.Errorf("%s: received %d bytes", name, n)
		}
		c.Close()
	}
}

func TestEmptyPeerIDTrustsNobody(t *testing.T) {
	id := newID(t)
	if err := verifyPeer(nil, ""); err == nil {
		t.Error("no certificate accepted")
	}
	if err := verifyPeer([]*x509.Certificate{id.Cert.Leaf}, ""); err == nil {
		t.Error("empty expected ID accepted a peer")
	}
}

func TestIsLAN(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "192.168.1.5": true, "10.0.0.1": true, "172.16.9.9": true,
		"169.254.1.1": true, "fe80::1": true, "fd00::1": true, "::ffff:192.168.1.5": true,
		"8.8.8.8": false, "172.32.0.1": false, "100.64.0.1": false, "2001:db8::1": false,
		"::ffff:8.8.8.8": false, "0.0.0.0": false,
	} {
		if got := IsLAN(netip.MustParseAddr(addr)); got != want {
			t.Errorf("IsLAN(%s) = %v", addr, got)
		}
	}
}

func TestDialRefusesInternetAddress(t *testing.T) {
	id := newID(t)
	start := time.Now()
	if _, err := Dial(context.Background(), "8.8.8.8:7420", id, id.ID, ProtoRPC); err == nil {
		t.Fatal("dialled a public address")
	}
	if time.Since(start) > time.Second {
		t.Fatal("tried to connect before refusing")
	}
}

func TestTunnelCarriesDataUnchanged(t *testing.T) {
	main, worker := newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	tun, err := OpenTunnel(func(ctx context.Context) (net.Conn, error) {
		return Dial(ctx, addr, main, worker.ID, ProtoRPC)
	}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()

	data := make([]byte, 32<<20)
	rand.Read(data)
	c, err := net.Dial("tcp", tun.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	go func() {
		io.Copy(c, bytes.NewReader(data))
		c.(*net.TCPConn).CloseWrite()
	}()
	h := sha256.New()
	n, err := io.Copy(h, c)
	if err != nil || n != int64(len(data)) || !bytes.Equal(h.Sum(nil), func() []byte { s := sha256.Sum256(data); return s[:] }()) {
		t.Fatalf("got %d of %d bytes, err %v", n, len(data), err)
	}
}

func TestTunnelCloseEndsOpenConnections(t *testing.T) {
	main, worker := newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	tun, err := OpenTunnel(func(ctx context.Context) (net.Conn, error) {
		return Dial(ctx, addr, main, worker.ID, ProtoRPC)
	}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", tun.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "x")
	io.ReadFull(c, make([]byte, 1))
	closed := make(chan struct{})
	go func() { tun.Close(); close(closed) }()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection survived Close")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hangs")
	}
}

func TestTunnelReportsUnreachablePC(t *testing.T) {
	failed := make(chan error, 1)
	broken := errors.New("kaputt")
	tun, err := OpenTunnel(func(context.Context) (net.Conn, error) { return nil, broken }, func(err error) { failed <- err })
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	c, err := net.Dial("tcp", tun.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	select {
	case err := <-failed:
		if err != broken {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nobody is told")
	}
}

// Silent connections from another device must not lock out the paired PC.
func TestSilentConnectionsDoNotBlock(t *testing.T) {
	main, worker := newID(t), newID(t)
	addr := startServer(t, worker, main.ID)
	for range 2 * maxPending {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	start := time.Now()
	c, err := Dial(t.Context(), addr, main, worker.ID, ProtoRPC)
	if err != nil {
		t.Fatalf("paired PC is locked out: %v", err)
	}
	c.Close()
	if d := time.Since(start); d > handshakeTimeout/2 {
		t.Fatalf("paired PC had to wait %s", d)
	}
}

// Only the race detector can see a failure here.
func TestStopWhileStarting(t *testing.T) {
	id := newID(t)
	for i := range 100 {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		srv := &Server{Self: id, Peer: id.ID, Control: http.NotFoundHandler(), RPC: func(c net.Conn) { c.Close() }}
		go func() { done <- srv.Serve(ctx, ln) }()
		time.Sleep(time.Duration(i) * time.Microsecond)
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestTunnelKnowsWhoseTurnItIs(t *testing.T) {
	other := make(chan net.Conn, 1)
	tun, err := OpenTunnel(func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		other <- b
		return a, nil
	}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer tun.Close()
	expect := func(when string, want bool) time.Time {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			last, awaiting := tun.Traffic()
			if awaiting == want {
				return last
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: awaiting an answer = %v", when, awaiting)
			}
		}
	}
	if !expect("before any traffic", false).IsZero() {
		t.Fatal("reports traffic that never happened")
	}
	local, err := net.Dial("tcp", tun.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	remote := <-other
	buf := make([]byte, 4)
	var last time.Time
	for range 100 { // the answer often arrives before the writer goroutine runs on
		io.WriteString(local, "ping")
		io.ReadFull(remote, buf)
		sent := expect("after the question", true)
		if sent.Before(last) || time.Since(sent) > 5*time.Second {
			t.Fatalf("wrong time: %v after %v", sent, last)
		}
		io.WriteString(remote, "pong")
		if _, err := io.ReadFull(local, buf); err != nil {
			t.Fatal(err)
		}
		last = expect("after the answer", false)
	}
}

// Parts of the model go to the worker without a reply. Once it has taken them,
// it is the main PC that has to act.
func TestTunnelKnowsWhatNeedsNoAnswer(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	tun := &Tunnel{opened: time.Now()}
	m := &meter{Conn: near, t: tun}
	command := func(number byte, size int) []byte {
		return append(binary.LittleEndian.AppendUint64([]byte{number}, uint64(size)), make([]byte, size)...)
	}
	const setTensor, getTensor, graphCompute = 6, 8, 10
	for _, c := range []struct {
		name  string
		bytes []byte
		want  bool
	}{
		{"part of the model", command(setTensor, 100_000), false},
		{"question", command(getTensor, 300), true},
		{"empty question", command(getTensor, 0), true},
		{"work", append(command(setTensor, 5000), command(graphCompute, 2000)...), true},
		{"part of the model again", append(command(getTensor, 10), command(setTensor, 7)...), false},
	} {
		for rest := c.bytes; len(rest) > 0; { // the pieces do not fit the commands
			n := min(len(rest), 1000)
			if len(rest) < 20 {
				n = 1
			}
			written := make(chan bool)
			go func() { m.Write(rest[:n]); close(written) }()
			io.ReadFull(far, make([]byte, 1))
			if _, awaiting := tun.Traffic(); n > 1 && !awaiting {
				t.Fatalf("%s: the other PC is still taking it", c.name)
			}
			io.ReadFull(far, make([]byte, n-1))
			<-written
			rest = rest[n:]
		}
		if _, awaiting := tun.Traffic(); awaiting != c.want {
			t.Errorf("%s: awaiting an answer = %v", c.name, awaiting)
		}
	}
}
