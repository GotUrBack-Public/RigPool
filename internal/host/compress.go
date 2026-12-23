package host

import (
	"fmt"

	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/netif"
)

// CompressAuto chooses the format by the speed of the network.
const CompressAuto = "auto"

// ParseCompress checks the setting of the user.
func ParseCompress(s string) (string, error) {
	switch s {
	case CompressAuto, llama.WireOff, llama.WireFloat16, llama.WireInt8:
		return s, nil
	}
	return "", fmt.Errorf("--compress %s gibt es nicht. Möglich: auto, float16, int8, off", s)
}

// wireFor is the rule for one connection.
func wireFor(s netif.Speed) string {
	switch {
	case s.Loopback, s.Mbit >= 10000:
		return llama.WireOff
	case s.WiFi, s.Mbit > 0 && s.Mbit < 1000: // 100 Mbit/s is as slow as WiFi
		return llama.WireInt8
	}
	return llama.WireFloat16 // also for unknown cards
}

// chooseWire picks the format for the way between two PCs and names the
// connection that decided, which is the slower one.
func chooseWire(a, b netif.Speed) (wire string, because netif.Speed) {
	wa, wb := wireFor(a), wireFor(b)
	if llama.WireRank(wb) > llama.WireRank(wa) {
		return wb, b
	}
	return wa, a
}

// compression decides how the activations travel to and from the worker, and
// says why.
func (h *Host) compression(worker netif.Speed) (wire, why string) {
	wire, why = h.Compress, "so eingestellt"
	if wire == "" || wire == CompressAuto {
		own, err := netif.Toward(h.WorkerAddr)
		if err != nil {
			own = netif.Speed{} // the rule has an answer for unknown speeds
		}
		var link netif.Speed
		wire, link = chooseWire(own, worker)
		why = "Verbindung: " + link.String()
	}
	if wire != llama.WireOff && !h.Patched {
		return llama.WireOff, "dafür fehlt das Zusatzpaket"
	}
	return wire, why
}
