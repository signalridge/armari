package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2/unstable/edit"
)

type editOp struct {
	path   []string
	delete bool
	value  any
}

// editTOML applies segmented key updates and deletions in place using
// github.com/pelletier/go-toml/v2/unstable/edit, preserving comments, key/table
// order, formatting, and unknown keys.
func editTOML(src []byte, ops []editOp) ([]byte, error) {
	doc, err := edit.Parse(src)
	if err != nil {
		return nil, fmt.Errorf("config: parse TOML for edit: %w", err)
	}
	if len(ops) == 0 {
		return doc.Bytes(), nil
	}

	sorted := append([]editOp(nil), ops...)
	sort.Slice(sorted, func(i, j int) bool {
		return strings.Join(sorted[i].path, "\x00") < strings.Join(sorted[j].path, "\x00")
	})

	for _, op := range sorted {
		if op.delete {
			doc.Delete(op.path)
			continue
		}
		if err := setDocValue(doc, op.path, op.value); err != nil {
			return nil, fmt.Errorf("config: edit %s: %w", strings.Join(op.path, "."), err)
		}
	}
	return doc.Bytes(), nil
}

func setDocValue(doc *edit.Document, path []string, val any) error {
	switch x := val.(type) {
	case SecretRef:
		return setSecretRef(doc, path, x)
	case *SecretRef:
		if x == nil {
			doc.Delete(path)
			return nil
		}
		return setSecretRef(doc, path, *x)
	case NetworkMode:
		val = string(x)
	case []string:
		if x == nil {
			val = []string{}
		}
	case map[string]string:
		// Dynamic map patch: update per entry without deleting sibling keys on the parent table.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := doc.Set(append(slices.Clone(path), k), x[k]); err != nil {
				return err
			}
		}
		return nil
	case map[string]bool:
		// Dynamic map patch: update per entry without deleting sibling keys on the parent table.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := doc.Set(append(slices.Clone(path), k), x[k]); err != nil {
				return err
			}
		}
		return nil
	}

	if doc.Has(path) {
		if cur, ok := doc.Get(path); ok {
			if _, isTable := cur.(map[string]any); isTable {
				doc.Delete(path)
			}
		}
	}
	return doc.Set(path, val)
}

func setSecretRef(doc *edit.Document, path []string, ref SecretRef) error {
	// Use unstable/edit's typed in-place Set directly for inline references so key
	// position and surrounding/trailing comments are preserved.
	if err := doc.Set(path, ref); err == nil {
		return nil
	} else if !doc.Has(path) {
		return err
	}

	// Table-form transition (e.g., [services.llm.api_key]\nenv = "OLD"): delete the
	// existing table before replacing, preserving any header comment.
	comment, hasComment := doc.Comment(path)
	doc.Delete(path)
	if err := doc.Set(path, ref); err != nil {
		return err
	}
	if hasComment && comment != "" {
		_ = doc.SetComment(path, comment)
	}
	return nil
}

func stageTempFile(path string, data []byte, perm os.FileMode) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("config: create directory %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("config: create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("config: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("config: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("config: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("config: close temp file: %w", err)
	}
	cleanup = false
	return tmpName, nil
}
