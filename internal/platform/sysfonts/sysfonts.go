package sysfonts

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

// PDFium FXFONT_* CJK charset constants used by FPDF_SYSFONTINFO::MapFont.
const (
	CharsetShiftJIS    = 128
	CharsetHangeul     = 129
	CharsetGB2312      = 134
	CharsetChineseBig5 = 136
)

const defaultMaxWalkDepth = 4

// FontEntry describes a discovered OS fallback font served to the PDFium WASM worker.
type FontEntry struct {
	ID          string `json:"id"`
	Family      string `json:"family"`
	Charset     int    `json:"charset"`
	CharsetName string `json:"charsetName"`
	Format      string `json:"format"`
	Size        int64  `json:"size"`
	URL         string `json:"url"`
}

// Manifest describes discovered OS CJK fallback fonts and any missing required charsets.
type Manifest struct {
	Available       bool        `json:"available"`
	Fonts           []FontEntry `json:"fonts"`
	MissingCharsets []string    `json:"missingCharsets"`
}

// Config configures system font discovery.
type Config struct {
	// Dirs overrides the OS system font directories to scan (intended for tests).
	Dirs []string
}

type charsetSpec struct {
	charset     int
	charsetName string
	required    bool
	candidates  []string
}

type discoveredFont struct {
	entry FontEntry
	path  string
}

var defaultSpecs = []charsetSpec{
	{
		charset:     CharsetGB2312,
		charsetName: "gb2312",
		required:    true,
		candidates: []string{
			"PingFang.ttc",
			"Hiragino Sans GB.ttc",
			"NotoSansCJKsc-Regular.otf",
			"NotoSansSC-Regular.otf",
			"NotoSansSC-Regular.ttf",
			"NotoSansCJK-Regular.ttc",
			"SourceHanSansSC-Regular.otf",
			"msyh.ttc",
			"msyh.ttf",
			"simsun.ttc",
			"simhei.ttf",
			"Songti.ttc",
			"STHeiti Light.ttc",
			"STHeiti Medium.ttc",
			"wqy-microhei.ttc",
			"wqy-zenhei.ttc",
			"Arial Unicode.ttf",
		},
	},
	{
		charset:     CharsetChineseBig5,
		charsetName: "chinesebig5",
		required:    false,
		candidates: []string{
			"PingFang.ttc",
			"Hiragino Sans GB.ttc",
			"NotoSansCJKtc-Regular.otf",
			"NotoSansTC-Regular.otf",
			"NotoSansTC-Regular.ttf",
			"NotoSansCJK-Regular.ttc",
			"SourceHanSansTC-Regular.otf",
			"msjh.ttc",
			"msjh.ttf",
			"mingliu.ttc",
			"Songti.ttc",
			"STHeiti Light.ttc",
			"Arial Unicode.ttf",
		},
	},
	{
		charset:     CharsetShiftJIS,
		charsetName: "shiftjis",
		required:    true,
		candidates: []string{
			"ヒラギノ角ゴシック W3.ttc",
			"Hiragino Kaku Gothic ProN W3.ttc",
			"ヒラギノ明朝 ProN.ttc",
			"Hiragino Mincho ProN.ttc",
			"NotoSansCJKjp-Regular.otf",
			"NotoSansJP-Regular.otf",
			"NotoSansJP-Regular.ttf",
			"NotoSansCJK-Regular.ttc",
			"SourceHanSansJP-Regular.otf",
			"YuGothR.ttc",
			"YuGothM.ttc",
			"meiryo.ttc",
			"msgothic.ttc",
			"msmincho.ttc",
			"ipag.ttf",
			"TakaoPGothic.ttf",
			"Hiragino Sans GB.ttc",
			"Arial Unicode.ttf",
		},
	},
	{
		charset:     CharsetHangeul,
		charsetName: "hangeul",
		required:    false,
		candidates: []string{
			"AppleSDGothicNeo.ttc",
			"NotoSansCJKkr-Regular.otf",
			"NotoSansKR-Regular.otf",
			"NotoSansKR-Regular.ttf",
			"NotoSansCJK-Regular.ttc",
			"SourceHanSansKR-Regular.otf",
			"malgun.ttf",
			"gulim.ttc",
			"batang.ttc",
			"Arial Unicode.ttf",
		},
	},
}

// DefaultDirs returns the OS system font directories for targetOS.
func DefaultDirs(targetOS string) []string {
	if targetOS == "" {
		targetOS = runtime.GOOS
	}
	home, _ := os.UserHomeDir()
	switch targetOS {
	case "darwin":
		dirs := []string{
			"/System/Library/Fonts",
			"/System/Library/Fonts/Supplemental",
			"/Library/Fonts",
		}
		if home != "" {
			dirs = append(dirs, filepath.Join(home, "Library", "Fonts"))
		}
		return dirs
	case "windows":
		winDir := strings.TrimSpace(os.Getenv("WINDIR"))
		if winDir == "" {
			winDir = `C:\Windows`
		}
		dirs := []string{filepath.Join(winDir, "Fonts")}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			dirs = append(dirs, filepath.Join(localAppData, "Microsoft", "Windows", "Fonts"))
		}
		return dirs
	default:
		dirs := []string{
			"/usr/share/fonts",
			"/usr/local/share/fonts",
		}
		if home != "" {
			dirs = append(dirs,
				filepath.Join(home, ".local", "share", "fonts"),
				filepath.Join(home, ".fonts"),
			)
		}
		return dirs
	}
}

