package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeTestPNG(t *testing.T, size int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	img.SetNRGBA(0, 0, color.NRGBA{R: 0x34, G: 0x32, B: 0x2d, A: 0xff})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestEncodeICNS(t *testing.T) {
	frames := []icnsFrame{
		{chunk: "ic11", png: makeTestPNG(t, 32)},
		{chunk: "ic10", png: makeTestPNG(t, 64)},
	}
	out, err := encodeICNS(frames)
	if err != nil {
		t.Fatalf("encodeICNS: %v", err)
	}
	if string(out[:4]) != "icns" {
		t.Fatalf("magic = %q, want icns", out[:4])
	}
	totalLen := binary.BigEndian.Uint32(out[4:8])
	if int(totalLen) != len(out) {
		t.Fatalf("header length = %d, actual = %d", totalLen, len(out))
	}
	off := 8
	for i, want := range frames {
		if off+8 > len(out) {
			t.Fatalf("frame %d truncated", i)
		}
		chunk := string(out[off : off+4])
		size := int(binary.BigEndian.Uint32(out[off+4 : off+8]))
		if chunk != want.chunk {
			t.Fatalf("frame %d chunk = %q, want %q", i, chunk, want.chunk)
		}
		payload := out[off+8 : off+size]
		if !bytes.Equal(payload, want.png) {
			t.Fatalf("frame %d payload mismatch", i)
		}
		off += size
	}
	if off != len(out) {
		t.Fatalf("trailing bytes: off=%d len=%d", off, len(out))
	}
}

func TestEncodeICO(t *testing.T) {
	frames := []icoFrame{
		{size: 16, png: makeTestPNG(t, 16)},
		{size: 256, png: makeTestPNG(t, 256)},
	}
	out, err := encodeICO(frames)
	if err != nil {
		t.Fatalf("encodeICO: %v", err)
	}
	if binary.LittleEndian.Uint16(out[0:2]) != 0 || binary.LittleEndian.Uint16(out[2:4]) != 1 {
		t.Fatalf("invalid ICO header: %x", out[:6])
	}
	if count := binary.LittleEndian.Uint16(out[4:6]); count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
	if out[6] != 16 || out[7] != 16 {
		t.Fatalf("entry 0 dims = %dx%d, want 16x16", out[6], out[7])
	}
	if out[22] != 0 || out[23] != 0 {
		t.Fatalf("entry 1 dims = %dx%d, want 0x0 (256)", out[22], out[23])
	}
}

func TestPaletteSubstitutionAndOverrides(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	cat, err := loadCatalog(filepath.Join(root, "resources", "icon", "palette.json"))
	if err != nil {
		t.Fatalf("loadCatalog: %v", err)
	}
	if cat.Default != "graphite" {
		t.Fatalf("default theme = %q, want graphite", cat.Default)
	}
	for _, name := range []string{"graphite", "ochre", "burgundy"} {
		_, pal, err := resolvePalette(cat, name, "", "")
		if err != nil {
			t.Fatalf("resolvePalette(%q): %v", name, err)
		}
		raw, err := os.ReadFile(filepath.Join(root, "resources", "icon", "templates", "armari.svg"))
		if err != nil {
			t.Fatalf("read template: %v", err)
		}
		out, err := applyPaletteTemplate(string(raw), pal)
		if err != nil {
			t.Fatalf("applyPaletteTemplate(%q): %v", name, err)
		}
		if strings.Contains(out, "{{") {
			t.Fatalf("theme %q left unresolved placeholders", name)
		}
	}

	// Custom accent and base overrides must produce valid hex values and sRGB fills.
	_, custom, err := resolvePalette(cat, "graphite", "#B5472A", "#2C2A26")
	if err != nil {
		t.Fatalf("resolvePalette with overrides: %v", err)
	}
	if !strings.HasPrefix(custom.AccentTop, "#") || len(custom.AccentTop) != 7 {
		t.Fatalf("unexpected AccentTop %q", custom.AccentTop)
	}
	if !strings.HasPrefix(custom.ICFillLight, "srgb:") {
		t.Fatalf("unexpected ICFillLight %q", custom.ICFillLight)
	}
}

func TestGeneratedRepoIconsValid(t *testing.T) {
	root := filepath.Join("..", "..", "..")

	// 1. resources/icon.png must be a valid 1024x1024 PNG.
	master, err := os.ReadFile(filepath.Join(root, "resources", "icon.png"))
	if err != nil {
		t.Fatalf("read resources/icon.png: %v", err)
	}
	if err := verifyPNGSquare(master, 1024); err != nil {
		t.Fatalf("resources/icon.png invalid: %v", err)
	}

	// 2. macOS ICNS must have valid header and all expected chunks.
	icnsData, err := os.ReadFile(filepath.Join(root, "resources", "icon", "armari.icns"))
	if err != nil {
		t.Fatalf("read armari.icns: %v", err)
	}
	if len(icnsData) < 8 || string(icnsData[:4]) != "icns" {
		t.Fatalf("armari.icns invalid header")
	}
	if int(binary.BigEndian.Uint32(icnsData[4:8])) != len(icnsData) {
		t.Fatalf("armari.icns length header mismatch")
	}
	seenChunks := map[string]bool{}
	for off := 8; off < len(icnsData); {
		chunk := string(icnsData[off : off+4])
		n := int(binary.BigEndian.Uint32(icnsData[off+4 : off+8]))
		if n < 8 || off+n > len(icnsData) {
			t.Fatalf("armari.icns corrupt chunk %q at %d", chunk, off)
		}
		seenChunks[chunk] = true
		off += n
	}
	for _, want := range icnsEntries {
		if !seenChunks[want.chunk] {
			t.Errorf("armari.icns missing chunk %s", want.chunk)
		}
	}

	// 3. Windows ICO must hold all 7 sizes 16..256.
	icoData, err := os.ReadFile(filepath.Join(root, "resources", "icon", "armari.ico"))
	if err != nil {
		t.Fatalf("read armari.ico: %v", err)
	}
	if len(icoData) < 6 || binary.LittleEndian.Uint16(icoData[2:4]) != 1 {
		t.Fatalf("armari.ico invalid header")
	}
	if got := int(binary.LittleEndian.Uint16(icoData[4:6])); got != len(windowsSizes) {
		t.Fatalf("armari.ico image count = %d, want %d", got, len(windowsSizes))
	}

	// 4. Linux hicolor PNGs and scalable SVG.
	for _, size := range linuxHicolorSizes {
		p := filepath.Join(root, "resources", "icon", "hicolor", strconvSize(size), "apps", "armari.png")
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read hicolor %dx%d: %v", size, size, err)
		}
		if err := verifyPNGSquare(data, size); err != nil {
			t.Fatalf("hicolor %dx%d invalid: %v", size, size, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "resources", "icon", "hicolor", "scalable", "apps", "armari.svg")); err != nil {
		t.Fatalf("missing hicolor scalable svg: %v", err)
	}

	// 5. macOS 26 Icon Composer bundle.
	iconJSON, err := os.ReadFile(filepath.Join(root, "resources", "icon", "armari.icon", "icon.json"))
	if err != nil {
		t.Fatalf("read armari.icon/icon.json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(iconJSON, &parsed); err != nil {
		t.Fatalf("parse armari.icon/icon.json: %v", err)
	}
	for _, layer := range []string{"arch.png", "accent.png"} {
		data, err := os.ReadFile(filepath.Join(root, "resources", "icon", "armari.icon", "Assets", layer))
		if err != nil {
			t.Fatalf("read armari.icon/Assets/%s: %v", layer, err)
		}
		if err := verifyPNGSquare(data, 1024); err != nil {
			t.Fatalf("armari.icon/Assets/%s invalid: %v", layer, err)
		}
	}
}

func strconvSize(s int) string {
	switch s {
	case 16:
		return "16x16"
	case 24:
		return "24x24"
	case 32:
		return "32x32"
	case 48:
		return "48x48"
	case 64:
		return "64x64"
	case 128:
		return "128x128"
	case 256:
		return "256x256"
	case 512:
		return "512x512"
	default:
		return ""
	}
}
