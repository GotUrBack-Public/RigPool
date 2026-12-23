package link

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// halfCloseGrace is how long the second direction may finish after the first
// one ended.
const halfCloseGrace = 2 * time.Second

// Splice copies between two connections until both directions are done, then
// closes them. It never returns while either connection is still open.
func Splice(a, b net.Conn) {
	defer a.Close()
	defer b.Close()
	done := make(chan error, 2)
	pipe := func(dst, src net.Conn) {
		_, err := io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok && err == nil {
			err = cw.CloseWrite()
		}
		done <- err
	}
	go pipe(a, b)
	go pipe(b, a)
	if err := <-done; err == nil {
		select {
		case <-done:
			return
		case <-time.After(halfCloseGrace):
		}
	}
	a.Close()
	b.Close()
	<-done
}

// Tunnel is a local port whose connections come out at the other PC.
type Tunnel struct {
	ln    net.Listener
	stop  context.CancelFunc
	wg    sync.WaitGroup
	mu    sync.Mutex
	conns map[net.Conn]struct{}

	opened time.Time
	// last is the moment of the latest transfer in nanoseconds since opened,
	// shifted left by one. The lowest bit is set if it went to the other PC.
	last atomic.Int64
}

// OpenTunnel listens on a free loopback port and dials out per connection.
// failed is called if that is not possible while the tunnel is open.
func OpenTunnel(dial func(context.Context) (net.Conn, error), failed func(error)) (*Tunnel, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{ln: ln, stop: cancel, conns: map[net.Conn]struct{}{}, opened: time.Now()}
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		for {
			local, err := ln.Accept()
			if err != nil {
				return
			}
			t.wg.Add(1)
			go func() {
				defer t.wg.Done()
				defer local.Close()
				remote, err := dial(ctx)
				if err != nil {
					if ctx.Err() == nil {
						failed(err)
					}
					return
				}
				if !t.track(local, remote) {
					remote.Close()
					return
				}
				defer t.untrack(local, remote)
				Splice(local, &meter{Conn: remote, t: t})
			}()
		}
	}()
	return t, nil
}

// Addr is the local endpoint in host:port form.
func (t *Tunnel) Addr() string { return t.ln.Addr().String() }

// Traffic reports when bytes last moved, and whether the other PC has to act:
// the last bytes went there, they ask for something, and nothing has come back
// since. The time is zero if there was no traffic yet.
func (t *Tunnel) Traffic() (last time.Time, awaiting bool) {
	v := t.last.Load()
	if v == 0 {
		return time.Time{}, false
	}
	return t.opened.Add(time.Duration(v >> 1)), v&1 == 1
}

// meter notes the traffic of the connection to the other PC.
type meter struct {
	net.Conn
	t *Tunnel

	// The latest command of the RPC protocol: its number, the size of its data
	// as eight bytes, and then the data.
	command byte
	size    []byte
	data    uint64 // bytes still to come
}

// oneWay has a bit for every command that only hands over data, for example a
// part of the model: FREE_BUFFER, BUFFER_CLEAR, SET_TENSOR, INIT_TENSOR,
// MEMSET_TENSOR and SET_TENSOR_2D. The other PC does not reply to them. It does
// not reply to GRAPH_COMPUTE either, but there it has to compute.
const oneWay = 1<<4 | 1<<5 | 1<<6 | 1<<12 | 1<<17 | 1<<18

// follow finds out to which command the end of p belongs.
func (m *meter) follow(p []byte) {
	for i := 0; i < len(p); {
		switch {
		case m.data > 0:
			n := min(m.data, uint64(len(p)-i))
			m.data -= n
			i += int(n)
			continue
		case m.size == nil:
			m.command, m.size = p[i], make([]byte, 0, 8)
		default:
			if m.size = append(m.size, p[i]); len(m.size) == 8 {
				m.data, m.size = binary.LittleEndian.Uint64(m.size), nil
			}
		}
		i++
	}
}

func (m *meter) note(sent int64) { m.t.last.Store(int64(time.Since(m.t.opened))<<1 | sent) }

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.Conn.Read(p)
	if n > 0 {
		m.note(0)
	}
	return n, err
}

// Write notes the transfer before it happens. Afterwards the answer could
// already be here, and the late note would hide it.
func (m *meter) Write(p []byte) (int, error) {
	m.note(1)
	n, err := m.Conn.Write(p)
	if m.follow(p); oneWay>>m.command&1 == 1 {
		m.note(0) // there will be no answer
	}
	return n, err
}

func (m *meter) CloseWrite() error {
	if cw, ok := m.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Close ends all connections and waits until they are gone.
func (t *Tunnel) Close() {
	t.stop()
	t.ln.Close()
	t.mu.Lock()
	for c := range t.conns {
		c.Close()
	}
	t.conns = nil
	t.mu.Unlock()
	t.wg.Wait()
}

func (t *Tunnel) track(cs ...net.Conn) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.conns == nil {
		return false
	}
	for _, c := range cs {
		t.conns[c] = struct{}{}
	}
	return true
}

func (t *Tunnel) untrack(cs ...net.Conn) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, c := range cs {
		delete(t.conns, c)
	}
}
