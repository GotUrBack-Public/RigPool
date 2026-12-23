package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// backend is a pool whose llama-server is an http.HandlerFunc.
type backend struct {
	addr  *url.URL
	ready chan error // answers Address, after loading was reported
	lost  chan error
}

func (b *backend) Address(ctx context.Context, loading func()) (*url.URL, error) {
	if b.ready != nil {
		loading()
		select {
		case err := <-b.ready:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return b.addr, nil
}

func (b *backend) Lost(ctx context.Context, _ *url.URL) error {
	select {
	case err := <-b.lost:
		return err
	case <-ctx.Done():
		return nil
	}
}

func (b *backend) CutReason(context.Context, *url.URL) error {
	return errors.New("Worker WOHNZIMMER ist nicht mehr erreichbar")
}

func llama(t *testing.T, h http.HandlerFunc) (*Chats, *backend) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer geheim" {
			t.Error("llama-server would refuse this request")
		}
		// Go only notices that a client is gone after its request was read.
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}))
	addr, _ := url.Parse(srv.URL)
	b := &backend{addr: addr, lost: make(chan error, 1)}
	s := New(Llama{Backend: b, Key: "geheim"}, &fakePool{turn: "HAUPT"})
	t.Cleanup(func() { s.Close(); srv.Close() })
	return s, b
}

// stream sends events the way llama-server b13368 does.
func stream(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, e := range events {
		io.WriteString(w, e+"\n\n")
		w.(http.Flusher).Flush()
	}
}

func delta(json string) string {
	return `data: {"choices":[{"finish_reason":null,"index":0,"delta":` + json + `}],"object":"chat.completion.chunk"}`
}

const (
	progress = `data: {"choices":[{"finish_reason":null,"index":0,"delta":{"role":"assistant","content":null}}],"prompt_progress":{"total":90,"cache":0,"processed":64,"time_ms":5}}`
	finished = `data: {"choices":[{"finish_reason":"stop","index":0,"delta":{}}],"timings":{}}`
)

func waitUntil(t *testing.T, c *Chat, what string, ok func(*State) bool) *State {
	t.Helper()
	w := c.Watch(false)
	timeout := time.After(10 * time.Second)
	for {
		_, more := w.Next()
		if s := c.State(); s != nil && ok(s) {
			return s
		}
		select {
		case <-more:
		case <-timeout:
			t.Fatalf("never: %s, state %+v", what, c.State())
		}
	}
}

func phase(p Phase) func(*State) bool { return func(s *State) bool { return s.Phase == p } }

func TestLlamaStream(t *testing.T) {
	requests := make(chan string, 2)
	s, _ := llama(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		requests <- r.Method + " " + r.URL.Path + " " + string(b)
		stream(w, progress, progress, delta(`{"role":"assistant","content":null}`), delta(`{"reasoning_content":"Geheime "}`),
			delta(`{"reasoning_content":"Gedanken"}`), ":", delta("{\"content\":\"Hallo:\\n`\"}"), delta("{\"content\":\"``go\\nx\\n``\"}"),
			delta("{\"content\":\"`\\nE\"}"), delta(`{"content":"nde"}`), finished, "data: [DONE]")
	})
	c := create(t, s)
	for i, want := range []string{
		`[{"role":"user","content":"Eins"}]`,
		`[{"role":"user","content":"Eins"},{"role":"assistant","content":"Hallo:\n` + "```go\\nx\\n```" + `\nEnde"},{"role":"user","content":"Zwei"}]`,
	} {
		send(t, c, []string{"Eins", "Zwei"}[i])
		st := waitUntil(t, c, "done", phase(Done))
		var steps []string
		for _, s := range st.Steps {
			steps = append(steps, strings.TrimSpace(string(s.Status)+" "+s.Detail))
		}
		if got := strings.Join(steps, ", "); got != "Reading, Thinking, Writing, Coding go, Writing" {
			t.Errorf("steps: %s", got)
		}
		got := <-requests
		body, ok := strings.CutPrefix(got, "POST /v1/chat/completions ")
		var req map[string]json.RawMessage
		if !ok || json.Unmarshal([]byte(body), &req) != nil || string(req["messages"]) != want ||
			string(req["stream"]) != "true" || string(req["return_progress"]) != "true" {
			t.Errorf("request %s\nwant messages %s", got, want)
		}
	}
	entries, _ := c.History()
	if b, _ := json.Marshal(entries); strings.Contains(string(b), "Gedanken") {
		t.Errorf("reasoning is part of the answer: %s", b)
	}
}

