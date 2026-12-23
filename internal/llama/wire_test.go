package llama

import (
	"slices"
	"testing"
)

func TestWireEnv(t *testing.T) {
	t.Setenv("LLAMA_RPC_COMPRESS", "RPC9=f16") // leftovers of the user must not count
	o := ServerOptions{Wire: WireInt8, WireDevices: []string{"RPC0", "RPC1"}}
	env := ServerEnv(o, "geheim")
	if !slices.Contains(env, "LLAMA_RPC_COMPRESS=RPC0=q8_0,RPC1=q8_0") || slices.Contains(env, "LLAMA_RPC_COMPRESS=RPC9=f16") {
		t.Errorf("%q", env)
	}
	if !slices.Contains(env, "LLAMA_API_KEY=geheim") {
		t.Error("key missing")
	}
	for _, o := range []ServerOptions{{Wire: WireOff, WireDevices: []string{"RPC0"}}, {Wire: WireInt8}, {}} {
		for _, v := range ServerEnv(o, "") {
			if len(v) >= len(wireVar) && v[:len(wireVar)] == wireVar {
				t.Errorf("%+v: %s", o, v)
			}
		}
	}
}

func TestWireState(t *testing.T) {
	for line, want := range map[string]WireUse{
		"0.00.000.003 W report_wire: activations travel as q8_0 (CPU -> RPC0)":                        {WireInt8, false},
		"0.00.000.003 W report_wire: activations travel as f16 (CPU -> RPC0), f16 (RPC0 -> CUDA0)":    {WireFloat16, false},
		"0.00.000.003 W report_wire: activations travel as q8_0 (CPU -> RPC0), f16 (RPC0 -> Vulkan0)": {WireInt8, true},
		"0.00.000.003 W report_wire: activations travel as f32 (CPU -> RPC0), f16 (RPC0 -> CUDA0)":    {WireFloat16, true},
		"0.00.000.003 W report_wire: activations travel as f32 (CPU -> RPC0)":                         {WireOff, false},
	} {
		if got, ok := WireState(line); !ok || got != want {
			t.Errorf("%s: %+v %v", line, got, ok)
		}
	}
	for _, line := range []string{"llama_context: n_ctx = 4096", "activations travel as "} {
		if _, ok := WireState(line); ok {
			t.Errorf("accepted: %q", line)
		}
	}
}
