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
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/chat"
	"github.com/GotUrBack-Public/RigPool/internal/ctl"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/link"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/proc"
	"github.com/GotUrBack-Public/RigPool/internal/sysmem"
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
	// Draft is the model that guesses ahead, DraftOff says why it does not.
	Draft    string `json:"draft,omitempty"`
	DraftOff string `json:"draft_off,omitempty"`
	// Compress is the format of the activations between the PCs.
	Compress    string `json:"compress,omitempty"`
	CompressWhy string `json:"compress_why,omitempty"`
}

// Host is the main PC.
type Host struct {
	Install    llama.Install
	Self       *identity.Identity
	WorkerAddr string
	WorkerID   identity.ID
	Model      string
	Draft      string // small model that guesses ahead, empty to switch it off
	DraftMax   int    // upper limit for one guess, 0 for the default
	Compress   string // CompressAuto or one of llama's formats
	Patched    bool   // llama.cpp has RigPool's patch
	Ctx        int
	Parallel   int
	APIKey     string

	// Heartbeat timing. Zero values mean every 2 s, 3 s patience, 3 misses.
	BeatEvery, BeatTimeout time.Duration
	BeatMisses             int
	// RetryMax caps the pause between attempts. Zero means 30 s.
	RetryMax time.Duration
	// Runner answers the chats of the web page. Nil means the model alone.
	Runner chat.Runner

	chats *chat.Chats

	instance   string // tells this program from another "rigpool start"
	backendKey string // protects llama-server from other local programs

	mu      sync.Mutex
	state   State
	changed chan struct{} // closed on every state change
	backend *url.URL      // set while Ready
	tunnel  *link.Tunnel  // set while there is one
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
	defer h.chats.Close()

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

const unconfirmed = "llama-server meldet nicht, dass es läuft"

// offer keeps the first message, await waits a moment for it.
func offer[T any](c chan<- T, message T) {
	select {
	case c <- message:
	default:
	}
}

func await[T any](c <-chan T) (message T, ok bool) {
	select {
	case message = <-c:
		return message, true
	case <-time.After(2 * time.Second):
		return message, false
	}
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
	if ctx.Err() != nil { // the worker dropped out, llama.cpp is fine
		return false, context.Cause(ctx)
	}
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
		slog.Debug("Tunnel zum Worker", "fehler", err) // technical and English
		cancel(fmt.Errorf("die Verbindung zu Worker %s ist abgerissen", name))
	})
	if err != nil {
		return false, err
	}
	defer tunnel.Close()
	h.setTunnel(tunnel)
	defer h.setTunnel(nil)
	pcs := []pc{{addr: tunnel.Addr(), name: name, devices: st.Session.Devices, freeRAM: st.FreeRAMMiB}}

	var local *llama.RPCServer
	if h.Draft != "" {
		// To guess ahead, this PC has to be a stage of the pipeline like every
		// other: llama.cpp waits for the previous stage if it uses the GPU
		// directly. As the last stage it is also the one that checks.
		threads, _ := shareThreads(runtime.NumCPU())
		if local, err = h.Install.StartRPC(ctx, llama.RPCOptions{Threads: threads}); err != nil {
			return false, h.explainExit(ctx, client, name, st.Session.ID, fmt.Errorf("auf diesem PC: %w", err))
		}
		defer local.Stop()
		pcs = append(pcs, pc{addr: local.Addr, name: "dieser PC", devices: local.Devices})
	}

	exit := func(err error) error {
		if local != nil && !local.Alive() && ctx.Err() == nil {
			return fmt.Errorf("auf diesem PC ist ggml-rpc-server ausgefallen: %s", local.Problem())
		}
		return h.explainExit(ctx, client, name, st.Session.ID, err)
	}

	h.set(State{Phase: Checking, Message: "Prüfe, ob das Modell passt", Worker: name})
	slog.Info("Worker verbunden, prüfe Speicher", "worker", name)
	plan, opts, err := h.plan(ctx, pcs)
	draftOff := ""
	var notFit *llama.NotFitError
	if local != nil && errors.As(err, &notFit) {
		draftOff = "zusammen mit dem Draft-Modell reicht der Speicher nicht: " + notFit.Numbers()
		local.Stop()
		local = nil
		plan, opts, err = h.plan(ctx, pcs[:1])
	}
	if err != nil {
		// Without the worker llama.cpp fails in many ways that look like a
		// broken or too large model. Its agent needs a moment to notice.
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
		return false, exit(err)
	}
	for _, s := range plan.Shares {
		slog.Info("Verteilung", "wo", s.Name, "belegt", llama.GiB(s.NeedMiB), "frei", llama.GiB(s.FreeMiB))
	}

	if opts.Port, err = llama.FreePort(); err != nil {
		return false, err
	}
	h.set(State{Phase: Loading, Message: "Modell wird geladen", Worker: name, Shares: plan.Shares})
	slog.Info("Modell wird geladen, der Anteil des Workers geht dabei durchs Netz")
	wire, wireWhy := h.compression(st.Link)
	opts.Wire = wire
	// What llama-server says about itself. The lines can arrive later than the
	// answer to the health check.
	pipeline := make(chan string, 1) // empty if it runs, else the reason
	wireUse := make(chan llama.WireUse, 1)
	srv, err := proc.Start(h.Install.ServerPath, llama.ServerArgs(opts), llama.ServerEnv(opts, h.backendKey), func(line string) {
		slog.Debug("llama-server", "ausgabe", line)
		if reason, ok := llama.PipelineState(line); ok {
			offer(pipeline, reason)
		}
		if got, ok := llama.WireState(line); ok {
			offer(wireUse, got)
		}
	})
	if err != nil {
		return false, fmt.Errorf("llama-server startet nicht: %w", err)
	}
	defer srv.Stop()

	backend := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.Port))}
	if err := waitHealthy(ctx, srv, backend); err != nil {
		return false, exit(err)
	}
	ready := State{Phase: Ready, Message: "Bereit", Worker: name, Shares: plan.Shares, Compress: wire, CompressWhy: wireWhy}
	if wire != llama.WireOff {
		if use, ok := await(wireUse); !ok {
			ready.Compress, ready.CompressWhy = llama.WireOff, unconfirmed+". Vielleicht ist das Zusatzpaket zu alt"
		} else if ready.Compress = use.Format; use.Format != wire {
			ready.CompressWhy = wire + " geht mit diesem Modell oder Gerät nicht"
		} else if use.Partly {
			ready.CompressWhy += ", an manchen Stellen nicht möglich"
		}
	}
	slog.Info("Kompression zwischen den PCs", "format", ready.Compress, "grund", ready.CompressWhy)
	if h.Draft != "" {
		ready.Draft = modelName(h.Draft)
		if ready.DraftOff = draftOff; opts.Draft != "" {
			if reason, ok := await(pipeline); ok {
				ready.DraftOff = reason
			} else {
				ready.DraftOff = unconfirmed
			}
		}
		if ready.DraftOff == "" {
			slog.Info("Vorausraten ist an", "draft", ready.Draft)
		} else {
			slog.Warn("Vorausraten ist aus, das Modell läuft normal weiter", "grund", ready.DraftOff)
		}
	}
	h.setReady(ready, backend)
	slog.Info("Bereit")

	var localDone <-chan struct{}
	if local != nil {
		localDone = local.Done()
	}
	select {
	case <-ctx.Done():
		err = context.Cause(ctx)
	case <-srv.Done():
		err = exit(exitError(srv))
	case <-localDone: // llama-server would only notice with the next request
		err = exit(nil)
	}
	// Publish the reason before llama-server is stopped, so that requests cut
	// off by the stop can already name it.
	msg := capitalize(err.Error())
	if parent.Err() != nil {
		msg = "RigPool wird beendet"
	}
	h.set(State{Phase: Failed, Message: msg, Worker: name})
	return true, err
}

