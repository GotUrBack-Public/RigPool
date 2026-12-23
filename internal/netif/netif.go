// Package netif tells how fast this PC is connected to the network.
package netif

import (
	"fmt"
	"net"
	"net/netip"
)

// Speed is the connection of one PC to its switch or router.
type Speed struct {
	WiFi     bool `json:"wifi,omitempty"`
	Loopback bool `json:"loopback,omitempty"`
	Mbit     int  `json:"mbit,omitempty"` // 0 if unknown
}

func (s Speed) String() string {
	switch {
	case s.Loopback:
		return "gleicher PC"
	case s.WiFi:
		return "WLAN"
	case s.Mbit == 0:
		return "unbekannt"
	case s.Mbit%1000 == 0:
		return fmt.Sprintf("%d Gbit/s", s.Mbit/1000)
	}
	return fmt.Sprintf("%d Mbit/s", s.Mbit)
}

// Toward returns the speed of the network card that leads to addr. It only
// asks the routing table, nothing is sent.
func Toward(addr string) (Speed, error) {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return Speed{}, err
	}
	defer c.Close()
	return Of(c.LocalAddr())
}

// Of returns the speed of the network card with this address.
func Of(local net.Addr) (Speed, error) {
	ap, err := netip.ParseAddrPort(local.String())
	if err != nil {
		return Speed{}, err
	}
	ip := ap.Addr().Unmap().WithZone("")
	if ip.IsLoopback() {
		return Speed{Loopback: true}, nil
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return Speed{}, err
	}
	for _, i := range ifaces {
		addrs, _ := i.Addrs() // cards can vanish at any time
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if got, ok := netip.AddrFromSlice(n.IP); ok && got.Unmap() == ip {
					return speed(i)
				}
			}
		}
	}
	return Speed{}, fmt.Errorf("keine Netzwerkkarte hat die Adresse %s", ip)
}
