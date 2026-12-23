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
	"slices"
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
	RPCCrashes bool          // ggml-rpc-server dies at start
	RPCLives   time.Duration // ggml-rpc-server dies after this time
	Loading    time.Duration
	PlanTime   time.Duration // the plan fails if the worker is gone afterwards
	AskTime    time.Duration // before llama-server tells its version
	SlowStart  time.Duration // before llama-server connects to the worker
	Unpatched  bool          // llama-server without RigPool's patch
	NeedDraft  int           // MiB the draft model needs in the main PC's RAM
	DraftOff   string        // reason why llama-server does not guess ahead
	NoInt8     bool          // the devices cannot convert to int8
}

const configName = "fake.json"

// Endless is a word that the model repeats until it is stopped.
const Endless = "endlos"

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
	if b.RPCLives > 0 {
		time.AfterFunc(b.RPCLives, func() {
			fmt.Fprintln(os.Stderr, "/src/fake.cpp:2: Treiber abgestürzt")
			os.Exit(1)
		})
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

// rpcs are the connections to all rpc-servers from the command line.
type rpcs []*bufio.ReadWriter

func dialRPC() (all rpcs, ok []bool) {
	for _, addr := range strings.Split(arg("--rpc"), ",") {
		c, err := net.Dial("tcp4", addr)
		if err != nil {
			all, ok = append(all, nil), append(ok, false)
			continue
		}
		rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
		all, ok = append(all, rw), append(ok, roundTrip(rw))
	}
	return all, ok
}

func (all rpcs) work() bool {
	for _, rw := range all {
		if rw == nil || !roundTrip(rw) {
			return false
		}
	}
	return true
}

func roundTrip(rw *bufio.ReadWriter) bool {
	rw.WriteString("x\n")
	if rw.Flush() != nil {
		return false
	}
	_, err := rw.ReadString('\n')
	return err == nil
}

func server(b Behaviour) {
	if has("--version") {
		time.Sleep(b.AskTime)
		fmt.Fprintf(os.Stderr, "version: 1.2.0-dev (build 13368, commit %s)\n", b.Commit)
		return
	}
	if !has("--list-devices") && !has("--help") {
		time.Sleep(b.SlowStart)
	}
	if has("--help") {
		fmt.Println("--rpc SERVERS\n--spec-type TYPES")
		if !b.Unpatched {
			fmt.Println("--spec-draft-pipeline")
		}
		return
	}
	conns, ok := dialRPC()
	if has("--list-devices") {
		fmt.Println("Available devices:")
		n := 0
		for i, addr := range strings.Split(arg("--rpc"), ",") {
			if ok[i] {
				fmt.Printf("  RPC%d: %s (16000 MiB, 16000 MiB free)\n", n, addr)
				n++
			}
		}
		return
	}
	if has("--spec-draft-pipeline") {
		state := "enabled, n_runs_max = 3"
		if b.DraftOff != "" {
			state = "is not available: " + b.DraftOff
		}
		fmt.Fprintln(os.Stderr, "0.00.000.002 I srv  pipeline_ini: pipelined speculative decoding "+state)
	}
	var used []string
	for _, pair := range strings.FieldsFunc(os.Getenv("LLAMA_RPC_COMPRESS"), func(r rune) bool { return r == ',' }) {
		dev, format, _ := strings.Cut(pair, "=")
		if b.NoInt8 && format == "q8_0" {
			format = "f16"
		}
		used = append(used, fmt.Sprintf("%s (CPU -> %s)", format, dev))
	}
	if used != nil {
		fmt.Fprintln(os.Stderr, "0.00.000.003 W init_wire: activations travel as "+strings.Join(used, ", "))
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
			MaxTokens int  `json:"max_tokens"`
			Progress  bool `json:"return_progress"`
			Messages  []struct{ Content string }
		}
		json.NewDecoder(req.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		compute := func(event string) {
			if !conns.work() {
				fmt.Fprintln(os.Stderr, "/src/ggml-rpc.cpp:32: Remote RPC server crashed or returned malformed response")
				os.Exit(134)
			}
			fmt.Fprint(w, event+"\n\n")
			w.(http.Flusher).Flush()
		}
		if body.Progress {
			compute(`data: {"choices":[{"delta":{"role":"assistant","content":null}}],"prompt_progress":{"total":2,"cache":0,"processed":1,"time_ms":1}}`)
		}
		// Without a number of tokens the model repeats the last message.
		tokens := strings.SplitAfter(strings.Repeat("a", body.MaxTokens), "a")
		if n := len(body.Messages); n > 0 && body.MaxTokens == 0 {
			tokens = strings.SplitAfter(body.Messages[n-1].Content, " ")
		}
		for i := 0; i < len(tokens) && req.Context().Err() == nil; i++ {
			if tokens[i] == "" {
				continue
			}
			text, _ := json.Marshal(tokens[i])
			compute(`data: {"choices":[{"delta":{"content":` + string(text) + `}}]}`)
			time.Sleep(20 * time.Millisecond)
			if strings.TrimSpace(tokens[i]) == Endless {
				i--
			}
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, req *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"alias": arg("--alias"), "auth": req.Header.Get("Authorization")})
	})
	panic(http.ListenAndServe(net.JoinHostPort(arg("--host"), arg("--port")), mux))
}

func fit(b Behaviour) {
	need := func(rows string) {
		fmt.Println(`{"type":"fit_memory_breakdown","data":{"unit":"MiB","rows":[` + rows + `]}}`)
	}
	if arg("--rpc") == "" { // the draft model, which stays on this PC
		need(fmt.Sprintf(`{"kind":"host","name":"Host","self":%d,"model":%d}`, b.NeedDraft, b.NeedDraft))
		return
	}
	conns, ok := dialRPC()
	time.Sleep(b.PlanTime)
	if !slices.Contains(ok, false) && !conns.work() {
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
	rows := ""
	for i := range ok {
		rows += fmt.Sprintf(`{"kind":"device","name":"RPC%d","free":16000,"self":%d,"model":%d},`, i, b.NeedRPC, b.NeedRPC)
	}
	need(rows + fmt.Sprintf(`{"kind":"host","name":"Host","self":%d,"model":%d}`, b.NeedHost, b.NeedHost))
}
