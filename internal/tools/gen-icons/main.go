// Command gen-icons generates armari's cross-platform application icon assets
// from variable-driven SVG templates under resources/icon/templates/ and the
// palette catalog in resources/icon/palette.json.
//
// Usage:
//
//	go run ./internal/tools/gen-icons                        # default neutral graphite theme
//	go run ./internal/tools/gen-icons -theme ochre           # candidate accent: terracotta ochre
//	go run ./internal/tools/gen-icons -theme burgundy        # candidate accent: deep burgundy + gold
//	go run ./internal/tools/gen-icons -accent '#B5472A'      # override accent hex on active theme
//	go run ./internal/tools/gen-icons -base '#2D2B27'        # override tile base hex on active theme
//
// Outputs:
//   - resources/icon/src/*.svg                    (resolved SVGs for the active theme)
//   - resources/icon/concepts/*.svg               (all 4 concepts across catalog themes)
//   - resources/icon.png                          (1024x1024 macOS master PNG for mygo)
//   - resources/icon/armari.icns                  (macOS multi-size ICNS with optical small glyphs)
//   - resources/icon/armari.ico                   (Windows multi-size ICO: 16..256)
//   - resources/icon/hicolor/<size>/apps/armari.png + scalable/apps/armari.svg (Linux)
//   - resources/icon/armari.icon/                 (macOS 26 Icon Composer layered bundle)
//
// SVG rasterization delegates to the first installed non-GPL CLI renderer found
// on PATH (resvg, rsvg-convert, or ImageMagick 7 `magick`). ICNS and ICO binary
// containers are packed in pure Go (CGO_ENABLED=0).
package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// paletteCatalog mirrors resources/icon/palette.json.
type paletteCatalog struct {
	Default string                 `json:"default"`
	Themes  map[string]iconPalette `json:"themes"`
}

// iconPalette holds every replaceable color variable injected into SVG templates.
type iconPalette struct {
	Label            string `json:"label"`
	Description      string `json:"description"`
	BGTop            string `json:"bgTop"`
	BGBottom         string `json:"bgBottom"`
	BGSheen          string `json:"bgSheen"`
	BGSheenOpacity   string `json:"bgSheenOpacity"`
	TileShadow       string `json:"tileShadow"`
	BookShadow       string `json:"bookShadow"`
	Book1Top         string `json:"book1Top"`
	Book1Bottom      string `json:"book1Bottom"`
	Book2Top         string `json:"book2Top"`
	Book2Bottom      string `json:"book2Bottom"`
	Book3Top         string `json:"book3Top"`
	Book3Bottom      string `json:"book3Bottom"`
	SpineMark        string `json:"spineMark"`
	ShelfTop         string `json:"shelfTop"`
	ShelfBottom      string `json:"shelfBottom"`
	AccentTop        string `json:"accentTop"`
	AccentBottom     string `json:"accentBottom"`
	AccentSheen      string `json:"accentSheen"`
	DarkBGTop        string `json:"darkBgTop"`
	DarkBGBottom     string `json:"darkBgBottom"`
	DarkRim          string `json:"darkRim"`
	DarkBook1Top     string `json:"darkBook1Top"`
	DarkBook1Bottom  string `json:"darkBook1Bottom"`
	DarkBook2Top     string `json:"darkBook2Top"`
	DarkBook2Bottom  string `json:"darkBook2Bottom"`
	DarkBook3Top     string `json:"darkBook3Top"`
	DarkBook3Bottom  string `json:"darkBook3Bottom"`
	DarkAccentTop    string `json:"darkAccentTop"`
	DarkAccentBottom string `json:"darkAccentBottom"`
	ICFillLight      string `json:"icFillLight"`
	ICFillDark       string `json:"icFillDark"`
}

// icnsEntry defines one Apple ICNS chunk and the pixel size it holds.
type icnsEntry struct {
	chunk string
	size  int
	small bool
}

// icnsEntries mirrors Apple's modern PNG-based ICNS table and omits legacy
// icp4/icp5 chunks so IconServices never misreads PNG payloads as ARGB.
var icnsEntries = []icnsEntry{
	{chunk: "ic11", size: 32, small: true},    // 16x16@2x
	{chunk: "ic12", size: 64, small: true},    // 32x32@2x
	{chunk: "ic07", size: 128, small: false},  // 128x128@1x
	{chunk: "ic13", size: 256, small: false},  // 128x128@2x
	{chunk: "ic08", size: 256, small: false},  // 256x256@1x
	{chunk: "ic14", size: 512, small: false},  // 256x256@2x
	{chunk: "ic09", size: 512, small: false},  // 512x512@1x
	{chunk: "ic10", size: 1024, small: false}, // 512x512@2x
}

