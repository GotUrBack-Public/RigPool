package host

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/proc"
)

// TestRealLlama runs the pool with real llama.cpp programs and a real model.
// Both roles run on this machine, connected through a cable that can be cut.
//
//	RIGPOOL_E2E_LLAMA_DIR=… RIGPOOL_E2E_MODEL=….gguf go test ./internal/host -run RealLlama
func TestRealLlama(t *testing.T) {
	p := realPool(t)
	p.startWorker(t)
	p.startHost(t)
	s := p.waitReady(t)
	if !s.Shares[0].RPC || s.Shares[0].ModelMiB == 0 {
		t.Fatalf("the worker holds no part of the model: %+v", s.Shares)
	}

	ask := func(tokens int, stream bool) *http.Response {
		body, _ := json.Marshal(map[string]any{
			"messages":   []map[string]string{{"role": "user", "content": "Tell me a very long story."}},
			"max_tokens": tokens, "stream": stream, "temperature": 0, "ignore_eos": true,
		})
		c := &http.Client{Timeout: 2 * time.Minute}
		resp, err := c.Post(p.url+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	answer := func() string {
		resp := ask(16, false)
		defer resp.Body.Close()
		var r struct {
			Choices []struct{ Message struct{ Content string } }
		}
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil || len(r.Choices) != 1 || r.Choices[0].Message.Content == "" {
			t.Fatalf("no answer: %+v %v", r, err)
		}
		return r.Choices[0].Message.Content
	}
	before := answer()

	resp := ask(1900, true)
	defer resp.Body.Close()
	r := bufio.NewReader(resp.Body)
	for range 10 {
		if _, err := r.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	cut := time.Now()
	p.cable.set(p.cable.target, true)
	rest, err := io.ReadAll(r)
	if err != nil || strings.Contains(string(rest), "[DONE]") || !strings.Contains(string(rest), "nicht mehr erreichbar") {
		t.Fatalf("client is not told what happened: %v …%s", err, rest[max(0, len(rest)-300):])
	}
	t.Logf("failure reported after %.1f s", time.Since(cut).Seconds())

	p.cable.set(p.cable.target, false)
	p.waitReady(t)
	if after := answer(); after != before {
		t.Fatalf("different answer after recovery: %q, before %q", after, before)
	}
}

// TestRealLlamaSplit is what RigPool is for: the worker alone is too small, so
// a part of the model stays in the RAM of the main PC.
func TestRealLlamaSplit(t *testing.T) {
	p := realPool(t)
	p.workerRAM = func() (uint64, error) { return 1024 + 160, nil } // llama.cpp keeps 1024 MiB free
	p.startWorker(t)
	p.startHost(t)
	s := p.waitReady(t)
	if len(s.Shares) != 2 || s.Shares[0].ModelMiB == 0 || s.Shares[1].ModelMiB < 20 {
		t.Fatalf("the model is not split: %+v", s.Shares)
	}
	// Windows measures its free RAM anew for every step, so the 1024 MiB that
	// llama.cpp keeps free can shrink a little.
	if w := s.Shares[0]; w.NeedMiB+900 > w.FreeMiB {
		t.Errorf("the worker keeps no reserve: %+v", w)
	}
	if b, _ := io.ReadAll(p.chat(t, 5).Body); !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("%s", b)
	}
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

func realPool(t *testing.T) *pool {
	t.Helper()
	dir, model := os.Getenv("RIGPOOL_E2E_LLAMA_DIR"), os.Getenv("RIGPOOL_E2E_MODEL")
	if dir == "" || model == "" {
		t.Skip("RIGPOOL_E2E_LLAMA_DIR and RIGPOOL_E2E_MODEL are not set")
	}
	inst, err := llama.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := setup(t, fakellama.Behaviour{}, fakellama.Behaviour{})
	p.host.Install, p.workerInst = inst, inst
	p.host.Model, p.host.Ctx = model, 2048
	p.host.BeatEvery, p.host.BeatTimeout = 0, 0 // the shipped timing
	return p
}

// TestRealSpeculation compares the answers with and without guessing ahead. It
// needs llama.cpp with RigPool's patch and a second, smaller model:
//
//	RIGPOOL_E2E_PATCHED_DIR=… RIGPOOL_E2E_TARGET=….gguf RIGPOOL_E2E_DRAFT=….gguf go test ./internal/host -run RealSpeculation
func TestRealSpeculation(t *testing.T) {
	dir, model, draft := os.Getenv("RIGPOOL_E2E_PATCHED_DIR"), os.Getenv("RIGPOOL_E2E_TARGET"), os.Getenv("RIGPOOL_E2E_DRAFT")
	if dir == "" || model == "" || draft == "" {
		t.Skip("RIGPOOL_E2E_PATCHED_DIR, RIGPOOL_E2E_TARGET and RIGPOOL_E2E_DRAFT are not set")
	}
	inst, err := llama.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := llama.SameTokenizer(model, draft); err != nil {
		t.Fatal(err)
	}
	if ok, err := inst.CanPipeline(t.Context()); err != nil || !ok {
		t.Fatalf("not the patched llama.cpp: %v", err)
	}
	start := func(t *testing.T, draft string) *pool {
		p := setup(t, fakellama.Behaviour{}, fakellama.Behaviour{})
		p.host.Install, p.workerInst = inst, inst
		p.host.Model, p.host.Ctx = model, 1024
		// Guesses of one token keep every batch at the same size. Longer ones
		// may round differently in the last digits, which is not an error.
		p.host.Draft, p.host.DraftMax = draft, 1
		// The same is true for the number of threads.
		p.workerCPUs, _ = shareThreads(runtime.NumCPU())
		p.host.BeatEvery, p.host.BeatTimeout = 0, 0
		p.startWorker(t)
		p.startHost(t)
		if s := p.waitReady(t); s.DraftOff != "" {
			t.Fatalf("speculation does not run: %s", s.DraftOff)
		}
		return p
	}
	type result struct {
		Content string `json:"content"`
		Timings struct {
			Drafted  int `json:"draft_n"`
			Accepted int `json:"draft_n_accepted"`
		} `json:"timings"`
	}
	ask := func(t *testing.T, p *pool, question string, temperature float64) (r result) {
		body, _ := json.Marshal(map[string]any{
			"messages":   []map[string]string{{"role": "user", "content": question}},
			"max_tokens": 48, "temperature": temperature, "seed": 7,
		})
		c := &http.Client{Timeout: 2 * time.Minute}
		resp, err := c.Post(p.url+"/v1/chat/completions", "application/json", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var raw struct {
			Choices []struct{ Message struct{ Content string } }
			result
		}
		if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil || len(raw.Choices) != 1 || raw.Choices[0].Message.Content == "" {
			t.Fatalf("no answer: %+v %v", raw, err)
		}
		r = raw.result
		r.Content = raw.Choices[0].Message.Content
		return r
	}
	questions := []string{
		"Count from one to thirty.", "Tell me a story about a lighthouse.",
		// longer than one physical batch of 512 tokens
		"Write a Python function that sorts these words: " + strings.Repeat("zebra apple mouse banana lemon ", 120),
	}

	var want []string
	t.Run("without", func(t *testing.T) {
		p := start(t, "")
		for _, q := range questions {
			for _, temperature := range []float64{0, 0.8} {
				r := ask(t, p, q, temperature)
				if r.Timings.Drafted != 0 {
					t.Fatal("guesses although it is switched off")
				}
				want = append(want, r.Content)
			}
		}
	})
	t.Run("with", func(t *testing.T) {
		p := start(t, draft)
		var got []string
		drafted, accepted := 0, 0
		for _, q := range questions {
			for _, temperature := range []float64{0, 0.8} {
				r := ask(t, p, q, temperature)
				got = append(got, r.Content)
				drafted += r.Timings.Drafted
				accepted += r.Timings.Accepted
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("different answers\nwith:    %q\nwithout: %q", got, want)
		}
		if accepted == 0 || accepted == drafted {
			t.Errorf("right and wrong guesses are both needed for this test: %d of %d", accepted, drafted)
		}
		t.Logf("%d of %d guesses used", accepted, drafted)

		p.cable.set(p.cable.target, true)
		p.waitFor(t, Failed, "erreichbar")
		p.cable.set(p.cable.target, false)
		p.waitReady(t)
		if r := ask(t, p, questions[0], 0); r.Content != want[0] {
			t.Errorf("different answer after recovery: %q", r.Content)
		}
	})
}

// TestRealEmptyTensor gives the second stage only the output layer. In a long
// prompt most batches have no output, so an empty tensor goes to that stage.
func TestRealEmptyTensor(t *testing.T) {
	dir, model := os.Getenv("RIGPOOL_E2E_PATCHED_DIR"), os.Getenv("RIGPOOL_E2E_DRAFT")
	if dir == "" || model == "" {
		t.Skip("RIGPOOL_E2E_PATCHED_DIR and RIGPOOL_E2E_DRAFT are not set")
	}
	inst, err := llama.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	port, err := llama.FreePort()
	if err != nil {
		t.Fatal(err)
	}
	o := llama.ServerOptions{Model: model, Port: port, Parallel: 1, Plan: []string{"-c", "1024", "-ub", "32", "-ngl", "99", "-ts", "30,1"}}
	for range 2 {
		s, err := inst.StartRPC(t.Context(), llama.RPCOptions{Devices: "CPU", Threads: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		o.RPC = append(o.RPC, s.Addr)
	}
	srv, err := proc.Start(inst.ServerPath, llama.ServerArgs(o), llama.Env(), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Stop()
	backend := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	if err := waitHealthy(t.Context(), srv, backend); err != nil {
		t.Fatal(err)
	}
	body := `{"n_predict":4,"prompt":"` + strings.Repeat("Once upon a time. ", 20) + `"}`
	resp, err := http.Post(backend.JoinPath("completion").String(), "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("%v: %q", err, srv.LastLines())
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal(resp.Status)
	}
}

func (p *pool) waitReady(t *testing.T) State {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if s := p.host.State(); s.Phase == Ready {
			return s
		}
		select {
		case err := <-p.result:
			t.Fatalf("gave up: %v", err)
		default:
		}
	}
	t.Fatalf("not ready: %+v", p.host.State())
	return State{}
}
