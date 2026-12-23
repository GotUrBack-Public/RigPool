package netif

import (
	"net"
	"testing"
)

func TestLoopback(t *testing.T) {
	if s, err := Toward("127.0.0.1:7420"); err != nil || !s.Loopback {
		t.Fatalf("%+v %v", s, err)
	}
	if s, err := Of(&net.TCPAddr{IP: net.IPv6loopback, Port: 1}); err != nil || !s.Loopback {
		t.Fatalf("%+v %v", s, err)
	}
}

// Every real card of the PC that runs the test must be readable.
func TestOwnCards(t *testing.T) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ip := a.(*net.IPNet).IP
		if ip.IsLoopback() {
			continue
		}
		s, err := Of(&net.TCPAddr{IP: ip, Port: 1})
		if err != nil || s.Loopback {
			t.Errorf("%s: %+v %v", ip, s, err)
		}
		t.Logf("%s: %s", ip, s)
	}
	if s, err := Of(&net.TCPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 1}); err == nil {
		t.Errorf("foreign address has speed %s", s)
	}
}
