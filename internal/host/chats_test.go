package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/chat"
	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/link"
)

// Nobody without access reaches a chat, no matter which way.
func TestChatAccess(t *testing.T) {
	routes := []string{
		"POST /rigpool/chats", "GET /rigpool/chats/x", "POST /rigpool/chats/x/messages", "POST /rigpool/chats/x/retry",
		"GET /rigpool/chats/x/events", "GET /rigpool/chats/x/events?live=1", "POST /rigpool/chats/x/stop",
		"GET /rigpool/chats/x/partial", "POST /rigpool/chats/x/answer",
	}
	for _, c := range access {
		h := (&Host{APIKey: c.key}).handler()
		for _, route := range routes {
			method, path, _ := strings.Cut(route, " ")
			w := request(h, method, path, c.host, c.auth, c.origin)
			want := c.want
			if want == 503 { // allowed, but there is no such chat
				want = 404
				if route == routes[0] {
					want = 200
				}
			}
			if w.Code != want {
				t.Errorf("%s, %s: got %d, want %d", c.name, route, w.Code, want)
			}
		}
	}
}

// The page itself has no data, and it has to be there to ask for the key.
func TestPage(t *testing.T) {
	h := (&Host{APIKey: "geheim"}).handler()
	get := func(method, path string) *httptest.ResponseRecorder {
		return request(h, method, path, "192.168.1.2:8080", "", "")
	}
	for path, kind := range map[string]string{"/": "text/html", "/highlight.css": "text/css"} {
		w := get("GET", path)
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), kind) || w.Body.Len() == 0 {
			t.Errorf("%s: %d %v", path, w.Code, w.Header())
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, want := range []string{"default-src 'none'", "script-src 'self'", "style-src 'self'", "connect-src 'self'",
			"img-src 'self' data:", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'none'"} {
			if !strings.Contains(csp+";", want+";") {
				t.Errorf("%s: policy lacks %s: %s", path, want, csp)
			}
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: %v", path, w.Header())
		}
	}
	for _, r := range []string{"POST /", "GET /gibtsnicht", "GET /../host.go", "GET /static/", "GET /rigpool/"} {
		method, path, _ := strings.Cut(r, " ")
		if w := get(method, path); w.Code != 404 && w.Code != 307 && w.Code != 301 {
			t.Errorf("%s: %d", r, w.Code)
		}
	}
	if w := get("GET", "/rigpool/status"); w.Code != 401 || !strings.Contains(w.Body.String(), "invalid_api_key") {
		t.Errorf("the page cannot see that it needs a key: %d %s", w.Code, w.Body)
	}
}

type runnerFunc func(context.Context, *chat.Task) error

func (f runnerFunc) Run(ctx context.Context, t *chat.Task) error { return f(ctx, t) }

// client talks to the chats like the page does.
type client struct {
	t   *testing.T
	url string // of the chat
}

func newClient(t *testing.T, url string) *client {
	c := &client{t, url + "/rigpool/chats"}
	var v struct{ ID string }
	if code := c.call("POST", "", "", &v); code != 200 || v.ID == "" {
		t.Fatalf("no chat: %d %+v", code, v)
	}
	c.url += "/" + v.ID
	return c
}

