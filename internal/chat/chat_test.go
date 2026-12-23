package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type runnerFunc func(context.Context, *Task) error

func (f runnerFunc) Run(ctx context.Context, t *Task) error { return f(ctx, t) }

type fakePool struct {
	mu      sync.Mutex
	turn    string
	traffic time.Time
}

func (p *fakePool) OnTurn() string         { p.mu.Lock(); defer p.mu.Unlock(); return p.turn }
func (p *fakePool) LastTraffic() time.Time { p.mu.Lock(); defer p.mu.Unlock(); return p.traffic }

func (p *fakePool) set(turn string, traffic time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.turn, p.traffic = turn, traffic
}

// bubble runs f with a clock of its own, so that waiting costs no time. It
// also fails if any goroutine is left behind. The code in the answers must be
// in an unknown language: the highlighter has a clock that would stay.
func bubble(t *testing.T, r runnerFunc, f func(*testing.T, *Chats, *fakePool)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		p := &fakePool{turn: "HAUPT"}
		s := New(r, p)
		f(t, s, p)
		s.Close()
	})
}

func create(t *testing.T, s *Chats) *Chat {
	t.Helper()
	c, err := s.Create()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func send(t *testing.T, c *Chat, text string) *State {
	t.Helper()
	s, err := c.Send(text)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// news returns what w has to tell right now, one "name json" per event.
func news(t *testing.T, w *Watcher) []string {
	t.Helper()
	synctest.Wait()
	var out []string
	events, _ := w.Next()
	for _, e := range events {
		b, err := json.Marshal(e.Data)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, e.Name+" "+string(b))
	}
	return out
}

func expect(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d events %q, want %q", len(got), got, want)
	}
	for i := range want {
		if !strings.Contains(got[i], want[i]) {
			t.Fatalf("event %d: got %s\nwant it to contain %s", i, got[i], want[i])
		}
	}
}

func TestStatusStepsAndAnswer(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error {
		time.Sleep(500 * time.Millisecond) // llama-server is busy with something else
		for range 3 {                      // one step, however often it is reported
			task.Status(Reading, "")
			time.Sleep(400 * time.Millisecond)
		}
		task.Status(Thinking, "")
		time.Sleep(2 * time.Second)
		for _, s := range []string{"So ", "geht es:\n\n**main.a1**\n``", "`a", "1\nprint(1)\n"} {
			task.Text(s)
			time.Sleep(time.Second)
		}
		task.Text("```\nFertig")
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		w := c.Watch(false)
		expect(t, news(t, w), "state null")
		send(t, c, "Frage")
		expect(t, news(t, w), `state {"id":"t1","phase":"running","status":"","detail":"","step":0,"elapsed_ms":0,"steps":[],"partial":false}`)
		time.Sleep(time.Second)
		expect(t, news(t, w), `"status":"Reading","detail":"","step":1,"elapsed_ms":1000,"steps":[]`)
		time.Sleep(time.Second)
		expect(t, news(t, w), `"status":"Thinking","detail":"","step":2,"elapsed_ms":2000,"steps":[{"status":"Reading","detail":"","ms":1200}]`)
		time.Sleep(2 * time.Second)
		expect(t, news(t, w), `"status":"Writing","detail":"","step":3`)
		time.Sleep(time.Second)
		expect(t, news(t, w)) // the fence is not complete yet, nothing to tell
		time.Sleep(2 * time.Second)
		expect(t, news(t, w), `"status":"Coding","detail":"main.a1","step":4`)
		time.Sleep(time.Second)
		got := news(t, w)
		expect(t, got, `"phase":"done","status":"","detail":"","step":5,"elapsed_ms":7700,"steps":[{"status":"Reading","detail":"","ms":1200},{"status":"Thinking","detail":"","ms":2000},{"status":"Writing","detail":"","ms":3000},{"status":"Coding","detail":"main.a1","ms":1000},{"status":"Writing","detail":"","ms":0}]`,
			`answer {"text":"So geht es:`)
		if !strings.Contains(got[1], `data-file=\"main.a1\"`) {
			t.Fatal(got[1])
		}
		time.Sleep(time.Hour)
		expect(t, news(t, w))
		expect(t, news(t, c.Watch(false)), `"elapsed_ms":7700`, "answer ") // after a reload
	})
}

