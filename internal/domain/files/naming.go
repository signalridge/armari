package files

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/pathutil"
)

const (
	// DefaultTemplate is the default managed attachment naming pattern (spec.md §5.4).
	DefaultTemplate = "{author}{year}-{title}"

	// MaxFilenameBytes is the maximum UTF-8 byte length of a managed attachment filename (spec.md §5.4).
	MaxFilenameBytes = pathutil.MaxFilenameBytes

	defaultTitleWords = 5
	fallbackStem      = "untitled"
)

var (
	// ErrInvalidPaperID indicates a paper ID cannot safely be used as a directory component.
	ErrInvalidPaperID = errors.New("files: invalid paper ID")

	// allocMu serializes candidate path collision checks and atomic placement in a directory.
	allocMu sync.Mutex
)

// NameMeta holds the metadata fields used to name a managed attachment file.
type NameMeta struct {
	Creators []model.Creator
	Year     *int
	Title    string
	Fallback string // optional fallback stem (e.g. original filename stem) when metadata is empty
}

// NameMetaFromPaper constructs NameMeta from a model.Paper.
func NameMetaFromPaper(p model.Paper) NameMeta {
	return NameMeta{
		Creators: p.Creators,
		Year:     p.Year,
		Title:    p.Title,
	}
}

// PaperShard returns the 2-hex-char directory shard from the end of paperID.
func PaperShard(paperID string) string {
	return pathutil.PaperShard(paperID)
}

// ValidatePaperID ensures paperID is a safe single path segment.
func ValidatePaperID(paperID string) error {
	if paperID == "" || paperID == "." || paperID == ".." {
		return ErrInvalidPaperID
	}
	if strings.ContainsAny(paperID, "/\\\x00") || strings.Contains(paperID, "..") {
		return ErrInvalidPaperID
	}
	for _, r := range paperID {
		if r < 0x20 || r == 0x7f {
			return ErrInvalidPaperID
		}
	}
	return nil
}

// PaperDirRel returns the library-relative slash path "papers/<shard>/<paper_id>".
func PaperDirRel(paperID string) (string, error) {
	if err := ValidatePaperID(paperID); err != nil {
		return "", err
	}
	return path.Join("papers", PaperShard(paperID), paperID), nil
}

// FormatFilename formats a safe, cross-platform filename (<= MaxFilenameBytes UTF-8 bytes)
// using template (defaulting to DefaultTemplate) and extension ext (e.g. ".pdf").
func FormatFilename(meta NameMeta, template, ext string) string {
	if strings.TrimSpace(template) == "" {
		template = DefaultTemplate
	}
	ext = pathutil.SanitizeExtension(ext)

	author := pathutil.SanitizeStem(firstAuthorFamily(meta.Creators))
	year := ""
	if meta.Year != nil && *meta.Year > 0 {
		year = strconv.Itoa(*meta.Year)
	}
	title := titlePreview(meta.Title, defaultTitleWords)

	replacer := strings.NewReplacer(
		"{author}", author,
		"{first_author}", author,
		"{year}", year,
		"{title}", title,
		"{title_words}", title,
	)
	stem := pathutil.SanitizeStem(replacer.Replace(template))
	if stem == "" {
		stem = pathutil.SanitizeStem(meta.Fallback)
	}
	if stem == "" {
		stem = fallbackStem
	}

	return pathutil.BuildBoundedFilename(stem, "", ext, MaxFilenameBytes)
}

// SanitizeFilename sanitizes an arbitrary filename (with or without extension)
// for macOS, Linux, and Windows, enforcing Windows reserved-name rules and
// truncating UTF-8 rune-safely to maxBytes (default MaxFilenameBytes if <= 0).
func SanitizeFilename(name string, maxBytes int) string {
	return pathutil.SanitizeFilename(name, maxBytes)
}

func firstAuthorFamily(creators []model.Creator) string {
	for _, role := range []string{"author", "editor", "translator", ""} {
		for _, c := range creators {
			if role != "" && c.Role != role {
				continue
			}
			if f := strings.TrimSpace(c.Family); f != "" {
				return f
			}
			if l := strings.TrimSpace(c.Literal); l != "" {
				return l
			}
			if g := strings.TrimSpace(c.Given); g != "" {
				return g
			}
		}
	}
	return ""
}

func titlePreview(title string, maxWords int) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	for _, r := range title {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			cur.WriteRune(r)
		} else {
			flush()
			if len(words) >= maxWords {
				break
			}
		}
	}
	if len(words) < maxWords {
		flush()
	}
	if len(words) > maxWords {
		words = words[:maxWords]
	}
	return strings.Join(words, "-")
}

// allocateManagedPathLocked finds a collision-free relative and absolute path in
// papers/<shard>/<paperID>/ (appending -2, -3, ... while keeping <= MaxFilenameBytes).
// Caller must hold allocMu.
func allocateManagedPathLocked(libDir, paperID, desiredFilename, selfRel string) (relPath, absPath string, err error) {
	dirRel, err := PaperDirRel(paperID)
	if err != nil {
		return "", "", err
	}
	dirAbs := filepath.Join(libDir, filepath.FromSlash(dirRel))
	if err := os.MkdirAll(dirAbs, 0o755); err != nil {
		return "", "", fmt.Errorf("files: create paper directory: %w", err)
	}

	// Read existing filenames in dirAbs to detect collisions case-insensitively
	// (prevents Foo.pdf / foo.pdf collisions across macOS, Windows, and Linux).
	entries, err := os.ReadDir(dirAbs)
	if err != nil {
		return "", "", fmt.Errorf("files: read paper directory: %w", err)
	}
	existing := make(map[string]bool, len(entries))
	selfBase := ""
	if selfRel != "" && path.Dir(selfRel) == dirRel {
		selfBase = path.Base(selfRel)
	}
	for _, e := range entries {
		name := e.Name()
		if selfBase != "" && name == selfBase {
			continue
		}
		existing[strings.ToLower(name)] = true
		// A staged-but-unpublished file reserves its final name.
		if strings.HasSuffix(name, PendingSuffix) {
			existing[strings.ToLower(strings.TrimSuffix(name, PendingSuffix))] = true
		}
	}

	ext := pathutil.SanitizeExtension(path.Ext(desiredFilename))
	rawStem := strings.TrimSuffix(desiredFilename, path.Ext(desiredFilename))
	stem := pathutil.SanitizeStem(rawStem)
	if stem == "" {
		stem = fallbackStem
	}

	for n := 1; ; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		candName := pathutil.BuildBoundedFilename(stem, suffix, ext, MaxFilenameBytes)
		if !existing[strings.ToLower(candName)] {
			candAbs := filepath.Join(dirAbs, candName)
			// Double-check with Stat on disk.
			if _, statErr := os.Stat(candAbs); errors.Is(statErr, os.ErrNotExist) || (selfBase != "" && strings.EqualFold(candName, selfBase)) {
				return path.Join(dirRel, candName), candAbs, nil
			} else if statErr != nil {
				return "", "", fmt.Errorf("files: stat candidate %q: %w", candAbs, statErr)
			}
		}
	}
}
