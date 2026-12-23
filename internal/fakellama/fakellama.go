// Package fakellama imitates the llama.cpp programs for tests. It copies the
// failure behaviour measured with the real ones: llama-server ignores a missing
// worker, aborts when a worker dies and hangs forever when a worker freezes,
// while /health keeps saying "ok".
package fakellama

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/llama"
)

// Behaviour configures one fake installation.
type Behaviour struct {
	Commit     string
	NeedRPC    int // MiB the model needs on the worker
	NeedHost   int // MiB the model needs in the main PC's RAM
	FitFails   bool
	RPCCrashes bool // ggml-rpc-server dies at start
	Loading    time.Duration
	PlanTime   time.Duration // the plan fails if the worker is gone afterwards
	SlowStart  time.Duration // before llama-server connects to the worker
}

const configName = "fake.json"

// Main runs the imitation if the test binary was started under the name of a
// llama.cpp program. Call it first in TestMain.
func Main() {
	name := strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe")
	run := map[string]func(Behaviour){"llama-server": server, "ggml-rpc-server": rpcServer, "llama-fit-params": fit}[name]
	if run == nil {
		return
	}
	var b Behaviour
	data, err := os.ReadFile(filepath.Join(filepath.Dir(os.Args[0]), configName))
	if err == nil {
		err = json.Unmarshal(data, &b)
	}
	if err != nil {
		panic(err)
	}
	run(b)
	os.Exit(0)
}

// Install creates a fake llama.cpp directory.
func Install(t testing.TB, b Behaviour) llama.Install {
	t.Helper()
	dir := t.TempDir()
	if b.Commit == "" {
		b.Commit = "7b923e6"
	}
	Configure(t, dir, b)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"llama-server", "ggml-rpc-server", "llama-fit-params"} {
		if runtime.GOOS == "windows" {
			n += ".exe"
		}
		if err := copyFile(filepath.Join(dir, n), self); err != nil {
			t.Fatal(err)
		}
	}
	in, err := llama.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// Configure changes the behaviour of programs started from now on.
func Configure(t testing.TB, dir string, b Behaviour) {
	t.Helper()
	if b.Commit == "" {
		b.Commit = "7b923e6"
	}
	data, err := json.Marshal(b)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, configName), data, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func copyFile(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func arg(name string) string {
	for i, a := range os.Args[:len(os.Args)-1] {
		if a == name {
			return os.Args[i+1]
		}
	}
	return ""
}

func has(name string) bool {
	for _, a := range os.Args {
		if a == name {
			return true
		}
	}
	return false
}

// rpcServer answers each line with the same line, one client at a time.
func rpcServer(b Behaviour) {
	if b.RPCCrashes {
		fmt.Fprintln(os.Stderr, "/src/fake.cpp:1: kein Treiber gefunden")
		os.Exit(1)
	}
	fmt.Println("Starting RPC server v12.0.0\nDevices:\n  CPU: Testprozessor (16000 MiB, 16000 MiB free)\n  transport      : TCP")
	ln, err := net.Listen("tcp4", net.JoinHostPort(arg("-H"), arg("-p")))
	if err != nil {
		panic(err)
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			panic(err)
		}
		io.Copy(c, c)
		c.Close()
	}
}

func dialRPC() (net.Conn, *bufio.Reader, bool) {
	c, err := net.Dial("tcp4", arg("--rpc"))
	if err != nil {
		return nil, nil, false
	}
	r := bufio.NewReader(c)
	return c, r, roundTrip(c, r)
}

func roundTrip(c net.Conn, r *bufio.Reader) bool {
	if _, err := io.WriteString(c, "x\n"); err != nil {
		return false
	}
	_, err := r.ReadString('\n')
	return err == nil
}

func server(b Behaviour) {
	if has("--version") {
		fmt.Fprintf(os.Stderr, "version: 1.2.0-dev (build 13368, commit %s)\n", b.Commit)
		return
	}
	if !has("--list-devices") {
		time.Sleep(b.SlowStart)
	}
	conn, r, ok := dialRPC()
	if has("--list-devices") {
		fmt.Println("Available devices:")
		if ok {
			fmt.Printf("  RPC0: %s (16000 MiB, 16000 MiB free)\n", arg("--rpc"))
		}
		return
	}
	start := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		if time.Since(start) < b.Loading {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"status":"ok"}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+os.Getenv("LLAMA_API_KEY") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		json.NewDecoder(req.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		for range body.MaxTokens {
			if !ok || !roundTrip(conn, r) {
				fmt.Fprintln(os.Stderr, "/src/ggml-rpc.cpp:32: Remote RPC server crashed or returned malformed response")
				os.Exit(134)
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, req *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"alias": arg("--alias"), "auth": req.Header.Get("Authorization")})
	})
	panic(http.ListenAndServe(net.JoinHostPort(arg("--host"), arg("--port")), mux))
}

func fit(b Behaviour) {
	c, r, ok := dialRPC()
	if ok {
		defer c.Close()
	}
	time.Sleep(b.PlanTime)
	if ok && !roundTrip(c, r) {
		fmt.Fprintln(os.Stderr, "/src/ggml-rpc.cpp:32: recv failed (bytes_recv=0, size_to_recv=8)")
		os.Exit(1)
	}
	if b.FitFails {
		fmt.Fprintln(os.Stderr, "0.00.000.002 E llama_model_load: unknown model architecture: 'neu'")
		os.Exit(1)
	}
	if !has("-fitp") {
		fmt.Printf("-c %s -ngl -1\n", arg("-c"))
		return
	}
	fmt.Printf(`{"type":"fit_memory_breakdown","data":{"unit":"MiB","rows":[{"kind":"device","name":"RPC0","free":16000,"self":%d,"model":%d},{"kind":"host","name":"Host","self":%d,"model":%d}]}}`+"\n",
		b.NeedRPC, b.NeedRPC, b.NeedHost, b.NeedHost)
}
