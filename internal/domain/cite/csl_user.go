package cite

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/signalridge/citeproc-go"
)

// MaxCSLStyleBytes bounds the size of a user CSL file. The largest official
// styles are about 250 KiB.
const MaxCSLStyleBytes = 2 << 20

// Errors returned by UserStyles.
var (
	ErrInvalidCSLStyle  = errors.New("not a usable CSL style")
	ErrCSLStyleNotFound = errors.New("citation style not found")
	ErrCSLStyleBundled  = errors.New("the style is already included")
)

var cslStyleFileRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// UserStyles serves the .csl files a user added to one directory, next to the
// bundled styles. A style's ID is its file name without the extension.
type UserStyles struct {
	dir string

	mu     sync.Mutex
	parsed map[string]userStyle
}

type userStyle struct {
	modTime time.Time
	size    int64
	style   *citeproc.Style
	err     error
}

// NewUserStyles returns the styles stored in dir, which need not exist yet.
func NewUserStyles(dir string) *UserStyles {
	return &UserStyles{dir: dir, parsed: make(map[string]userStyle)}
}

// List returns the usable user styles ordered by title. Files that do not parse
// are left out.
func (u *UserStyles) List() []CSLStyleInfo {
	if u == nil {
		return nil
	}
	entries, err := os.ReadDir(u.dir)
	if err != nil {
		return nil
	}
	var out []CSLStyleInfo
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".csl")
		if !ok || !cslStyleFileRe.MatchString(id) || NormalizeCSLStyleID(id) != "" {
			continue
		}
		if st, err := u.load(id); err == nil {
			out = append(out, cslStyleInfo(id, st, ""))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Resolve returns the ID of the bundled or user style named by raw, or "".
func (u *UserStyles) Resolve(raw string) string {
	if id := NormalizeCSLStyleID(raw); id != "" {
		return id
	}
	if u == nil {
		return ""
	}
	id := strings.ToLower(strings.TrimSpace(raw))
	if !cslStyleFileRe.MatchString(id) {
		return ""
	}
	if _, err := u.load(id); err != nil {
		return ""
	}
	return id
}

// Add validates the CSL file at src and copies it into the style directory,
// replacing an earlier copy of the same style.
func (u *UserStyles) Add(src string) (CSLStyleInfo, error) {
	raw, err := readStyleFile(src)
	if err != nil {
		return CSLStyleInfo{}, err
	}
	st, err := parseUserStyle(raw)
	if err != nil {
		return CSLStyleInfo{}, err
	}
	// Official styles name themselves "http://www.zotero.org/styles/<id>"; other
	// files fall back to their own name.
	id := strings.ToLower(path.Base(strings.TrimSpace(st.Info.ID)))
	if !cslStyleFileRe.MatchString(id) {
		id = strings.ToLower(strings.TrimSuffix(filepath.Base(src), filepath.Ext(src)))
		id = strings.Join(strings.Fields(id), "-")
	}
	if !cslStyleFileRe.MatchString(id) {
		return CSLStyleInfo{}, fmt.Errorf("%w: rename the file to letters, digits and hyphens", ErrInvalidCSLStyle)
	}
	if NormalizeCSLStyleID(id) != "" {
		return CSLStyleInfo{}, fmt.Errorf("%w: %s", ErrCSLStyleBundled, id)
	}
	if err := os.MkdirAll(u.dir, 0o755); err != nil {
		return CSLStyleInfo{}, fmt.Errorf("create style directory: %w", err)
	}
	tmp, err := os.CreateTemp(u.dir, "."+id+"-*")
	if err != nil {
		return CSLStyleInfo{}, fmt.Errorf("store style: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(raw)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), u.file(id))
	}
	if err != nil {
		return CSLStyleInfo{}, fmt.Errorf("store style: %w", err)
	}
	u.mu.Lock()
	delete(u.parsed, id)
	u.mu.Unlock()
	return cslStyleInfo(id, st, ""), nil
}

// Remove deletes a user style.
func (u *UserStyles) Remove(id string) error {
	id = strings.ToLower(strings.TrimSpace(id))
	if NormalizeCSLStyleID(id) != "" {
		return fmt.Errorf("%w and cannot be removed: %s", ErrCSLStyleBundled, id)
	}
	if !cslStyleFileRe.MatchString(id) {
		return ErrCSLStyleNotFound
	}
	if err := os.Remove(u.file(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return ErrCSLStyleNotFound
		}
		return fmt.Errorf("remove style: %w", err)
	}
	u.mu.Lock()
	delete(u.parsed, id)
	u.mu.Unlock()
	return nil
}

func (u *UserStyles) file(id string) string { return filepath.Join(u.dir, id+".csl") }

// load returns the parsed style, reading the file again only after it changed.
func (u *UserStyles) load(id string) (*citeproc.Style, error) {
	fi, err := os.Stat(u.file(id))
	if err != nil {
		return nil, ErrCSLStyleNotFound
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if c, ok := u.parsed[id]; ok && c.modTime.Equal(fi.ModTime()) && c.size == fi.Size() {
		return c.style, c.err
	}
	c := userStyle{modTime: fi.ModTime(), size: fi.Size()}
	raw, err := readStyleFile(u.file(id))
	if err != nil {
		return nil, err
	}
	c.style, c.err = parseUserStyle(raw)
	u.parsed[id] = c
	return c.style, c.err
}

func readStyleFile(name string) ([]byte, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return nil, fmt.Errorf("read style: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() > MaxCSLStyleBytes {
		return nil, fmt.Errorf("%w: the file is too large", ErrInvalidCSLStyle)
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("read style: %w", err)
	}
	return raw, nil
}

func parseUserStyle(raw []byte) (*citeproc.Style, error) {
	st, err := citeproc.ParseStyle(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCSLStyle, err)
	}
	if st.DependentParent != "" {
		return nil, fmt.Errorf("%w: it only refers to %q; add that style instead", ErrInvalidCSLStyle, path.Base(st.DependentParent))
	}
	if strings.TrimSpace(st.Info.Title) == "" {
		return nil, fmt.Errorf("%w: it has no title", ErrInvalidCSLStyle)
	}
	// A dry run catches styles the engine parses but cannot render.
	sample := []Entry{{ID: "sample", Type: TypeArticle, Title: "Title", Year: 2020, Creators: []Creator{{Family: "Doe", Given: "Jane", Role: "author"}}}}
	if _, err := formatWithCiteproc(st, "sample", "", sample, CSLFormatOptions{Mode: CSLModeCitation}); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidCSLStyle, err)
	}
	return st, nil
}

// Format implements CSLEngine for bundled and user styles.
func (u *UserStyles) Format(style, locale string, items []Entry, opts CSLFormatOptions) (CSLFormatResult, error) {
	if NormalizeCSLStyleID(style) != "" {
		return DefaultCSLEngine().Format(style, locale, items, opts)
	}
	id := u.Resolve(style)
	if id == "" {
		return CSLFormatResult{}, fmt.Errorf("%w: %q", ErrCSLStyleNotFound, style)
	}
	st, err := u.load(id)
	if err != nil {
		return CSLFormatResult{}, err
	}
	return formatWithCiteproc(st, id, locale, items, opts)
}