// windowsSizes are the standard icon sizes packed into armari.ico.
var windowsSizes = []int{16, 24, 32, 48, 64, 128, 256}

// linuxHicolorSizes are the standard freedesktop hicolor PNG sizes.
var linuxHicolorSizes = []int{16, 24, 32, 48, 64, 128, 256, 512}

// rasterizer describes a CLI tool that renders an SVG file to a square RGBA PNG.
type rasterizer struct {
	name string
	path string
}

type genOptions struct {
	root      string
	theme     string
	accentHex string
	baseHex   string
	renderer  string
}

func main() {
	var opts genOptions
	flag.StringVar(&opts.root, "root", ".", "repository root directory")
	flag.StringVar(&opts.theme, "theme", "", "palette theme name from resources/icon/palette.json (default from catalog)")
	flag.StringVar(&opts.accentHex, "accent", "", "optional #RRGGBB override for bookmark/accent variables")
	flag.StringVar(&opts.baseHex, "base", "", "optional #RRGGBB override for tile background variables")
	flag.StringVar(&opts.renderer, "renderer", "", "explicit SVG renderer (resvg, rsvg-convert, magick)")
	flag.Parse()

	if err := generateAll(opts); err != nil {
		fmt.Fprintf(os.Stderr, "gen-icons: %v\n", err)
		os.Exit(1)
	}
}

func loadCatalog(path string) (paletteCatalog, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return paletteCatalog{}, fmt.Errorf("read palette catalog %s: %w", path, err)
	}
	var cat paletteCatalog
	if err := json.Unmarshal(raw, &cat); err != nil {
		return paletteCatalog{}, fmt.Errorf("parse palette catalog %s: %w", path, err)
	}
	if len(cat.Themes) == 0 {
		return paletteCatalog{}, errors.New("palette catalog has no themes")
	}
	return cat, nil
}

func resolvePalette(cat paletteCatalog, themeName, accentHex, baseHex string) (string, iconPalette, error) {
	if themeName == "" {
		themeName = cat.Default
	}
	pal, ok := cat.Themes[themeName]
	if !ok {
		names := make([]string, 0, len(cat.Themes))
		for k := range cat.Themes {
			names = append(names, k)
		}
		sort.Strings(names)
		return "", iconPalette{}, fmt.Errorf("unknown theme %q (available: %s)", themeName, strings.Join(names, ", "))
	}
	if accentHex != "" {
		if err := applyAccentOverride(&pal, accentHex); err != nil {
			return "", iconPalette{}, err
		}
	}
	if baseHex != "" {
		if err := applyBaseOverride(&pal, baseHex); err != nil {
			return "", iconPalette{}, err
		}
	}
	return themeName, pal, nil
}

func applyAccentOverride(pal *iconPalette, hexColor string) error {
	r, g, b, err := parseHexRGB(hexColor)
	if err != nil {
		return fmt.Errorf("invalid -accent %q: %w", hexColor, err)
	}
	pal.AccentTop = formatHexRGB(mixRGB(r, g, b, 255, 255, 255, 0.10))
	pal.AccentBottom = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.22))
	pal.AccentSheen = formatHexRGB(mixRGB(r, g, b, 255, 255, 255, 0.55))
	pal.DarkAccentTop = formatHexRGB(mixRGB(r, g, b, 255, 255, 255, 0.24))
	pal.DarkAccentBottom = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.08))
	return nil
}

func applyBaseOverride(pal *iconPalette, hexColor string) error {
	r, g, b, err := parseHexRGB(hexColor)
	if err != nil {
		return fmt.Errorf("invalid -base %q: %w", hexColor, err)
	}
	pal.BGTop = formatHexRGB(mixRGB(r, g, b, 255, 255, 255, 0.08))
	pal.BGBottom = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.42))
	pal.BGSheen = formatHexRGB(mixRGB(r, g, b, 255, 255, 255, 0.35))
	pal.TileShadow = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.72))
	pal.BookShadow = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.78))
	pal.SpineMark = formatHexRGB(mixRGB(r, g, b, 0, 0, 0, 0.20))
	pal.ICFillLight = fmt.Sprintf("srgb:%.5f,%.5f,%.5f,1.00000", float64(r)/255.0, float64(g)/255.0, float64(b)/255.0)
	dr, dg, db := mixRGB(r, g, b, 0, 0, 0, 0.55)
	pal.ICFillDark = fmt.Sprintf("srgb:%.5f,%.5f,%.5f,1.00000", float64(dr)/255.0, float64(dg)/255.0, float64(db)/255.0)
	return nil
}

