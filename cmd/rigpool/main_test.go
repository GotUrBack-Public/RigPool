package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
