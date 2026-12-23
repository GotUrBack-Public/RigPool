// Package host runs on the main PC: it checks the worker, plans the
// distribution, supervises llama-server and serves the API.
package host

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/ctl"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/link"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/proc"
	"github.com/GotUrBack-Public/RigPool/internal/sysmem"
	"github.com/GotUrBack-Public/RigPool/internal/worker"
)

// sessionTimeout leaves the worker time to load its GPU drivers.
const sessionTimeout = 100 * time.Second

// Phase is where the pool currently stands.
type Phase string

// Phases in the order of a normal start.
const (
	Connecting Phase = "connecting"
	Checking   Phase = "checking"
	Loading    Phase = "loading"
	Ready      Phase = "ready"
	Failed     Phase = "failed"
)

// State is the public status of the pool.
type State struct {
	Phase   Phase         `json:"phase"`
	Message string        `json:"message"`
	Since   time.Time     `json:"since"`
	Model   string        `json:"model"`
	Worker  string        `json:"worker"`
	Shares  []llama.Share `json:"shares,omitempty"`
}

// Host is the main PC.
type Host struct {
	Install    llama.Install
	Self       *identity.Identity
	WorkerAddr string
	WorkerID   identity.ID
	Model      string
	Ctx        int
	Parallel   int
	APIKey     string

	// Heartbeat timing. Zero values mean every 2 s, 3 s patience, 3 misses.
	BeatEvery, BeatTimeout time.Duration
	BeatMisses             int
	// RetryMax caps the pause between attempts. Zero means 30 s.
	RetryMax time.Duration

	instance   string // tells this program from another "rigpool start"
	backendKey string // protects llama-server from other local programs

	mu      sync.Mutex
	state   State
	changed chan struct{} // closed on every state change
	backend *url.URL      // set while Ready
}

// setupError marks problems that only the user can solve. Before the pool has
// ever been ready they end the program instead of being retried forever.
type setupError struct{ error }

func (e setupError) Unwrap() error { return e.error }

func setupf(format string, a ...any) error { return setupError{fmt.Errorf(format, a...)} }

