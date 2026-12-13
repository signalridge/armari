package modelstore

import (
	"fmt"
	"path/filepath"
	"strings"
)

// VaultRootFromDataDir returns the root directory under dataDir used for
// model store records, verified cache files, journals, and locks.
func VaultRootFromDataDir(dataDir string) string {
	return filepath.Join(strings.TrimSpace(dataDir), "models")
}

// SafeModelDir converts a canonical model ID such as "minishlab/potion-multilingual-128M"
// into a flat directory name safe across all filesystems.
func SafeModelDir(canonicalID string) string {
	s := strings.TrimSpace(canonicalID)
	s = strings.ReplaceAll(s, "/", "--")
	s = strings.ReplaceAll(s, "\\", "--")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	res := strings.Trim(b.String(), ".")
	if res == "" || res == "." || res == ".." {
		return "model"
	}
	return res
}

// IsSafeCacheRelativePath reports whether rel is a clean forward-slash relative path
// without traversal, Windows separators, leading slashes, or reserved metadata names.
func IsSafeCacheRelativePath(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return false
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	if rel == verifiedDigestsFileName {
		return false
	}
	return true
}

// PreparedModelRecordPath returns the path to a prepared model's model.toml record.
func PreparedModelRecordPath(vaultRoot string, kind ModelKind, canonicalID string) string {
	sub := "embeddings"
	if kind == KindReranker {
		sub = "rerankers"
	}
	return filepath.Join(vaultRoot, sub, SafeModelDir(canonicalID), "model.toml")
}

// OfflineModelCacheDir returns the verified cache directory for canonicalID under vaultRoot.
func OfflineModelCacheDir(vaultRoot, canonicalID string) string {
	return filepath.Join(vaultRoot, "cache", SafeModelDir(canonicalID))
}

func modelInstallJournalPath(vaultRoot, canonicalID string) string {
	return filepath.Join(vaultRoot, "journals", SafeModelDir(canonicalID)+".toml")
}

func modelProcessLockPath(vaultRoot, canonicalID string) string {
	return filepath.Join(vaultRoot, "locks", SafeModelDir(canonicalID)+".lock")
}

func formatVerificationErr(msg string, args ...any) error {
	return fmt.Errorf("%w: "+msg, append([]any{ErrVerification}, args...)...)
}
