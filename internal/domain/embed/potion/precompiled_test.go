package potion

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMalformedPrecompiledTrieRejectedNoPanic(t *testing.T) {
	tmp := t.TempDir()

	raw := make([]byte, 2*16*4)
	hdr, _ := json.Marshal(map[string]any{
		"embeddings": map[string]any{
			"dtype":        "F32",
			"shape":        []int{2, 16},
			"data_offsets": []int{0, len(raw)},
		},
	})
	for (8+len(hdr))%8 != 0 {
		hdr = append(hdr, ' ')
	}
	var stBuf bytes.Buffer
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(hdr)))
	stBuf.Write(lenBuf[:])
	stBuf.Write(hdr)
	stBuf.Write(raw)

	stPath := filepath.Join(tmp, "model.safetensors")
	if err := os.WriteFile(stPath, stBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, rawCharsmap := range [][]byte{
		{0, 0, 0, 0},       // trieSize = 0
		{2, 0, 0, 0, 1, 2}, // trieSize = 2 (not multiple of 4)
	} {
		b64 := base64.StdEncoding.EncodeToString(rawCharsmap)
		tokJSON, _ := json.Marshal(map[string]any{
			"normalizer": map[string]any{
				"type":                 "Precompiled",
				"precompiled_charsmap": b64,
			},
			"pre_tokenizer": map[string]any{
				"type":        "Metaspace",
				"replacement": "\u2581",
			},
			"model": map[string]any{
				"type":   "Unigram",
				"unk_id": 0,
				"vocab":  [][]any{{"<unk>", 0.0}, {"\u2581hello", -1.0}},
			},
		})
		tokPath := filepath.Join(tmp, "tokenizer.json")
		if err := os.WriteFile(tokPath, tokJSON, 0o644); err != nil {
			t.Fatal(err)
		}

		pot, err := NewFromFiles(stPath, tokPath)
		if err == nil {
			_ = pot.Close()
			t.Fatalf("expected malformed Precompiled charsmap (%x) to fail load instead of panicking", rawCharsmap)
		}
	}

	// Direct defense-in-depth check on empty firstPrefixMatch.
	empty := &precompiled{}
	if _, ok := empty.firstPrefixMatch("hello"); ok {
		t.Fatalf("expected empty precompiled trie to return false without panic")
	}
}