func parseHexRGB(s string) (uint8, uint8, uint8, error) {
	s = strings.TrimSpace(strings.TrimPrefix(s, "#"))
	if len(s) != 6 {
		return 0, 0, 0, errors.New("expected #RRGGBB")
	}
	v, err := strconv.ParseUint(s, 16, 32)
	if err != nil {
		return 0, 0, 0, err
	}
	return uint8(v >> 16), uint8((v >> 8) & 0xff), uint8(v & 0xff), nil
}

func mixRGB(r1, g1, b1, r2, g2, b2 uint8, t float64) (uint8, uint8, uint8) {
	lerp := func(a, b uint8) uint8 {
		v := math.Round(float64(a)*(1-t) + float64(b)*t)
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	return lerp(r1, r2), lerp(g1, g2), lerp(b1, b2)
}

func formatHexRGB(r, g, b uint8) string {
	return fmt.Sprintf("#%02X%02X%02X", r, g, b)
}

func applyPaletteTemplate(tmpl string, p iconPalette) (string, error) {
	replacer := strings.NewReplacer(
		"{{BG_TOP}}", p.BGTop,
		"{{BG_BOTTOM}}", p.BGBottom,
		"{{BG_SHEEN}}", p.BGSheen,
		"{{BG_SHEEN_OPACITY}}", p.BGSheenOpacity,
		"{{TILE_SHADOW}}", p.TileShadow,
		"{{BOOK_SHADOW}}", p.BookShadow,
		"{{BOOK1_TOP}}", p.Book1Top,
		"{{BOOK1_BOTTOM}}", p.Book1Bottom,
		"{{BOOK2_TOP}}", p.Book2Top,
		"{{BOOK2_BOTTOM}}", p.Book2Bottom,
		"{{BOOK3_TOP}}", p.Book3Top,
		"{{BOOK3_BOTTOM}}", p.Book3Bottom,
		"{{SPINE_MARK}}", p.SpineMark,
		"{{SHELF_TOP}}", p.ShelfTop,
		"{{SHELF_BOTTOM}}", p.ShelfBottom,
		"{{ACCENT_TOP}}", p.AccentTop,
		"{{ACCENT_BOTTOM}}", p.AccentBottom,
		"{{ACCENT_SHEEN}}", p.AccentSheen,
		"{{DARK_BG_TOP}}", p.DarkBGTop,
		"{{DARK_BG_BOTTOM}}", p.DarkBGBottom,
		"{{DARK_RIM}}", p.DarkRim,
		"{{DARK_BOOK1_TOP}}", p.DarkBook1Top,
		"{{DARK_BOOK1_BOTTOM}}", p.DarkBook1Bottom,
		"{{DARK_BOOK2_TOP}}", p.DarkBook2Top,
		"{{DARK_BOOK2_BOTTOM}}", p.DarkBook2Bottom,
		"{{DARK_BOOK3_TOP}}", p.DarkBook3Top,
		"{{DARK_BOOK3_BOTTOM}}", p.DarkBook3Bottom,
		"{{DARK_ACCENT_TOP}}", p.DarkAccentTop,
		"{{DARK_ACCENT_BOTTOM}}", p.DarkAccentBottom,
	)
	out := replacer.Replace(tmpl)
	if strings.Contains(out, "{{") {
		return "", errors.New("unresolved template placeholder remained in SVG")
	}
	return out, nil
}

func generateAll(opts genOptions) error {
	r, err := detectRasterizer(opts.renderer)
	if err != nil {
		return err
	}

	iconDir := filepath.Join(opts.root, "resources", "icon")
	tmplDir := filepath.Join(iconDir, "templates")
	srcDir := filepath.Join(iconDir, "src")
	conceptDir := filepath.Join(iconDir, "concepts")

	cat, err := loadCatalog(filepath.Join(iconDir, "palette.json"))
	if err != nil {
		return err
	}
	themeName, pal, err := resolvePalette(cat, opts.theme, opts.accentHex, opts.baseHex)
	if err != nil {
		return err
	}

	// 1. Resolve active theme SVG templates into resources/icon/src/.
	srcTemplates := []string{
		"armari.svg",
		"armari-small-macos.svg",
		"armari-flat.svg",
		"armari-small-flat.svg",
		"armari-dark.svg",
		"armari-tinted.svg",
		"layer-bg.svg",
		"layer-arch.svg",
		"layer-accent.svg",
	}
	for _, name := range srcTemplates {
		raw, err := os.ReadFile(filepath.Join(tmplDir, name))
		if err != nil {
			return fmt.Errorf("read template %s: %w", name, err)
		}
		resolved, err := applyPaletteTemplate(string(raw), pal)
		if err != nil {
			return fmt.Errorf("resolve template %s: %w", name, err)
		}
		if err := writeFileAtomic(filepath.Join(srcDir, name), []byte(resolved)); err != nil {
			return fmt.Errorf("write resolved %s: %w", name, err)
		}
	}

	// 2. Render all 4 concept SVGs across every catalog theme so reviewers can
	//    compare neutral graphite alongside candidate accent themes.
	conceptMap := []struct {
		id   string
		tmpl string
	}{
		{id: "concept-a-shelf", tmpl: "concept-a-shelf.svg"},
		{id: "concept-b-catalog", tmpl: "concept-b-catalog.svg"},
		{id: "concept-c-folio", tmpl: "concept-c-folio.svg"},
		{id: "concept-d-monogram", tmpl: "armari.svg"},
	}
	themeKeys := make([]string, 0, len(cat.Themes))
	for k := range cat.Themes {
		themeKeys = append(themeKeys, k)
	}
	sort.Strings(themeKeys)
	for _, c := range conceptMap {
		raw, err := os.ReadFile(filepath.Join(tmplDir, c.tmpl))
		if err != nil {
			return fmt.Errorf("read concept template %s: %w", c.tmpl, err)
		}
		// Write default concept file using active theme, plus per-theme files.
		defaultOut, err := applyPaletteTemplate(string(raw), pal)
		if err != nil {
			return fmt.Errorf("resolve concept %s: %w", c.id, err)
		}
		if err := writeFileAtomic(filepath.Join(conceptDir, c.id+".svg"), []byte(defaultOut)); err != nil {
			return fmt.Errorf("write concept %s: %w", c.id, err)
		}
		for _, tk := range themeKeys {
			tOut, err := applyPaletteTemplate(string(raw), cat.Themes[tk])
			if err != nil {
				return fmt.Errorf("resolve concept %s (%s): %w", c.id, tk, err)
			}
			if err := writeFileAtomic(filepath.Join(conceptDir, fmt.Sprintf("%s-%s.svg", c.id, tk)), []byte(tOut)); err != nil {
				return fmt.Errorf("write concept %s (%s): %w", c.id, tk, err)
			}
		}
	}

	masterSVG := filepath.Join(srcDir, "armari.svg")
	smallMacSVG := filepath.Join(srcDir, "armari-small-macos.svg")
	flatSVG := filepath.Join(srcDir, "armari-flat.svg")
	smallFlatSVG := filepath.Join(srcDir, "armari-small-flat.svg")
	layerArchSVG := filepath.Join(srcDir, "layer-arch.svg")
	layerAccentSVG := filepath.Join(srcDir, "layer-accent.svg")

	tmpDir, err := os.MkdirTemp("", "armari-gen-icons-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	cache := make(map[string][]byte)
	renderCached := func(svgPath string, size int) ([]byte, error) {
		key := fmt.Sprintf("%s@%d", svgPath, size)
		if data, ok := cache[key]; ok {
			return data, nil
		}
		outPath := filepath.Join(tmpDir, fmt.Sprintf("%s-%d.png", strings.TrimSuffix(filepath.Base(svgPath), ".svg"), size))
		if err := r.render(svgPath, outPath, size); err != nil {
			return nil, fmt.Errorf("render %s at %dx%d via %s: %w", filepath.Base(svgPath), size, size, r.name, err)
		}
		data, err := os.ReadFile(outPath)
		if err != nil {
			return nil, fmt.Errorf("read rendered png %s: %w", outPath, err)
		}
		if err := verifyPNGSquare(data, size); err != nil {
			return nil, fmt.Errorf("verify rendered png %s: %w", outPath, err)
		}
		cache[key] = data
		return data, nil
	}

	// 3. Master resources/icon.png (1024x1024) used by mygo across platforms.
	master1024, err := renderCached(masterSVG, 1024)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(opts.root, "resources", "icon.png"), master1024); err != nil {
		return fmt.Errorf("write resources/icon.png: %w", err)
	}

	// 4. macOS multi-size ICNS (using optically simplified small master for 32/64px).
	icnsFrames := make([]icnsFrame, 0, len(icnsEntries))
	for _, entry := range icnsEntries {
		svg := masterSVG
		if entry.small {
			svg = smallMacSVG
		}
		data, err := renderCached(svg, entry.size)
		if err != nil {
			return err
		}
		icnsFrames = append(icnsFrames, icnsFrame{chunk: entry.chunk, png: data})
	}
	icnsBytes, err := encodeICNS(icnsFrames)
	if err != nil {
		return fmt.Errorf("encode icns: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(iconDir, "armari.icns"), icnsBytes); err != nil {
		return fmt.Errorf("write armari.icns: %w", err)
	}

	// 5. Windows multi-size ICO (16..256, optical small master for <=32px).
	icoFrames := make([]icoFrame, 0, len(windowsSizes))
	for _, size := range windowsSizes {
		svg := flatSVG
		if size <= 32 {
			svg = smallFlatSVG
		}
		data, err := renderCached(svg, size)
		if err != nil {
			return err
		}
		icoFrames = append(icoFrames, icoFrame{size: size, png: data})
	}
	icoBytes, err := encodeICO(icoFrames)
	if err != nil {
		return fmt.Errorf("encode ico: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(iconDir, "armari.ico"), icoBytes); err != nil {
		return fmt.Errorf("write armari.ico: %w", err)
	}

	// 6. Linux freedesktop hicolor theme tree (16..512 PNG + scalable SVG).
	for _, size := range linuxHicolorSizes {
		svg := flatSVG
		if size <= 32 {
			svg = smallFlatSVG
		}
		data, err := renderCached(svg, size)
		if err != nil {
			return err
		}
		target := filepath.Join(iconDir, "hicolor", fmt.Sprintf("%dx%d", size, size), "apps", "armari.png")
		if err := writeFileAtomic(target, data); err != nil {
			return fmt.Errorf("write linux hicolor %dx%d: %w", size, size, err)
		}
	}
	flatBytes, err := os.ReadFile(flatSVG)
	if err != nil {
		return fmt.Errorf("read flat svg: %w", err)
	}
	scalablePath := filepath.Join(iconDir, "hicolor", "scalable", "apps", "armari.svg")
	if err := writeFileAtomic(scalablePath, flatBytes); err != nil {
		return fmt.Errorf("write linux scalable svg: %w", err)
	}

	// 7. macOS 26 Icon Composer layered bundle (resources/icon/armari.icon/).
	arch1024, err := renderCached(layerArchSVG, 1024)
	if err != nil {
		return err
	}
	accent1024, err := renderCached(layerAccentSVG, 1024)
	if err != nil {
		return err
	}
	bundleDir := filepath.Join(iconDir, "armari.icon")
	if err := writeFileAtomic(filepath.Join(bundleDir, "Assets", "arch.png"), arch1024); err != nil {
		return fmt.Errorf("write armari.icon arch layer: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(bundleDir, "Assets", "accent.png"), accent1024); err != nil {
		return fmt.Errorf("write armari.icon accent layer: %w", err)
	}
	iconJSON, err := buildIconComposerJSON(pal)
	if err != nil {
		return fmt.Errorf("marshal armari.icon/icon.json: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(bundleDir, "icon.json"), iconJSON); err != nil {
		return fmt.Errorf("write armari.icon/icon.json: %w", err)
	}

	fmt.Printf("gen-icons: generated all icon assets (theme=%s, renderer=%s)\n", themeName, r.name)
	return nil
}

func detectRasterizer(preferred string) (rasterizer, error) {
	candidates := []string{"resvg", "rsvg-convert", "magick"}
	if preferred != "" {
		candidates = []string{preferred}
	}
	for _, name := range candidates {
		if path, err := exec.LookPath(name); err == nil {
			return rasterizer{name: name, path: path}, nil
		}
	}
	return rasterizer{}, errors.New("no SVG rasterizer found on PATH; install resvg, rsvg-convert, or ImageMagick 7 (magick)")
}

func (r rasterizer) render(svgPath, pngPath string, size int) error {
	dim := strconv.Itoa(size)
	var cmd *exec.Cmd
	switch r.name {
	case "resvg":
		cmd = exec.Command(r.path, "--width", dim, "--height", dim, svgPath, pngPath)
	case "rsvg-convert":
		cmd = exec.Command(r.path, "-w", dim, "-h", dim, "-o", pngPath, svgPath)
	case "magick":
		density := "144"
		if size <= 64 {
			density = "72"
		}
		cmd = exec.Command(
			r.path,
			"-background", "none",
			"-density", density,
			svgPath,
			"-filter", "Lanczos",
			"-resize", fmt.Sprintf("%dx%d!", size, size),
			"PNG32:"+pngPath,
		)
	default:
		return fmt.Errorf("unsupported rasterizer %q", r.name)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s failed: %w\n%s", r.name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

type icnsFrame struct {
	chunk string
	png   []byte
}

// encodeICNS packs PNG payloads into an Apple ICNS container.
func encodeICNS(frames []icnsFrame) ([]byte, error) {
	if len(frames) == 0 {
		return nil, errors.New("no ICNS frames provided")
	}
	var body bytes.Buffer
	for _, f := range frames {
		if len(f.chunk) != 4 {
			return nil, fmt.Errorf("invalid ICNS chunk type %q", f.chunk)
		}
		if len(f.png) == 0 {
			return nil, fmt.Errorf("empty payload for ICNS chunk %q", f.chunk)
		}
		body.WriteString(f.chunk)
		if err := binary.Write(&body, binary.BigEndian, uint32(len(f.png)+8)); err != nil {
			return nil, fmt.Errorf("write chunk length: %w", err)
		}
		body.Write(f.png)
	}
	var out bytes.Buffer
	out.WriteString("icns")
	if err := binary.Write(&out, binary.BigEndian, uint32(body.Len()+8)); err != nil {
		return nil, fmt.Errorf("write icns header length: %w", err)
	}
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

type icoFrame struct {
	size int
	png  []byte
}

// encodeICO packs PNG payloads into a Windows ICO container.
func encodeICO(frames []icoFrame) ([]byte, error) {
	if len(frames) == 0 {
		return nil, errors.New("no ICO frames provided")
	}
	var out bytes.Buffer
	if err := binary.Write(&out, binary.LittleEndian, [3]uint16{0, 1, uint16(len(frames))}); err != nil {
		return nil, fmt.Errorf("write ico header: %w", err)
	}
	offset := uint32(6 + 16*len(frames))
	for _, f := range frames {
		if f.size <= 0 || f.size > 256 {
			return nil, fmt.Errorf("invalid ICO frame size %d", f.size)
		}
		if len(f.png) == 0 {
			return nil, fmt.Errorf("empty ICO frame payload for %dx%d", f.size, f.size)
		}
		dim := byte(f.size)
		if f.size == 256 {
			dim = 0
		}
		out.Write([]byte{dim, dim, 0, 0})
		if err := binary.Write(&out, binary.LittleEndian, [2]uint16{1, 32}); err != nil {
			return nil, fmt.Errorf("write ico planes/bpp: %w", err)
		}
		if err := binary.Write(&out, binary.LittleEndian, [2]uint32{uint32(len(f.png)), offset}); err != nil {
			return nil, fmt.Errorf("write ico size/offset: %w", err)
		}
		offset += uint32(len(f.png))
	}
	for _, f := range frames {
		out.Write(f.png)
	}
	return out.Bytes(), nil
}

func buildIconComposerJSON(pal iconPalette) ([]byte, error) {
	doc := map[string]any{
		"fill": map[string]any{
			"automatic-gradient": pal.ICFillLight,
		},
		"fill-specializations": []map[string]any{
			{
				"appearance": "dark",
				"value": map[string]any{
					"automatic-gradient": pal.ICFillDark,
				},
			},
		},
		"groups": []map[string]any{
			{
				"layers": []map[string]any{
					{
						"image-name": "accent.png",
						"name":       "accent",
						"glass":      true,
					},
					{
						"image-name": "arch.png",
						"name":       "arch",
						"glass":      true,
					},
				},
				"shadow": map[string]any{
					"kind":    "neutral",
					"opacity": 0.42,
				},
				"translucency": map[string]any{
					"enabled": true,
					"value":   0.30,
				},
			},
		},
		"supported-platforms": map[string]any{
			"squares": "shared",
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func verifyPNGSquare(data []byte, wantSize int) error {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("decode image config: %w", err)
	}
	if format != "png" {
		return fmt.Errorf("expected png format, got %q", format)
	}
	if cfg.Width != wantSize || cfg.Height != wantSize {
		return fmt.Errorf("expected %dx%d, got %dx%d", wantSize, wantSize, cfg.Width, cfg.Height)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return fmt.Errorf("decode png body: %w", err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}
