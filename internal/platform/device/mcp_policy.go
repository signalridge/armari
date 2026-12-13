package device

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// MaxMCPImportDirs bounds the allowed-import-directory list of one library.
const MaxMCPImportDirs = 64

// ErrCorruptMCPPolicy marks a stored local MCP policy that cannot be read or
// validated. Callers must fail closed: writes off, imports denied, private hidden.
var ErrCorruptMCPPolicy = errors.New("device: corrupt local MCP policy")

// MCPPolicy is the per device × library local MCP policy (spec.md §20, M-R-09).
// The zero value for a library is the default: writes off, no import
// directories, private items hidden.
type MCPPolicy struct {
	LibraryID      string   `json:"libraryId"`
	WriteEnabled   bool     `json:"writeEnabled"`
	PrivateVisible bool     `json:"privateVisible"`
	ImportDirs     []string `json:"importDirs"`
	UpdatedAt      int64    `json:"updatedAt,omitzero"`
}

// DefaultMCPPolicy returns the fail-closed policy for libraryID.
func DefaultMCPPolicy(libraryID string) MCPPolicy {
	return MCPPolicy{LibraryID: libraryID, ImportDirs: []string{}}
}

// MCPPolicyPatch describes a partial update of a library's local MCP policy.
type MCPPolicyPatch struct {
	WriteEnabled     *bool
	PrivateVisible   *bool
	AddImportDirs    []string
	RemoveImportDirs []string
}

// IsEmpty reports whether the patch changes nothing.
func (p MCPPolicyPatch) IsEmpty() bool {
	return p.WriteEnabled == nil && p.PrivateVisible == nil &&
		len(p.AddImportDirs) == 0 && len(p.RemoveImportDirs) == 0
}

// NormalizeMCPImportDir validates one allowed import directory: it must be a
// non-empty absolute path without control characters. The result is cleaned
// (no "..", duplicate separators or trailing slash). Existence is not required
// so an unplugged volume does not invalidate the policy; symlinks are resolved
// at check time.
func NormalizeMCPImportDir(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", fmt.Errorf("%w: empty import directory", ErrInvalidArgument)
	}
	if strings.IndexFunc(p, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: import directory contains control characters", ErrInvalidArgument)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%w: import directory %q must be an absolute path", ErrInvalidArgument, p)
	}
	clean := filepath.Clean(p)
	if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return "", fmt.Errorf("%w: the filesystem root cannot be an allowed import directory", ErrInvalidArgument)
	}
	return clean, nil
}

// GetMCPPolicy returns libraryID's local MCP policy. A library without a stored
// row gets the defaults. A stored row that fails validation returns
// ErrCorruptMCPPolicy together with the fail-closed default policy so a caller
// that ignores the error still fails closed.
func (s *Store) GetMCPPolicy(ctx context.Context, libraryID string) (MCPPolicy, error) {
	libID := strings.TrimSpace(libraryID)
	if libID == "" {
		return DefaultMCPPolicy(""), fmt.Errorf("%w: empty library id", ErrInvalidArgument)
	}
	if err := s.requireReadable(); err != nil {
		return DefaultMCPPolicy(libID), err
	}
	return getMCPPolicyQuery(ctx, s.db.Reader(), libID)
}

type mcpPolicyQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getMCPPolicyQuery(ctx context.Context, q mcpPolicyQuerier, libID string) (MCPPolicy, error) {
	var (
		write, priv int64
		rawDirs     string
		updatedAt   int64
	)
	err := q.QueryRowContext(ctx,
		`SELECT write_enabled, private_visible, import_dirs, updated_at FROM library_mcp_policy WHERE library_id = ?`,
		libID,
	).Scan(&write, &priv, &rawDirs, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultMCPPolicy(libID), nil
	}
	if err != nil {
		return DefaultMCPPolicy(libID), fmt.Errorf("device: read local MCP policy: %w", err)
	}
	if (write != 0 && write != 1) || (priv != 0 && priv != 1) {
		return DefaultMCPPolicy(libID), fmt.Errorf("%w: switch value out of range", ErrCorruptMCPPolicy)
	}
	dirs, err := decodeMCPImportDirs(rawDirs)
	if err != nil {
		return DefaultMCPPolicy(libID), err
	}
	return MCPPolicy{
		LibraryID:      libID,
		WriteEnabled:   write == 1,
		PrivateVisible: priv == 1,
		ImportDirs:     dirs,
		UpdatedAt:      updatedAt,
	}, nil
}

