package config

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	// EnvDataDir overrides the resolved application data directory (for tests and dev).
	EnvDataDir = "ARMARI_DATA_DIR"
	// EnvLibraryDir overrides the resolved attachment library directory (for tests and dev).
	EnvLibraryDir = "ARMARI_LIBRARY_DIR"
	// EnvConfigFile overrides the config.toml file path.
	EnvConfigFile = "ARMARI_CONFIG"
	// EnvServeListen overrides the headless server listen address for the current run.
	EnvServeListen = "ARMARI_SERVE_LISTEN"

	appName        = "armari"
	configFileName = "config.toml"
)

// RuntimeOverrides holds the startup-only overrides allowed by M-C-04 and M-C-25.
// These affect only the current process and are never written back to config.toml.
type RuntimeOverrides struct {
	ConfigPath     string
	ConfigExplicit bool
	DataDir        string
	ServeListen    string
}

// ResolveRuntimeOverrides resolves startup-only overrides with flag > env > default
// precedence. None of these values are ever persisted to config.toml.
func ResolveRuntimeOverrides(flagConfigPath, flagDataDir, flagServeListen string) (RuntimeOverrides, error) {
	cfgPath, explicit, err := ResolveConfigPath(flagConfigPath)
	if err != nil {
		return RuntimeOverrides{}, err
	}
	dataDir := strings.TrimSpace(flagDataDir)
	if dataDir != "" {
		dataDir, err = resolveOverridePath(runtime.GOOS, dataDir)
		if err != nil {
			return RuntimeOverrides{}, err
		}
	} else {
		dataDir, err = DataDir()
		if err != nil {
			return RuntimeOverrides{}, err
		}
	}
	return RuntimeOverrides{
		ConfigPath:     cfgPath,
		ConfigExplicit: explicit,
		DataDir:        dataDir,
		ServeListen:    ResolveServeListen(flagServeListen),
	}, nil
}

// ConfigPath returns the resolved config.toml path:
//   - ARMARI_CONFIG if set
//   - Windows: %APPDATA%\armari\config.toml
//   - macOS / Linux: $XDG_CONFIG_HOME/armari/config.toml (default ~/.config/armari/config.toml)
func ConfigPath() (string, error) {
	p, _, err := ResolveConfigPath("")
	return p, err
}

// ResolveConfigPath returns the config.toml path honoring an optional CLI flag
// override, then ARMARI_CONFIG, then the platform default. explicit reports
// whether a flag or environment override was supplied.
func ResolveConfigPath(flagValue string) (resolved string, explicit bool, err error) {
	return resolveConfigPathFor(runtime.GOOS, flagValue, os.Getenv)
}

func resolveConfigPathFor(goos, flagValue string, getenv func(string) string) (string, bool, error) {
	if v := strings.TrimSpace(flagValue); v != "" {
		p, err := resolveOverridePath(goos, v)
		return p, true, err
	}
	if v := strings.TrimSpace(getenv(EnvConfigFile)); v != "" {
		p, err := resolveOverridePath(goos, v)
		return p, true, err
	}
	p, err := defaultConfigPathFor(goos, getenv)
	return p, false, err
}

func defaultConfigPathFor(goos string, getenv func(string) string) (string, error) {
	if goos == "windows" {
		if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" && isRooted(goos, appData) {
			return joinOS(goos, cleanOS(goos, appData), appName, configFileName), nil
		}
		home, err := homeDirFor(goos, getenv)
		if err != nil {
			return "", err
		}
		return joinOS(goos, home, "AppData", "Roaming", appName, configFileName), nil
	}
	if goos == "linux" {
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" && isRooted(goos, xdg) {
			return joinOS(goos, cleanOS(goos, xdg), appName, configFileName), nil
		}
	}
	home, err := homeDirFor(goos, getenv)
	if err != nil {
		return "", err
	}
	return joinOS(goos, home, ".config", appName, configFileName), nil
}

