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

// WireState reads from an output line which format is really in use. If the
// connections differ, it is the one that saves the least.
func WireState(line string) (wire string, ok bool) {
	_, list, found := strings.Cut(line, wireLine)
	if !found {
		return "", false
	}
	wire = WireInt8
	for _, m := range wireRe.FindAllStringSubmatch(list, -1) {
		got := WireOff
		for w, t := range ggmlTypes {
			if t == m[1] {
				got = w
			}
		}
		if ok = true; WireRank(got) < WireRank(wire) {
			wire = got
		}
	}
	return wire, ok
}
