// Command rigpool joins PCs in one LAN so that they can run a language model
// that is too large for each of them alone.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"

	"github.com/GotUrBack-Public/RigPool/internal/host"
	"github.com/GotUrBack-Public/RigPool/internal/identity"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/worker"
)

const defaultPort = "7420"

const usage = `RigPool verbindet PCs im lokalen Netz, damit ein großes Sprachmodell verteilt läuft.

  rigpool id      zeigt die Geräte-ID dieses PCs
  rigpool join    stellt den Speicher dieses PCs bereit (Worker)
  rigpool start   lädt das Modell, startet die Chat-Seite und die API (Hauptrechner)
  rigpool version

Alle Optionen eines Befehls zeigt "rigpool <befehl> -h".
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := run(ctx, os.Args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
	case err != nil:
		fmt.Fprintln(os.Stderr, "Fehler:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	switch args[0] {
	case "id":
		return cmdID(args[1:])
	case "join":
		return cmdJoin(ctx, args[1:])
	case "start":
		return cmdStart(ctx, args[1:])
	case "version", "--version":
		fmt.Printf("RigPool %s, getestet mit llama.cpp %s\n", version(), llama.Recommended)
		return nil
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("unbekannter Befehl %q, Hilfe zeigt \"rigpool help\"", args[0])
}

func version() string {
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" {
		return bi.Main.Version
	}
	return "(unbekannt)"
}

// options are the flags shared by all commands.
type options struct {
	*flag.FlagSet
	dataDir string
	verbose bool
	save    bool
}

func newOptions(name string) *options {
	o := &options{FlagSet: flag.NewFlagSet("rigpool "+name, flag.ContinueOnError)}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	o.StringVar(&o.dataDir, "data-dir", filepath.Join(base, "rigpool"), "Ordner für Geräteschlüssel und Einstellungen")
	return o
}

// parse reads the flags on top of the saved settings: a saved value counts
// unless the flag is given.
func (o *options) parse(args []string, section string, target any) error {
	o.BoolVar(&o.verbose, "v", false, "auch die Ausgaben von llama.cpp zeigen")
	o.BoolVar(&o.save, "save", false, "diese Angaben speichern, danach reicht der Befehl ohne Optionen")
	// The first pass only finds --data-dir, the second one lets flags win.
	if err := o.Parse(args); err != nil {
		return err
	}
	if o.NArg() > 0 {
		return fmt.Errorf("unerwartete Angabe %q", o.Arg(0))
	}
	if err := loadSettings(o.dataDir, section, target); err != nil {
		return err
	}
	if err := o.Parse(args); err != nil {
		return err
	}
	if o.verbose {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	return nil
}

func cmdID(args []string) error {
	o := newOptions("id")
	if err := o.Parse(args); err != nil {
		return err
	}
	self, err := identity.LoadOrCreate(o.dataDir)
	if err != nil {
		return err
	}
	fmt.Println(self.ID)
	return nil
}

type joinSettings struct {
	MainID   string `json:"main_id"`
	Listen   string `json:"listen"`
	LlamaDir string `json:"llama_dir"`
	Device   string `json:"device"`
	Threads  int    `json:"threads"`
	Cache    bool   `json:"cache"`
}

func cmdJoin(ctx context.Context, args []string) error {
	s := joinSettings{Listen: "0.0.0.0:" + defaultPort}
	o := newOptions("join")
	o.StringVar(&s.MainID, "main-id", s.MainID, "Geräte-ID des Hauptrechners (dort: rigpool id)")
	o.StringVar(&s.Listen, "listen", s.Listen, "Adresse, unter der dieser PC im LAN erreichbar ist")
	o.StringVar(&s.LlamaDir, "llama-dir", s.LlamaDir, "Ordner mit den llama.cpp-Programmen")
	o.StringVar(&s.Device, "device", s.Device, "Geräte für llama.cpp, z. B. CUDA0,CPU (Standard: GPU, sonst CPU)")
	o.IntVar(&s.Threads, "threads", s.Threads, "CPU-Threads (0 = Standard von llama.cpp)")
	o.BoolVar(&s.Cache, "cache", s.Cache, "empfangene Modellteile auf der Festplatte behalten, lädt beim nächsten Mal schneller")
	if err := o.parse(args, "join", &s); err != nil {
		return err
	}
	self, err := identity.LoadOrCreate(o.dataDir)
	if err != nil {
		return err
	}
	if s.MainID == "" {
		return fmt.Errorf("--main-id fehlt. Auf dem Hauptrechner \"rigpool id\" ausführen und die ID hier angeben.\nGeräte-ID dieses PCs: %s", self.ID)
	}
	mainID, err := identity.ParseID(s.MainID)
	if err != nil {
		return err
	}
	if mainID == self.ID {
		return errors.New("--main-id ist die ID dieses PCs, gebraucht wird die des Hauptrechners")
	}
	inst, err := findLlama(&s.LlamaDir)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.Listen)
	if err != nil {
		return fmt.Errorf("Adresse %s ist nicht nutzbar: %w", s.Listen, err)
	}
	if o.save {
		if err := saveSettings(o.dataDir, "join", s); err != nil {
			ln.Close()
			return err
		}
	}
	a := &worker.Agent{Install: inst, Devices: s.Device, Threads: s.Threads, Cache: s.Cache}
	fmt.Printf("Geräte-ID dieses PCs: %s\nWarte auf den Hauptrechner an %s. Beenden mit Strg+C.\n", self.ID, ln.Addr())
	return a.Run(ctx, ln, self, mainID)
}

// findLlama makes the folder absolute first, because a saved one has to work
// from everywhere.
func findLlama(dir *string) (llama.Install, error) {
	if *dir != "" {
		abs, err := filepath.Abs(*dir)
		if err != nil {
			return llama.Install{}, err
		}
		*dir = abs
	}
	return llama.Find(*dir)
}

type startSettings struct {
	Worker   string `json:"worker"`
	WorkerID string `json:"worker_id"`
	Model    string `json:"model"`
	Draft    string `json:"draft"`
	Guess    bool   `json:"speculate"`
	Compress string `json:"compress"`
	Ctx      int    `json:"ctx"`
	Parallel int    `json:"parallel"`
	API      string `json:"api"`
	APIKey   string `json:"api_key"`
	LlamaDir string `json:"llama_dir"`
}

func cmdStart(ctx context.Context, args []string) error {
	s := startSettings{Guess: true, Compress: host.CompressAuto, Ctx: 8192, Parallel: 1, API: "127.0.0.1:8080"}
	o := newOptions("start")
	o.StringVar(&s.Worker, "worker", s.Worker, "IP-Adresse des Workers, z. B. 192.168.1.20")
	o.StringVar(&s.WorkerID, "worker-id", s.WorkerID, "Geräte-ID des Workers (dort: rigpool id)")
	o.StringVar(&s.Model, "model", s.Model, "GGUF-Datei, liegt nur auf diesem PC")
	o.StringVar(&s.Draft, "draft", s.Draft, "kleines GGUF-Modell aus derselben Familie, das Token vorausrät, damit alle PCs gleichzeitig rechnen")
	o.BoolVar(&s.Guess, "speculate", s.Guess, "Vorausraten mit --draft, abschalten mit --speculate=false")
	o.StringVar(&s.Compress, "compress", s.Compress, "Zwischenergebnisse zwischen den PCs verkleinern: auto (nach Netzwerk), float16, int8, off")
	o.IntVar(&s.Ctx, "ctx", s.Ctx, "Kontextlänge in Token")
	o.IntVar(&s.Parallel, "parallel", s.Parallel, "gleichzeitige Anfragen, sie teilen sich den Kontext")
	o.StringVar(&s.API, "api", s.API, "Adresse für Chat-Seite und API")
	o.StringVar(&s.APIKey, "api-key", s.APIKey, "API-Schlüssel, Pflicht wenn die API im LAN erreichbar ist (auch: RIGPOOL_API_KEY)")
	o.StringVar(&s.LlamaDir, "llama-dir", s.LlamaDir, "Ordner mit den llama.cpp-Programmen")
	if err := o.parse(args, "start", &s); err != nil {
		return err
	}
	self, err := identity.LoadOrCreate(o.dataDir)
	if err != nil {
		return err
	}
	if s.Worker == "" || s.WorkerID == "" || s.Model == "" {
		return fmt.Errorf("--worker, --worker-id und --model sind nötig.\nGeräte-ID dieses PCs: %s", self.ID)
	}
	workerID, err := identity.ParseID(s.WorkerID)
	if err != nil {
		return err
	}
	if workerID == self.ID {
		return errors.New("--worker-id ist die ID dieses PCs, gebraucht wird die des Workers")
	}
	if _, _, err := net.SplitHostPort(s.Worker); err != nil {
		s.Worker = net.JoinHostPort(s.Worker, defaultPort)
	}
	if s.Ctx < 256 || s.Parallel < 1 {
		return errors.New("--ctx muss mindestens 256 sein und --parallel mindestens 1")
	}
	if s.Model, err = filepath.Abs(s.Model); err != nil {
		return err
	}
	if err := llama.CheckModel(s.Model); err != nil {
		return err
	}
	inst, err := findLlama(&s.LlamaDir)
	if err != nil {
		return err
	}
	v, err := inst.Version(ctx)
	if err != nil {
		return err
	}
	if v.Outdated() {
		slog.Warn("Diese llama.cpp-Version ist älter als die getestete und hat bekannte Sicherheitslücken", "gefunden", v, "empfohlen", llama.Recommended)
	}
	if s.Compress, err = host.ParseCompress(s.Compress); err != nil {
		return err
	}
	patched, err := inst.Patched(ctx)
	if err != nil {
		return err
	}
	if !patched && s.Compress != host.CompressAuto && s.Compress != llama.WireOff {
		return fmt.Errorf("--compress %s braucht auf diesem PC das Zusatzpaket von RigPool für llama.cpp %s, siehe README. Ohne: --compress off", s.Compress, llama.Recommended)
	}
	draft := ""
	if s.Guess && s.Draft != "" {
		if s.Draft, err = filepath.Abs(s.Draft); err != nil {
			return err
		}
		if err := checkDraft(patched, s.Model, s.Draft); err != nil {
			return err
		}
		draft = s.Draft
	}
	key := s.APIKey
	if key == "" {
		key = os.Getenv("RIGPOOL_API_KEY")
	}
	if err := host.CheckAPIAddr(s.API, key); err != nil {
		return err
	}
	ln, err := net.Listen("tcp", s.API)
	if err != nil {
		return fmt.Errorf("API-Adresse %s ist nicht nutzbar: %w", s.API, err)
	}
	if o.save {
		if err := saveSettings(o.dataDir, "start", s); err != nil {
			ln.Close()
			return err
		}
	}
	page := pageURL(ln.Addr().(*net.TCPAddr))
	fmt.Printf("Chat im Browser: %s\nAPI für andere Programme: %sv1\nBeenden mit Strg+C.\n", page, page)
	h := &host.Host{
		Install: inst, Self: self, WorkerAddr: s.Worker, WorkerID: workerID,
		Model: s.Model, Draft: draft, Compress: s.Compress, Patched: patched, Ctx: s.Ctx, Parallel: s.Parallel, APIKey: key,
	}
	return h.Run(ctx, ln)
}

func checkDraft(patched bool, model, draft string) error {
	if err := llama.CheckModel(draft); err != nil {
		return fmt.Errorf("--draft: %w", err)
	}
	if err := llama.SameTokenizer(model, draft); err != nil {
		return err
	}
	if !patched {
		return fmt.Errorf("Vorausraten braucht auf diesem PC das Zusatzpaket von RigPool für llama.cpp %s, siehe README. Ohne: --speculate=false", llama.Recommended)
	}
	return nil
}

// pageURL is where a browser on this PC finds the page. If RigPool listens on
// all addresses, the one it reports cannot be opened.
func pageURL(a *net.TCPAddr) string {
	host := a.IP.String()
	if a.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(a.Port)) + "/"
}
