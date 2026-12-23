// Package worker lends this PC's memory to the paired main PC.
package worker

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/ctl"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/link"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/netif"
	"github.com/GotUrBack-Public/RigPool/internal/sysmem"
)

// Agent owns the ggml-rpc-server on this PC.
type Agent struct {
	Install llama.Install
	Devices string // passed to ggml-rpc-server -d, empty for its default
	Threads int    // 0 for the default
	Cache   bool   // keep received weights on disk
	// MainTimeout is how long the main PC may stay silent before its memory
	// is released. Zero means 15 seconds.
	MainTimeout time.Duration
	// FreeRAM measures the free memory in MiB. Nil means the real one.
	FreeRAM func() (uint64, error)

	startMu sync.Mutex // serialises session changes

	mu       sync.Mutex
	version  llama.Version
	session  *session
	lastSeen time.Time
}

type session struct {
	id    string
	owner string // see ctl.HeaderInstance
	rpc   *llama.RPCServer
	conns map[net.Conn]struct{}
}

// Run serves the paired main PC until ctx ends. It leaves no process behind.
func (a *Agent) Run(ctx context.Context, ln net.Listener, self *identity.Identity, main identity.ID) error {
	if a.MainTimeout == 0 {
		a.MainTimeout = 15 * time.Second
	}
	if a.FreeRAM == nil {
		a.FreeRAM = sysmem.AvailableMiB
	}
	if err := a.refreshVersion(ctx); err != nil {
		ln.Close()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() { defer close(watchDone); a.watchMain(ctx) }()
	srv := &link.Server{Self: self, Peer: main, Control: a.handler(), RPC: a.serveRPC}
	err := srv.Serve(ctx, ln)
	cancel()
	<-watchDone
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.end()
	return err
}

// LlamaVersion returns the version found at start.
func (a *Agent) LlamaVersion() llama.Version {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.version
}

func (a *Agent) refreshVersion(ctx context.Context) error {
	v, err := a.Install.Version(ctx)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.version = v
	a.mu.Unlock()
	return nil
}

func (a *Agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ctl.PathStatus, func(w http.ResponseWriter, r *http.Request) {
		a.seen(r.Header.Get(ctl.HeaderInstance))
		reply(w, http.StatusOK, a.status(r))
	})
	mux.HandleFunc("POST "+ctl.PathSession, func(w http.ResponseWriter, r *http.Request) {
		if err := a.begin(r.Context(), r.Header.Get(ctl.HeaderInstance)); err != nil {
			slog.Error("Start für den Hauptrechner fehlgeschlagen", "fehler", err)
			reply(w, http.StatusInternalServerError, ctl.Failure{Error: err.Error()})
			return
		}
		reply(w, http.StatusOK, a.status(r))
	})
	mux.HandleFunc("DELETE "+ctl.PathSession, func(w http.ResponseWriter, r *http.Request) {
		a.startMu.Lock()
		if a.owns(r.Header.Get(ctl.HeaderInstance)) && a.end() {
			slog.Info("Hauptrechner hat sich abgemeldet, Speicher ist wieder frei")
		}
		a.startMu.Unlock()
		reply(w, http.StatusOK, a.status(r))
	})
	return mux
}

func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// seen notes a sign of life, but only of the program the session belongs to.
func (a *Agent) seen(instance string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.session != nil && a.session.owner == instance {
		a.lastSeen = time.Now()
	}
}

func (a *Agent) owns(instance string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session != nil && a.session.owner == instance
}

// busy reports whether another program on the main PC uses this worker. After
// a crash there the worker is free again as soon as heartbeats are missing.
func (a *Agent) busy(instance string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session != nil && a.session.owner != instance && time.Since(a.lastSeen) < a.MainTimeout/2
}

func (a *Agent) status(r *http.Request) ctl.Status {
	st := ctl.Status{OS: runtime.GOOS}
	st.Hostname, _ = os.Hostname()
	st.FreeRAMMiB, _ = a.FreeRAM()
	if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok {
		st.Link, _ = netif.Of(local) // stays unknown on errors
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st.Llama = a.version
	if s := a.session; s != nil {
		st.Session = &ctl.Session{ID: s.id, Alive: s.rpc.Alive(), Devices: s.rpc.Devices}
		if !st.Session.Alive {
			st.Session.Exit = s.rpc.Problem()
		}
	}
	return st
}

// begin replaces the current session. A fresh process also gets rid of a
// ggml-rpc-server still waiting for a main PC that vanished without a word.
func (a *Agent) begin(ctx context.Context, instance string) error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	if a.busy(instance) {
		return errors.New("wird schon von einem anderen „rigpool start“ auf dem Hauptrechner benutzt")
	}
	a.end()
	if err := a.refreshVersion(ctx); err != nil {
		return err
	}
	rpc, err := a.Install.StartRPC(ctx, llama.RPCOptions{Devices: a.Devices, Threads: a.Threads, Cache: a.Cache})
	if err != nil {
		return err
	}
	s := &session{id: rand.Text(), owner: instance, rpc: rpc, conns: map[net.Conn]struct{}{}}
	names := make([]string, len(rpc.Devices))
	for i, d := range rpc.Devices {
		names[i] = d.Name + " (" + d.Description + ")"
	}
	slog.Info("Hauptrechner verbunden, Speicher wird bereitgestellt", "geräte", strings.Join(names, ", "))
	a.mu.Lock()
	a.session, a.lastSeen = s, time.Now()
	a.mu.Unlock()
	return nil
}

// end stops the current session. The caller holds startMu.
func (a *Agent) end() bool {
	a.mu.Lock()
	s := a.session
	a.session = nil
	if s != nil {
		for c := range s.conns {
			c.Close()
		}
	}
	a.mu.Unlock()
	if s == nil {
		return false
	}
	s.rpc.Stop()
	return true
}

// watchMain releases the memory if the main PC disappears.
func (a *Agent) watchMain(ctx context.Context) {
	tick := time.NewTicker(a.MainTimeout / 10)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if !a.mainGone() || !a.startMu.TryLock() {
			continue // a session change in progress proves the main PC is there
		}
		if a.mainGone() && a.end() {
			slog.Warn("Hauptrechner meldet sich nicht mehr, Speicher ist wieder frei")
		}
		a.startMu.Unlock()
	}
}

func (a *Agent) mainGone() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.session != nil && time.Since(a.lastSeen) > a.MainTimeout
}

func (a *Agent) serveRPC(remote net.Conn) {
	defer remote.Close()
	a.mu.Lock()
	s := a.session
	a.mu.Unlock()
	if s == nil {
		return
	}
	local, err := net.DialTimeout("tcp4", s.rpc.Addr, 5*time.Second)
	if err != nil {
		slog.Warn("ggml-rpc-server nimmt keine Verbindung an", "fehler", err)
		return
	}
	defer local.Close()
	a.mu.Lock()
	if a.session != s {
		a.mu.Unlock()
		return
	}
	s.conns[remote], s.conns[local] = struct{}{}, struct{}{}
	a.mu.Unlock()
	link.Splice(remote, local)
	a.mu.Lock()
	delete(s.conns, remote)
	delete(s.conns, local)
	a.mu.Unlock()
}
