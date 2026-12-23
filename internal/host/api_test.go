package host

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
)

const evil = "https://boese.example"

// access lists who may use the API. The code is for a backend that is not ready.
var access = []struct {
	name, key, host, auth, origin string
	want                          int
}{
	{"local without key", "", "127.0.0.1:8080", "", "", 503},
	{"local web app", "", "localhost:8080", "", "http://localhost:3000", 503},
	{"foreign web page", "", "127.0.0.1:8080", "", evil, 403},
	{"sandboxed web page", "", "127.0.0.1:8080", "", "null", 403},
	{"DNS rebinding", "", "boese.example:8080", "", "", 403},
	{"key missing", "geheim", "192.168.1.2:8080", "", "", 401},
	{"key wrong", "geheim", "192.168.1.2:8080", "Bearer falsch", "", 401},
	{"key right", "geheim", "192.168.1.2:8080", "Bearer geheim", evil, 503},
}

func request(h http.Handler, method, path, host, auth, origin string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.Host = host
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestAPIAccess(t *testing.T) {
	for _, c := range access {
		for _, path := range []string{"/v1/models", "/rigpool/status"} {
			h := &Host{APIKey: c.key, state: State{Phase: Loading, Message: "Modell wird geladen"}}
			w := request(h.handler(), "GET", path, c.host, c.auth, c.origin)
			want := c.want
			if want == 503 && path == "/rigpool/status" {
				want = 200
			}
			if w.Code != want {
				t.Errorf("%s %s: got %d, want %d", c.name, path, w.Code, want)
			}
			if want == 503 {
				var e struct {
					Error struct{ Message, Type string }
				}
				if json.Unmarshal(w.Body.Bytes(), &e) != nil || e.Error.Message != "Modell wird geladen" || e.Error.Type != "pool_loading" {
					t.Errorf("%s: not an OpenAI error: %s", c.name, w.Body)
				}
			}
		}
	}
}

func TestOnlyV1IsPublic(t *testing.T) {
	h := &Host{state: State{Phase: Ready}}
	for _, path := range []string{"/slots", "/props", "/completion", "/v1/../slots"} {
		r := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		w := httptest.NewRecorder()
		h.handler().ServeHTTP(w, r)
		if w.Code == http.StatusOK || w.Code == http.StatusServiceUnavailable {
			t.Errorf("%s reached the backend: %d", path, w.Code)
		}
	}
}

func TestKeyIsNotForwarded(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 1}, fakellama.Behaviour{})
	p.host.APIKey = "geheim"
	p.startWorker(t)
	p.startHost(t)
	p.waitFor(t, Ready, "")
	r, _ := http.NewRequest("GET", p.url+"/v1/models", nil)
	r.Header.Set("Authorization", "Bearer geheim")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || strings.Contains(string(b), "geheim") {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

func TestCheckAPIAddr(t *testing.T) {
	for _, c := range []struct {
		addr, key string
		ok        bool
	}{
		{"127.0.0.1:8080", "", true}, {"localhost:8080", "", true}, {"[::1]:8080", "", true},
		{"0.0.0.0:8080", "", false}, {":8080", "", false}, {"192.168.1.2:8080", "", false},
		{"0.0.0.0:8080", "k", true}, {"192.168.1.2:8080", "k", true},
		{"8.8.8.8:8080", "k", false}, {"8080", "k", false},
	} {
		if err := CheckAPIAddr(c.addr, c.key); (err == nil) != c.ok {
			t.Errorf("%q key=%q: %v", c.addr, c.key, err)
		}
	}
}

// llama-server often starts to answer in the very moment in which it has got
// the whole question. That must not break the connection to it.
func TestQuickAnswerIsNotCutOff(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.CopyN(io.Discard, r.Body, r.ContentLength)
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		time.Sleep(time.Millisecond)
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backend.Close()
	addr, _ := url.Parse(backend.URL)
	h := &Host{BeatTimeout: time.Millisecond, state: State{Phase: Ready}, backend: addr}
	api := httptest.NewServer(h.handler())
	defer api.Close()
	var tasks sync.WaitGroup
	for range 8 {
		tasks.Go(func() {
			for range 250 {
				resp, err := http.Post(api.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"stream":true}`))
				if err != nil {
					t.Error(err)
					return
				}
				b, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || string(b) != "data: [DONE]\n\n" {
					t.Errorf("%q %v", b, err)
					return
				}
			}
		})
	}
	tasks.Wait()
}