type discoveredSet struct {
	manifest Manifest
	byID     map[string]discoveredFont
}

func normalizeCandidateKey(name string) string {
	return strings.ToLower(norm.NFC.String(name))
}

func canonicalFontID(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		cleaned = resolved
	}
	normalized := norm.NFC.String(cleaned)
	sum := sha256.Sum256([]byte(normalized))
	return "font-" + hex.EncodeToString(sum[:8])
}

func discover(cfg Config) discoveredSet {
	dirs := cfg.Dirs
	if len(dirs) == 0 {
		dirs = DefaultDirs(runtime.GOOS)
	}

	type fileCandidate struct {
		path   string
		format string
		size   int64
	}
	indexed := make(map[string]fileCandidate)

	for _, root := range dirs {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		cleanRoot := filepath.Clean(root)
		_ = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			rel, relErr := filepath.Rel(cleanRoot, path)
			if relErr != nil {
				return nil
			}
			depth := 0
			if rel != "." {
				depth = strings.Count(rel, string(filepath.Separator)) + 1
			}
			if d.IsDir() {
				if depth > defaultMaxWalkDepth {
					return filepath.SkipDir
				}
				return nil
			}
			ext := strings.ToLower(filepath.Ext(d.Name()))
			if ext != ".ttf" && ext != ".otf" && ext != ".ttc" {
				return nil
			}
			key := normalizeCandidateKey(d.Name())
			if _, exists := indexed[key]; exists {
				return nil
			}
			st, statErr := os.Stat(path)
			if statErr != nil || !st.Mode().IsRegular() || st.Size() < 12 {
				return nil
			}
			format, ok := inspectFontHeader(path)
			if !ok {
				return nil
			}
			indexed[key] = fileCandidate{
				path:   path,
				format: format,
				size:   st.Size(),
			}
			return nil
		})
	}

	fonts := make([]FontEntry, 0, len(defaultSpecs))
	byID := make(map[string]discoveredFont, len(defaultSpecs))
	missing := make([]string, 0)

	for _, spec := range defaultSpecs {
		var matched *fileCandidate
		var matchedName string
		for _, cand := range spec.candidates {
			if fc, ok := indexed[normalizeCandidateKey(cand)]; ok {
				fcCopy := fc
				matched = &fcCopy
				matchedName = cand
				break
			}
		}
		if matched == nil {
			if spec.required {
				missing = append(missing, spec.charsetName)
			}
			continue
		}

		// Share the same id/url when multiple charsets resolve to the same physical file.
		fontID := canonicalFontID(matched.path)
		family := strings.TrimSuffix(norm.NFC.String(matchedName), filepath.Ext(matchedName))
		entry := FontEntry{
			ID:          fontID,
			Family:      family,
			Charset:     spec.charset,
			CharsetName: spec.charsetName,
			Format:      matched.format,
			Size:        matched.size,
			URL:         "/" + fontID,
		}
		fonts = append(fonts, entry)
		if _, exists := byID[fontID]; !exists {
			byID[fontID] = discoveredFont{entry: entry, path: matched.path}
		}
	}

	return discoveredSet{
		manifest: Manifest{
			Available:       len(missing) == 0 && len(fonts) > 0,
			Fonts:           fonts,
			MissingCharsets: missing,
		},
		byID: byID,
	}
}

func inspectFontHeader(path string) (string, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()

	var hdr [4]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return "", false
	}
	tag := string(hdr[:])
	switch tag {
	case "OTTO":
		return "otf", true
	case "ttcf":
		return "ttc", true
	case "true":
		return "ttf", true
	}
	if binary.BigEndian.Uint32(hdr[:]) == 0x00010000 {
		return "ttf", true
	}
	return "", false
}

// Handler serves discovered OS fallback fonts over HTTP or custom URL schemes.
type Handler struct {
	cfg  Config
	once sync.Once
	set  discoveredSet
}

// NewHandler creates an http.Handler serving /manifest and /<font_id> from OS system font directories.
func NewHandler(cfg Config) *Handler {
	return &Handler{cfg: cfg}
}

func (h *Handler) ensureDiscovered() discoveredSet {
	h.once.Do(func() {
		h.set = discover(h.cfg)
	})
	return h.set
}

// Manifest returns the discovered font manifest.
func (h *Handler) Manifest() Manifest {
	return h.ensureDiscovered().manifest
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	target := strings.TrimPrefix(r.URL.Path, "/")
	if target == "" || strings.ContainsAny(target, "/\\") || target == "." || target == ".." || strings.ContainsRune(target, 0) {
		http.NotFound(w, r)
		return
	}

	set := h.ensureDiscovered()
	if target == "manifest" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		payload, err := json.Marshal(set.manifest)
		if err != nil {
			http.Error(w, "marshal font manifest", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
		return
	}

	font, ok := set.byID[target]
	if !ok {
		http.NotFound(w, r)
		return
	}

	f, err := os.Open(font.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", fontContentType(font.entry.Format))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	modTime := st.ModTime()
	if modTime.IsZero() {
		modTime = time.Unix(0, 0)
	}
	http.ServeContent(w, r, filepath.Base(font.path), modTime, f)
}

func fontContentType(format string) string {
	switch format {
	case "otf":
		return "font/otf"
	case "ttc":
		return "font/collection"
	default:
		return "font/ttf"
	}
}