// pc is one PC that takes part through a ggml-rpc-server.
type pc struct {
	addr    string
	name    string
	devices []llama.Device
	freeRAM uint64 // only known for other PCs
}

// plan distributes the model. The first PC is the worker, a second one is this
// PC itself, which only takes part through RPC while guessing ahead.
func (h *Host) plan(ctx context.Context, pcs []pc) (llama.Plan, llama.ServerOptions, error) {
	fail := func(err error) (llama.Plan, llama.ServerOptions, error) {
		return llama.Plan{}, llama.ServerOptions{}, err
	}
	opts := llama.ServerOptions{Model: h.Model, Parallel: h.Parallel}
	for _, p := range pcs {
		opts.RPC = append(opts.RPC, p.addr)
	}
	listed, err := h.Install.Devices(ctx, opts.RPC...)
	if err != nil {
		return fail(err)
	}
	hostFree, err := sysmem.AvailableMiB()
	if err != nil {
		return fail(err)
	}

	var draft *llama.Share
	var draftHost uint64
	if len(pcs) > 1 {
		opts.Draft, opts.DraftMax = h.Draft, h.DraftMax
		_, opts.DraftThreads = shareThreads(runtime.NumCPU())
		own := &pcs[1]
		if d := own.devices[0]; !d.IsCPU() && slices.ContainsFunc(listed, func(l llama.Device) bool { return l.Name == d.Name }) {
			opts.DraftDevice = d.Name
		}
		onDevice, onHost, err := h.Install.Need(ctx, h.Draft, opts.DraftDevice, h.Ctx, h.Parallel)
		if err != nil {
			return fail(setupf("Draft-Modell: %w", err))
		}
		draft = &llama.Share{Name: "dieser PC, Draft-Modell", NeedMiB: onDevice + onHost, FreeMiB: hostFree}
		if opts.DraftDevice != "" {
			draft.FreeMiB = own.devices[0].FreeMiB
			if onDevice > draft.FreeMiB {
				return fail(&llama.NotFitError{Short: []llama.Share{*draft}})
			}
			own.devices = slices.Clone(own.devices)
			own.devices[0].FreeMiB -= min(own.devices[0].FreeMiB, onDevice)
		}
		draftHost = min(onHost, hostFree)
		own.freeRAM = hostFree - draftHost
	}

	names := map[string]string{}
	owner := map[string]int{}
	realFree := map[string]uint64{}
	seen := make([]int, len(pcs))
	devs := listed[:0:0]
	for _, d := range listed {
		i := slices.IndexFunc(pcs, func(p pc) bool { return p.addr == d.Description })
		if i < 0 {
			if len(pcs) == 1 {
				names[d.Name] = "dieser PC (" + d.Name + ")"
				devs = append(devs, d)
			}
			continue
		}
		if seen[i] < len(pcs[i].devices) {
			own := pcs[i].devices[seen[i]]
			names[d.Name] = pcs[i].name + " (" + own.Name + ")"
			realFree[d.Name] = own.FreeMiB
			if own.IsCPU() {
				realFree[d.Name] = pcs[i].freeRAM
			}
		}
		owner[d.Name] = i
		if i == 0 {
			opts.WireDevices = append(opts.WireDevices, d.Name)
		}
		devs = append(devs, d)
		seen[i]++
	}
	// llama-server would silently continue without a missing worker.
	for i, p := range pcs {
		if seen[i] != len(p.devices) {
			return fail(fmt.Errorf("llama.cpp erreicht %s nicht über den Tunnel (%d von %d Geräten sichtbar)", p.name, seen[i], len(p.devices)))
		}
	}
	if len(pcs) > 1 {
		for _, d := range devs {
			opts.Only = append(opts.Only, d.Name)
		}
	}

	plan, err := h.Install.Fit(ctx, llama.FitRequest{
		RPC: opts.RPC, Only: opts.Only, Model: h.Model, Ctx: h.Ctx, Parallel: h.Parallel,
		Devices: devs, RealFreeMiB: realFree, HostFreeMiB: hostFree - draftHost,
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
		return fail(setupError{err})
	}
	planned, used := make([]int, len(pcs)), false
	ownRAM := draftHost // everything that shares the RAM of this PC
	for _, s := range plan.Shares {
		if s.Host {
			ownRAM += s.NeedMiB
		}
		if i, ok := owner[s.Name]; ok {
			planned[i]++
			used = used || i == 0 && s.ModelMiB > 0
			if i > 0 && pcs[i].devices[planned[i]-1].IsCPU() {
				ownRAM += s.NeedMiB
			}
		}
	}
	// llama-fit-params also reports success if the worker dropped out meanwhile.
	for i, p := range pcs {
		if planned[i] != seen[i] {
			return fail(fmt.Errorf("%s ist während der Prüfung ausgefallen", p.name))
		}
	}
	if ownRAM > hostFree {
		return fail(setupError{&llama.NotFitError{Short: []llama.Share{{Name: "dieser PC (RAM)", NeedMiB: ownRAM, FreeMiB: hostFree}}}})
	}
	if !used {
		slog.Warn("Der Worker hat zu wenig freien Speicher und bekommt keinen Teil des Modells", "worker", pcs[0].name)
	}
	rename(plan.Shares)
	if draft != nil {
		plan.Shares = append(plan.Shares, *draft)
	}
	opts.Plan = plan.Args
	return plan, opts, nil
}

// shareThreads divides the processor between this PC's part of the model and
// the draft model, because both compute at the same time. llama.cpp's threads
// wait for each other in busy loops, so more threads than cores make it many
// times slower. Like llama.cpp, count two logical processors as one core.
func shareThreads(processors int) (stage, draft int) {
	cores := max(2, processors/2)
	draft = max(1, cores/4)
	return cores - draft, draft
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
	var network net.Error
	switch {
	case errors.As(err, &mismatch):
		return setupf("unter %s antwortet ein anderer PC als erwartet: %w", h.WorkerAddr, err)
	case link.IsRejection(err):
		return setupf("der Worker %s kennt diesen PC nicht. Dort muss RigPool mit --main-id %s laufen", h.WorkerAddr, h.Self.ID)
	case errors.As(err, &remote):
		return fmt.Errorf("Worker %s meldet: %w", h.WorkerAddr, err)
	case errors.As(err, &network): // its text is technical and English
		slog.Debug("Verbindung zum Worker", "fehler", err)
		return fmt.Errorf("Worker %s ist nicht erreichbar (ausgeschaltet, andere Adresse, Firewall oder RigPool dort nicht gestartet)", h.WorkerAddr)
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

func (h *Host) setTunnel(t *link.Tunnel) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tunnel = t
}

// OnTurn names the PC that has to act right now. While the pool computes, that
// is the worker if it still owes an answer, else this PC.
func (h *Host) OnTurn() string {
	h.mu.Lock()
	state, tunnel := h.state, h.tunnel
	h.mu.Unlock()
	if state.Phase == Connecting {
		return h.WorkerAddr // its name is not known yet
	}
	if tunnel != nil {
		if _, awaiting := tunnel.Traffic(); awaiting {
			return state.Worker
		}
	}
	name, err := os.Hostname()
	if err != nil {
		return "Hauptrechner"
	}
	return name
}

// LastTraffic is when bytes last moved between the PCs.
func (h *Host) LastTraffic() time.Time {
	h.mu.Lock()
	tunnel := h.tunnel
	h.mu.Unlock()
	if tunnel == nil {
		return time.Time{}
	}
	last, _ := tunnel.Traffic()
	return last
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
