package chat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// Backend is where llama-server runs and how it is doing.
type Backend interface {
	// Address waits until llama-server can be used and calls loading whenever
	// the pool gets a step closer to that. It fails if the pool has failed.
	Address(ctx context.Context, loading func()) (*url.URL, error)
	// Lost waits until the pool gives up on this llama-server, says why and
	// returns nil only if ctx has ended.
	Lost(ctx context.Context, addr *url.URL) error
	// CutReason explains why llama-server has stopped in the middle.
	CutReason(ctx context.Context, addr *url.URL) error
}

// Llama is the Runner that answers with the model, without any tools.
type Llama struct {
	Backend Backend
	Key     string // what llama-server wants to see
}

// chunk is one event in the stream of llama-server.
type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			Reasoning string `json:"reasoning_content"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	PromptProgress *struct{} `json:"prompt_progress"`
	Error          *apiError `json:"error"`
}

type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
}

func (e *apiError) Error() string {
	if e.Type == "exceed_context_size_error" {
		return "Der Chat ist zu lang für den eingestellten Kontext. Ein neuer Chat hilft oder ein größerer Wert für --ctx"
	}
	return "llama-server meldet: " + e.Message
}

// Run sends the conversation to llama-server and turns its stream into events.
func (l Llama) Run(ctx context.Context, t *Task) error {
	addr, err := l.Backend.Address(ctx, func() { t.Status(LoadingModel, "") })
	if err != nil {
		return err
	}
	t.Status("", "") // the model is loaded, but llama-server may be busy with another chat
	// llama-server does not notice a frozen worker. The pool does.
	ctx, cancel := context.WithCancelCause(ctx)
	var lost sync.WaitGroup
	defer lost.Wait()
	defer cancel(nil)
	lost.Go(func() { cancel(l.Backend.Lost(ctx, addr)) })

	err = l.stream(ctx, t, addr)
	var reported *apiError
	switch {
	case err == nil, errors.As(err, &reported), errors.Is(err, errFull):
		return err
	case ctx.Err() != nil:
		return context.Cause(ctx)
	}
	return l.Backend.CutReason(ctx, addr)
}

var errFull = errors.New("Der Kontext ist voll, die Antwort ist nicht vollständig. Ein neuer Chat hilft oder ein größerer Wert für --ctx")

func (l Llama) stream(ctx context.Context, t *Task, addr *url.URL) error {
	body, err := json.Marshal(map[string]any{"messages": t.Prompt(), "stream": true, "return_progress": true})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr.JoinPath("v1/chat/completions").String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+l.Key)
	req.Close = true // the next request may go to a new llama-server
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var c chunk
		if json.NewDecoder(resp.Body).Decode(&c) != nil || c.Error == nil {
			return &apiError{Message: resp.Status}
		}
		return c.Error
	}
	full := false
	for r := bufio.NewReader(resp.Body); ; {
		line, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("stream ended early: %w", err)
		}
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data: ")
		if !ok {
			continue // also skips the pings, which come even if nothing moves
		}
		if data == "[DONE]" {
			if full {
				return errFull
			}
			return nil
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return err
		}
		if c.Error != nil {
			return c.Error
		}
		if c.PromptProgress != nil {
			t.Status(Reading, "")
		}
		for _, choice := range c.Choices {
			if choice.Delta.Reasoning != "" {
				t.Status(Thinking, "")
			}
			if choice.Delta.Content != "" {
				t.Text(choice.Delta.Content)
			}
			full = full || choice.FinishReason == "length"
		}
	}
}
