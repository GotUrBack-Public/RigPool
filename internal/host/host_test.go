package host

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/worker"
)

func TestMain(m *testing.M) {
	fakellama.Main()
	os.Exit(m.Run())
}

// cable is the network between the PCs. It can be unplugged: packets vanish,
// but no connection is closed.
type cable struct {
	ln      net.Listener
	mu      sync.Mutex
	target  string
	cut     bool
	plugged *sync.Cond
	bytes   atomic.Int64 // everything that went through
}

func newCable(t *testing.T, target string) *cable {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &cable{ln: ln, target: target}
	c.plugged = sync.NewCond(&c.mu)
	t.Cleanup(func() { c.set(target, false); ln.Close() })
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				c.wait()
				c.mu.Lock()
				target := c.target
				c.mu.Unlock()
				b, err := net.Dial("tcp4", target)
				if err != nil {
					a.Close()
					return
				}
				go c.copy(a, b)
				c.copy(b, a)
			}()
		}
	}()
	return c
}

func (c *cable) wait() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.cut {
		c.plugged.Wait()
	}
}

func (c *cable) set(target string, cut bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.target, c.cut = target, cut
	c.plugged.Broadcast()
}

func (c *cable) copy(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		c.wait()
		c.bytes.Add(int64(n))
		if n > 0 {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type pool struct {
	host       *Host
	url        string
	cable      *cable
	workerID   *identity.Identity
	workerInst llama.Install
	workerRAM  func() (uint64, error) // nil for the real one
	workerCPUs int                    // threads, 0 for the default
	stopWorker func()
	result     chan error
}

func newIdentity(t *testing.T) *identity.Identity {
	id, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func setup(t *testing.T, mainB, workerB fakellama.Behaviour) *pool {
	t.Helper()
	p := &pool{workerID: newIdentity(t), result: make(chan error, 1)}
	model := filepath.Join(t.TempDir(), "Test-Q4.gguf")
	if err := os.WriteFile(model, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.workerInst = fakellama.Install(t, workerB)
	p.host = &Host{
		Install: fakellama.Install(t, mainB), Self: newIdentity(t), WorkerID: p.workerID.ID,
		Model: model, Ctx: 4096, Parallel: 1,
		BeatEvery: 100 * time.Millisecond, BeatTimeout: 400 * time.Millisecond, RetryMax: time.Second,
	}
	p.cable = newCable(t, "127.0.0.1:1")
	p.host.WorkerAddr = p.cable.ln.Addr().String()
	return p
}

func (p *pool) startWorker(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	agent, mainID := &worker.Agent{Install: p.workerInst, FreeRAM: p.workerRAM, Threads: p.workerCPUs}, p.host.Self.ID
	go func() { defer close(done); agent.Run(ctx, ln, p.workerID, mainID) }()
	var once sync.Once
	p.stopWorker = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(p.stopWorker)
	p.cable.set(ln.Addr().String(), false)
}

func (p *pool) startHost(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.url = "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); p.result <- p.host.Run(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (p *pool) waitFor(t *testing.T, phase Phase, contains string) State {
	t.Helper()
	var s State
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if s = p.host.State(); s.Phase == phase && strings.Contains(s.Message, contains) {
			return s
		}
	}
	t.Fatalf("never reached %q with %q, last state: %+v", phase, contains, s)
	return s
}

func (p *pool) fails(t *testing.T, contains string) {
	t.Helper()
	select {
	case err := <-p.result:
		if err == nil || !strings.Contains(err.Error(), contains) {
			t.Fatalf("want error with %q, got %v", contains, err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("did not give up, state: %+v", p.host.State())
	}
}

func (p *pool) chat(t *testing.T, tokens int) *http.Response {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"max_tokens": tokens, "stream": true, "messages": []map[string]string{{"role": "user", "content": "Hi"}},
	})
	c := &http.Client{Timeout: 20 * time.Second}
	resp, err := c.Post(p.url+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func ready(t *testing.T) *pool {
	t.Helper()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100, NeedHost: 1}, fakellama.Behaviour{})
	p.startWorker(t)
	p.startHost(t)
	p.waitFor(t, Ready, "")
	return p
}

func TestChatThroughThePool(t *testing.T) {
	t.Parallel()
	p := ready(t)
	b, err := io.ReadAll(p.chat(t, 3).Body)
	if err != nil || strings.Count(string(b), `"content":"a"`) != 3 || !strings.HasSuffix(string(b), "data: [DONE]\n\n") {
		t.Fatalf("%q %v", b, err)
	}
	s := p.host.State()
	if s.Model != "Test-Q4" || len(s.Shares) != 2 || !strings.HasSuffix(s.Shares[0].Name, "(CPU)") {
		t.Fatalf("%+v", s)
	}
}

func TestWorkerMayStartLater(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100}, fakellama.Behaviour{})
	p.startHost(t)
	p.waitFor(t, Failed, "nicht erreichbar")
	resp := p.chat(t, 1)
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), "nicht erreichbar") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	p.startWorker(t)
	p.waitFor(t, Ready, "")
}