// ResolveServeListen returns the runtime serve listen address override
// (flag > ARMARI_SERVE_LISTEN > ""). It is never written back to config.toml.
func ResolveServeListen(flagValue string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v
	}
	return strings.TrimSpace(os.Getenv(EnvServeListen))
}

// DataDir returns the platform-specific armari data directory:
//   - ARMARI_DATA_DIR if set
//   - macOS: ~/Library/Application Support/armari
//   - Windows: %AppData%\armari (or %USERPROFILE%\AppData\Roaming\armari)
//   - Linux / others: $XDG_DATA_HOME/armari (or ~/.local/share/armari)
func DataDir() (string, error) {
	return dataDirFor(runtime.GOOS, os.Getenv)
}

// DefaultLibraryDir returns the default attachment library directory:
//   - ARMARI_LIBRARY_DIR if set
//   - ~/armari (%USERPROFILE%\armari on Windows); never under Documents, which
//     iCloud Drive and OneDrive commonly sync
func DefaultLibraryDir() (string, error) {
	return defaultLibraryDirFor(runtime.GOOS, os.Getenv)
}

// EnvLibraryDirOverride returns the active ARMARI_LIBRARY_DIR environment
// override resolved to an absolute path, and whether it is set.
func EnvLibraryDirOverride() (string, bool) {
	v := strings.TrimSpace(os.Getenv(EnvLibraryDir))
	if v == "" {
		return "", false
	}
	abs, err := resolveOverridePath(runtime.GOOS, v)
	if err != nil {
		return v, true
	}
	return abs, true
}

// SameDirectoryIdentity reports whether paths a and b refer to the same
// filesystem directory (accounting for symlinks and case-insensitive volumes).
func SameDirectoryIdentity(a, b string) (bool, error) {
	absA, err := filepath.Abs(strings.TrimSpace(a))
	if err != nil {
		return false, fmt.Errorf("config: resolve directory %q: %w", a, err)
	}
	absB, err := filepath.Abs(strings.TrimSpace(b))
	if err != nil {
		return false, fmt.Errorf("config: resolve directory %q: %w", b, err)
	}
	if absA == absB {
		return true, nil
	}
	fiA, errA := os.Stat(absA)
	fiB, errB := os.Stat(absB)
	if errA == nil && errB == nil {
		return os.SameFile(fiA, fiB), nil
	}
	if errA != nil && !os.IsNotExist(errA) {
		return false, fmt.Errorf("config: stat directory %q: %w", absA, errA)
	}
	if errB != nil && !os.IsNotExist(errB) {
		return false, fmt.Errorf("config: stat directory %q: %w", absB, errB)
	}

	ancA, tailA, err := resolveNearestAncestor(absA)
	if err != nil {
		return false, err
	}
	ancB, tailB, err := resolveNearestAncestor(absB)
	if err != nil {
		return false, err
	}
	if ancA != ancB {
		fiAncA, errAncA := os.Stat(ancA)
		fiAncB, errAncB := os.Stat(ancB)
		if errAncA != nil || errAncB != nil || !os.SameFile(fiAncA, fiAncB) {
			return false, nil
		}
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(tailA, tailB), nil
	}
	return tailA == tailB, nil
}

func resolveNearestAncestor(absPath string) (string, string, error) {
	cur := filepath.Clean(absPath)
	var parts []string
	for {
		if _, err := os.Stat(cur); err == nil {
			resolved, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				resolved = cur
			}
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return resolved, filepath.Join(parts...), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur, filepath.Join(parts...), nil
		}
		parts = append(parts, filepath.Base(cur))
		cur = parent
	}
}