// An agent uses tools in the middle of its text.
func TestTextGoesOnAfterATool(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error {
		task.Text("Ich teste")
		task.Status(Running, "go test")
		task.Text(" und")
		task.Text(" schreibe:\n```a1\na")
		task.Status(Thinking, "")
		task.Text("b\n```\n")
		task.Status(Searching, "RigPool")
		task.Text("``")
		task.Text("`b1\n")
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		send(t, c, "?")
		synctest.Wait()
		var got []string
		for _, s := range c.State().Steps {
			got = append(got, strings.TrimSpace(string(s.Status)+" "+s.Detail))
		}
		if got := strings.Join(got, ", "); got != "Writing, Running go test, Writing, Coding a1, Thinking, Coding a1, Searching RigPool, Coding b1" {
			t.Fatal(got)
		}
	})
}

func TestTextIsOnlySentLive(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error {
		for _, s := range []string{"gehe", "im", "nis"} {
			task.Text(s)
			time.Sleep(time.Second)
		}
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		quiet, live := c.Watch(false), c.Watch(true)
		send(t, c, "?")
		var a []string
		a = append(a, news(t, quiet)...)
		expect(t, news(t, live), "state ", `text {"delta":"gehe"}`)
		time.Sleep(1100 * time.Millisecond)
		a = append(a, news(t, quiet)...)
		expect(t, news(t, live), `text {"delta":"im"}`)
		a = append(a, news(t, c.Watch(false))...)
		expect(t, news(t, c.Watch(true)), "state ", `text {"delta":"geheim"}`)
		if entries, _ := c.History(); len(entries) != 1 {
			t.Fatalf("unfinished answer in the history: %+v", entries)
		}
		if _, err := c.Partial(); err != ErrNoPartial {
			t.Fatalf("text of a running task: %v", err)
		}
		if strings.Contains(strings.Join(a, ""), "gehe") {
			t.Fatalf("text was sent: %q", a)
		}
		time.Sleep(3 * time.Second)
		expect(t, news(t, quiet), `"phase":"done"`, `answer {"text":"geheimnis"`)
		expect(t, news(t, live), `"phase":"done"`, `answer {"text":"geheimnis"`)
	})
}

func TestStopKeepsTheTextBack(t *testing.T) {
	bubble(t, func(ctx context.Context, task *Task) error {
		task.Text("Anfang **fett**")
		<-ctx.Done()
		time.Sleep(time.Minute) // takes long to notice
		task.Text(" zu spät")
		task.Status(Running, "")
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		send(t, c, "?")
		w := c.Watch(true)
		news(t, w)
		if st := c.Stop(); st.Phase != Stopped || !st.Partial || st.Status != Writing {
			t.Fatalf("%+v", st)
		}
		expect(t, news(t, w), `"phase":"stopped"`)
		time.Sleep(2 * time.Minute)
		expect(t, news(t, w))
		p, err := c.Partial()
		if err != nil || p.Text != "Anfang **fett**" || p.HTML != "<p>Anfang <strong>fett</strong></p>\n" {
			t.Fatalf("%+v %v", p, err)
		}
		if st := c.Stop(); st.Phase != Stopped { // twice does no harm
			t.Fatalf("%+v", st)
		}
	})
}

