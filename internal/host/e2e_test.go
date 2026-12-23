package host

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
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
