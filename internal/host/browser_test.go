package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/chat"
)

// The page in a real browser. The runner of this test also does what only an
// agent would do, such as asking for a confirmation.
func TestPageInBrowser(t *testing.T) {
	type move func(context.Context, *chat.Task) error // nil finishes the answer
	do := make(chan move)
	h := &Host{Runner: runnerFunc(func(ctx context.Context, task *chat.Task) error {
		for {
			select {
			case m := <-do:
				if m == nil {
					return nil
				}
				if err := m(ctx, task); err != nil {
					return err
				}
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})}
	handler := h.handler()
	var dead atomic.Bool
	var streams atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/events") {
			streams.Add(1)
			defer streams.Add(-1)
			w = mutable{w, &dead}
		}
		handler.ServeHTTP(w, r)
	}))
	h.chats.HangLimit = time.Second
	h.set(State{Phase: Ready, Message: "Bereit", Worker: "WOHNZIMMER"})
	b := openBrowser(t, srv.URL)
	t.Cleanup(func() { h.chats.Close(); srv.CloseClientConnections(); srv.Close() })
	tell := func(m move) {
		t.Helper()
		select {
		case do <- m:
		case <-time.After(20 * time.Second):
			t.Fatal("no task is running")
		}
	}
	ask := func(text string) {
		b.wait(`!document.querySelector('#send').disabled`)
		b.wait(`(document.querySelector('#input').value = '` + text + `', document.querySelector('#composer').requestSubmit(), true)`)
	}
	say := func(text string) {
		t.Helper()
		tell(func(_ context.Context, task *chat.Task) error { task.Text(text); return nil })
	}
	status := func(re string) { b.wait(`/^` + re + `$/.test(document.querySelector('#status').textContent)`) }
	// innerText leaves out what is hidden.
	shows := func(selector, text string) {
		b.wait(`document.querySelector('` + selector + `')?.innerText === ` + strconv.Quote(text))
	}
	// inReach tells whether a finger would hit all of these.
	inReach := func(selectors string) {
		b.wait(`[...document.querySelectorAll('` + selectors + `')].filter(e => {
			const r = e.getBoundingClientRect()
			return document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === e
		}).length === ` + strconv.Itoa(strings.Count(selectors, ",")+1))
	}
	click := func(selector string) {
		b.wait(`(e => e?.checkVisibility() && (e.click(), true))(document.querySelector('` + selector + `'))`)
	}

	shows("#pool-state", "Bereit") // only once the script of the page runs
	ask("Frage")
	for i, s := range []struct {
		status chat.Status
		detail string
	}{
		{chat.LoadingModel, ""}, {chat.Reading, ""}, {chat.Thinking, ""}, {chat.Coding, "main.py"}, {chat.Running, "pytest"},
		{chat.Searching, "llama.cpp"}, {chat.LoadingSkill, "pdf"}, {chat.Writing, ""},
	} {
		tell(func(_ context.Context, task *chat.Task) error { task.Status(s.status, s.detail); return nil })
		want := string(s.status) + " · "
		if s.detail != "" {
			want += s.detail + " · "
		}
		status(regexp.QuoteMeta(want+"Schritt "+strconv.Itoa(i+1)) + ` · \d:\d\d`)
		b.wait(`document.querySelectorAll('#steps li').length === ` + strconv.Itoa(i))
	}
	say("GEHEIM\n\n```python\nprint('GEHEIM')\n")
	status(`Coding · python · Schritt 9 · \d:\d\d`)
	b.wait(`!document.documentElement.outerHTML.includes('GEHEIM')`)

	b.wait(`(window.old = true)`)
	b.call("Page.reload", nil, nil)
	b.wait(`!window.old && document.querySelector('#status')`)
	status(`Coding · python · Schritt 9 · \d:\d\d`)
	b.wait(`!document.documentElement.outerHTML.includes('GEHEIM') && document.querySelectorAll('#steps li').length === 8`)

	self, _ := os.Hostname()
	shows("#slow", "Dauert länger als üblich. Gerade dran: "+self)
	replies := make(chan chat.Reply, 1)
	tell(func(ctx context.Context, task *chat.Task) error {
		r, err := task.Ask(ctx, chat.Question{Kind: chat.Confirm, Action: "delete", Text: "alt.txt wird gelöscht."})
		replies <- r
		return err
	})
	shows("#ask-title", "Löschen erlauben?")
	shows("#ask-text", "alt.txt wird gelöscht.")
	shows("#stop", "Stopp")
	// For a moment clicks are ignored, somebody could still be typing.
	b.wait(`document.querySelector('#ask').hidden || document.querySelector('#ask-options .danger').click()`)
	if r := <-replies; !r.OK {
		t.Errorf("the consent did not arrive: %+v", r)
	}
	tell(nil)
	b.wait(`document.querySelectorAll('.answer').length === 1 && document.querySelector('#line').hidden`)
	b.wait(`document.querySelector('.answer .code pre').textContent === "print('GEHEIM')\n"`)

	ask("Frage")
	status(`Wartet · \d:\d\d`)
	// A small phone with its keyboard open, while a message is typed.
	b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 320, "height": 278, "deviceScaleFactor": 1, "mobile": true}, nil)
	b.wait(`(document.querySelector('#input').value = 'Zeile\n'.repeat(6), true)`)
	inReach("#stop, #send")
	b.call("Emulation.clearDeviceMetricsOverride", nil, nil)
	say("Halber Satz")
	status(`Writing · Schritt 1 · \d:\d\d`)
	dead.Store(true) // the stop has to show without the events
	click("#stop")
	status(`Gestoppt nach \d:\d\d`)
	dead.Store(false)
	b.wait(`!document.documentElement.outerHTML.includes('Halber')`)
	shows("#partial", "Bisherigen Text anzeigen")
	click("#partial")
	shows(".partial .text", "Halber Satz")
	click("#retry")
	b.wait(`!document.querySelector('.partial')`)
	tell(func(context.Context, *chat.Task) error { return errors.New("Worker WOHNZIMMER ist weg") })
	shows("#error", "Worker WOHNZIMMER ist weg")
	shows("#retry", "Erneut versuchen")
	click("#partial") // the second attempt has got no text, so the first one still counts
	shows(".partial .text", "Halber Satz")

	ask("Frage")
	tell(func(ctx context.Context, task *chat.Task) error {
		_, err := task.Ask(ctx, chat.Question{Kind: chat.Confirm, Action: "delete", Text: strings.Repeat("alt.txt\n", 100)})
		return err
	})
	// However long the text is, nobody decides without seeing what is asked.
	inReach("#ask-title, #ask-options .danger, #stop")
	b.wait(`document.querySelector('#ask-text').scrollTop === 0`)
	b.wait(`document.querySelector('#ask').hidden || document.querySelector('#ask-options .danger').click()`)
	say(strings.Repeat("Absatz\n\n", 100))
	click("#new")
	shows("#notice", "Erst die laufende Aufgabe stoppen, dann einen neuen Chat beginnen.")
	tell(nil)
	b.wait(`document.querySelectorAll('.answer:not(.partial)').length === 2`)
	shows("#notice", "")
	shows(".partial .text", "Halber Satz") // was asked for and stays

	// Who reads further up learns that the answer is there, but is not moved.
	ask("Frage")
	b.wait(`document.querySelector('#send').disabled`)
	b.wait(`(m => window.up || (m.onscroll = () => { window.up = m.scrollTop === 1 }, m.scrollTop = 1, false))(document.querySelector('#main'))`)
	say("Ganz unten")
	tell(nil)
	b.wait(`document.querySelectorAll('.answer:not(.partial)').length === 3 && document.querySelector('#main').scrollTop === 1`)
	click("#ready")
	b.wait(`document.querySelector('#ready').hidden && document.querySelector('#main').scrollTop > 1000`)

	// Another tab goes on with the chat. The first one must not mix up the answers.
	texts := `[...document.querySelectorAll('.question p, .answer:not(.partial) .text')].map(e => e.innerText.trim().slice(0, 10)).join()`
	first := b.session
	b.open(srv.URL)
	b.wait(texts + `.endsWith('Frage,Ganz unten')`)
	ask("Tab 2 fragt")
	say("Tab zwei")
	tell(nil)
	b.wait(texts + `.endsWith('Tab 2 frag,Tab zwei')`)
	b.wait(`(window.chat = localStorage.getItem('rigpool.chat'), location.hash = '#gibtesnicht')`)
	shows("#log .break", "Den bisherigen Chat gibt es auf dem Hauptrechner nicht mehr. Hier beginnt ein neuer, das Modell kennt das Vorherige nicht.")
	b.wait(`localStorage.getItem('rigpool.chat') === window.chat`)
	second := b.session
	b.session = first
	ask("Tab 1 fragt")
	say("Tab eins")
	tell(nil)
	b.wait(texts + `.endsWith('Ganz unten,Tab 2 frag,Tab zwei,Tab 1 frag,Tab eins')`)

	// A browser has only six connections for all tabs. One in the background
	// leaves its own to the others and catches up once it is looked at.
	b.call("Page.bringToFront", nil, nil)
	ask("Frage")
	say("Im Hintergrund")
	status(`Writing · Schritt 1 · \d:\d\d`)
	b.session = second
	b.call("Page.bringToFront", nil, nil)
	b.wait(`(location.hash = '#' + window.chat, true)`)
	status(`Writing · Schritt 1 · \d:\d\d`)
	tell(func(_ context.Context, task *chat.Task) error { task.Status(chat.Thinking, ""); return nil })
	status(`Thinking · Schritt 2 · \d:\d\d`) // its own stream is open
	for deadline := time.Now().Add(20 * time.Second); streams.Load() != 1; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d event streams for one tab in front", streams.Load())
		}
	}
	tell(nil)
	b.wait(texts + `.endsWith('Im Hinterg')`)
	b.session = first
	b.call("Page.bringToFront", nil, nil)
	b.wait(texts + `.endsWith('Im Hinterg')`)

	for _, p := range b.problems {
		if !strings.HasSuffix(p, "/gibtesnicht") {
			t.Errorf("the browser complains: %s", p)
		}
	}
}