// The pool is still down, so the second attempt gets to nothing.
func TestRetryKeepsTheTextUntilThereIsANewOne(t *testing.T) {
	attempt := 0
	bubble(t, func(_ context.Context, task *Task) error {
		if attempt++; attempt == 1 || attempt == 4 {
			task.Text(fmt.Sprint("Text ", attempt))
		}
		return errors.New("Worker WOHNZIMMER ist weg")
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		send(t, c, "?")
		for _, want := range []string{"Text 1", "Text 1", "Text 1", "Text 4"} {
			synctest.Wait()
			if p, err := c.Partial(); err != nil || p.Text != want || !c.State().Partial {
				t.Fatalf("attempt %d: %+v %v, want %s", attempt, p, err, want)
			}
			if _, err := c.Retry(); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		send(t, c, "andere Frage")
		synctest.Wait()
		if p, err := c.Partial(); err != ErrNoPartial {
			t.Fatalf("text of another question: %+v %v", p, err)
		}
	})
}

// Every step sends the list again. It must not grow without end.
func TestManySteps(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error {
		for i := range 1000 {
			task.Status(Running, fmt.Sprint(i))
		}
		task.Text("x")
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		send(t, c, "?")
		synctest.Wait()
		if st := c.State(); st.Step != 1001 || len(st.Steps) != maxSteps || st.Steps[maxSteps-1].Status != Writing || st.Steps[maxSteps-2].Detail != "999" {
			t.Fatalf("step %d, %d listed, last %+v", st.Step, len(st.Steps), st.Steps[len(st.Steps)-1])
		}
	})
}

func TestStopBeforeAnyText(t *testing.T) {
	bubble(t, func(ctx context.Context, _ *Task) error { <-ctx.Done(); return ctx.Err() },
		func(t *testing.T, s *Chats, _ *fakePool) {
			c := create(t, s)
			if c.Stop() != nil {
				t.Fatal("state without a task")
			}
			send(t, c, "?")
			if st := c.Stop(); st.Phase != Stopped || st.Partial {
				t.Fatalf("%+v", st)
			}
			if _, err := c.Partial(); err != ErrNoPartial {
				t.Fatal(err)
			}
		})
}

// Whatever happened before, the model must get a conversation in which the
// roles alternate and nothing brings back an earlier failure.
func TestNextQuestionAfterStopAndFailure(t *testing.T) {
	var prompts [][]Message
	bubble(t, func(ctx context.Context, task *Task) error {
		prompts = append(prompts, task.Prompt())
		q := task.Prompt()[len(task.Prompt())-1].Content
		task.Text("Antwort")
		switch {
		case strings.HasSuffix(q, "halt"):
			<-ctx.Done()
		case strings.HasSuffix(q, "kaputt"):
			return errors.New("Kaputt")
		}
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		if _, err := c.Retry(); err != ErrNoRetry {
			t.Fatalf("retry in an empty chat: %v", err)
		}
		send(t, c, "eins")
		synctest.Wait()
		if _, err := c.Retry(); err != ErrNoRetry {
			t.Fatalf("retry of an answered question: %v", err)
		}
		send(t, c, "zwei halt")
		synctest.Wait()
		c.Stop()
		if st, err := c.Retry(); err != nil || st.ID != "t3" || st.Phase != Active {
			t.Fatalf("%+v %v", st, err)
		}
		synctest.Wait()
		c.Stop()
		send(t, c, "drei kaputt")
		synctest.Wait()
		if st := c.State(); st.Phase != Failed || st.Error != "Kaputt" || !st.Partial {
			t.Fatalf("%+v", st)
		}
		send(t, c, "vier")
		synctest.Wait()
		send(t, c, "fünf")
		synctest.Wait()

		first := []Message{{"user", "eins"}, {"assistant", "Antwort"}}
		want := [][]Message{
			{{"user", "eins"}},
			append(first[:2:2], Message{"user", "zwei halt"}),
			append(first[:2:2], Message{"user", "zwei halt"}),
			append(first[:2:2], Message{"user", "zwei halt\n\ndrei kaputt"}),
			append(first[:2:2], Message{"user", "zwei halt\n\nvier"}),
			append(first[:2:2], Message{"user", "zwei halt\n\nvier"}, Message{"assistant", "Antwort"}, Message{"user", "fünf"}),
		}
		if !reflect.DeepEqual(prompts, want) {
			t.Fatalf("got  %q\nwant %q", prompts, want)
		}
		entries, st := c.History()
		roles := ""
		for _, e := range entries {
			roles += e.Role[:1]
		}
		if roles != "uauuuaua" || st.Phase != Done {
			t.Fatalf("%s %+v", roles, st)
		}
	})
}

func TestEmptyAnswerIsAFailure(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error { task.Status(Thinking, ""); task.Text("\n"); return nil },
		func(t *testing.T, s *Chats, _ *fakePool) {
			c := create(t, s)
			send(t, c, "?")
			synctest.Wait()
			if st := c.State(); st.Phase != Failed || !strings.Contains(st.Error, "keine Antwort") {
				t.Fatalf("%+v", st)
			}
		})
}

