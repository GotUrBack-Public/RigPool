package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/chat"
)

const (
	maxQuestion = 4 << 20 // bytes
	// keepAlive is shorter than the patience of proxies and of the page.
	keepAlive = 15 * time.Second
	// writeTimeout ends connections whose other side has silently vanished.
	writeTimeout = 30 * time.Second
)

// chatRoutes serves the conversations of the web page.
func (h *Host) chatRoutes(mux *http.ServeMux) {
	handle := func(pattern string, f func(http.ResponseWriter, *http.Request, *chat.Chat)) {
		mux.HandleFunc(pattern, h.guard(func(w http.ResponseWriter, r *http.Request) {
			c := h.chats.Get(r.PathValue("id"))
			if c == nil {
				writeError(w, http.StatusNotFound, "not_found", "Diesen Chat gibt es nicht mehr.")
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			f(w, r, c)
		}))
	}
	mux.HandleFunc("POST /rigpool/chats", h.guard(func(w http.ResponseWriter, _ *http.Request) {
		c, err := h.chats.Create()
		if err != nil {
			refuse(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": c.ID})
	}))
	handle("GET /rigpool/chats/{id}", func(w http.ResponseWriter, _ *http.Request, c *chat.Chat) {
		messages, task := c.History()
		writeJSON(w, http.StatusOK, map[string]any{"messages": messages, "task": task})
	})
	handle("POST /rigpool/chats/{id}/messages", func(w http.ResponseWriter, r *http.Request, c *chat.Chat) {
		var body struct{ Text string }
		if !readJSON(w, r, &body) {
			return
		}
		if strings.TrimSpace(body.Text) == "" {
			writeError(w, http.StatusBadRequest, "bad_request", "Die Nachricht ist leer.")
			return
		}
		reply(w)(c.Send(body.Text))
	})
	handle("POST /rigpool/chats/{id}/retry", func(w http.ResponseWriter, _ *http.Request, c *chat.Chat) {
		reply(w)(c.Retry())
	})
	handle("POST /rigpool/chats/{id}/stop", func(w http.ResponseWriter, _ *http.Request, c *chat.Chat) {
		writeJSON(w, http.StatusOK, c.Stop())
	})
	handle("POST /rigpool/chats/{id}/answer", func(w http.ResponseWriter, r *http.Request, c *chat.Chat) {
		var body struct {
			ID string
			chat.Reply
		}
		if readJSON(w, r, &body) {
			reply(w)(c.Answer(body.ID, body.Reply))
		}
	})
	handle("GET /rigpool/chats/{id}/partial", func(w http.ResponseWriter, _ *http.Request, c *chat.Chat) {
		text, err := c.Partial()
		if err != nil {
			refuse(w, err)
			return
		}
		writeJSON(w, http.StatusOK, text)
	})
	handle("GET /rigpool/chats/{id}/events", serveEvents)
}

func reply(w http.ResponseWriter) func(*chat.State, error) {
	return func(s *chat.State, err error) {
		if err != nil {
			refuse(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s)
	}
}

func refuse(w http.ResponseWriter, err error) {
	code := http.StatusConflict
	if errors.Is(err, chat.ErrTooMany) || errors.Is(err, chat.ErrClosed) {
		code = http.StatusServiceUnavailable
	}
	writeError(w, code, "refused", err.Error()+".")
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxQuestion)).Decode(v)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, "too_large", "Die Nachricht ist zu lang.")
	case err != nil:
		writeError(w, http.StatusBadRequest, "bad_request", "Die Anfrage ist kein gültiges JSON.")
	}
	return err == nil
}

// serveEvents streams the state of a chat until the browser goes away.
func serveEvents(w http.ResponseWriter, r *http.Request, c *chat.Chat) {
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	send := func(s string) bool {
		rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		_, err := io.WriteString(w, s)
		return err == nil && rc.Flush() == nil
	}
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	for watch := c.Watch(r.URL.Query().Get("live") == "1"); ; {
		events, more := watch.Next()
		for _, e := range events {
			data, err := json.Marshal(e.Data)
			if err != nil || !send("event: "+e.Name+"\ndata: "+string(data)+"\n\n") {
				return
			}
		}
		select {
		case <-more:
		case <-tick.C:
			if !send(": keep-alive\n\n") {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

// The Host is the chat.Backend of its own chats.

// Address waits until llama-server is ready.
func (h *Host) Address(ctx context.Context, loading func()) (*url.URL, error) {
	for {
		s, backend, changed := h.snapshot()
		switch {
		case backend != nil:
			return backend, nil
		case s.Phase == Failed:
			return nil, errors.New(s.Message)
		}
		loading()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Lost waits until the pool has given up addr.
func (h *Host) Lost(ctx context.Context, addr *url.URL) error {
	for {
		s, backend, changed := h.snapshot()
		if backend != addr {
			return errors.New(s.Message)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		}
	}
}

// CutReason explains a broken connection to llama-server.
func (h *Host) CutReason(ctx context.Context, addr *url.URL) error {
	return errors.New(h.reasonAfterCut(ctx, addr).Message)
}