// Run serves the API on ln and keeps the pool alive until ctx ends.
func (h *Host) Run(ctx context.Context, ln net.Listener) error {
	h.defaults()
	h.set(State{Phase: Connecting, Message: "Verbinde mit Worker " + h.WorkerAddr})
	srv := &http.Server{Handler: h.handler(), ReadHeaderTimeout: 10 * time.Second}
	apiErr := make(chan error, 1)
	go func() { apiErr <- srv.Serve(link.LANOnly(ln)) }()
	defer srv.Close()

	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		if err := <-apiErr; !errors.Is(err, http.ErrServerClosed) {
			cancel(fmt.Errorf("API ausgefallen: %w", err))
		}
	}()

	everReady, last := false, ""
	for wait := time.Second; ; wait = min(wait*2, h.RetryMax) {
		wasReady, err := h.session(ctx)
		if ctx.Err() != nil {
			if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
				return cause
			}
			return nil
		}
		var setup setupError
		if errors.As(err, &setup) && !everReady && !wasReady {
			return err
		}
		if wasReady {
			everReady, wait, last = true, time.Second, ""
		}
		h.set(State{Phase: Failed, Message: capitalize(err.Error())})
		if err.Error() != last { // do not repeat the same line on every retry
			last = err.Error()
			slog.Error(capitalize(last) + ". Neuer Versuch folgt automatisch.")
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

func (h *Host) defaults() {
	if h.BeatEvery == 0 {
		h.BeatEvery = 2 * time.Second
	}
	if h.BeatTimeout == 0 {
		h.BeatTimeout = 3 * time.Second
	}
	if h.BeatMisses == 0 {
		h.BeatMisses = 3
	}
	if h.RetryMax == 0 {
		h.RetryMax = 30 * time.Second
	}
	h.instance, h.backendKey = rand.Text(), rand.Text()
}

// session is one complete life of the pool, from connecting to failure.
func (h *Host) session(parent context.Context) (wasReady bool, err error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	client := ctl.NewClient(h.WorkerAddr, h.Self, h.WorkerID, h.instance)
	defer client.Close()

	sctx, done := context.WithTimeout(ctx, sessionTimeout)
	st, err := client.StartSession(sctx)
	done()
	if err != nil {
		return false, h.explainConnect(err)
	}
	if st.Session == nil {
		return false, fmt.Errorf("Worker %s hat keinen Speicher bereitgestellt", h.WorkerAddr)
	}
	name := st.Hostname
	defer func() { // free the worker's memory, unless it is gone anyway
		ectx, done := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer done()
		client.EndSession(ectx)
	}()
	var beat sync.WaitGroup
	defer beat.Wait()
	defer cancel(nil)
	beat.Go(func() { h.heartbeat(ctx, client, name, st.Session.ID, cancel) })

	own, err := h.Install.Version(ctx)
	if err != nil {
		return false, setupError{err}
	}
	if !llama.SameBuild(own, st.Llama) {
		return false, setupf("auf den PCs laufen verschiedene llama.cpp-Versionen: hier %s, auf %s %s", own, name, st.Llama)
	}
	if err := llama.CheckModel(h.Model); err != nil {
		return false, setupError{err}
	}

	tunnel, err := link.OpenTunnel(func(ctx context.Context) (net.Conn, error) {
		return link.Dial(ctx, h.WorkerAddr, h.Self, h.WorkerID, link.ProtoRPC)
	}, func(err error) {
		// llama-server would silently load everything on this PC.
		cancel(fmt.Errorf("die Verbindung zu Worker %s ist abgerissen: %w", name, err))
	})
	if err != nil {
		return false, err
	}
	defer tunnel.Close()

	h.set(State{Phase: Checking, Message: "Prüfe, ob das Modell passt", Worker: name})
	slog.Info("Worker verbunden, prüfe Speicher", "worker", name)
	plan, err := h.plan(ctx, tunnel.Addr(), st)
	if err != nil {
		// Without the worker llama.cpp fails in many ways that look like a
		// broken or too large model. Its agent needs a moment to notice.
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
		return false, h.explainExit(ctx, client, name, st.Session.ID, err)
	}
	for _, s := range plan.Shares {
		slog.Info("Verteilung", "wo", s.Name, "belegt", llama.GiB(s.NeedMiB), "frei", llama.GiB(s.FreeMiB))
	}

	port, err := worker.FreePort()
	if err != nil {
		return false, err
	}
	h.set(State{Phase: Loading, Message: "Modell wird geladen", Worker: name, Shares: plan.Shares})
	slog.Info("Modell wird geladen, der Anteil des Workers geht dabei durchs Netz")
	srv, err := proc.Start(h.Install.ServerPath, llama.ServerArgs(tunnel.Addr(), h.Model, port, h.Parallel, plan.Args),
		append(llama.Env(), "LLAMA_API_KEY="+h.backendKey), // or any website in this PC's browser could use it
		func(line string) { slog.Debug("llama-server", "ausgabe", line) })
	if err != nil {
		return false, fmt.Errorf("llama-server startet nicht: %w", err)
	}
	defer srv.Stop()

	backend := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	if err := waitHealthy(ctx, srv, backend); err != nil {
		return false, h.explainExit(ctx, client, name, st.Session.ID, err)
	}
	h.setReady(State{Phase: Ready, Message: "Bereit", Worker: name, Shares: plan.Shares}, backend)
	slog.Info("Bereit")

	select {
	case <-ctx.Done():
		err = context.Cause(ctx)
	case <-srv.Done():
		err = h.explainExit(ctx, client, name, st.Session.ID, exitError(srv))
	}
	// Publish the reason before llama-server is stopped, so that requests cut
	// off by the stop can already name it.
	h.set(State{Phase: Failed, Message: capitalize(err.Error()), Worker: name})
	return true, err
}

func (h *Host) plan(ctx context.Context, rpcAddr string, st ctl.Status) (llama.Plan, error) {
	devs, err := h.Install.Devices(ctx, rpcAddr)
	if err != nil {
		return llama.Plan{}, err
	}
	names := map[string]string{}
	realFree := map[string]uint64{}
	n := 0
	for _, d := range devs {
		if d.Description != rpcAddr {
			names[d.Name] = "dieser PC (" + d.Name + ")"
			continue
		}
		if n < len(st.Session.Devices) {
			wd := st.Session.Devices[n]
			names[d.Name] = st.Hostname + " (" + wd.Name + ")"
			if wd.IsCPU() {
				realFree[d.Name] = st.FreeRAMMiB
			}
		}
		n++
	}
	// llama-server would silently continue without a missing worker.
	if n != len(st.Session.Devices) {
		return llama.Plan{}, fmt.Errorf("llama.cpp erreicht %s nicht über den Tunnel (%d von %d Geräten sichtbar)", st.Hostname, n, len(st.Session.Devices))
	}
	hostFree, err := sysmem.AvailableMiB()
	if err != nil {
		return llama.Plan{}, err
	}
	plan, err := h.Install.Fit(ctx, llama.FitRequest{
		RPCAddr: rpcAddr, Model: h.Model, Ctx: h.Ctx, Parallel: h.Parallel,
		Devices: devs, RealFreeMiB: realFree, HostFreeMiB: hostFree,
	})
	rename := func(shares []llama.Share) {
		for i, s := range shares {
			if s.Host {
				shares[i].Name = "dieser PC (RAM)"
			} else if nice, ok := names[s.Name]; ok {
				shares[i].Name = nice
			}
		}
	}
	var notFit *llama.NotFitError
	if errors.As(err, &notFit) {
		rename(notFit.Short)
	}
	if err != nil {
		return plan, setupError{err}
	}
	planned, used := 0, false
	for _, s := range plan.Shares {
		if s.RPC {
			planned++
			used = used || s.ModelMiB > 0
		}
	}
	// llama-fit-params also reports success if the worker dropped out meanwhile.
	if planned != n {
		return plan, fmt.Errorf("Worker %s ist während der Prüfung ausgefallen", st.Hostname)
	}
	if !used {
		slog.Warn("Der Worker hat zu wenig freien Speicher und bekommt keinen Teil des Modells", "worker", st.Hostname)
	}
	rename(plan.Shares)
	return plan, nil
}

// heartbeat watches the worker through the control channel. llama-server
// itself cannot tell: it hangs without a time limit when a worker freezes.
func (h *Host) heartbeat(ctx context.Context, client *ctl.Client, name, session string, fail context.CancelCauseFunc) {
	tick := time.NewTicker(h.BeatEvery)
	defer tick.Stop()
	for misses := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		bctx, done := context.WithTimeout(ctx, h.BeatTimeout)
		st, err := client.Status(bctx)
		done()
		if err == nil {
			misses = 0
			if err := sessionProblem(st, name, session); err != nil {
				fail(err)
				return
			}
			continue
		}
		if misses++; misses >= h.BeatMisses {
			fail(unreachable(name))
			return
		}
	}
}