func TestNothingHappens(t *testing.T) {
	var next chan func(*Task)
	bubble(t, func(ctx context.Context, task *Task) error {
		for {
			select {
			case f := <-next:
				f(task)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}, func(t *testing.T, s *Chats, p *fakePool) {
		next = make(chan func(*Task))
		c := create(t, s)
		w := c.Watch(false)
		slow := func(want string) {
			t.Helper()
			synctest.Wait()
			got := ""
			if st := c.State(); st.Slow != nil {
				got = fmt.Sprint(st.Slow.PC, " ", st.Slow.MS)
			}
			if got != want {
				t.Fatalf("slow is %q, want %q", got, want)
			}
		}
		send(t, c, "?")
		next <- func(task *Task) { task.Text("a") }
		time.Sleep(59 * time.Second)
		slow("")
		news(t, w)
		p.set("WOHNZIMMER", time.Time{})
		time.Sleep(time.Second)
		slow("WOHNZIMMER 60000")
		expect(t, news(t, w), `"slow":{"pc":"WOHNZIMMER","ms":60000}`)
		time.Sleep(5 * time.Second)
		expect(t, news(t, w)) // the page counts on by itself
		p.set("HAUPT", time.Time{})
		time.Sleep(time.Second)
		expect(t, news(t, w), `"slow":{"pc":"HAUPT","ms":66000}`)

		// Every sign of life ends it, whether it is a token or not.
		for _, f := range []func(*Task){
			func(task *Task) { task.Text("b") },
			func(task *Task) { task.Alive() },
			func(task *Task) { task.Status(Writing, "") },
		} {
			next <- f
			synctest.Wait()
			slow("")
			if got := news(t, w); len(got) != 1 || strings.Contains(got[0], "slow") {
				t.Fatalf("%q", got)
			}
			time.Sleep(time.Minute)
			slow("HAUPT 60000")
			news(t, w)
		}

		// Traffic between the PCs counts while loading and reading, and only then.
		p.set("HAUPT", time.Now())
		time.Sleep(time.Second)
		slow("HAUPT 61000")
		for _, status := range []Status{LoadingModel, Reading} {
			next <- func(task *Task) { task.Status(status, "") }
			for range 5 {
				time.Sleep(40 * time.Second)
				p.set("HAUPT", time.Now())
			}
			slow("")
			time.Sleep(time.Minute)
			slow("HAUPT 60000")
			p.set("HAUPT", time.Now())
			time.Sleep(time.Second)
			slow("")
		}

		time.Sleep(time.Minute)
		c.Stop()
		slow("")
	})
}

func TestQuestionsToTheHuman(t *testing.T) {
	var replies []Reply
	bubble(t, func(ctx context.Context, task *Task) error {
		task.Status(Running, "rm alt.txt")
		for _, q := range []Question{
			{Kind: Confirm, Action: "delete", Text: "alt.txt löschen?"},
			{Kind: Ask, Text: "Welche Farbe?", Options: []string{"rot", "blau"}},
		} {
			r, err := task.Ask(ctx, q)
			if err != nil {
				return err
			}
			replies = append(replies, r)
			time.Sleep(time.Second)
		}
		_, err := task.Ask(ctx, Question{Kind: Confirm, Action: "network", Text: "Laden?"})
		return err
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		w := c.Watch(false)
		send(t, c, "?")
		expect(t, news(t, w), `"phase":"waiting","status":"Running","detail":"rm alt.txt","step":1,"elapsed_ms":0,"steps":[],"ask":{"id":"t1-1","kind":"confirm","action":"delete","text":"alt.txt löschen?","options":[]}`)
		time.Sleep(time.Hour) // the human may take as long as they like
		expect(t, news(t, w))
		expect(t, news(t, c.Watch(false)), `"ask":{"id":"t1-1"`) // after a reload
		if _, err := c.Answer("t1-2", Reply{OK: true}); err != ErrNotAsked {
			t.Fatalf("answer to a question nobody asked: %v", err)
		}
		if st, err := c.Answer("t1-1", Reply{OK: true}); err != nil || st.Phase != Active || st.Ask != nil {
			t.Fatalf("%+v %v", st, err)
		}
		if _, err := c.Answer("t1-1", Reply{OK: true}); err != ErrNotAsked {
			t.Fatalf("second answer: %v", err)
		}
		time.Sleep(30 * time.Second)
		expect(t, news(t, w), `"ask":{"id":"t1-2","kind":"question","action":"","text":"Welche Farbe?","options":["rot","blau"]}`)
		if _, err := c.Answer("t1-2", Reply{Text: "blau"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if want := []Reply{{OK: true}, {Text: "blau"}}; !reflect.DeepEqual(replies, want) {
			t.Fatalf("%+v", replies)
		}
		if st := c.Stop(); st.Phase != Stopped || st.Ask != nil {
			t.Fatalf("stop while a question is open: %+v", st)
		}
	})
}

func TestTwoChatsAtOnce(t *testing.T) {
	bubble(t, func(ctx context.Context, task *Task) error {
		q := task.Prompt()[0].Content
		task.Text("Antwort auf " + q)
		time.Sleep(time.Duration(len(q)) * time.Second)
		return ctx.Err()
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		a, b := create(t, s), create(t, s)
		send(t, a, "a")
		if _, err := a.Send("noch eine"); err != ErrBusy {
			t.Fatalf("second question in a busy chat: %v", err)
		}
		if _, err := a.Retry(); err != ErrBusy {
			t.Fatalf("retry in a busy chat: %v", err)
		}
		send(t, b, "bbb")
		time.Sleep(2 * time.Second)
		if a, b := a.State(), b.State(); a.Phase != Done || b.Phase != Active {
			t.Fatalf("%+v %+v", a, b)
		}
		time.Sleep(2 * time.Second)
		if e, _ := b.History(); len(e) != 2 || e[1].Text != "Antwort auf bbb" {
			t.Fatalf("%+v", e)
		}
	})
}

// A watcher that never asks for news costs the task nothing.
func TestVanishedWatcher(t *testing.T) {
	bubble(t, func(_ context.Context, task *Task) error {
		for i := range 20000 {
			task.Status(Running, fmt.Sprint(i%2))
			task.Alive()
		}
		task.Text("x")
		return nil
	}, func(t *testing.T, s *Chats, _ *fakePool) {
		c := create(t, s)
		w := c.Watch(true)
		send(t, c, "?")
		w.Next()
		expect(t, news(t, w), `"phase":"done"`, "answer ") // and misses only what is outdated
	})
}

func TestOldChatsMakeRoom(t *testing.T) {
	bubble(t, func(ctx context.Context, _ *Task) error { <-ctx.Done(); return nil },
		func(t *testing.T, s *Chats, _ *fakePool) {
			var chats []*Chat
			for range maxChats {
				chats = append(chats, create(t, s))
			}
			send(t, chats[0], "läuft") // the oldest, but busy
			s.Get(chats[1].ID)         // used again
			create(t, s)
			for i, want := range []bool{true, true, false, true} {
				if got := s.Get(chats[i].ID) != nil; got != want {
					t.Errorf("chat %d still there: %v", i, got)
				}
			}
			for _, c := range s.chats {
				if !c.busy() {
					send(t, c, "läuft")
				}
			}
			if _, err := s.Create(); err != ErrTooMany {
				t.Errorf("chat number %d: %v", maxChats+1, err)
			}
			if s.Get("") != nil || len(s.chats) != maxChats {
				t.Error("wrong list")
			}
		})
}

func TestClose(t *testing.T) {
	bubble(t, func(ctx context.Context, _ *Task) error { <-ctx.Done(); return ctx.Err() },
		func(t *testing.T, s *Chats, _ *fakePool) {
			c := create(t, s)
			send(t, c, "?")
			s.Close()
			if st := c.State(); st.Phase != Stopped {
				t.Errorf("%+v", st)
			}
			if _, err := c.Send("?"); err != ErrClosed {
				t.Errorf("task after the end: %v", err)
			}
		})
}
