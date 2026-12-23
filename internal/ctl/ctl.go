// Package ctl is the control protocol between the two agents: small JSON
// messages over HTTP on an authenticated link.
package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/link"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/netif"
)

// Paths of the control protocol.
const (
	PathStatus  = "/status"
	PathSession = "/session" // POST starts one, DELETE ends it
)

// HeaderInstance names the running "rigpool start". Two of them on the same main
// PC have the same device ID, but a worker serves only one.
const HeaderInstance = "RigPool-Instance"

const maxReply = 1 << 20

// Status is what a worker reports about itself.
type Status struct {
	Hostname   string        `json:"hostname"`
	OS         string        `json:"os"`
	Llama      llama.Version `json:"llama"`
	FreeRAMMiB uint64        `json:"free_ram_mib"`
	Session    *Session      `json:"session,omitempty"`
	// Link is the network card through which the main PC reached this one.
	Link netif.Speed `json:"link"`
}

// Session is one run of ggml-rpc-server, reserved for the main PC.
type Session struct {
	ID      string         `json:"id"`
	Alive   bool           `json:"alive"`
	Exit    string         `json:"exit,omitempty"`
	Devices []llama.Device `json:"devices"`
}

// Failure is the body of every non-2xx reply.
type Failure struct {
	Error string `json:"error"`
}

// RemoteError is a problem the worker itself reported.
type RemoteError struct{ Message string }

func (e *RemoteError) Error() string { return e.Message }

// Client talks to one worker.
type Client struct {
	http     *http.Client
	instance string
}

// NewClient prepares a client. Connections are opened on demand.
func NewClient(addr string, self *identity.Identity, peer identity.ID, instance string) *Client {
	return &Client{instance: instance, http: &http.Client{Transport: &http.Transport{
		MaxIdleConns: 1,
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return link.Dial(ctx, addr, self, peer, link.ProtoControl)
		},
	}}}
}

// Close drops idle connections.
func (c *Client) Close() { c.http.CloseIdleConnections() }

// Status asks for the current state. It doubles as the heartbeat.
func (c *Client) Status(ctx context.Context) (Status, error) {
	return c.call(ctx, http.MethodGet, PathStatus)
}

// StartSession ends any previous session and starts a fresh ggml-rpc-server.
func (c *Client) StartSession(ctx context.Context) (Status, error) {
	return c.call(ctx, http.MethodPost, PathSession)
}

// EndSession frees the worker's memory.
func (c *Client) EndSession(ctx context.Context) error {
	_, err := c.call(ctx, http.MethodDelete, PathSession)
	return err
}

func (c *Client) call(ctx context.Context, method, path string) (Status, error) {
	var st Status
	req, err := http.NewRequestWithContext(ctx, method, "https://worker"+path, nil)
	if err != nil {
		return st, err
	}
	req.Header.Set(HeaderInstance, c.instance)
	resp, err := c.http.Do(req)
	if err != nil {
		return st, errors.Unwrap(err) // drop the internal URL from the message
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReply))
	if err != nil {
		return st, err
	}
	if resp.StatusCode != http.StatusOK {
		var f Failure
		if json.Unmarshal(body, &f) != nil || f.Error == "" {
			f.Error = "unerwartete Antwort " + resp.Status
		}
		return st, &RemoteError{f.Error}
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return st, fmt.Errorf("Antwort des Workers ist unlesbar: %w", err)
	}
	return st, nil
}