func decodeMCPImportDirs(raw string) ([]string, error) {
	var dirs []string
	if err := json.Unmarshal([]byte(raw), &dirs); err != nil {
		return nil, fmt.Errorf("%w: import_dirs: %v", ErrCorruptMCPPolicy, err)
	}
	if len(dirs) > MaxMCPImportDirs {
		return nil, fmt.Errorf("%w: too many import directories", ErrCorruptMCPPolicy)
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		clean, err := NormalizeMCPImportDir(d)
		if err != nil || clean != d {
			return nil, fmt.Errorf("%w: import directory %q is not a canonical absolute path", ErrCorruptMCPPolicy, d)
		}
		out = append(out, clean)
	}
	return out, nil
}

// SetMCPPolicy applies patch to libraryID's local MCP policy and returns the
// result. A corrupt stored row is repaired by applying the patch to the
// fail-closed defaults. Every successful change bumps the policy revision.
func (s *Store) SetMCPPolicy(ctx context.Context, libraryID string, patch MCPPolicyPatch) (MCPPolicy, error) {
	if err := s.requireWritable(); err != nil {
		return DefaultMCPPolicy(libraryID), err
	}
	libID := strings.TrimSpace(libraryID)
	if libID == "" {
		return DefaultMCPPolicy(""), fmt.Errorf("%w: empty library id", ErrInvalidArgument)
	}
	add := make([]string, 0, len(patch.AddImportDirs))
	for _, d := range patch.AddImportDirs {
		clean, err := NormalizeMCPImportDir(d)
		if err != nil {
			return DefaultMCPPolicy(libID), err
		}
		add = append(add, clean)
	}
	remove := make([]string, 0, len(patch.RemoveImportDirs))
	for _, d := range patch.RemoveImportDirs {
		p := strings.TrimSpace(d)
		if p == "" {
			return DefaultMCPPolicy(libID), fmt.Errorf("%w: empty import directory", ErrInvalidArgument)
		}
		remove = append(remove, filepath.Clean(p))
	}

	var out MCPPolicy
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM library_bindings WHERE id = ?`, libID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("device: look up library for MCP policy: %w", err)
		}
		cur, err := getMCPPolicyQuery(ctx, tx, libID)
		if err != nil && !errors.Is(err, ErrCorruptMCPPolicy) {
			return err
		}
		// On a corrupt row cur holds the fail-closed defaults and the patch repairs it.
		if patch.WriteEnabled != nil {
			cur.WriteEnabled = *patch.WriteEnabled
		}
		if patch.PrivateVisible != nil {
			cur.PrivateVisible = *patch.PrivateVisible
		}
		dirs := slices.Clone(cur.ImportDirs)
		dirs = slices.DeleteFunc(dirs, func(d string) bool { return slices.Contains(remove, d) })
		for _, d := range add {
			if !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
		if len(dirs) > MaxMCPImportDirs {
			return fmt.Errorf("%w: at most %d import directories", ErrInvalidArgument, MaxMCPImportDirs)
		}
		if dirs == nil {
			dirs = []string{}
		}
		rawDirs, err := json.Marshal(dirs)
		if err != nil {
			return fmt.Errorf("device: encode import dirs: %w", err)
		}
		now := s.nowMs()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO library_mcp_policy(library_id, write_enabled, private_visible, import_dirs, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(library_id) DO UPDATE SET
			   write_enabled = excluded.write_enabled,
			   private_visible = excluded.private_visible,
			   import_dirs = excluded.import_dirs,
			   updated_at = excluded.updated_at`,
			libID, boolInt(cur.WriteEnabled), boolInt(cur.PrivateVisible), string(rawDirs), now,
		); err != nil {
			return fmt.Errorf("device: write local MCP policy: %w", err)
		}
		if _, err := bumpPolicyRevisionTx(ctx, tx); err != nil {
			return err
		}
		out = MCPPolicy{
			LibraryID:      libID,
			WriteEnabled:   cur.WriteEnabled,
			PrivateVisible: cur.PrivateVisible,
			ImportDirs:     dirs,
			UpdatedAt:      now,
		}
		return nil
	})
	if err != nil {
		return DefaultMCPPolicy(libID), err
	}
	return out, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
