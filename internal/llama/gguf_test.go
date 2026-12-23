package llama

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gguf writes the start of a model file with values of several types before
// the tokenizer, as real files have them.
func gguf(t *testing.T, name, kind string, tokens []string) string {
	t.Helper()
	var b bytes.Buffer
	num := func(v any) { binary.Write(&b, binary.LittleEndian, v) }
	str := func(s string) { num(uint64(len(s))); b.WriteString(s) }
	b.WriteString("GGUF")
	num(uint32(3))
	num(uint64(0))
	num(uint64(6))
	str("general.name")
	num(uint32(8))
	str("Test")
	str("general.count")
	num(uint32(4))
	num(uint32(7))
	str("numbers")
	num(uint32(9))
	num(uint32(10))
	num(uint64(3))
	num([3]uint64{1, 2, 3})
	str("words")
	num(uint32(9))
	num(uint32(8))
	num(uint64(2))
	str("a")
	str("bc")
	str("tokenizer.ggml.model")
	num(uint32(8))
	str(kind)
	str("tokenizer.ggml.tokens")
	num(uint32(9))
	num(uint32(8))
	num(uint64(len(tokens)))
	for _, s := range tokens {
		str(s)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func words(n int, change map[int]string) []string {
	list := make([]string, n)
	for i := range list {
		list[i] = fmt.Sprint("t", i)
		if s, ok := change[i]; ok {
			list[i] = s
		}
	}
	return list
}

func TestSameTokenizer(t *testing.T) {
	big := gguf(t, "gross.gguf", "gpt2", words(1000, nil))
	for name, c := range map[string]struct {
		kind   string
		tokens []string
		ok     bool
	}{
		"same":                    {"gpt2", words(1000, nil), true},
		"padded to another size":  {"gpt2", words(1128, nil), true},
		"other control tokens":    {"gpt2", words(1000, map[int]string{0: "<s>", 4: "<pad>"}), true},
		"other kind":              {"llama", words(1000, nil), false},
		"one token differs":       {"gpt2", words(1000, map[int]string{999: "x"}), false},
		"much larger vocabulary":  {"gpt2", words(1129, nil), false},
		"much smaller vocabulary": {"gpt2", words(871, nil), false},
	} {
		err := SameTokenizer(big, gguf(t, "klein.gguf", c.kind, c.tokens))
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && !strings.Contains(err.Error(), "klein.gguf hat einen anderen Tokenizer als gross.gguf") {
			t.Errorf("%s: unclear message %q", name, err)
		}
	}
}

func TestBrokenModelFileIsAnError(t *testing.T) {
	good := gguf(t, "gut.gguf", "gpt2", words(20, nil))
	data, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "kaputt.gguf")
	for cut := range data {
		if err := os.WriteFile(path, data[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		if SameTokenizer(good, path) == nil {
			t.Fatalf("file cut after %d of %d bytes accepted", cut, len(data))
		}
	}
}

func FuzzVocab(f *testing.F) {
	f.Add([]byte("GGUF\x03\x00\x00\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		path := filepath.Join(t.TempDir(), "x.gguf")
		os.WriteFile(path, data, 0o600)
		readVocab(path)
	})
}
