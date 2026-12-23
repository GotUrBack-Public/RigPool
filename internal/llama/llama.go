// Package llama drives the llama.cpp programs and understands their output. Everything here was checked against llama.cpp v1.2.0 (build b13368).
package llama

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/proc"
)

// Recommended is the llama.cpp release RigPool is tested with.
const (
	Recommended      = "v1.2.0 (b13368)"
	recommendedBuild = 13368
)

// Install is one llama.cpp directory. All programs must come from the same
// directory, otherwise they could belong to different versions.
type Install struct {
	Dir        string
	ServerPath string // llama-server
	RPCPath    string // ggml-rpc-server
	FitPath    string // llama-fit-params
}

// Find locates llama.cpp in dir or, if dir is empty, next to RigPool and in PATH.
func Find(dir string) (Install, error) {
	if dir != "" {
		for _, d := range []string{dir, filepath.Join(dir, "bin"), filepath.Join(dir, "build", "bin")} {
			if in, missing := look(d); missing == "" {
				return in, nil
			}
		}
		_, missing := look(dir)
		return Install{}, fmt.Errorf("in %s fehlt %s, dort muss das entpackte llama.cpp %s liegen", dir, missing, Recommended)
	}
	if exe, err := os.Executable(); err == nil {
		if in, missing := look(filepath.Join(filepath.Dir(exe), "llama.cpp")); missing == "" {
			return in, nil
		}
	}
	if p, err := exec.LookPath("ggml-rpc-server"); err == nil {
		if in, missing := look(filepath.Dir(p)); missing == "" {
			return in, nil
		}
	}
	return Install{}, fmt.Errorf("llama.cpp nicht gefunden: %s herunterladen, entpacken und den Ordner mit --llama-dir angeben", Recommended)
}

func look(dir string) (in Install, missing string) {
	in.Dir = dir
	for _, prog := range []struct {
		name string
		path *string
	}{{"llama-server", &in.ServerPath}, {"ggml-rpc-server", &in.RPCPath}, {"llama-fit-params", &in.FitPath}} {
		if runtime.GOOS == "windows" {
			prog.name += ".exe"
		}
		*prog.path = filepath.Join(dir, prog.name)
		if fi, err := os.Stat(*prog.path); err != nil || fi.IsDir() {
			return in, prog.name
		}
	}
	return in, ""
}

// Env is the environment for every llama.cpp program. LLAMA_ARG_* is dropped
// because such variables would silently change the options RigPool relies on.
// The two GGML_RPC_NO_* switches keep llama.cpp from opening connections that
// bypass the tunnel.
func Env() []string {
	return proc.CleanEnv([]string{"LLAMA_ARG_", "LLAMA_API_KEY=", wireVar, "GGML_RPC_NO_"},
		"GGML_RPC_NO_COMM=1", "GGML_RPC_NO_RDMA=1", "GGML_NO_BACKTRACE=1")
}

// Version identifies a llama.cpp build.
type Version struct {
	Text   string `json:"text"`
	Build  int    `json:"build"`
	Commit string `json:"commit"`
}

func (v Version) String() string { return v.Text }

var versionRe = regexp.MustCompile(`version: (.*?\(build (\d+), commit ([0-9a-f]{7,40})\))`)

func parseVersion(out string) (Version, error) {
	m := versionRe.FindStringSubmatch(out)
	if m == nil {
		return Version{}, errors.New("llama.cpp nennt keine Version, vermutlich ist es zu alt")
	}
	build, _ := strconv.Atoi(m[2])
	return Version{Text: m[1], Build: build, Commit: m[3]}, nil
}

// Version asks llama-server for its build.
func (in Install) Version(ctx context.Context) (Version, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, errOut, err := proc.Run(ctx, in.ServerPath, []string{"--version"}, Env())
	if err != nil {
		return Version{}, fmt.Errorf("%s startet nicht: %s", in.ServerPath, reason(err, errOut))
	}
	return parseVersion(out + errOut)
}