func TestLlamaFailures(t *testing.T) {
	const text = "Teil einer Antwort"
	for name, c := range map[string]struct {
		handler http.HandlerFunc
		want    string
		partial bool
	}{
		"chat too long": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":400,"message":"request (9000 tokens) exceeds the available context size (8192 tokens)","type":"exceed_context_size_error","n_prompt_tokens":9000,"n_ctx":8192}}`)
		}, "zu lang für den eingestellten Kontext", false},
		"refused": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			io.WriteString(w, `{"error":{"code":500,"message":"template failed","type":"server_error"}}`)
		}, "llama-server meldet: template failed", false},
		"no JSON": {func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }, "502 Bad Gateway", false},
		"error in the stream": {func(w http.ResponseWriter, _ *http.Request) {
			stream(w, progress, delta(`{"content":"`+text+`"}`), `data: {"error":{"code":500,"message":"Compute error.","type":"server_error"}}`)
		}, "llama-server meldet: Compute error.", true},
		"context full": {func(w http.ResponseWriter, _ *http.Request) {
			stream(w, delta(`{"content":"`+text+`"}`), strings.Replace(finished, `"stop"`, `"length"`, 1), "data: [DONE]")
		}, "Der Kontext ist voll", true},
		"ends without DONE": {func(w http.ResponseWriter, _ *http.Request) {
			stream(w, delta(`{"content":"`+text+`"}`))
		}, "WOHNZIMMER ist nicht mehr", true},
		"connection breaks": {func(w http.ResponseWriter, _ *http.Request) {
			stream(w, delta(`{"content":"`+text+`"}`))
			panic(http.ErrAbortHandler)
		}, "WOHNZIMMER ist nicht mehr", true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := llama(t, c.handler)
			ch := create(t, s)
			send(t, ch, "?")
			st := waitUntil(t, ch, "failed", phase(Failed))
			if !strings.Contains(st.Error, c.want) || st.Partial != c.partial {
				t.Fatalf("%+v", st)
			}
			if p, err := ch.Partial(); c.partial && p.Text != text || c.partial != (err == nil) {
				t.Fatalf("%+v %v", p, err)
			}
		})
	}
}

// A frozen worker blocks llama-server forever. The pool notices it and the
// task must not wait for the connection to break.
func TestPoolFailsDuringTheAnswer(t *testing.T) {
	s, b := llama(t, func(w http.ResponseWriter, r *http.Request) {
		stream(w, delta(`{"content":"Hallo"}`))
		<-r.Context().Done()
	})
	c := create(t, s)
	send(t, c, "?")
	waitUntil(t, c, "writing", func(s *State) bool { return s.Status == Writing })
	b.lost <- errors.New("Worker KÜCHE ist weg")
	if st := waitUntil(t, c, "failed", phase(Failed)); st.Error != "Worker KÜCHE ist weg" || !st.Partial {
		t.Fatalf("%+v", st)
	}
}

func TestTaskWaitsForTheModel(t *testing.T) {
	other := make(chan bool)
	s, b := llama(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-other:
		case <-r.Context().Done():
		}
		stream(w, progress, delta(`{"content":"Hallo"}`), finished, "data: [DONE]")
	})
	b.ready = make(chan error)
	c := create(t, s)
	send(t, c, "?")
	waitUntil(t, c, "loading", func(s *State) bool { return s.Status == LoadingModel })
	b.ready <- nil
	// The model is loaded, but llama-server is busy with another chat.
	if st := waitUntil(t, c, "waiting", func(s *State) bool { return s.Status == "" }); len(st.Steps) != 1 {
		t.Fatalf("%+v", st)
	}
	close(other)
	if st := waitUntil(t, c, "done", phase(Done)); len(st.Steps) != 3 || st.Steps[0].Status != LoadingModel {
		t.Fatalf("%+v", st)
	}
	send(t, c, "?")
	b.ready <- errors.New("Das Modell passt nicht")
	if st := waitUntil(t, c, "failed", phase(Failed)); st.Error != "Das Modell passt nicht" || st.Partial {
		t.Fatalf("%+v", st)
	}
}

func TestStopEndsTheRequest(t *testing.T) {
	gone := make(chan bool, 1)
	s, _ := llama(t, func(w http.ResponseWriter, r *http.Request) {
		stream(w, progress)
		<-r.Context().Done()
		gone <- true
	})
	c := create(t, s)
	send(t, c, "?")
	waitUntil(t, c, "reading", func(s *State) bool { return s.Status == Reading })
	c.Stop()
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("llama-server goes on computing")
	}
}

// llama-server sends pings while a worker is frozen. They prove nothing.
func TestPingsAreNoSignOfLife(t *testing.T) {
	tokens := make(chan string)
	s, _ := llama(t, func(w http.ResponseWriter, r *http.Request) {
		for {
			select {
			case text := <-tokens:
				stream(w, delta(text))
			case <-time.After(5 * time.Millisecond):
				stream(w, ":")
			case <-r.Context().Done():
				return
			}
		}
	})
	s.HangLimit = 100 * time.Millisecond
	c := create(t, s)
	send(t, c, "?")
	for _, text := range []string{`{"reasoning_content":"a"}`, `{"content":"b"}`} {
		waitUntil(t, c, "slow", func(s *State) bool { return s.Slow != nil && s.Slow.PC == "HAUPT" && s.Slow.MS >= 100 })
		tokens <- text
		waitUntil(t, c, "going on", func(s *State) bool { return s.Slow == nil })
	}
}
