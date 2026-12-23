package netif

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSysfs(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{"eth0": "1000\n", "fast": "10000\n", "down": "-1\n", "dummy0": "", "br0": "10000\n", "tun0": "10000\n"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "speed"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"wlan0/phy80211", "br0/bridge", "tun0/tun_flags"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{
		"eth0": "1 Gbit/s", "fast": "10 Gbit/s", "down": "unbekannt", "dummy0": "unbekannt", "br0": "unbekannt", "tun0": "unbekannt", "gone": "unbekannt", "wlan0": "WLAN",
	} {
		if got := sysfs(root, name).String(); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}
