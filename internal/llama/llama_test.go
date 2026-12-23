package llama

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The literal outputs below were recorded from llama.cpp b13368.

func TestParseVersion(t *testing.T) {
	v, err := parseVersion("version: 1.2.0-dev (build 13368, commit 7b923e6)\r\nbuilt with GNU 13.3.0 for Linux x86_64\n")
	if err != nil || v.Build != 13368 || v.Commit != "7b923e6" {
		t.Fatalf("%+v %v", v, err)
	}
	if _, err := parseVersion("unbekannt"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestSameBuild(t *testing.T) {
	c := func(s string) Version { return Version{Commit: s} }
	if !SameBuild(c("7b923e6"), c("7b923e6a1")) || SameBuild(c("7b923e6"), c("15dd768")) || SameBuild(c(""), c("")) || SameBuild(c("7b923e6"), c("")) {
		t.Fatal("wrong comparison")
	}
}

func TestOutdated(t *testing.T) {
	for build, want := range map[int]bool{1: false, 12000: true, 13368: false, 13643: false} {
		if (Version{Build: build}).Outdated() != want {
			t.Errorf("build %d", build)
		}
	}
}

func TestParseDevice(t *testing.T) {
	d, ok := ParseDevice("  CUDA0: NVIDIA GeForce RTX 5090 (32109 MiB, 31588 MiB free)\r")
	if !ok || d != (Device{"CUDA0", "NVIDIA GeForce RTX 5090", 32109, 31588}) || d.IsCPU() {
		t.Fatalf("%+v %v", d, ok)
	}
	d, ok = ParseDevice("  CPU: Intel(R) Xeon(R) Processor @ 2.10GHz (16087 MiB, 16087 MiB free)")
	if !ok || !d.IsCPU() || d.Description != "Intel(R) Xeon(R) Processor @ 2.10GHz" {
		t.Fatalf("%+v %v", d, ok)
	}
	d, ok = ParseDevice("  RPC0: 127.0.0.1:50093 (16087 MiB, 16087 MiB free)")
	if !ok || d.Name != "RPC0" || d.Description != "127.0.0.1:50093" {
		t.Fatalf("%+v %v", d, ok)
	}
	for _, l := range []string{"Available devices:", "  (none)", "  endpoint       : 127.0.0.1:50093", "  transport      : TCP", ""} {
		if _, ok := ParseDevice(l); ok {
			t.Errorf("%q taken for a device", l)
		}
	}
}

func TestParsePlanArgs(t *testing.T) {
	for in, want := range map[string][]string{
		"-c 4096 -ngl -1\n":                 {"-c", "4096", "-ngl", "-1"},
		"\r\n-c 8192 -ngl 30 -ts 20,10\r\n": {"-c", "8192", "-ngl", "30", "-ts", "20,10"},
		`-c 4096 -ngl 9 -ot "blk\.8\.ffn_(up|down)=CPU,a b=RPC0[127.0.0.1:5]"`: {"-c", "4096", "-ngl", "9", "-ot", `blk\.8\.ffn_(up|down)=CPU,a b=RPC0[127.0.0.1:5]`},
	} {
		got, err := parsePlanArgs(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, in := range []string{"", "irgendwas", `-c 4096 -ot "offen`, "-c 4096 -ngl"} {
		if got, err := parsePlanArgs(in); err == nil {
			t.Errorf("%q accepted: %q", in, got)
		}
	}
}

func TestParseBreakdown(t *testing.T) {
	const out = `{"type":"log","time":4008,"level":"info","msg":"llama_fit_params: printing estimated memory\n"}
{"type":"fit_memory_breakdown","data":{"unit":"MiB","rows":[{"kind":"device","name":"RPC0","description":"127.0.0.1:50093","total":16087,"free":16087,"self":729,"model":373,"context":48,"compute":307,"unaccounted":-729},{"kind":"host","name":"Host","self":100,"model":89,"context":0,"compute":11}]}}
RPC0 373 48 307 
Host 89 0 11 
`
	got, err := parseBreakdown(out)
	want := []Share{{Name: "RPC0", RPC: true, ModelMiB: 373, NeedMiB: 729, FreeMiB: 16087}, {Name: "Host", Host: true, ModelMiB: 89, NeedMiB: 100}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := parseBreakdown("RPC0 373 48 307\n"); err == nil {
		t.Fatal("missing JSON accepted")
	}
}

// On a PC without a GPU llama.cpp lists repacked weights in a row of their own
// that has no free memory.
func TestRepackedWeightsBelongToTheRAM(t *testing.T) {
	const out = `{"type":"fit_memory_breakdown","data":{"unit":"MiB","rows":[{"kind":"device","name":"RPC0","free":1250,"self":200,"model":150},{"kind":"host","name":"Host","self":100,"model":89},{"kind":"buffer_type","name":"CPU_REPACK","self":21,"model":20}]}}`
	got, err := parseBreakdown(out)
	want := []Share{{Name: "RPC0", RPC: true, ModelMiB: 150, NeedMiB: 200, FreeMiB: 1250}, {Name: "Host", Host: true, ModelMiB: 109, NeedMiB: 121}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestMarginsCorrectOverestimatedMemory(t *testing.T) {
	devs := []Device{{Name: "RPC0", FreeMiB: 16000}, {Name: "RPC1", FreeMiB: 32000}, {Name: "CUDA0", FreeMiB: 8000}}
	if got := margins(devs, map[string]uint64{"RPC1": 20000}); got != "1024,13024,1024" {
		t.Fatal(got)
	}
	// --list-devices shows the GPU of this PC first, the model uses it last.
	devs = []Device{{Name: "CUDA0", FreeMiB: 8000}, {Name: "RPC0", FreeMiB: 16000}}
	if got := margins(devs, map[string]uint64{"RPC0": 10000}); got != "7024,1024" {
		t.Fatal(got)
	}
	if margins(nil, nil) != "" {
		t.Fatal("margin without devices")
	}
}

func TestNotFitMessageNamesNumbers(t *testing.T) {
	msg := (&NotFitError{Short: []Share{{Name: "Worker", NeedMiB: 12595, FreeMiB: 8192}}}).Error()
	if !strings.Contains(msg, "Worker braucht 12,3 GiB, frei sind 8,0 GiB") {
		t.Fatal(msg)
	}
}

func TestServerArgsStayLocal(t *testing.T) {
	args := ServerArgs(ServerOptions{RPC: []string{"127.0.0.1:5"}, Model: "/m/Modell-Q4.gguf", Port: 9000, Parallel: 1, Plan: []string{"-c", "4096"}})
	for _, pair := range [][2]string{{"--host", "127.0.0.1"}, {"--split-mode", "layer"}, {"--fit", "off"}, {"--cache-ram", "0"}, {"--alias", "Modell-Q4"}, {"-c", "4096"}} {
		i := slices.Index(args, pair[0])
		if i < 0 || args[i+1] != pair[1] {
			t.Errorf("%v missing in %q", pair, args)
		}
	}
	if args[0] != "--rpc" {
		t.Error("--rpc must come first, later options depend on it")
	}
	if slices.Contains(args, "--spec-type") || slices.Contains(args, "--device") {
		t.Errorf("speculation without a draft model: %q", args)
	}
}

func TestServerArgsForSpeculation(t *testing.T) {
	args := ServerArgs(ServerOptions{RPC: []string{"a:1", "b:2"}, Only: []string{"RPC0", "RPC1"}, Model: "m.gguf", Draft: "klein.gguf"})
	for _, pair := range [][2]string{
		{"--rpc", "a:1,b:2"}, {"--device", "RPC0,RPC1"}, {"--spec-draft-model", "klein.gguf"},
		// Without this the draft model would be spread over all PCs.
		{"--spec-draft-device", "none"}, {"--spec-draft-n-max", "16"}, {"--spec-type", "draft-simple"},
	} {
		if i := slices.Index(args, pair[0]); i < 0 || args[i+1] != pair[1] {
			t.Errorf("%v missing in %q", pair, args)
		}
	}
	if !slices.Contains(args, "--spec-draft-pipeline") {
		t.Error("pipeline not switched on")
	}
}

func TestPipelineState(t *testing.T) {
	for line, want := range map[string]string{
		"0.00.1.2 I srv pipeline_ini: pipelined speculative decoding enabled, n_runs_max = 4":                                                         "",
		"0.00.1.2 W srv pipeline_ini: pipelined speculative decoding is not available: the model is not completely offloaded to at least two devices": "ein Teil des Modells liegt im RAM dieses PCs statt auf den Geräten des Pools",
		"0.00.1.2 W srv pipeline_ini: pipelined speculative decoding is not available: something new":                                                 "something new",
	} {
		if got, ok := PipelineState(line); !ok || got != want {
			t.Errorf("%q: %q %v", line, got, ok)
		}
	}
	if _, ok := PipelineState("I srv: model loaded"); ok {
		t.Error("unrelated line taken for a state")
	}
}

func TestEnvCannotBeOverridden(t *testing.T) {
	t.Setenv("LLAMA_ARG_HOST", "0.0.0.0")
	t.Setenv("GGML_RPC_NO_COMM", "")
	env := Env()
	if slices.Contains(env, "LLAMA_ARG_HOST=0.0.0.0") || slices.Contains(env, "GGML_RPC_NO_COMM=") {
		t.Fatal("user environment leaked")
	}
	for _, want := range []string{"GGML_RPC_NO_COMM=1", "GGML_RPC_NO_RDMA=1"} {
		if !slices.Contains(env, want) {
			t.Errorf("%s missing", want)
		}
	}
}

func TestErrorLines(t *testing.T) {
	for _, c := range []struct {
		lines       []string
		first, last string
	}{
		{[]string{
			"0.00.001.000 I loading",
			"0.00.004.559 E llama_model_load: error loading model: x.gguf",
			"0.00.004.681 E llama_fit_params: failed to fit CLI arguments to free memory, exiting...",
		}, "llama_model_load: error loading model: x.gguf", "llama_model_load: error loading model: x.gguf"},
		{[]string{"0.1.2.3 I ok", "/src/ggml-rpc.cpp:904: Remote RPC server crashed", "Aborted"}, "Remote RPC server crashed", "Remote RPC server crashed"},
		{[]string{"0.1.2.3 I Accepted client connection", ""}, "", "Accepted client connection"},
		{[]string{"error while loading shared libraries: libcudart.so.13"}, "", "error while loading shared libraries: libcudart.so.13"},
		{nil, "", ""},
	} {
		if got := FirstError(c.lines); got != c.first {
			t.Errorf("FirstError(%q) = %q", c.lines, got)
		}
		if got := ErrorOrLastLine(c.lines); got != c.last {
			t.Errorf("ErrorOrLastLine(%q) = %q", c.lines, got)
		}
	}
}

func TestCheckModel(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := CheckModel(write("a.gguf", "GGUFrest")); err != nil {
		t.Error(err)
	}
	if err := CheckModel(write("m-00001-of-00003.gguf", "GGUF")); err != nil {
		t.Error(err)
	}
	for _, p := range []string{write("b.gguf", "PK\x03\x04"), write("c.gguf", "GG"), write("m-00002-of-00003.gguf", "GGUF"), filepath.Join(dir, "fehlt.gguf")} {
		if CheckModel(p) == nil {
			t.Errorf("%s accepted", p)
		}
	}
}

func TestFindNeedsAllProgramsInOneDirectory(t *testing.T) {
	dir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	bin := filepath.Join(dir, "build", "bin")
	os.MkdirAll(bin, 0o755)
	for _, n := range []string{"llama-server", "ggml-rpc-server"} {
		os.WriteFile(filepath.Join(bin, n+ext), nil, 0o755)
	}
	if _, err := Find(dir); err == nil {
		t.Fatal("incomplete installation accepted")
	}
	os.WriteFile(filepath.Join(bin, "llama-fit-params"+ext), nil, 0o755)
	in, err := Find(dir)
	if err != nil || in.Dir != bin {
		t.Fatalf("%+v %v", in, err)
	}
}
