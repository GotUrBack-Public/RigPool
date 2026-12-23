package identity

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIdentitySurvivesRestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	a, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if a.ID != b.ID {
		t.Fatalf("ID changed after reload: %s != %s", a.ID, b.ID)
	}
	other, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if other.ID == a.ID {
		t.Fatal("two PCs got the same ID")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, fileName))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("key file is readable by others: %v", fi.Mode())
		}
	}
}

func TestDamagedKeyIsNotReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, fileName)
	if err := os.WriteFile(path, []byte("kaputt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreate(dir); err == nil {
		t.Fatal("damaged key was accepted")
	}
	if got, _ := os.ReadFile(path); string(got) != "kaputt" {
		t.Fatal("damaged key was overwritten")
	}
}

func TestParseID(t *testing.T) {
	id, err := LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	plain := strings.ReplaceAll(string(id.ID), "-", "")
	for _, in := range []string{string(id.ID), plain, strings.ToLower(plain), " " + string(id.ID) + "\n"} {
		got, err := ParseID(in)
		if err != nil || got != id.ID {
			t.Errorf("ParseID(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "ABCD", plain + "A", strings.Repeat("1", 32), strings.Repeat("Ä", 16)} {
		if _, err := ParseID(in); err == nil {
			t.Errorf("ParseID(%q) accepted", in)
		}
	}
}
