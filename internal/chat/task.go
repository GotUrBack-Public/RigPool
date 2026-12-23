package chat

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/markdown"
)

// Status says what is happening right now. The page shows it as it is.
type Status string

// All statuses. The runner reports them, except for Coding and Writing, which
// also follow from the text itself.
const (
	LoadingModel Status = "Loading model"
	Reading      Status = "Reading"
	Thinking     Status = "Thinking"
	Coding       Status = "Coding"
	Running      Status = "Running"
	Searching    Status = "Searching"
	LoadingSkill Status = "Loading skill"
	Writing      Status = "Writing"
)

// Phase is where a task stands.
type Phase string

// Phases of a task. Waiting means waiting for the human.
const (
	Active  Phase = "running"
	Waiting Phase = "waiting"
	Done    Phase = "done"
	Stopped Phase = "stopped"
	Failed  Phase = "failed"
)

// maxSteps is how many finished steps a state lists. It is sent again for every
// step, so the total would grow with the square of their number.
const maxSteps = 200

// Step is one finished step.
type Step struct {
	Status Status `json:"status"`
	Detail string `json:"detail"`
	MS     int64  `json:"ms"`
}

// Slow names the PC that has to act while nothing is happening.
type Slow struct {
	PC string `json:"pc"`
	MS int64  `json:"ms"` // how long nothing has happened
}

// Question is something only the human can decide.
type Question struct {
	Kind    string   `json:"kind"`   // Confirm or Ask
	Action  string   `json:"action"` // for Confirm: delete, install, send or network
	Text    string   `json:"text"`
	Options []string `json:"options"`
}

// Kinds of questions.
const (
	Confirm = "confirm"
	Ask     = "question"
)

// Reply is the human's decision. It counts as "no" unless OK is set.
type Reply struct {
	OK   bool   `json:"ok"`
	Text string `json:"text"`
}

type openQuestion struct {
	ID string `json:"id"`
	Question
	reply chan Reply
}

// State is everything the page shows about a task, except for its text.
type State struct {
	ID        string        `json:"id"`
	Phase     Phase         `json:"phase"`
	Status    Status        `json:"status"`
	Detail    string        `json:"detail"`
	Step      int           `json:"step"` // counts all steps
	ElapsedMS int64         `json:"elapsed_ms"`
	Steps     []Step        `json:"steps"` // only the latest
	Slow      *Slow         `json:"slow,omitempty"`
	Ask       *openQuestion `json:"ask,omitempty"`
	Error     string        `json:"error,omitempty"`
	Partial   bool          `json:"partial"`
}

// Runner does the work of a task: it asks the model and, once there is one,
// drives an agent with tools. Run must return soon after ctx has ended. The
// text of its error is shown to the user as it is.
type Runner interface {
	Run(ctx context.Context, t *Task) error
}

// Task is one answer in the making. Its exported methods are for the Runner.
// They only report what really happens, and do nothing once the task is over.
type Task struct {
	chat   *Chat
	id     string
	prompt []Message
	cancel context.CancelFunc

	// Guarded by the mutex of Chats.
	phase    Phase
	status   Status
	detail   string
	started  time.Time
	since    time.Time // when the current step began
	ended    time.Time
	alive    time.Time // latest sign of life
	slow     string    // PC on turn while nothing happens
	steps    []Step
	ask      *openQuestion
	asked    int
	err      string
	text     []byte
	earlier  []byte // text of the attempts before, until there is a new one
	html     string
	fence    fence
	revision int // counts changes of the state
}

// Message is one turn of the conversation as the model sees it.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Prompt is the conversation up to the question to answer. Roles alternate.
func (t *Task) Prompt() []Message { return t.prompt }

// Status begins a new step. Repeating the current one is only a sign of life,
// an empty one says that nobody is working on the task right now.
func (t *Task) Status(s Status, detail string) {
	t.report(func() { t.setStatus(s, detail) })
}

// Text adds to the answer. Whether it is prose or code decides the status.
func (t *Task) Text(delta string) {
	t.report(func() {
		t.text = append(t.text, delta...)
		t.fence.add(delta, t.setStatus)
		t.chat.wake()
	})
}

// Alive is a sign of life without anything to show.
func (t *Task) Alive() { t.report(func() {}) }

func (t *Task) report(change func()) {
	t.chat.all.mu.Lock()
	defer t.chat.all.mu.Unlock()
	if t.over() {
		return
	}
	t.alive = time.Now()
	if t.slow != "" {
		t.slow = ""
		t.changed()
	}
	change()
}

