// Package pathutil provides cross-platform path confinement, filename
// sanitization, UTF-8 byte truncation, paper sharding, and root-scoped file
// verification helpers shared across platform, domain, and app packages.
package pathutil

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// MaxFilenameBytes is the default maximum UTF-8 byte length for managed and
// backup attachment filenames across macOS, Linux, and Windows.
const MaxFilenameBytes = 120

const fallbackStem = "untitled"

// CanonicalPathWithAncestors resolves symlinks for the deepest existing
// ancestor of targetPath and reattaches any non-existent trailing segments.
func CanonicalPathWithAncestors(targetPath string) (string, error) {
	absPath, err := filepath.Abs(targetPath)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(absPath)
	var tail []string
	for {
		if _, lerr := os.Lstat(cur); lerr == nil {
			resolved, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil {
				return "", rerr
			}
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// IsWithinCanonicalDir reports whether targetPath resolves to dir or a path
// strictly inside dir after resolving symlinks on existing ancestors.
func IsWithinCanonicalDir(targetPath, dir string) (bool, error) {
	if strings.TrimSpace(dir) == "" {
		return false, nil
	}
	canonTarget, err := CanonicalPathWithAncestors(targetPath)
	if err != nil {
		return false, err
	}
	canonDir, err := CanonicalPathWithAncestors(dir)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(canonDir, canonTarget)
	if err != nil {
		return false, err
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}

// TruncateUTF8 truncates s to at most maxBytes bytes without splitting a
// multi-byte UTF-8 rune. Returns "" when maxBytes <= 0.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// PaperShard returns the 2-hex-char directory shard taken from the last two
// hexadecimal characters of paperID, zero-padded to two characters when fewer
// than two hex digits exist.
func PaperShard(paperID string) string {
	var hexChars [2]byte
	found := 0
	for i := len(paperID) - 1; i >= 0 && found < 2; i-- {
		c := paperID[i]
		switch {
		case c >= '0' && c <= '9':
			hexChars[1-found] = c
			found++
		case c >= 'a' && c <= 'f':
			hexChars[1-found] = c
			found++
		case c >= 'A' && c <= 'F':
			hexChars[1-found] = c + ('a' - 'A')
			found++
		}
	}
	if found == 2 {
		return string(hexChars[:])
	}
	if found == 1 {
		return "0" + string(hexChars[1])
	}
	return "00"
}

// SanitizeFilename sanitizes an arbitrary filename (with or without extension)
// for macOS, Linux, and Windows, stripping control characters, enforcing
// Windows reserved-name rules, and truncating UTF-8 rune-safely to maxBytes
// (defaulting to MaxFilenameBytes when maxBytes <= 0).
func SanitizeFilename(name string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxFilenameBytes
	}
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, "\\", "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	ext := SanitizeExtension(path.Ext(name))
	rawStem := strings.TrimSuffix(name, path.Ext(name))
	stem := SanitizeStem(rawStem)
	if stem == "" {
		stem = fallbackStem
	}
	return BuildBoundedFilename(stem, "", ext, maxBytes)
}

// BuildBoundedFilename combines stem + suffix + ext so the resulting UTF-8 byte
// length never exceeds maxBytes, never splits a UTF-8 rune, and avoids Windows
// reserved device names.
func BuildBoundedFilename(stem, suffix, ext string, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = MaxFilenameBytes
	}
	if len(ext) >= maxBytes {
		ext = TruncateUTF8(ext, maxBytes/4)
	}
	budget := maxBytes - len(ext) - len(suffix)
	if budget < 1 {
		budget = 1
	}

	s := SanitizeStem(stem)
	if s == "" {
		s = fallbackStem
	}
	s = TruncateUTF8(s, budget)
	s = strings.TrimRight(s, " .-")
	if s == "" {
		s = TruncateUTF8(fallbackStem, budget)
	}

	candidate := s + suffix
	if IsWindowsReserved(candidate + ext) {
		s = TruncateUTF8(s, max(1, budget-1))
		s = strings.TrimRight(s, " .-")
		if s == "" {
			s = "f"
		}
		if suffix == "" {
			if IsWindowsReserved(s + "_" + ext) {
				s = "_" + s
			} else {
				s = s + "_"
			}
			s = TruncateUTF8(s, budget)
		} else if IsWindowsReserved(s + suffix + ext) {
			s = "_" + TruncateUTF8(s, max(1, budget-1))
		}
		candidate = s + suffix
	}

	out := candidate + ext
	if len(out) > maxBytes {
		s = TruncateUTF8(s, max(1, maxBytes-len(ext)-len(suffix)))
		out = s + suffix + ext
	}
	return out
}

// SanitizeStem replaces control characters, illegal path characters, and
// whitespace runs with single dashes and trims leading/trailing dots, spaces,
// and dashes.
func SanitizeStem(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevDash := false
	for _, r := range s {
		switch {
		case r < 0x20 || r == 0x7f:
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		case r == '<' || r == '>' || r == ':' || r == '"' || r == '/' || r == '\\' || r == '|' || r == '?' || r == '*':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		case unicode.IsSpace(r):
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		case r == '-':
			if !prevDash && b.Len() > 0 {
				b.WriteByte('-')
				prevDash = true
			}
		default:
			b.WriteRune(r)
			prevDash = false
		}
	}
	out := strings.Trim(b.String(), " .-")
	if out == "." || out == ".." {
		return ""
	}
	return out
}

// SanitizeExtension normalizes a filename extension to lowercase ASCII
// [a-z0-9._-] with a leading dot, or "" when no valid characters remain.
func SanitizeExtension(ext string) string {
	ext = strings.TrimSpace(ext)
	if ext == "" || ext == "." {
		return ""
	}
	if !strings.HasPrefix(ext, ".") {
		ext = "." + ext
	}
	var b strings.Builder
	b.WriteByte('.')
	for _, r := range strings.ToLower(ext[1:]) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	res := strings.TrimRight(b.String(), ".")
	if res == "" || res == "." {
		return ""
	}
	return res
}

// IsWindowsReserved reports whether filename's base name (before the first dot)
// matches a Windows reserved device name (CON, PRN, AUX, NUL, COM1-9, LPT1-9,
// and superscript variants).
func IsWindowsReserved(filename string) bool {
	base := filename
	if dot := strings.IndexByte(base, '.'); dot >= 0 {
		base = base[:dot]
	}
	base = strings.TrimRight(base, " .")
	upper := strings.ToUpper(base)
	switch upper {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"COM¹", "COM²", "COM³",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9",
		"LPT¹", "LPT²", "LPT³":
		return true
	}
	return false
}

// VerifyFileInRoot verifies that cleanRel inside root is a regular file whose
// byte size (when expectedSize >= 0) and SHA-256 digest match expected values.
func VerifyFileInRoot(root *os.Root, cleanRel, expectedSHA string, expectedSize int64) error {
	nativeRel := filepath.FromSlash(cleanRel)
	fi, err := root.Lstat(nativeRel)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file", cleanRel)
	}
	if expectedSize >= 0 && fi.Size() != expectedSize {
		return fmt.Errorf("size mismatch: got %d, want %d", fi.Size(), expectedSize)
	}
	if expectedSHA == "" {
		return fmt.Errorf("missing expected sha256 to verify integrity of %q", cleanRel)
	}
	f, err := root.Open(nativeRel)
	if err != nil {
		return err
	}
	defer f.Close()

	h := sha256.New()
	gotSize, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if expectedSize >= 0 && gotSize != expectedSize {
		return fmt.Errorf("size mismatch: got %d, want %d", gotSize, expectedSize)
	}
	if !strings.EqualFold(gotSHA, expectedSHA) {
		return fmt.Errorf("sha256 mismatch: got %s, want %s", gotSHA, expectedSHA)
	}
	return nil
}

// IsHardlinkUnsupportedError reports whether err indicates the filesystem does
// not support hard links or that source and destination span devices.
func IsHardlinkUnsupportedError(err error) bool {
	return errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EXDEV)
}