func unreachable(name string) error {
	return fmt.Errorf("Worker %s ist nicht mehr erreichbar (ausgeschaltet, Netzwerk getrennt oder RigPool dort beendet)", name)
}

func sessionProblem(st ctl.Status, name, session string) error {
	switch {
	case st.Session == nil || st.Session.ID != session:
		return fmt.Errorf("Worker %s wurde neu gestartet", name)
	case !st.Session.Alive:
		return fmt.Errorf("auf Worker %s ist ggml-rpc-server ausgefallen: %s", name, st.Session.Exit)
	}
	return nil
}

// explainExit finds out why llama-server ended. Usually the cause is the
// worker, and its own state says more than llama-server's abort message.
func (h *Host) explainExit(ctx context.Context, client *ctl.Client, name, session string, exit error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	qctx, done := context.WithTimeout(ctx, h.BeatTimeout)
	defer done()
	st, err := client.Status(qctx)
	if err != nil {
		return unreachable(name)
	}
	if err := sessionProblem(st, name, session); err != nil {
		return err
	}
	return exit
}

func (h *Host) explainConnect(err error) error {
	var mismatch *link.PeerMismatchError
	var remote *ctl.RemoteError
	switch {
	case errors.As(err, &mismatch):
		return setupf("unter %s antwortet ein anderer PC als erwartet: %w", h.WorkerAddr, err)
	case link.IsRejection(err):
		return setupf("der Worker %s kennt diesen PC nicht. Dort muss RigPool mit --main-id %s laufen", h.WorkerAddr, h.Self.ID)
	case errors.As(err, &remote):
		return fmt.Errorf("Worker %s meldet: %w", h.WorkerAddr, err)
	}
	return fmt.Errorf("Worker %s ist nicht erreichbar: %w", h.WorkerAddr, err)
}

func exitError(p *proc.Process) error {
	return fmt.Errorf("das Programm llama-server wurde %s: %s", proc.ExitText(p.Err()), llama.ErrorOrLastLine(p.LastLines()))
}

func waitHealthy(ctx context.Context, p *proc.Process, backend *url.URL) error {
	client := &http.Client{Timeout: 2 * time.Second}
	defer client.CloseIdleConnections()
	for {
		// No overall limit: loading many gigabytes over a LAN takes minutes,
		// and the heartbeat already notices a dead worker.
		if resp, err := client.Get(backend.JoinPath("health").String()); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-p.Done():
			return exitError(p)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (h *Host) set(s State) { h.setReady(s, nil) }

func (h *Host) setReady(s State, backend *url.URL) {
	s.Since = time.Now()
	s.Model = modelName(h.Model)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.state, h.backend = s, backend
	if h.changed != nil {
		close(h.changed)
	}
	h.changed = make(chan struct{})
}

// State returns the current status.
func (h *Host) State() State {
	s, _, _ := h.snapshot()
	return s
}

func (h *Host) snapshot() (State, *url.URL, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state, h.backend, h.changed
}

func modelName(path string) string {
	path = path[strings.LastIndexAny(path, `/\`)+1:]
	return strings.TrimSuffix(path, ".gguf")
}

func capitalize(s string) string {
	r := []rune(s)
	if len(r) > 0 {
		r[0] = []rune(strings.ToUpper(string(r[0])))[0]
	}
	return string(r)
}
