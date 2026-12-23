package host

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
)

func TestAPIAccess(t *testing.T) {
	const evil = "https://boese.example"
	for _, c := range []struct {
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
	} {
		for _, path := range []string{"/v1/models", "/rigpool/status"} {
			h := &Host{APIKey: c.key, state: State{Phase: Loading, Message: "Modell wird geladen"}}
			r := httptest.NewRequest("GET", path, nil)
			r.Host = c.host
			if c.auth != "" {
				r.Header.Set("Authorization", c.auth)
			}
			if c.origin != "" {
				r.Header.Set("Origin", c.origin)
			}
			w := httptest.NewRecorder()
			h.handler().ServeHTTP(w, r)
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
	for _, path := range []string{"/", "/slots", "/props", "/completion", "/v1/../slots"} {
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