// SameBuild compares commits. Their abbreviated length may differ.
func SameBuild(a, b Version) bool {
	if a.Commit == "" || b.Commit == "" {
		return false
	}
	return strings.HasPrefix(a.Commit, b.Commit) || strings.HasPrefix(b.Commit, a.Commit)
}

// Outdated reports release builds older than the tested one. Self-compiled
// builds from shallow clones carry the number 1 and cannot be judged.
func (v Version) Outdated() bool { return v.Build > 1 && v.Build < recommendedBuild }

// Device is one GPU (or the CPU) as llama.cpp lists it.
type Device struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	TotalMiB    uint64 `json:"total_mib"`
	FreeMiB     uint64 `json:"free_mib"`
}

// IsCPU reports whether the device is plain system RAM.
func (d Device) IsCPU() bool { return strings.HasPrefix(d.Name, "CPU") }

var deviceRe = regexp.MustCompile(`^\s+([^\s:]+): (.*) \((\d+) MiB, (\d+) MiB free\)\s*$`)

// ParseDevice reads one device line, as printed by llama-server and
// ggml-rpc-server alike.
func ParseDevice(line string) (Device, bool) {
	m := deviceRe.FindStringSubmatch(line)
	if m == nil {
		return Device{}, false
	}
	total, err1 := strconv.ParseUint(m[3], 10, 64)
	free, err2 := strconv.ParseUint(m[4], 10, 64)
	return Device{Name: m[1], Description: m[2], TotalMiB: total, FreeMiB: free}, err1 == nil && err2 == nil
}

// Devices lists the devices llama-server would use with these rpc-servers.
func (in Install) Devices(ctx context.Context, rpc ...string) ([]Device, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, errOut, err := proc.Run(ctx, in.ServerPath, append(deviceArgs(rpc, nil), "--list-devices"), Env())
	if err != nil {
		return nil, fmt.Errorf("Geräteliste von llama.cpp: %s", reason(err, errOut))
	}
	var devs []Device
	for _, l := range strings.Split(out, "\n") {
		if d, ok := ParseDevice(l); ok {
			devs = append(devs, d)
		}
	}
	return devs, nil
}

// CheckModel catches the common mistakes before llama.cpp prints a wall of text.
func CheckModel(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("Modell lässt sich nicht öffnen: %w", err)
	}
	defer f.Close()
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil || string(magic) != "GGUF" {
		return fmt.Errorf("%s ist keine GGUF-Datei", path)
	}
	if m := shardRe.FindStringSubmatch(filepath.Base(path)); m != nil && m[1] != "00001" {
		return fmt.Errorf("bei geteilten Modellen den ersten Teil angeben (…-00001-of-%s.gguf)", m[2])
	}
	return nil
}

var shardRe = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// ServerOptions describe one llama-server for a checked plan.
type ServerOptions struct {
	RPC      []string
	Only     []string // see FitRequest
	Model    string
	Port     int
	Parallel int
	Plan     []string

	Draft        string // small model for speculation, empty for none
	DraftDevice  string // empty for the CPU
	DraftThreads int
	DraftMax     int // upper limit of the draft length, 0 for the default

	Wire        string   // format of the activations between the PCs
	WireDevices []string // the devices of other PCs
}

// ServerEnv is the environment for llama-server. The key keeps other programs
// and any website in this PC's browser from using it.
func ServerEnv(o ServerOptions, key string) []string {
	return append(append(Env(), "LLAMA_API_KEY="+key), wireEnv(o.Wire, o.WireDevices)...)
}

