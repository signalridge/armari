package sync

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

const lfsPointerPrefix = "version https://git-lfs.github.com/spec/v1\n"

// MarshalDeterministicJSON encodes v as formatted JSON with keys sorted
// lexicographically at every depth, one field per line, HTML characters
// unescaped, exact numeric precision, and a single trailing newline.
func MarshalDeterministicJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("decode generic json: %w", err)
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(generic); err != nil {
		return nil, fmt.Errorf("encode deterministic json: %w", err)
	}
	return buf.Bytes(), nil
}

// canonicalJSONString returns compact deterministic JSON for value equality checks
// and conflict recording.
func canonicalJSONString(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

// PaperShard returns the 2-character lowercase hex directory shard for paperID
// (last 2 hex digits of paper_id). For UUIDv7 IDs this matches
// pathutil.PaperShard identically; for non-hex custom IDs sync preserves a
// deterministic SHA-256 tail fallback to remain compatible with existing synced
// remote repository directory layouts.
func PaperShard(paperID string) string {
	lower := strings.ToLower(paperID)
	if len(lower) >= 2 {
		tail := lower[len(lower)-2:]
		if isHexByte(tail) {
			return tail
		}
	}
	sum := sha256.Sum256([]byte(paperID))
	return fmt.Sprintf("%02x", sum[len(sum)-1])
}

func isHexByte(s string) bool {
	if len(s) != 2 {
		return false
	}
	for i := 0; i < 2; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// PaperRelDir returns the slash-separated relative path papers/<shard>/<paper_id>.
func PaperRelDir(paperID string) string {
	return path.Join("papers", PaperShard(paperID), paperID)
}

// FormatNoteFile serializes a SyncNote into deterministic Markdown with metadata frontmatter.
func FormatNoteFile(note SyncNote) []byte {
	var b strings.Builder
	b.WriteString("---\n")
	b.WriteString("armari_note_id: ")
	b.WriteString(note.ID)
	b.WriteByte('\n')
	b.WriteString("created_at: ")
	b.WriteString(strconv.FormatInt(note.CreatedAt, 10))
	b.WriteByte('\n')
	if note.Origin != "" && note.Origin != "user" {
		b.WriteString("origin: ")
		b.WriteString(note.Origin)
		b.WriteByte('\n')
	}
	b.WriteString("updated_at: ")
	b.WriteString(strconv.FormatInt(note.UpdatedAt, 10))
	b.WriteByte('\n')
	b.WriteString("---\n")
	b.WriteString(note.BodyMD)
	return []byte(b.String())
}

// ParseNoteFile parses a Markdown note file written by FormatNoteFile (or plain Markdown).
func ParseNoteFile(paperID, noteID string, raw []byte) SyncNote {
	s := string(raw)
	note := SyncNote{
		ID:      noteID,
		PaperID: paperID,
		BodyMD:  s,
	}
	if !strings.HasPrefix(s, "---\n") {
		return note
	}
	rest := s[len("---\n"):]
	endIdx := strings.Index(rest, "\n---\n")
	headerOnly := false
	if endIdx < 0 {
		if strings.HasSuffix(rest, "\n---") {
			endIdx = len(rest) - len("\n---")
			headerOnly = true
		} else {
			return note
		}
	}
	header := rest[:endIdx]
	var hasArmariID bool
	var createdAt, updatedAt int64
	var origin string
	parsedID := noteID
	for _, line := range strings.Split(header, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "armari_note_id":
			hasArmariID = true
			if v != "" {
				parsedID = v
			}
		case "created_at":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				createdAt = n
			}
		case "origin":
			origin = v
		case "updated_at":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				updatedAt = n
			}
		}
	}
	if !hasArmariID {
		return note
	}
	note.ID = parsedID
	note.Origin = origin
	note.CreatedAt = createdAt
	note.UpdatedAt = updatedAt
	if headerOnly {
		note.BodyMD = ""
	} else {
		note.BodyMD = rest[endIdx+len("\n---\n"):]
	}
	return note
}

// IsLFSPointer reports whether raw bytes are a Git LFS v1 pointer file.
func IsLFSPointer(data []byte) bool {
	if len(data) == 0 || len(data) > 1024 {
		return false
	}
	_, _, ok := ParseLFSPointer(data)
	return ok
}

// ParseLFSPointer extracts the SHA-256 hex digest and size from a Git LFS pointer.
func ParseLFSPointer(data []byte) (shaHex string, size int64, ok bool) {
	if len(data) == 0 || len(data) > 1024 {
		return "", 0, false
	}
	s := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(s, lfsPointerPrefix) {
		return "", 0, false
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "oid sha256:") {
			shaHex = strings.TrimPrefix(line, "oid sha256:")
		} else if strings.HasPrefix(line, "size ") {
			n, err := strconv.ParseInt(strings.TrimPrefix(line, "size "), 10, 64)
			if err != nil {
				return "", 0, false
			}
			size = n
		}
	}
	if len(shaHex) != 64 || size < 0 {
		return "", 0, false
	}
	return shaHex, size, true
}

// FileIsLFSPointer checks whether a file on disk is a Git LFS pointer.
// It opens the file before returning so unreadable files fail closed regardless of size.
func FileIsLFSPointer(filePath string) (bool, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return false, err
	}
	f, err := os.Open(filePath)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if info.Size() > 1024 {
		return false, nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return false, err
	}
	return IsLFSPointer(data), nil
}

// FileSHA256AndSize computes the SHA-256 hex digest and byte size of filePath.
func FileSHA256AndSize(filePath string) (string, int64, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// writeFileIfChanged atomically writes data to targetPath only when the file
// does not exist or its current contents differ from data.
func writeFileIfChanged(targetPath string, data []byte) (bool, error) {
	existing, err := os.ReadFile(targetPath)
	if err == nil && bytes.Equal(existing, data) {
		return false, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read existing %s: %w", targetPath, err)
	}

	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".armari-tmp-*")
	if err != nil {
		return false, fmt.Errorf("create temp for %s: %w", targetPath, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, fmt.Errorf("write temp for %s: %w", targetPath, err)
	}
	if err := tmp.Close(); err != nil {
		return false, fmt.Errorf("close temp for %s: %w", targetPath, err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return false, fmt.Errorf("rename %s: %w", targetPath, err)
	}
	cleanup = false
	return true, nil
}