// The cable is pulled in the middle of an answer. llama-server would hang
// forever and keep reporting "ok".
func TestUnpluggedCableDuringAnswer(t *testing.T) {
	t.Parallel()
	p := ready(t)
	resp := p.chat(t, 100000)
	r := bufio.NewReader(resp.Body)
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	p.cable.set(p.cable.target, true)
	rest, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	if !strings.Contains(string(rest), `"error"`) || !strings.Contains(string(rest), "nicht mehr erreichbar") || strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("client is not told what happened: …%s", rest[max(0, len(rest)-300):])
	}
	p.waitFor(t, Failed, "erreichbar")
	p.cable.set(p.cable.target, false)
	p.waitFor(t, Ready, "")
	if b, _ := io.ReadAll(p.chat(t, 2).Body); !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("pool does not work after recovery: %s", b)
	}
}

func TestWorkerStoppedWhileIdle(t *testing.T) {
	t.Parallel()
	p := ready(t)
	p.stopWorker()
	p.waitFor(t, Failed, "erreichbar")
	resp, err := http.Get(p.url + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("/health says %d although the worker is gone", resp.StatusCode)
	}
	p.startWorker(t)
	p.waitFor(t, Ready, "")
}

func TestDifferentVersionsAreRefused(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{Commit: "aaaaaaa"}, fakellama.Behaviour{Commit: "bbbbbbb"})
	p.startWorker(t)
	p.startHost(t)
	p.fails(t, "verschiedene llama.cpp-Versionen")
}

func TestModelThatDoesNotFitIsRefused(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]fakellama.Behaviour{
		"(CPU) braucht":           {NeedRPC: 1 << 30},
		"dieser PC (RAM) braucht": {NeedRPC: 1, NeedHost: 1 << 30},
	} {
		p := setup(t, b, fakellama.Behaviour{})
		p.startWorker(t)
		p.startHost(t)
		p.fails(t, name)
	}
}

func TestBrokenModelIsExplained(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{FitFails: true}, fakellama.Behaviour{})
	p.startWorker(t)
	p.startHost(t)
	p.fails(t, "unknown model architecture")
}

func TestWrongIDsAreExplained(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{}, fakellama.Behaviour{})
	p.startWorker(t)
	p.host.WorkerID = newIdentity(t).ID
	p.startHost(t)
	p.fails(t, "ein anderer PC als erwartet")

	p = setup(t, fakellama.Behaviour{}, fakellama.Behaviour{})
	p.startWorker(t)
	p.host.Self = newIdentity(t) // the worker still expects the old ID
	p.startHost(t)
	p.fails(t, "--main-id "+string(p.host.Self.ID))
}

func TestHeartbeatRunsWhileLoading(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 1, Loading: time.Hour}, fakellama.Behaviour{})
	p.startWorker(t)
	p.startHost(t)
	p.waitFor(t, Loading, "")
	p.cable.set(p.cable.target, true)
	p.waitFor(t, Failed, "erreichbar")
}

func TestWorkerLostDuringTheCheckIsNotTheModelsFault(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100, PlanTime: time.Second}, fakellama.Behaviour{})
	p.startWorker(t)
	p.startHost(t)
	p.waitFor(t, Checking, "")
	time.Sleep(200 * time.Millisecond)
	p.stopWorker()
	p.waitFor(t, Failed, "erreichbar")
	p.startWorker(t)
	p.waitFor(t, Ready, "")
}

// Without the worker llama-server would load everything on this PC and say ok.
func TestCutWhileModelStartsIsNoticed(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100, SlowStart: time.Second}, fakellama.Behaviour{})
	p.startWorker(t)
	worker := p.cable.target
	p.startHost(t)
	p.waitFor(t, Loading, "")
	p.cable.set("127.0.0.1:1", false) // open connections survive, new ones fail
	p.waitFor(t, Failed, "ist abgerissen")
	p.cable.set(worker, false)
	p.waitFor(t, Ready, "")
}