// Ask shows a question to the human and waits for the reply. There can be only
// one at a time.
func (t *Task) Ask(ctx context.Context, q Question) (Reply, error) {
	if q.Options == nil {
		q.Options = []string{}
	}
	open := &openQuestion{Question: q, reply: make(chan Reply, 1)}
	err := errors.New("task is over or already waits for a reply")
	t.report(func() {
		if t.ask != nil {
			return
		}
		err = nil
		t.asked++
		open.ID = t.id + "-" + strconv.Itoa(t.asked)
		t.ask, t.phase = open, Waiting
		t.changed()
	})
	if err != nil {
		return Reply{}, err
	}
	select {
	case r := <-open.reply:
		return r, nil
	case <-ctx.Done():
		t.report(func() { t.closeQuestion(open) })
		return Reply{}, context.Cause(ctx)
	}
}

func (t *Task) closeQuestion(q *openQuestion) {
	if t.ask == q {
		t.ask, t.phase, t.alive = nil, Active, time.Now()
		t.changed()
	}
}

func (t *Task) over() bool { return t.phase != Active && t.phase != Waiting }

func (t *Task) changed() {
	t.revision++
	t.chat.wake()
}

func (t *Task) setStatus(s Status, detail string) {
	if s == t.status && detail == t.detail {
		return
	}
	t.closeStep()
	t.status, t.detail, t.since = s, detail, time.Now()
	t.changed()
}

func (t *Task) closeStep() {
	if t.status != "" {
		t.steps = append(t.steps, Step{t.status, t.detail, time.Since(t.since).Milliseconds()})
		t.status, t.detail = "", ""
	}
}

func (t *Task) state() *State {
	s := &State{
		ID: t.id, Phase: t.phase, Status: t.status, Detail: t.detail,
		Step: len(t.steps), Steps: slices.Clip(t.steps[max(0, len(t.steps)-maxSteps):]), Ask: t.ask, Error: t.err, Partial: t.partial(),
	}
	if t.status != "" {
		s.Step++
	}
	if s.Steps == nil {
		s.Steps = []Step{}
	}
	end := t.ended
	if end.IsZero() {
		end = time.Now()
	}
	s.ElapsedMS = end.Sub(t.started).Milliseconds()
	if t.slow != "" {
		s.Slow = &Slow{PC: t.slow, MS: time.Since(t.alive).Milliseconds()}
	}
	return s
}

func (t *Task) partial() bool {
	return (t.phase == Stopped || t.phase == Failed) && len(t.unfinished()) > 0
}

func (t *Task) unfinished() []byte {
	if len(t.text) > 0 {
		return t.text
	}
	return t.earlier
}

// run does the work and publishes the result.
func (t *Task) run(ctx context.Context, r Runner) {
	defer t.cancel()
	err := r.Run(ctx, t)
	t.chat.all.mu.Lock()
	text := string(t.text)
	t.chat.all.mu.Unlock()
	html := ""
	switch {
	case ctx.Err() != nil:
		t.end(Stopped, "", "") // if stop has not done so already
		return
	case err == nil && strings.TrimSpace(text) == "":
		err = errors.New("Das Modell hat keine Antwort gegeben")
	case err == nil:
		html = markdown.HTML(text)
	}
	if err != nil {
		t.end(Failed, err.Error(), "")
		return
	}
	t.end(Done, "", html)
}

func (t *Task) end(p Phase, err, html string) {
	t.chat.all.mu.Lock()
	defer t.chat.all.mu.Unlock()
	if t.over() {
		return
	}
	if p == Done {
		t.closeStep()
	}
	t.phase, t.err, t.html, t.ended = p, err, html, time.Now()
	t.ask, t.slow = nil, ""
	t.changed()
}

// watch notices when nothing happens for too long.
func (t *Task) watch(ctx context.Context, limit time.Duration, pool Pool) {
	tick := time.NewTicker(max(limit/60, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		pc, traffic := pool.OnTurn(), pool.LastTraffic()
		t.chat.all.mu.Lock()
		if t.phase == Active {
			// Loading produces no events and reading only one per batch, which
			// can take minutes. In between, the traffic shows that it goes on.
			if (t.status == LoadingModel || t.status == Reading) && traffic.After(t.alive) {
				t.alive = traffic
			}
			if time.Since(t.alive) < limit {
				pc = ""
			}
			if pc != t.slow {
				t.slow = pc
				t.changed()
			}
		}
		t.chat.all.mu.Unlock()
	}
}