func (c *client) call(method, path, body string, v any) int {
	c.t.Helper()
	r, _ := http.NewRequest(method, c.url+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if v != nil && json.Unmarshal(b, v) != nil {
		c.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func (c *client) send(text string) {
	c.t.Helper()
	b, _ := json.Marshal(map[string]string{"text": text})
	if code := c.call("POST", "/messages", string(b), nil); code != 200 {
		c.t.Fatalf("message refused: %d", code)
	}
}

// listen returns the raw event stream until it contains what is wanted.
func (c *client) listen(query, want string) string {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, "GET", c.url+"/events"+query, nil)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Content-Type"); got != "text/event-stream" {
		c.t.Fatalf("content type %q", got)
	}
	var got strings.Builder
	for b := bufio.NewReader(resp.Body); ; {
		line, err := b.ReadString('\n')
		got.WriteString(line)
		if line == "\n" && strings.Contains(got.String(), want) {
			return got.String()
		}
		if err != nil {
			c.t.Fatalf("never got %q: %v\n%s", want, err, got.String())
		}
	}
}

func serve(t *testing.T, run runnerFunc) string {
	t.Helper()
	h := &Host{Runner: run}
	srv := httptest.NewServer(h.handler())
	t.Cleanup(func() { h.chats.Close(); srv.CloseClientConnections(); srv.Close() })
	return srv.URL
}

func TestChatOverHTTP(t *testing.T) {
	goOn := make(chan bool)
	c := newClient(t, serve(t, func(ctx context.Context, task *chat.Task) error {
		task.Status(chat.Reading, "")
		task.Text("ein geheimes ")
		<-goOn
		r, err := task.Ask(ctx, chat.Question{Kind: chat.Confirm, Action: "delete", Text: "Löschen?"})
		if err != nil {
			return err
		}
		if !r.OK {
			return errors.New("Abgelehnt")
		}
		task.Text("**Wort**")
		return nil
	}))
	if got := c.listen("", "\n\n"); got != "event: state\ndata: null\n\n" {
		t.Fatalf("%q", got)
	}
	for _, body := range []string{"", "{", `{"text":" \n"}`, `{"text":5}`} {
		if code := c.call("POST", "/messages", body, nil); code != 400 {
			t.Errorf("message %q: %d", body, code)
		}
	}
	if code := c.call("POST", "/messages", `{"text":"`+strings.Repeat("x", maxQuestion)+`"}`, nil); code != 413 {
		t.Errorf("huge message: %d", code)
	}
	if code := c.call("POST", "/retry", "", nil); code != 409 {
		t.Errorf("retry of nothing: %d", code)
	}

	c.send("Los")
	if got := c.listen("?live=1", `{"delta":"ein geheimes "}`); !strings.HasPrefix(got, "event: state\ndata: {") {
		t.Errorf("does not begin with the state: %s", got)
	}
	var e struct {
		Error struct{ Message, Type string }
	}
	if code := c.call("POST", "/messages", `{"text":"noch eine"}`, &e); code != 409 || !strings.Contains(e.Error.Message, "läuft schon") {
		t.Errorf("second task in one chat: %d %+v", code, e)
	}
	if code := c.call("GET", "/partial", "", nil); code != 409 {
		t.Errorf("text of a running task: %d", code)
	}
	goOn <- true
	quiet := c.listen("", `"ask":{"id":"t1-1","kind":"confirm","action":"delete"`)
	var s chat.State
	if code := c.call("POST", "/answer", `{"id":"t1-1","ok":true}`, &s); code != 200 || s.Phase != chat.Active {
		t.Errorf("answer: %d %+v", code, s)
	}
	if code := c.call("POST", "/answer", `{"id":"t1-1","ok":true}`, nil); code != 409 {
		t.Errorf("second answer: %d", code)
	}
	all := c.listen("", "event: answer")
	before, answer, _ := strings.Cut(all, "event: answer")
	if quiet += before; strings.Contains(quiet, "geheim") || strings.Contains(quiet, "Wort") || strings.Contains(quiet, "event: text") {
		t.Errorf("text was sent before the end:\n%s", quiet)
	}
	if want := `data: {"text":"ein geheimes **Wort**","html":"\u003cp\u003eein geheimes`; !strings.Contains(answer, want) {
		t.Errorf("answer: %s", answer)
	}

	// The page was reloaded.
	var page struct {
		Messages []chat.Entry
		Task     *chat.State
	}
	if code := c.call("GET", "", "", &page); code != 200 || len(page.Messages) != 2 || page.Messages[1].Role != "assistant" ||
		page.Messages[1].HTML != "<p>ein geheimes <strong>Wort</strong></p>\n" || page.Task.Phase != chat.Done {
		t.Errorf("%+v", page)
	}

	c.send("Noch einmal")
	goOn <- true
	c.listen("", `"phase":"waiting"`)
	if code := c.call("POST", "/stop", "", &s); code != 200 || s.Phase != chat.Stopped || !s.Partial {
		t.Errorf("stop: %d %+v", code, s)
	}
	var p chat.Content
	if code := c.call("GET", "/partial", "", &p); code != 200 || p.Text != "ein geheimes " {
		t.Errorf("partial: %d %+v", code, p)
	}
	if code := c.call("POST", "/retry", "", &s); code != 200 || s.ID != "t3" || s.Phase != chat.Active {
		t.Errorf("retry: %d %+v", code, s)
	}
	goOn <- true
	c.listen("", `"phase":"waiting"`)
	c.call("POST", "/answer", `{"id":"t3-1"}`, nil) // no "ok" means no
	if got := c.listen("", `"phase":"failed"`); !strings.Contains(got, `"error":"Abgelehnt"`) {
		t.Errorf("%s", got)
	}
}

// Nothing may close the stream while a task thinks for a long time.
func TestEventStreamStaysOpen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &Host{Runner: runnerFunc(func(ctx context.Context, _ *chat.Task) error { <-ctx.Done(); return nil })}
		mux := h.handler()
		c, _ := h.chats.Create()
		c.Send("?")
		ctx, cancel := context.WithCancel(t.Context())
		w := httptest.NewRecorder()
		done := make(chan bool)
		go func() {
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "http://localhost/rigpool/chats/"+c.ID+"/events", nil))
			close(done)
		}()
		time.Sleep(50 * time.Second)
		synctest.Wait()
		if got := strings.Count(w.Body.String(), "\n: "); got != 3 {
			t.Errorf("%d signs of life in 50 s:\n%s", got, w.Body)
		}
		cancel()
		<-done
		h.chats.Close()
	})
}

