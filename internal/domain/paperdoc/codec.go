package paperdoc

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/signalridge/armari/internal/domain/docjson"
)

const (
	// maxDecompressedBytes caps decompressed zstd payloads as a guard against
	// corrupted or adversarial blobs.
	maxDecompressedBytes = 256 << 20 // 256 MiB
)

var (
	zstdEncPool = sync.Pool{
		New: func() any {
			enc, err := zstd.NewWriter(nil,
				zstd.WithEncoderLevel(zstd.SpeedDefault),
				zstd.WithEncoderConcurrency(1),
			)
			if err != nil {
				return err
			}
			return enc
		},
	}

	zstdDecPool = sync.Pool{
		New: func() any {
			dec, err := zstd.NewReader(nil,
				zstd.WithDecoderConcurrency(1),
				zstd.WithDecoderMaxMemory(maxDecompressedBytes),
			)
			if err != nil {
				return err
			}
			return dec
		},
	}
)

// Compress compresses src using a pooled single-threaded pure-Go zstd encoder.
func Compress(src []byte) ([]byte, error) {
	v := zstdEncPool.Get()
	if err, ok := v.(error); ok {
		return nil, fmt.Errorf("paperdoc: init zstd encoder: %w", err)
	}
	enc := v.(*zstd.Encoder)
	defer zstdEncPool.Put(enc)
	return enc.EncodeAll(src, make([]byte, 0, len(src)/2+16)), nil
}

// Decompress decompresses a zstd payload using a pooled single-threaded decoder.
func Decompress(src []byte) ([]byte, error) {
	if len(src) == 0 {
		return nil, nil
	}
	v := zstdDecPool.Get()
	if err, ok := v.(error); ok {
		return nil, fmt.Errorf("paperdoc: init zstd decoder: %w", err)
	}
	dec := v.(*zstd.Decoder)
	defer zstdDecPool.Put(dec)
	out, err := dec.DecodeAll(src, nil)
	if err != nil {
		return nil, fmt.Errorf("paperdoc: decompress zstd: %w", err)
	}
	if len(out) > maxDecompressedBytes {
		return nil, errors.New("paperdoc: decompressed payload exceeds safety limit")
	}
	return out, nil
}

// DecompressText decompresses a paper_docs.text_z blob into UTF-8 text.
func DecompressText(textZ []byte) (string, error) {
	b, err := Decompress(textZ)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// EncodeLayout JSON-encodes and zstd-compresses newline-aligned LayoutBlocks.
func EncodeLayout(blocks []docjson.LayoutBlock) ([]byte, error) {
	if len(blocks) == 0 {
		return Compress([]byte("[]"))
	}
	raw, err := json.Marshal(blocks)
	if err != nil {
		return nil, fmt.Errorf("paperdoc: marshal layout blocks: %w", err)
	}
	return Compress(raw)
}

// DecodeLayout decompresses and unmarshals a paper_docs.layout_z blob.
func DecodeLayout(layoutZ []byte) ([]docjson.LayoutBlock, error) {
	if len(layoutZ) == 0 {
		return nil, nil
	}
	raw, err := Decompress(layoutZ)
	if err != nil {
		return nil, err
	}
	var blocks []docjson.LayoutBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, fmt.Errorf("paperdoc: unmarshal layout blocks: %w", err)
	}
	return blocks, nil
}

// ParseOutline unmarshals paper_docs.outline_json into a docjson.Outline.
func ParseOutline(outlineJSON string) (docjson.Outline, error) {
	if outlineJSON == "" || outlineJSON == "{}" {
		return docjson.Outline{}, nil
	}
	var out docjson.Outline
	if err := json.Unmarshal([]byte(outlineJSON), &out); err != nil {
		return docjson.Outline{}, fmt.Errorf("paperdoc: unmarshal outline_json: %w", err)
	}
	return out, nil
}
