package netif

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func speed(i net.Interface) (Speed, error) { return sysfs("/sys/class/net", i.Name), nil }

// sysfs reads what the driver reports. Virtual cards often have no speed.
func sysfs(root, name string) Speed {
	dir := filepath.Join(root, name)
	if _, err := os.Stat(filepath.Join(dir, "phy80211")); err == nil {
		return Speed{WiFi: true}
	}
	b, err := os.ReadFile(filepath.Join(dir, "speed"))
	if err != nil {
		return Speed{}
	}
	mbit, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || mbit < 0 {
		return Speed{}
	}
	return Speed{Mbit: mbit}
}