// ServerArgs is the llama-server command line.
func ServerArgs(o ServerOptions) []string {
	args := append(deviceArgs(o.RPC, o.Only), "-m", o.Model)
	args = append(args, o.Plan...)
	args = append(args,
		"-np", strconv.Itoa(o.Parallel),
		"--fit", "off", // the plan is already checked, llama.cpp must not change it
		"--split-mode", "layer",
		"--cache-ram", "0", // old conversations would fill up to 8 GiB that nobody planned for
		"--host", "127.0.0.1", "--port", strconv.Itoa(o.Port),
		"--alias", strings.TrimSuffix(filepath.Base(o.Model), ".gguf"),
		"--no-ui")
	if o.Draft != "" {
		args = append(args, pipelineFlag,
			"--spec-type", "draft-simple",
			"--spec-draft-model", o.Draft,
			"--spec-draft-device", deviceOrNone(o.DraftDevice), "--spec-draft-ngl", "all",
			"--spec-draft-threads", strconv.Itoa(max(1, o.DraftThreads)),
			"--spec-draft-n-max", strconv.Itoa(cmp.Or(o.DraftMax, 16)))
	}
	return args
}

func deviceArgs(rpc, only []string) []string {
	args := []string{"--rpc", strings.Join(rpc, ",")}
	if len(only) > 0 {
		args = append(args, "--device", strings.Join(only, ","))
	}
	return args
}

func deviceOrNone(name string) string { return cmp.Or(name, "none") }

// pipelineFlag comes from RigPool's patch, see the directory llama.cpp.
const pipelineFlag = "--spec-draft-pipeline"

// Patched reports whether llama-server has RigPool's patch.
func (in Install) Patched(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, errOut, err := proc.Run(ctx, in.ServerPath, []string{"--help"}, Env())
	if err != nil {
		return false, fmt.Errorf("%s startet nicht: %s", in.ServerPath, reason(err, errOut))
	}
	return strings.Contains(out+errOut, pipelineFlag), nil
}

// PipelineState reads from an output line whether speculation is running.
// The reason is empty if it is, and says in German why not otherwise.
func PipelineState(line string) (reason string, ok bool) {
	_, state, ok := strings.Cut(line, "pipelined speculative decoding ")
	if !ok {
		return "", false
	}
	if strings.HasPrefix(state, "enabled") {
		return "", true
	}
	_, reason, ok = strings.Cut(state, "is not available: ")
	if german := pipelineReasons[reason]; german != "" {
		reason = german
	}
	return reason, ok
}

var pipelineReasons = map[string]string{
	"the model is not completely offloaded to at least two devices": "ein Teil des Modells liegt im RAM dieses PCs statt auf den Geräten des Pools",
	"the memory of the model cannot be rolled back":                 "dieses Modell oder das Draft-Modell kann falsch geratene Token nicht zurücknehmen",
	"it needs a draft model and --spec-type draft-simple":           "das Draft-Modell lässt sich nicht laden oder passt nicht zum großen Modell",
	"the RPC backend cannot cancel batches":                         "das Zusatzpaket von RigPool ist nicht vollständig entpackt",
}

// reason condenses a failed program run into one readable line.
func reason(err error, stderr string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "keine Antwort innerhalb der Zeitgrenze"
	}
	if l := ErrorOrLastLine(strings.Split(stderr, "\n")); l != "" {
		return l
	}
	return proc.ExitText(err)
}

var (
	logPrefixRe = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+ ([A-Z]) `)
	pathNoiseRe = regexp.MustCompile(`^\S+\.(cpp|c|h|cu):\d+: `)
)

// FirstError returns the first line llama.cpp marked as an error. Later ones
// are usually consequences of it.
func FirstError(lines []string) string {
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if m := logPrefixRe.FindStringSubmatch(l); m != nil && m[1] == "E" {
			return strings.TrimSpace(l[len(m[0]):])
		} else if m == nil && pathNoiseRe.MatchString(l) { // GGML_ABORT
			return pathNoiseRe.ReplaceAllString(l, "")
		}
	}
	return ""
}

// ErrorOrLastLine also covers programs that fail without a marked error, such
// as a missing library.
func ErrorOrLastLine(lines []string) string {
	if l := FirstError(lines); l != "" {
		return l
	}
	for _, l := range slices.Backward(lines) {
		if l = strings.TrimSpace(l); l != "" {
			return logPrefixRe.ReplaceAllString(l, "")
		}
	}
	return ""
}