func dataDirFor(goos string, getenv func(string) string) (string, error) {
	if v := strings.TrimSpace(getenv(EnvDataDir)); v != "" {
		return resolveOverridePath(goos, v)
	}
	switch goos {
	case "darwin":
		home, err := homeDirFor(goos, getenv)
		if err != nil {
			return "", err
		}
		return joinOS(goos, home, "Library", "Application Support", appName), nil
	case "windows":
		if appData := strings.TrimSpace(getenv("APPDATA")); appData != "" && isRooted(goos, appData) {
			return joinOS(goos, cleanOS(goos, appData), appName), nil
		}
		home, err := homeDirFor(goos, getenv)
		if err != nil {
			return "", err
		}
		return joinOS(goos, home, "AppData", "Roaming", appName), nil
	default:
		if xdg := strings.TrimSpace(getenv("XDG_DATA_HOME")); xdg != "" && isRooted(goos, xdg) {
			return joinOS(goos, cleanOS(goos, xdg), appName), nil
		}
		home, err := homeDirFor(goos, getenv)
		if err != nil {
			return "", err
		}
		return joinOS(goos, home, ".local", "share", appName), nil
	}
}

func defaultLibraryDirFor(goos string, getenv func(string) string) (string, error) {
	if v := strings.TrimSpace(getenv(EnvLibraryDir)); v != "" {
		return resolveOverridePath(goos, v)
	}
	home, err := homeDirFor(goos, getenv)
	if err != nil {
		return "", err
	}
	return joinOS(goos, home, appName), nil
}

func homeDirFor(goos string, getenv func(string) string) (string, error) {
	envName := "HOME"
	if goos == "windows" {
		envName = "USERPROFILE"
	}
	h := strings.TrimSpace(getenv(envName))
	if h == "" {
		return "", fmt.Errorf("config: %s is not set", envName)
	}
	if !isRooted(goos, h) {
		return "", fmt.Errorf("config: %s is %q, not an absolute path", envName, h)
	}
	return cleanOS(goos, h), nil
}

func resolveOverridePath(goos, raw string) (string, error) {
	if raw == "" {
		return "", errors.New("config: empty path override")
	}
	if goos == runtime.GOOS {
		abs, err := filepath.Abs(raw)
		if err != nil {
			return "", fmt.Errorf("config: resolve %q: %w", raw, err)
		}
		return abs, nil
	}
	if !isRooted(goos, raw) {
		return "", fmt.Errorf("config: override %q is not an absolute path for %s", raw, goos)
	}
	return cleanOS(goos, raw), nil
}

func isRooted(goos, p string) bool {
	if p == "" {
		return false
	}
	if goos == "windows" {
		// Drive-rooted: C:\... or C:/...
		if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
			return true
		}
		// UNC path: \\server\share...
		if (strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")) && len(p) > 2 {
			rest := strings.ReplaceAll(p[2:], `\`, "/")
			parts := strings.SplitN(rest, "/", 3)
			return len(parts) >= 2 && parts[0] != "" && parts[1] != ""
		}
		return false
	}
	return strings.HasPrefix(p, "/")
}

func cleanOS(goos, p string) string {
	if goos == runtime.GOOS {
		return filepath.Clean(p)
	}
	if goos == "windows" {
		isUNC := strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
		slash := strings.ReplaceAll(p, `\`, "/")
		cleaned := path.Clean(slash)
		win := strings.ReplaceAll(cleaned, "/", `\`)
		if isUNC && !strings.HasPrefix(win, `\\`) {
			win = `\` + win
		}
		return win
	}
	return path.Clean(p)
}

func joinOS(goos string, elem ...string) string {
	if goos == runtime.GOOS {
		return filepath.Join(elem...)
	}
	if goos == "windows" {
		joined := make([]string, len(elem))
		for i, e := range elem {
			joined[i] = strings.ReplaceAll(e, `\`, "/")
		}
		isUNC := len(joined) > 0 && strings.HasPrefix(joined[0], "//")
		res := strings.ReplaceAll(path.Join(joined...), "/", `\`)
		if isUNC && !strings.HasPrefix(res, `\\`) {
			res = `\` + res
		}
		return res
	}
	return path.Join(elem...)
}
