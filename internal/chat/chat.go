// Package chat keeps the conversations of the web page. A task belongs to the
// server: it goes on whether or not somebody is watching, and the page gets
// its text only when it is finished.
package chat

import (
	"context"
	"crypto/rand"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/markdown"
)

const (
	maxChats  = 50
	hangLimit = 60 * time.Second
)

// Reasons for a refusal, worded for the page.
var (
	ErrBusy      = errors.New("In diesem Chat läuft schon eine Aufgabe")
	ErrTooMany   = errors.New("Es laufen zu viele Aufgaben gleichzeitig")
	ErrNoRetry   = errors.New("Hier gibt es nichts zu wiederholen")
	ErrNoPartial = errors.New("Es gibt keinen unfertigen Text")
	ErrNotAsked  = errors.New("Diese Frage ist nicht mehr offen")
	ErrClosed    = errors.New("RigPool wird gerade beendet")
)

// Pool tells which PC is working.
type Pool interface {
	// OnTurn names the PC that has to act right now. It is never empty.
	OnTurn() string
	// LastTraffic is when bytes last moved between the PCs.
	LastTraffic() time.Time
}

// Chats holds all conversations, in memory only.
type Chats struct {
	// HangLimit is how long nothing may happen before the page says so.
	HangLimit time.Duration

	runner Runner
	pool   Pool
	ctx    context.Context // ends all tasks
	stop   context.CancelFunc
	tasks  sync.WaitGroup

	mu    sync.Mutex // guards the list and everything in it
	chats []*Chat    // the one used last is at the end
}

// Chat is one conversation.
type Chat struct {
	ID    string
	all   *Chats
	turns []*turn
	count int           // tasks so far
	more  chan struct{} // closed when there is something new for watchers
}

type turn struct {
	question string
	task     *Task // the latest attempt to answer
}

// Entry is a message as the page shows it.
type Entry struct {
	Role string `json:"role"`
	Text string `json:"text"`
	HTML string `json:"html"`
}

// Content is a text together with its HTML.
type Content struct {
	Text string `json:"text"`
	HTML string `json:"html"`
}

// New returns an empty list whose tasks are done by r.
func New(r Runner, p Pool) *Chats {
	ctx, stop := context.WithCancel(context.Background())
	return &Chats{HangLimit: hangLimit, runner: r, pool: p, ctx: ctx, stop: stop}
}

// Create starts a conversation. If there are too many, the one that has been
// unused for the longest time is dropped.
func (s *Chats) Create() (*Chat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.chats) >= maxChats {
		i := 0
		for i < len(s.chats) && s.chats[i].busy() {
			i++
		}
		if i == len(s.chats) {
			return nil, ErrTooMany
		}
		s.chats = append(s.chats[:i:i], s.chats[i+1:]...)
	}
	c := &Chat{ID: rand.Text(), all: s, more: make(chan struct{})}
	s.chats = append(s.chats, c)
	return c, nil
}

// Get returns nil if there is no such chat.
func (s *Chats) Get(id string) *Chat {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.chats {
		if c.ID == id {
			s.chats = append(append(s.chats[:i:i], s.chats[i+1:]...), c)
			return c
		}
	}
	return nil
}

// Close stops all tasks and waits for them.
func (s *Chats) Close() {
	s.mu.Lock() // no task can start between stop and Wait
	s.stop()
	s.mu.Unlock()
	s.tasks.Wait()
}

// The unexported methods below expect the caller to hold Chats.mu.

func (c *Chat) wake() {
	close(c.more)
	c.more = make(chan struct{})
}

func (c *Chat) task() *Task {
	if len(c.turns) == 0 {
		return nil
	}
	return c.turns[len(c.turns)-1].task
}

func (c *Chat) busy() bool {
	t := c.task()
	return t != nil && !t.over()
}

func (c *Chat) state() *State {
	if t := c.task(); t != nil {
		return t.state()
	}
	return nil
}

// prompt is what the model gets to see. A failed question is left out, because
// it may be the reason for the failure, for example by being too long. After a
// stop the next question often builds on the last one, so both go together.
func (c *Chat) prompt() []Message {
	var out []Message
	open := ""
	last := len(c.turns) - 1
	for i, t := range c.turns {
		switch {
		case i == last || t.task.phase == Done:
			out = append(out, Message{"user", open + t.question})
			open = ""
			if i != last {
				out = append(out, Message{"assistant", string(t.task.text)})
			}
		case t.task.phase == Stopped:
			open += t.question + "\n\n"
		}
	}
	return out
}

