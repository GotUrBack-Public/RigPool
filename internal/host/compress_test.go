package host

import (
	"testing"

	"github.com/GotUrBack-Public/RigPool/internal/fakellama"
	"github.com/GotUrBack-Public/RigPool/internal/llama"
	"github.com/GotUrBack-Public/RigPool/internal/netif"
)

func TestSlowerConnectionDecides(t *testing.T) {
	var (
		same    = netif.Speed{Loopback: true}
		wifi    = netif.Speed{WiFi: true}
		unknown = netif.Speed{}
		mbit    = func(n int) netif.Speed { return netif.Speed{Mbit: n} }
	)
	for _, c := range []struct {
		a, b netif.Speed
		want string
	}{
		{mbit(10000), mbit(10000), llama.WireOff},
		{mbit(25000), mbit(10000), llama.WireOff},
		{mbit(1000), mbit(1000), llama.WireFloat16},
		{mbit(10000), mbit(1000), llama.WireFloat16},
		{mbit(2500), mbit(5000), llama.WireFloat16},
		{mbit(10000), wifi, llama.WireInt8},
		{mbit(1000), wifi, llama.WireInt8},
		{wifi, wifi, llama.WireInt8},
		{mbit(1000), mbit(100), llama.WireInt8},
		{mbit(10000), unknown, llama.WireFloat16},
		{same, same, llama.WireOff},
	} {
		for _, pair := range [][2]netif.Speed{{c.a, c.b}, {c.b, c.a}} {
			got, because := chooseWire(pair[0], pair[1])
			if got != c.want || wireFor(because) != got {
				t.Errorf("%s and %s: %s because of %s, want %s", pair[0], pair[1], got, because, c.want)
			}
		}
	}
}

func TestCompressSetting(t *testing.T) {
	for _, s := range []string{"auto", "off", "float16", "int8"} {
		if got, err := ParseCompress(s); err != nil || got != s {
			t.Errorf("%s: %s %v", s, got, err)
		}
	}
	if _, err := ParseCompress("zip"); err == nil {
		t.Error("unknown format accepted")
	}
}

func TestCompressionIsShown(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		setting   string
		unpatched bool
		noInt8    bool
		wire, why string
	}{
		"rule":              {CompressAuto, false, false, llama.WireOff, "Verbindung: gleicher PC"},
		"setting":           {llama.WireInt8, false, false, llama.WireInt8, "so eingestellt"},
		"switched off":      {llama.WireOff, true, false, llama.WireOff, "so eingestellt"},
		"add-on missing":    {llama.WireFloat16, true, false, llama.WireOff, "dafür fehlt das Zusatzpaket"},
		"device without it": {llama.WireInt8, false, true, llama.WireFloat16, "int8 geht mit diesem Modell oder Gerät nicht"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := setup(t, fakellama.Behaviour{NeedRPC: 100, Unpatched: c.unpatched, NoInt8: c.noInt8}, fakellama.Behaviour{})
			p.host.Compress, p.host.Patched = c.setting, !c.unpatched
			p.startWorker(t)
			p.startHost(t)
			if s := p.waitFor(t, Ready, ""); s.Compress != c.wire || s.CompressWhy != c.why {
				t.Errorf("%q %q, want %q %q", s.Compress, s.CompressWhy, c.wire, c.why)
			}
		})
	}
}
