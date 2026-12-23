package llama

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// llama.cpp tolerates small differences, because models of one family are
// padded to different vocabulary sizes and differ in their first control tokens.
const (
	maxVocabDifference = 128
	firstCheckedToken  = 5
)

// SameTokenizer checks whether draft can guess tokens for model. llama.cpp has
// the last word, but it only speaks up after loading for minutes.
func SameTokenizer(model, draft string) error {
	a, err := readVocab(model)
	if err != nil {
		return err
	}
	b, err := readVocab(draft)
	if err != nil {
		return err
	}
	mismatch := fmt.Errorf("%s hat einen anderen Tokenizer als %s. Zum Vorausraten muss es ein kleines Modell aus derselben Familie sein", filepath.Base(draft), filepath.Base(model))
	if a.kind != b.kind || max(len(a.tokens), len(b.tokens))-min(len(a.tokens), len(b.tokens)) > maxVocabDifference {
		return mismatch
	}
	for i := firstCheckedToken; i < min(len(a.tokens), len(b.tokens)); i++ {
		if a.tokens[i] != b.tokens[i] {
			return mismatch
		}
	}
	return nil
}

type vocab struct {
	kind   string
	tokens []string
}

func readVocab(path string) (vocab, error) {
	f, err := os.Open(path)
	if err != nil {
		return vocab{}, fmt.Errorf("Modell lässt sich nicht öffnen: %w", err)
	}
	defer f.Close()
	v, err := parseVocab(bufio.NewReaderSize(f, 1<<20))
	if err != nil {
		return vocab{}, fmt.Errorf("%s ist beschädigt oder kein Sprachmodell: %w", path, err)
	}
	return v, nil
}

const (
	ggufString = 8
	ggufArray  = 9
)

// ggufSize is the size of the fixed-size value types.
var ggufSize = map[uint32]int64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

// parseVocab reads the metadata at the start of a GGUF file:
// magic, version, number of tensors, number of entries, then key, type, value.
func parseVocab(r *bufio.Reader) (vocab, error) {
	var head struct {
		Magic            [4]byte
		Version          uint32
		Tensors, Entries uint64
	}
	if err := binary.Read(r, binary.LittleEndian, &head); err != nil {
		return vocab{}, err
	}
	if string(head.Magic[:]) != "GGUF" || head.Version < 2 || head.Version > 3 {
		return vocab{}, errors.New("unbekanntes Dateiformat")
	}
	var v vocab
	for range head.Entries {
		key, err := readString(r)
		if err != nil {
			return vocab{}, err
		}
		kind, err := readU32(r)
		if err != nil {
			return vocab{}, err
		}
		switch {
		case key == "tokenizer.ggml.model" && kind == ggufString:
			v.kind, err = readString(r)
		case key == "tokenizer.ggml.tokens" && kind == ggufArray:
			v.tokens, err = readStrings(r)
		default:
			err = skipValue(r, kind)
		}
		if err != nil {
			return vocab{}, err
		}
		if v.kind != "" && v.tokens != nil {
			return v, nil
		}
	}
	return vocab{}, errors.New("kein Tokenizer enthalten")
}

func readU32(r io.Reader) (uint32, error) {
	var b [4]byte
	_, err := io.ReadFull(r, b[:])
	return binary.LittleEndian.Uint32(b[:]), err
}

func readU64(r io.Reader) (uint64, error) {
	var b [8]byte
	_, err := io.ReadFull(r, b[:])
	return binary.LittleEndian.Uint64(b[:]), err
}

func readString(r io.Reader) (string, error) {
	n, err := readU64(r)
	if err != nil {
		return "", err
	}
	if n > 1<<20 { // keys and tokens are short, do not trust a broken length
		return "", errors.New("unglaubwürdige Textlänge")
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return string(b), err
}

func readStrings(r io.Reader) ([]string, error) {
	kind, err := readU32(r)
	if err != nil {
		return nil, err
	}
	n, err := readU64(r)
	if err != nil {
		return nil, err
	}
	if kind != ggufString {
		return nil, errors.New("Tokenliste hat den falschen Typ")
	}
	list := []string{}
	for range n {
		s, err := readString(r)
		if err != nil {
			return nil, err
		}
		list = append(list, s)
	}
	return list, nil
}

func skipValue(r *bufio.Reader, kind uint32) error {
	switch kind {
	case ggufString:
		n, err := readU64(r)
		if err != nil {
			return err
		}
		return skip(r, n)
	case ggufArray:
		elem, err := readU32(r)
		if err != nil {
			return err
		}
		n, err := readU64(r)
		if err != nil {
			return err
		}
		if size, ok := ggufSize[elem]; ok {
			if n > 1<<40 {
				return errors.New("unglaubwürdige Listenlänge")
			}
			return skip(r, n*uint64(size))
		}
		if elem != ggufString {
			return errors.New("unbekannter Listentyp")
		}
		for range n {
			if err := skipValue(r, elem); err != nil {
				return err
			}
		}
		return nil
	}
	size, ok := ggufSize[kind]
	if !ok {
		return errors.New("unbekannter Werttyp")
	}
	return skip(r, uint64(size))
}

func skip(r io.Reader, n uint64) error {
	if n > 1<<50 {
		return errors.New("unglaubwürdige Länge")
	}
	_, err := io.CopyN(io.Discard, r, int64(n))
	return err
}
