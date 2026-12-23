package llama

import (
	"regexp"
	"slices"
	"strings"
)

// Formats for the activations on their way between two PCs.
const (
	WireOff     = "off"
	WireFloat16 = "float16"
	WireInt8    = "int8" // blocks of 32 values with a common scale
)

var wires = []string{WireOff, WireFloat16, WireInt8}

// WireRank orders the formats, higher means smaller data.
func WireRank(wire string) int { return slices.Index(wires, wire) }

// ggmlTypes are the names of the formats in llama.cpp.
var ggmlTypes = map[string]string{WireFloat16: "f16", WireInt8: "q8_0"}

// wireVar is read by RigPool's patch, see the directory llama.cpp.
const wireVar = "LLAMA_RPC_COMPRESS="

// wireEnv asks for a format on the way to and from these devices.
func wireEnv(wire string, devices []string) []string {
	t := ggmlTypes[wire]
	if t == "" || len(devices) == 0 {
		return nil
	}
	pairs := make([]string, len(devices))
	for i, d := range devices {
		pairs[i] = d + "=" + t
	}
	return []string{wireVar + strings.Join(pairs, ",")}
}

// The line names each connection: "activations travel as f16 (CPU -> RPC0), f32 (RPC0 -> CUDA0)".
const wireLine = "activations travel as "

var wireRe = regexp.MustCompile(`(\w+) \(\S+ -> \S+\)`)

// WireUse is what llama-server really does, which depends on the model and on
// the devices.
type WireUse struct {
	Format string // the smallest one in use
	Partly bool   // some connections use a larger one
}

// WireState reads this from an output line.
func WireState(line string) (use WireUse, ok bool) {
	_, list, found := strings.Cut(line, wireLine)
	if !found {
		return use, false
	}
	for i, m := range wireRe.FindAllStringSubmatch(list, -1) {
		got := WireOff
		for w, t := range ggmlTypes {
			if t == m[1] {
				got = w
			}
		}
		if i == 0 {
			use.Format = got
		} else if got != use.Format {
			use.Partly = true
			if WireRank(got) > WireRank(use.Format) {
				use.Format = got
			}
		}
	}
	return use, use.Format != ""
}