func TestChatWithThePool(t *testing.T) {
	t.Parallel()
	p := setup(t, fakellama.Behaviour{NeedRPC: 100, NeedHost: 1, Loading: 300 * time.Millisecond}, fakellama.Behaviour{})
	p.startHost(t)
	p.waitFor(t, Failed, "nicht erreichbar")
	c := newClient(t, p.url)
	c.send("Hallo")
	if got := c.listen("", `"phase":"failed"`); !strings.Contains(got, "nicht erreichbar") {
		t.Fatalf("failed pool is not explained: %s", got)
	}

	p.startWorker(t)
	p.waitFor(t, Loading, "")
	c.send("Hallo ```go x\n```")
	c.listen("", `"status":"Loading model"`)
	got := c.listen("", "event: answer")
	if !strings.Contains(got, `[{"status":"Loading model","detail":"","ms":`) || !strings.Contains(got, `{"status":"Reading"`) ||
		!strings.Contains(got, `{"status":"Writing"`) {
		t.Fatalf("task did not start by itself: %s", got)
	}

	c.send(fakellama.Endless)
	c.listen("?live=1", "event: text")
	p.cable.set(p.cable.target, true)
	if got := c.listen("", `"phase":"failed"`); !strings.Contains(got, "nicht mehr erreichbar") || !strings.Contains(got, `"partial":true`) {
		t.Fatalf("%s", got)
	}
	p.cable.set(p.cable.target, false)
	p.waitFor(t, Ready, "")
	c.send("Wieder da")
	if got := c.listen("", "event: answer"); !strings.Contains(got, "Wieder da") {
		t.Fatalf("no answer after recovery: %s", got)
	}

	// After a stop llama-server is free again for others.
	c.send(fakellama.Endless)
	c.listen("?live=1", "event: text")
	c.call("POST", "/stop", "", nil)
	if b, _ := io.ReadAll(p.chat(t, 2).Body); !strings.HasSuffix(string(b), "[DONE]\n\n") {
		t.Fatalf("%s", b)
	}
}

func TestWhoseTurnItIs(t *testing.T) {
	self, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	other := make(chan net.Conn, 1)
	tunnel, err := link.OpenTunnel(func(context.Context) (net.Conn, error) {
		a, b := net.Pipe()
		other <- b
		return a, nil
	}, func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	h := &Host{WorkerAddr: "192.168.1.20:7420"}
	expect := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); h.OnTurn() != want; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("on turn: %q, want %q", h.OnTurn(), want)
			}
		}
	}
	h.set(State{Phase: Connecting})
	expect("192.168.1.20:7420")
	h.set(State{Phase: Ready, Worker: "WOHNZIMMER"})
	expect(self)
	if h.setTunnel(tunnel); !h.LastTraffic().IsZero() {
		t.Fatal("traffic before there was any")
	}
	expect(self)
	local, err := net.Dial("tcp", tunnel.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	worker := <-other
	io.WriteString(local, "rechne")
	io.ReadFull(worker, make([]byte, 6))
	expect("WOHNZIMMER")
	if since := time.Since(h.LastTraffic()); since < 0 || since > 5*time.Second {
		t.Fatalf("last traffic %v ago", since)
	}
	io.WriteString(worker, "fertig")
	expect(self)
	h.setTunnel(nil)
	expect(self)
}
