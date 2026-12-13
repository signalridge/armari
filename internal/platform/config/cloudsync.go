package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// CloudSyncWarning is the English text shown by the CLI and `armari doctor`
// when the attachment library sits in a cloud-synced folder. The desktop
// wizard shows the localized equivalent.
const CloudSyncWarning = "the library directory is inside a cloud-synced folder (iCloud Drive, OneDrive, ...); syncing thousands of PDFs and the library files can be slow and cause conflicts, so a local folder such as ~/armari is recommended"

// IsCloudSyncedDir reports whether path is inside a well-known cloud-synced
// location: iCloud Drive / File Provider folders on macOS (including a synced
// ~/Documents) and the OneDrive folders on Windows. Detection is a cheap
// best-effort heuristic; Linux always reports false.
func IsCloudSyncedDir(path string) bool {
	if isCloudSyncedDirFor(runtime.GOOS, os.Getenv, fileProviderDomainID, path) {
		return true
	}
	// A symlink into a synced folder is synced too; resolve it when the target exists.
	if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
		return isCloudSyncedDirFor(runtime.GOOS, os.Getenv, fileProviderDomainID, real)
	}
	return false
}

func isCloudSyncedDirFor(goos string, getenv func(string) string, hasDomainID func(string) bool, path string) bool {
	path = strings.TrimSpace(path)
	if path == "" || !isRooted(goos, path) {
		return false
	}
	path = cleanOS(goos, path)
	switch goos {
	case "darwin":
		home, err := homeDirFor(goos, getenv)
		if err != nil || !pathUnder(goos, home, path) || path == home {
			return false
		}
		for _, sub := range []string{"Mobile Documents", "CloudStorage"} {
			if pathUnder(goos, joinOS(goos, home, "Library", sub), path) {
				return true
			}
		}
		// The path or an ancestor below $HOME (e.g. ~/Documents with iCloud
		// "Desktop & Documents") carries the file-provider domain xattr.
		for p := path; p != home && pathUnder(goos, home, p); p = cleanOS(goos, joinOS(goos, p, "..")) {
			if hasDomainID(p) {
				return true
			}
		}
	case "windows":
		for _, name := range []string{"OneDrive", "OneDriveConsumer", "OneDriveCommercial"} {
			if root := strings.TrimSpace(getenv(name)); root != "" && isRooted(goos, root) && pathUnder(goos, cleanOS(goos, root), path) {
				return true
			}
		}
	}
	return false
}

// pathUnder reports whether p equals base or is inside it.
func pathUnder(goos, base, p string) bool {
	sep := "/"
	if goos == "windows" {
		sep = `\`
	}
	// Windows and default macOS volumes are case-insensitive.
	if goos == "windows" || goos == "darwin" {
		base, p = strings.ToLower(base), strings.ToLower(p)
	}
	return p == base || strings.HasPrefix(p, strings.TrimSuffix(base, sep)+sep)
}