// start begins a new attempt to answer the last question.
func (c *Chat) start() (*State, error) {
	s := c.all
	if s.ctx.Err() != nil {
		return nil, ErrClosed
	}
	ctx, cancel := context.WithCancel(s.ctx)
	now := time.Now()
	c.count++
	t := &Task{
		chat: c, id: "t" + strconv.Itoa(c.count), prompt: c.prompt(), cancel: cancel,
		phase: Active, started: now, alive: now,
	}
	last := c.turns[len(c.turns)-1]
	if last.task != nil {
		t.earlier = last.task.unfinished()
	}
	last.task = t
	t.changed()
	s.tasks.Go(func() { t.run(ctx, s.runner) })
	s.tasks.Go(func() { t.watch(ctx, s.HangLimit, s.pool) })
	return t.state(), nil
}

// Send asks the model a question.
func (c *Chat) Send(text string) (*State, error) {
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	if c.busy() {
		return nil, ErrBusy
	}
	c.turns = append(c.turns, &turn{question: text})
	s, err := c.start()
	if err != nil {
		c.turns = c.turns[:len(c.turns)-1]
	}
	return s, err
}

// Retry asks the last question again after a stop or a failure.
func (c *Chat) Retry() (*State, error) {
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	if c.busy() {
		return nil, ErrBusy
	}
	if t := c.task(); t == nil || t.phase == Done {
		return nil, ErrNoRetry
	}
	return c.start()
}

// Stop ends the running task. Without one it does nothing, because the task
// may just have finished by itself.
func (c *Chat) Stop() *State {
	c.all.mu.Lock()
	t := c.task()
	c.all.mu.Unlock()
	if t != nil {
		t.end(Stopped, "", "") // at once, however long the runner takes to notice
		t.cancel()
	}
	return c.State()
}

// Answer passes the human's reply to the task that asked.
func (c *Chat) Answer(id string, r Reply) (*State, error) {
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	t := c.task()
	if t == nil || t.ask == nil || t.ask.ID != id {
		return nil, ErrNotAsked
	}
	t.ask.reply <- r
	t.closeQuestion(t.ask)
	return t.state(), nil
}

// State returns the state of the latest task, or nil.
func (c *Chat) State() *State {
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	return c.state()
}

// Partial returns the text that was there when the last question remained
// without an answer.
func (c *Chat) Partial() (Content, error) {
	c.all.mu.Lock()
	t := c.task()
	if t == nil || !t.partial() {
		c.all.mu.Unlock()
		return Content{}, ErrNoPartial
	}
	text := string(t.unfinished())
	c.all.mu.Unlock()
	return Content{text, markdown.HTML(text)}, nil
}

// History returns the finished messages and the state of the latest task.
func (c *Chat) History() ([]Entry, *State) {
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	entries := []Entry{}
	for _, t := range c.turns {
		entries = append(entries, Entry{"user", t.question, markdown.Plain(t.question)})
		if t.task.phase == Done {
			entries = append(entries, Entry{"assistant", string(t.task.text), t.task.html})
		}
	}
	return entries, c.state()
}

// Event is one message to a watcher.
type Event struct {
	Name string // state, answer or text
	Data any
}

// Watcher follows a chat. It asks for news instead of being sent them, so a
// slow or vanished one costs the task nothing.
type Watcher struct {
	chat     *Chat
	live     bool
	begun    bool
	task     *Task
	revision int
	sent     int // bytes of the text
}

// Watch follows the chat. Only with live does the watcher get unfinished text.
func (c *Chat) Watch(live bool) *Watcher { return &Watcher{chat: c, live: live} }

// Next returns what is new, and a channel that closes when there may be more.
// The first event is always the whole state.
func (w *Watcher) Next() ([]Event, <-chan struct{}) {
	c := w.chat
	c.all.mu.Lock()
	defer c.all.mu.Unlock()
	var events []Event
	t := c.task()
	if t != w.task {
		w.task, w.revision, w.sent = t, 0, 0
	}
	if t == nil {
		if !w.begun {
			events = append(events, Event{"state", nil})
		}
	} else if t.revision != w.revision {
		w.revision = t.revision
		events = append(events, Event{"state", t.state()})
		if t.phase == Done {
			events = append(events, Event{"answer", Content{string(t.text), t.html}})
		}
	}
	w.begun = true
	if w.live && t != nil && !t.over() && len(t.text) > w.sent {
		events = append(events, Event{"text", map[string]string{"delta": string(t.text[w.sent:])}})
		w.sent = len(t.text)
	}
	return events, c.more
}
