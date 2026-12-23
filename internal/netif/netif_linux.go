package netif

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func speed(i net.Interface) (Speed, error) { return sysfs("/sys/class/net", i.Name), nil }

// sysfs reads what the driver reports. Virtual cards have no speed or an
// invented one: tunnels always say 10 Gbit/s, and a bridge repeats that if a
// virtual machine is connected to it.
func sysfs(root, name string) Speed {
	dir := filepath.Join(root, name)
	if _, err := os.Stat(filepath.Join(dir, "phy80211")); err == nil {
		return Speed{WiFi: true}
	}
	for _, virtual := range []string{"bridge", "tun_flags"} {
		if _, err := os.Stat(filepath.Join(dir, virtual)); err == nil {
			return Speed{}
		}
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
