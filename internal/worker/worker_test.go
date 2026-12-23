package worker

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/ctl"
	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/link"
)

func TestMain(m *testing.M) {
	fakellama.Main()
	os.Exit(m.Run())
}

type rig struct {
	agent        *Agent
	addr         string
	main, worker *identity.Identity
	client       *ctl.Client
}

func start(t *testing.T, a *Agent) *rig {
	t.Helper()
	r := &rig{agent: a}
	var err error
	if r.main, err = identity.LoadOrCreate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if r.worker, err = identity.LoadOrCreate(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln, r.worker, r.main.ID) }()
	r.client = ctl.NewClient(r.addr, r.main, r.worker.ID)
	t.Cleanup(func() { r.client.Close(); cancel(); <-done })
	return r
}

func (r *rig) rpc(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := link.Dial(context.Background(), r.addr, r.main, r.worker.ID, link.ProtoRPC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(10 * time.Second))
	return c, bufio.NewReader(c)
}

func ping(c net.Conn, r *bufio.Reader) error {
	io.WriteString(c, "hallo\n")
	_, err := r.ReadString('\n')
	return err
}

func TestSessionCarriesRPC(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{})})
	st, err := r.client.Status(t.Context())
	if err != nil || st.Session != nil || st.Llama.Commit != "7b923e6" || st.FreeRAMMiB == 0 {
		t.Fatalf("%+v %v", st, err)
	}
	st, err = r.client.StartSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Session.Alive || len(st.Session.Devices) != 1 || !st.Session.Devices[0].IsCPU() {
		t.Fatalf("%+v", st.Session)
	}
	c, br := r.rpc(t)
	if err := ping(c, br); err != nil {
		t.Fatal(err)
	}
	// Ending the session must cut open connections and free the memory.
	if err := r.client.EndSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := ping(c, br); err == nil {
		t.Fatal("connection survived the session")
	}
	if st, _ := r.client.Status(t.Context()); st.Session != nil {
		t.Fatal("session still reported")
	}
}

func TestNoRPCWithoutSession(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{})})
	c, br := r.rpc(t)
	if err := ping(c, br); err == nil {
		t.Fatal("RPC reachable without a session")
	}
}

// A main PC that lost power leaves a connection behind that blocks the
// single-client ggml-rpc-server. A new session has to get through anyway.
func TestNewSessionReplacesBlockedOne(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{})})
	first, err := r.client.StartSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	old, oldR := r.rpc(t)
	if err := ping(old, oldR); err != nil {
		t.Fatal(err)
	}
	second, err := r.client.StartSession(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.Session.ID == second.Session.ID {
		t.Fatal("session ID did not change")
	}
	c, br := r.rpc(t)
	if err := ping(c, br); err != nil {
		t.Fatalf("new session is blocked: %v", err)
	}
}

func TestMemoryIsReleasedWhenMainVanishes(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{}), MainTimeout: 500 * time.Millisecond})
	if _, err := r.client.StartSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.agent.mu.Lock()
	p := r.agent.session.proc
	r.agent.mu.Unlock()
	select {
	case <-p.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("ggml-rpc-server still holds the memory")
	}
}

func TestCrashIsReported(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{})})
	if _, err := r.client.StartSession(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.agent.mu.Lock()
	r.agent.session.proc.Stop()
	r.agent.mu.Unlock()
	st, err := r.client.Status(t.Context())
	if err != nil || st.Session == nil || st.Session.Alive || st.Session.Exit == "" {
		t.Fatalf("%+v %v", st.Session, err)
	}
}

func TestStartFailureReachesMainPC(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{RPCCrashes: true})})
	_, err := r.client.StartSession(t.Context())
	if err == nil || !strings.Contains(err.Error(), "kein Treiber gefunden") {
		t.Fatalf("cause is missing: %v", err)
	}
}

func TestStrangerCannotControl(t *testing.T) {
	r := start(t, &Agent{Install: fakellama.Install(t, fakellama.Behaviour{})})
	stranger, err := identity.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := ctl.NewClient(r.addr, stranger, r.worker.ID)
	defer c.Close()
	if _, err := c.StartSession(t.Context()); !link.IsRejection(err) {
		t.Fatalf("got %v", err)
	}
	if st, _ := r.client.Status(t.Context()); st.Session != nil {
		t.Fatal("stranger started a session")
	}
}