// This once ended the program with "llama-server startet nicht".
func TestWorkerLostDuringFirstStart(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100, AskTime: 2 * time.Second}, fakellama.Behaviour{})
	p.startWorker(t)
	p.startHost(t)
	for p.cable.bytes.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond) // the session exists, llama-server is being asked
	p.stopWorker()
	p.waitFor(t, Failed, "erreichbar")
	fakellama.Configure(t, p.host.Install.Dir, fakellama.Behaviour{NeedRPC: 100})
	p.startWorker(t)
	p.waitFor(t, Ready, "")
}

func TestLlamaServerWantsTheKey(t *testing.T) {
	t.Parallel()
	p := ready(t)
	_, backend, _ := p.host.snapshot()
	resp, err := http.Post(backend.JoinPath("v1/chat/completions").String(), "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("llama-server answers other programs with %d", resp.StatusCode)
	}
}

// guessing is a pool with a draft model, so this PC is a second stage.
func guessing(t *testing.T, mainB fakellama.Behaviour) *pool {
	t.Helper()
	p := setup(t, mainB, fakellama.Behaviour{})
	p.host.Draft = filepath.Join(t.TempDir(), "Klein-Q4.gguf")
	if err := os.WriteFile(p.host.Draft, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.startWorker(t)
	p.startHost(t)
	return p
}

func TestGuessingAhead(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 100, NeedHost: 1, NeedDraft: 7})
	s := p.waitFor(t, Ready, "")
	if s.Draft != "Klein-Q4" || s.DraftOff != "" {
		t.Fatalf("speculation not reported as running: %+v", s)
	}
	if len(s.Shares) != 4 || !strings.HasPrefix(s.Shares[1].Name, "dieser PC (") || s.Shares[3].NeedMiB != 7 {
		t.Fatalf("this PC must be the last stage and the draft model must be listed: %+v", s.Shares)
	}
	if b, _ := io.ReadAll(p.chat(t, 3).Body); strings.Count(string(b), `"content":"a"`) != 3 {
		t.Fatalf("%s", b)
	}
}

func TestReasonForNotGuessingIsShown(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 100, DraftOff: "the memory of the model cannot be rolled back"})
	if s := p.waitFor(t, Ready, ""); !strings.Contains(s.DraftOff, "nicht zurücknehmen") {
		t.Fatalf("%+v", s)
	}
}

func TestWithoutRoomForTheDraftModelTheRestRuns(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 1, NeedDraft: 1 << 30})
	s := p.waitFor(t, Ready, "")
	if !strings.Contains(s.DraftOff, "reicht der Speicher nicht: dieser PC") || len(s.Shares) != 2 {
		t.Fatalf("%+v", s)
	}
}

func TestModelTooLargeEvenWithoutDraft(t *testing.T) {
	t.Parallel()
	guessing(t, fakellama.Behaviour{NeedRPC: 1 << 30, NeedDraft: 1}).fails(t, "passt nicht in den gemeinsamen Speicher")
}

func TestOwnStageDiesWhileIdle(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 100, RPCLives: 2 * time.Second})
	p.waitFor(t, Ready, "")
	p.waitFor(t, Failed, "diesem PC ist ggml-rpc-server ausgefallen: abgebrochen (exit status 1): Treiber abgestürzt")
}

func TestOwnStageDiesDuringTheCheck(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 100, RPCLives: 700 * time.Millisecond, PlanTime: 2 * time.Second})
	p.waitFor(t, Failed, "diesem PC ist ggml-rpc-server ausgefallen: abgebrochen (exit status 1): Treiber abgestürzt")
}

func TestWorkerLostWhileGuessing(t *testing.T) {
	t.Parallel()
	p := guessing(t, fakellama.Behaviour{NeedRPC: 100})
	p.waitFor(t, Ready, "")
	p.stopWorker()
	p.waitFor(t, Failed, "erreichbar")
	p.startWorker(t)
	p.waitFor(t, Ready, "")
}

func TestDraftAndStageShareTheProcessor(t *testing.T) {
	for processors, want := range map[int][2]int{1: {1, 1}, 4: {1, 1}, 8: {3, 1}, 16: {6, 2}, 32: {12, 4}} {
		if stage, draft := shareThreads(processors); stage != want[0] || draft != want[1] {
			t.Errorf("%d processors: %d and %d threads, want %v", processors, stage, draft, want)
		}
	}
}
