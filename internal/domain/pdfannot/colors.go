package pdfannot

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// RGB represents an 8-bit sRGB color triplet.
type RGB struct {
	R, G, B uint8
}

// Hex formats c as an uppercase "#RRGGBB" color string.
func (c RGB) Hex() string {
	return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
}

type namedColor struct {
	name string
	rgb  RGB
}

// Canonical 5 legacy/named annotation colors (spec.md §7).
var canonicalPalette = []namedColor{
	{name: "yellow", rgb: RGB{R: 0xFF, G: 0xD4, B: 0x00}},
	{name: "green", rgb: RGB{R: 0x5F, G: 0xB2, B: 0x36}},
	{name: "blue", rgb: RGB{R: 0x2E, G: 0xA8, B: 0xE5}},
	{name: "pink", rgb: RGB{R: 0xF0, G: 0x62, B: 0x92}},
	{name: "purple", rgb: RGB{R: 0xA2, G: 0x8A, B: 0xE5}},
}

// UI v2 semantic highlight colors (src/styles/tokens.css). Matched on exact/near-exact
// RGB so armari-exported semantic highlights round-trip losslessly without absorbing
// unrelated external PDF colors.
var semanticPalette = []namedColor{
	{name: "key", rgb: RGB{R: 0xFA, G: 0xF0, B: 0xC6}},
	{name: "method", rgb: RGB{R: 0xD6, G: 0xE6, B: 0xDA}},
	{name: "question", rgb: RGB{R: 0xEF, G: 0xCA, B: 0xC0}},
	{name: "def", rgb: RGB{R: 0xAD, G: 0xC8, B: 0xCB}},
}

// Additional well-known external PDF / Zotero palette anchors used when mapping
// arbitrary imported RGB colors to armari's 5 canonical color names.
var externalAnchors = []namedColor{
	{name: "yellow", rgb: RGB{R: 0xFF, G: 0xFF, B: 0x00}}, // Acrobat yellow
	{name: "yellow", rgb: RGB{R: 0xFF, G: 0xEB, B: 0x6B}}, // macOS Preview yellow
	{name: "yellow", rgb: RGB{R: 0xF1, G: 0x98, B: 0x37}}, // Zotero orange
	{name: "pink", rgb: RGB{R: 0xFF, G: 0x66, B: 0x66}},   // Zotero red
	{name: "pink", rgb: RGB{R: 0xE5, G: 0x6E, B: 0xEE}},   // Zotero magenta
}

// ColorToRGB converts an armari annotation color name (canonical or semantic)
// or hex string ("#RRGGBB" / "#RGB") into an RGB triplet. Empty or unknown
// values default to canonical yellow.
func ColorToRGB(color string) RGB {
	s := strings.TrimSpace(strings.ToLower(color))
	if s == "" {
		return canonicalPalette[0].rgb
	}
	for _, nc := range canonicalPalette {
		if nc.name == s {
			return nc.rgb
		}
	}
	for _, nc := range semanticPalette {
		if nc.name == s {
			return nc.rgb
		}
	}
	switch s {
	case "red", "magenta", "coral", "rose":
		return canonicalPalette[3].rgb // pink
	case "orange", "amber", "gold":
		return canonicalPalette[0].rgb // yellow
	case "cyan", "teal", "navy":
		return canonicalPalette[2].rgb // blue
	case "violet", "indigo", "lavender":
		return canonicalPalette[4].rgb // purple
	}
	if rgb, ok := ParseHexColor(s); ok {
		return rgb
	}
	return canonicalPalette[0].rgb
}

// RGBToColorName maps an RGB color read from a PDF or Zotero annotation into
// an armari annotation color name. Exact matches (within +/-3 per channel for
// PDF floating-point rounding) preserve UI v2 semantic colors; all other RGBs
// map to the nearest canonical 5-color entry (yellow, green, blue, pink, purple).
func RGBToColorName(c RGB) string {
	// First check exact/near-exact match on canonical and semantic palettes.
	const exactTol = 3
	for _, nc := range canonicalPalette {
		if colorClose(c, nc.rgb, exactTol) {
			return nc.name
		}
	}
	for _, nc := range semanticPalette {
		if colorClose(c, nc.rgb, exactTol) {
			return nc.name
		}
	}

	// Fall back to perceptual (weighted RGB) nearest canonical or external anchor color.
	bestName := canonicalPalette[0].name
	bestDist := math.Inf(1)
	for _, nc := range canonicalPalette {
		d := colorDistanceSq(c, nc.rgb)
		if d < bestDist {
			bestDist = d
			bestName = nc.name
		}
	}
	for _, nc := range externalAnchors {
		d := colorDistanceSq(c, nc.rgb)
		if d < bestDist {
			bestDist = d
			bestName = nc.name
		}
	}
	return bestName
}

// NormalizeColor normalizes an arbitrary color string (armari name, CSS alias,
// or hex "#RRGGBB" such as Zotero's "#ffd400" / "#ff6666") to an armari color name.
func NormalizeColor(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return "yellow"
	}
	for _, nc := range canonicalPalette {
		if nc.name == s {
			return nc.name
		}
	}
	for _, nc := range semanticPalette {
		if nc.name == s {
			return nc.name
		}
	}
	if rgb, ok := ParseHexColor(s); ok {
		return RGBToColorName(rgb)
	}
	return RGBToColorName(ColorToRGB(s))
}

// ParseHexColor parses "#RRGGBB", "RRGGBB", or "#RGB" hex strings.
func ParseHexColor(raw string) (RGB, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return RGB{}, false
	}
	r, err1 := strconv.ParseUint(s[0:2], 16, 8)
	g, err2 := strconv.ParseUint(s[2:4], 16, 8)
	b, err3 := strconv.ParseUint(s[4:6], 16, 8)
	if err1 != nil || err2 != nil || err3 != nil {
		return RGB{}, false
	}
	return RGB{R: uint8(r), G: uint8(g), B: uint8(b)}, true
}

func colorClose(a, b RGB, tol int) bool {
	dr := int(a.R) - int(b.R)
	dg := int(a.G) - int(b.G)
	db := int(a.B) - int(b.B)
	if dr < 0 {
		dr = -dr
	}
	if dg < 0 {
		dg = -dg
	}
	if db < 0 {
		db = -db
	}
	return dr <= tol && dg <= tol && db <= tol
}

// colorDistanceSq computes redmean-weighted squared RGB distance for better
// perceptual matching of highlight colors (e.g. red/orange vs pink/yellow).
func colorDistanceSq(a, b RGB) float64 {
	rmean := (float64(a.R) + float64(b.R)) / 2.0
	dr := float64(a.R) - float64(b.R)
	dg := float64(a.G) - float64(b.G)
	db := float64(a.B) - float64(b.B)
	return (2+rmean/256.0)*dr*dr + 4*dg*dg + (2+(255.0-rmean)/256.0)*db*db
}