// mutable loses what is written to a connection, as if it had broken silently.
type mutable struct {
	http.ResponseWriter
	dead *atomic.Bool
}

func (m mutable) Unwrap() http.ResponseWriter { return m.ResponseWriter }

func (m mutable) Write(p []byte) (int, error) {
	if m.dead.Load() {
		return len(p), nil
	}
	return m.ResponseWriter.Write(p)
}

// browser is a Chrome without a window. It speaks its debugging protocol over
// two pipes, so the test needs no other packages.
type browser struct {
	t        *testing.T
	out      *os.File
	in       *bufio.Reader
	session  string // the tab in use
	calls    int
	problems []string // errors in scripts and violations of the page's policy
}

func openBrowser(t *testing.T, url string) *browser {
	path := ""
	for _, name := range []string{"google-chrome", "chromium", "chromium-browser"} {
		if path == "" {
			path, _ = exec.LookPath(name)
		}
	}
	if path == "" || runtime.GOOS == "windows" { // where Go cannot pass on pipes
		t.Skip("found no Chrome or Chromium to drive")
	}
	theirIn, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	in, theirOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	profile, err := os.MkdirTemp("", "rigpool-browser")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, path, "--headless", "--no-sandbox", "--remote-debugging-pipe", "--user-data-dir="+profile, "about:blank")
	cmd.ExtraFiles = []*os.File{theirIn, theirOut}
	err = cmd.Start()
	theirIn.Close()
	theirOut.Close()
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{t: t, out: out, in: bufio.NewReader(in)}
	t.Cleanup(func() {
		out.Close() // makes the browser quit
		cmd.Wait()
		in.Close()
		cancel()
		os.RemoveAll(profile)
	})
	b.open(url)
	return b
}

