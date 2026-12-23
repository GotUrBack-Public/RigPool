package link

import (
	"context"
	"io"
	"net"
	"sync"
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
}

// OpenTunnel listens on a free loopback port and dials out per connection.
// failed is called if that is not possible while the tunnel is open.
func OpenTunnel(dial func(context.Context) (net.Conn, error), failed func(error)) (*Tunnel, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &Tunnel{ln: ln, stop: cancel, conns: map[net.Conn]struct{}{}}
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
				Splice(local, remote)
			}()
		}
	}()
	return t, nil
}

// Addr is the local endpoint in host:port form.
func (t *Tunnel) Addr() string { return t.ln.Addr().String() }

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
