package main

import (
	"encoding/binary"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
)

func TestMain(m *testing.M) {
	fakellama.Main()
	os.Exit(m.Run())
}

func TestSavedSettingsAndFlags(t *testing.T) {
	dir := t.TempDir()
	if err := saveSettings(dir, "start", startSettings{Worker: "192.168.1.20", Ctx: 4096, API: "127.0.0.1:8080"}); err != nil {
		t.Fatal(err)
	}
	if err := saveSettings(dir, "join", joinSettings{Threads: 4}); err != nil {
		t.Fatal(err)
	}
	s := startSettings{Ctx: 8192, Parallel: 1}
	o := newOptions("start")
	o.IntVar(&s.Ctx, "ctx", s.Ctx, "")
	o.StringVar(&s.Worker, "worker", s.Worker, "")
	if err := o.parse([]string{"--data-dir", dir, "--ctx", "2048"}, "start", &s); err != nil {
		t.Fatal(err)
	}
	if s.Ctx != 2048 {
		t.Errorf("flag did not win over saved value: %d", s.Ctx)
	}
	if s.Worker != "192.168.1.20" {
		t.Errorf("saved value lost: %q", s.Worker)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(filepath.Join(dir, settingsFile)); fi.Mode().Perm() != 0o600 {
			t.Errorf("settings readable by others: %v", fi.Mode())
		}
	}
}

func TestDamagedSettingsAreReported(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, settingsFile), []byte("{kaputt"), 0o600)
	if err := saveSettings(dir, "join", joinSettings{}); err == nil {
		t.Error("damaged file was overwritten")
	}
}

func TestMistakesAreExplained(t *testing.T) {
	model := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(model, []byte("GGUF"), 0o600)
	const other = "AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA-AAAA"
	for want, args := range map[string][]string{
		"unbekannter Befehl":    {"strat"},
		"--main-id fehlt":       {"join"},
		"Geräte-ID \"ABC\"":     {"join", "--main-id", "ABC"},
		"--worker, --worker-id": {"start"},
		"unerwartete Angabe":    {"start", "modell.gguf"},
		"keine GGUF-Datei":      {"start", "--worker", "192.168.1.2", "--worker-id", other, "--model", os.Args[0]},
		"fehlt llama-server":    {"start", "--worker", "192.168.1.2", "--worker-id", other, "--model", model, "--llama-dir", t.TempDir()},
	} {
		if len(args) > 1 || args[0] != "strat" {
			args = append([]string{args[0], "--data-dir", t.TempDir()}, args[1:]...)
		}
		if err := run(t.Context(), args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: want %q, got %v", args, want, err)
		}
	}
}

// vocabFile is a GGUF file that holds nothing but a tokenizer.
func vocabFile(t *testing.T, name string, tokens ...string) string {
	t.Helper()
	text := func(s string) []byte {
		return append(binary.LittleEndian.AppendUint64(nil, uint64(len(s))), s...)
	}
	b := []byte("GGUF\x03\x00\x00\x00")
	b = binary.LittleEndian.AppendUint64(b, 0)
	b = binary.LittleEndian.AppendUint64(b, 2)
	b = append(b, text("tokenizer.ggml.model")...)
	b = binary.LittleEndian.AppendUint32(b, 8)
	b = append(b, text("gpt2")...)
	b = append(b, text("tokenizer.ggml.tokens")...)
	b = binary.LittleEndian.AppendUint32(b, 9)
	b = binary.LittleEndian.AppendUint32(b, 8)
	b = binary.LittleEndian.AppendUint64(b, uint64(len(tokens)))
	for _, s := range tokens {
		b = append(b, text(s)...)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDraftIsCheckedBeforeLoading(t *testing.T) {
	big := vocabFile(t, "gross.gguf", "0", "1", "2", "3", "4", "a", "b")
	same := vocabFile(t, "klein.gguf", "0", "1", "2", "3", "4", "a", "b")
	other := vocabFile(t, "fremd.gguf", "0", "1", "2", "3", "4", "a", "x")
	for name, c := range map[string]struct {
		unpatched bool
		draft     string
		want      string
	}{
		"fits":              {false, same, ""},
		"not a model":       {false, os.Args[0], "--draft: "},
		"other tokenizer":   {false, other, "fremd.gguf hat einen anderen Tokenizer"},
		"unpatched program": {true, same, "Zusatzpaket von RigPool"},
	} {
		inst := fakellama.Install(t, fakellama.Behaviour{Unpatched: c.unpatched})
		patched, err := inst.Patched(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		err = checkDraft(patched, big, c.draft)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want %q, got %v", name, c.want, err)
		}
	}
}

// Settings saved by version 1 do not mention speculation.
func TestOldSettingsKeepSpeculationOn(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, settingsFile), []byte(`{"start":{"ctx":4096}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := startSettings{Guess: true}
	if err := loadSettings(dir, "start", &s); err != nil || !s.Guess || s.Ctx != 4096 {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestPageURL(t *testing.T) {
	for addr, want := range map[string]string{
		"127.0.0.1:8080":    "http://127.0.0.1:8080/",
		"0.0.0.0:8080":      "http://127.0.0.1:8080/",
		"[::]:8080":         "http://127.0.0.1:8080/",
		"[::1]:8080":        "http://[::1]:8080/",
		"192.168.1.10:9000": "http://192.168.1.10:9000/",
	} {
		if got := pageURL(net.TCPAddrFromAddrPort(netip.MustParseAddrPort(addr))); got != want {
			t.Errorf("%s: %s", addr, got)
		}
	}
}