// open shows url in a new tab and goes on there.
func (b *browser) open(url string) {
	b.t.Helper()
	b.session = ""
	var target, attached struct{ TargetID, SessionID string }
	b.call("Target.createTarget", map[string]any{"url": "about:blank"}, &target)
	b.call("Target.attachToTarget", map[string]any{"targetId": target.TargetID, "flatten": true}, &attached)
	b.session = attached.SessionID
	b.call("Runtime.enable", nil, nil)
	b.call("Log.enable", nil, nil)
	b.call("Page.navigate", map[string]any{"url": url}, nil)
}

func (b *browser) call(method string, params map[string]any, result any) {
	b.t.Helper()
	b.calls++
	request := map[string]any{"id": b.calls, "method": method}
	if params != nil {
		request["params"] = params
	}
	if b.session != "" {
		request["sessionId"] = b.session
	}
	data, err := json.Marshal(request)
	if err == nil {
		_, err = b.out.Write(append(data, 0))
	}
	if err != nil {
		b.t.Fatal(err)
	}
	for {
		data, err := b.in.ReadBytes(0)
		if err != nil {
			b.t.Fatalf("browser is gone during %s: %v", method, err)
		}
		var m struct {
			ID     int
			Method string
			Params struct {
				Entry            struct{ Level, Text, URL string }
				ExceptionDetails json.RawMessage
			}
			Result json.RawMessage
		}
		if err := json.Unmarshal(data[:len(data)-1], &m); err != nil {
			b.t.Fatal(err)
		}
		if e := m.Params.Entry; e.Level == "error" {
			b.problems = append(b.problems, e.Text+" "+e.URL)
		}
		if e := m.Params.ExceptionDetails; e != nil {
			b.problems = append(b.problems, string(e))
		}
		if m.ID == b.calls {
			if result != nil && len(m.Result) > 0 {
				err = json.Unmarshal(m.Result, result)
			}
			if err != nil {
				b.t.Fatal(err)
			}
			return
		}
	}
}

func (b *browser) eval(js string) any {
	b.t.Helper()
	var r struct{ Result struct{ Value any } }
	b.call("Runtime.evaluate", map[string]any{"expression": js, "returnByValue": true}, &r)
	return r.Result.Value
}

// wait repeats the JavaScript until it yields something true.
func (b *browser) wait(js string) {
	b.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if v := b.eval("!!(" + js + ")"); v == true {
			return
		}
		if time.Now().After(deadline) {
			b.t.Fatalf("never true: %s\nThe page shows:\n%v\n%s", js, b.eval("document.body.innerText"), b.problems)
		}
	}
}
