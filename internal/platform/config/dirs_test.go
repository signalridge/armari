package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDataDirForPlatforms(t *testing.T) {
	cases := []struct {
		name    string
		goos    string
		env     map[string]string
		want    string
		wantErr bool
	}{
		{
			name: "darwin default",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice"},
			want: "/Users/alice/Library/Application Support/armari",
		},
		{
			name: "darwin override",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice", EnvDataDir: "/tmp/armari-data"},
			want: "/tmp/armari-data",
		},
		{
			name: "windows appdata",
			goos: "windows",
			env: map[string]string{
				"USERPROFILE": `C:\Users\alice`,
				"APPDATA":     `C:\Users\alice\AppData\Roaming`,
			},
			want: `C:\Users\alice\AppData\Roaming\armari`,
		},
		{
			name: "windows fallback without appdata",
			goos: "windows",
			env:  map[string]string{"USERPROFILE": `C:\Users\alice`},
			want: `C:\Users\alice\AppData\Roaming\armari`,
		},
		{
			name: "windows ignores relative and drive-relative appdata",
			goos: "windows",
			env: map[string]string{
				"USERPROFILE": `C:\Users\alice`,
				"APPDATA":     `C:relative\dir`,
			},
			want: `C:\Users\alice\AppData\Roaming\armari`,
		},
		{
			name: "windows ignores leading-backslash appdata without drive",
			goos: "windows",
			env: map[string]string{
				"USERPROFILE": `C:\Users\alice`,
				"APPDATA":     `\AppData\Roaming`,
			},
			want: `C:\Users\alice\AppData\Roaming\armari`,
		},
		{
			name: "windows UNC appdata",
			goos: "windows",
			env: map[string]string{
				"USERPROFILE": `C:\Users\alice`,
				"APPDATA":     `\\fileserver\profiles\alice`,
			},
			want: `\\fileserver\profiles\alice\armari`,
		},
		{
			name: "windows override",
			goos: "windows",
			env:  map[string]string{"USERPROFILE": `C:\Users\alice`, EnvDataDir: `D:\armari-test`},
			want: `D:\armari-test`,
		},
		{
			name: "linux xdg data home",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", "XDG_DATA_HOME": "/var/lib/xdg"},
			want: "/var/lib/xdg/armari",
		},
		{
			name: "linux default",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice"},
			want: "/home/alice/.local/share/armari",
		},
		{
			name: "linux ignores relative xdg",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", "XDG_DATA_HOME": "relative/data"},
			want: "/home/alice/.local/share/armari",
		},
		{
			name:    "missing home returns error",
			goos:    "linux",
			env:     map[string]string{},
			wantErr: true,
		},
		{
			name:    "relative home returns error",
			goos:    "darwin",
			env:     map[string]string{"HOME": "Users/alice"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dataDirFor(tc.goos, func(k string) string { return tc.env[k] })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("dataDirFor(%s) = %q, want %q", tc.goos, got, tc.want)
			}
		})
	}
}

func TestConfigPathForPlatforms(t *testing.T) {
	cases := []struct {
		name         string
		goos         string
		flag         string
		env          map[string]string
		want         string
		wantExplicit bool
		wantErr      bool
	}{
		{
			name: "darwin default",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice"},
			want: "/Users/alice/.config/armari/config.toml",
		},
		{
			name: "darwin ignores xdg config home",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice", "XDG_CONFIG_HOME": "/Users/alice/xdg"},
			want: "/Users/alice/.config/armari/config.toml",
		},
		{
			name: "linux default",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice"},
			want: "/home/alice/.config/armari/config.toml",
		},
		{
			name: "linux xdg config home",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", "XDG_CONFIG_HOME": "/etc/xdg-custom"},
			want: "/etc/xdg-custom/armari/config.toml",
		},
		{
			name: "windows appdata",
			goos: "windows",
			env:  map[string]string{"USERPROFILE": `C:\Users\alice`, "APPDATA": `C:\Users\alice\AppData\Roaming`},
			want: `C:\Users\alice\AppData\Roaming\armari\config.toml`,
		},
		{
			name: "windows fallback",
			goos: "windows",
			env:  map[string]string{"USERPROFILE": `C:\Users\alice`},
			want: `C:\Users\alice\AppData\Roaming\armari\config.toml`,
		},
		{
			name:         "env override",
			goos:         "linux",
			env:          map[string]string{"HOME": "/home/alice", EnvConfigFile: "/opt/armari/custom.toml"},
			want:         "/opt/armari/custom.toml",
			wantExplicit: true,
		},
		{
			name:         "flag overrides env",
			goos:         "linux",
			flag:         "/tmp/flag.toml",
			env:          map[string]string{"HOME": "/home/alice", EnvConfigFile: "/opt/armari/custom.toml"},
			want:         "/tmp/flag.toml",
			wantExplicit: true,
		},
		{
			name:    "missing home errors",
			goos:    "linux",
			env:     map[string]string{},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, explicit, err := resolveConfigPathFor(tc.goos, tc.flag, func(k string) string { return tc.env[k] })
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want || explicit != tc.wantExplicit {
				t.Fatalf("resolveConfigPathFor = (%q, %v), want (%q, %v)", got, explicit, tc.want, tc.wantExplicit)
			}
		})
	}
}

func TestDefaultLibraryDirForPlatforms(t *testing.T) {
	cases := []struct {
		name string
		goos string
		env  map[string]string
		want string
	}{
		{
			name: "darwin default",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice"},
			want: "/Users/alice/armari",
		},
		{
			name: "windows default",
			goos: "windows",
			env:  map[string]string{"USERPROFILE": `C:\Users\alice`},
			want: `C:\Users\alice\armari`,
		},
		{
			name: "linux default",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice"},
			want: "/home/alice/armari",
		},
		{
			name: "env override",
			goos: "linux",
			env:  map[string]string{"HOME": "/home/alice", EnvLibraryDir: "/mnt/papers"},
			want: "/mnt/papers",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := defaultLibraryDirFor(tc.goos, func(k string) string { return tc.env[k] })
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("defaultLibraryDirFor(%s) = %q, want %q", tc.goos, got, tc.want)
			}
		})
	}
}

func TestRuntimeOverridesNeverWrittenBack(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "custom.toml")
	dataDir := filepath.Join(dir, "data")
	t.Setenv(EnvConfigFile, cfgPath)
	t.Setenv(EnvDataDir, dataDir)
	t.Setenv(EnvServeListen, "127.0.0.1:9999")

	ov, err := ResolveRuntimeOverrides("", "", "")
	if err != nil {
		t.Fatalf("ResolveRuntimeOverrides: %v", err)
	}
	if ov.ConfigPath != cfgPath || !ov.ConfigExplicit || ov.DataDir != dataDir || ov.ServeListen != "127.0.0.1:9999" {
		t.Fatalf("unexpected overrides: %+v", ov)
	}

	// Flag overrides env for serve listen.
	if got := ResolveServeListen("0.0.0.0:8443"); got != "0.0.0.0:8443" {
		t.Fatalf("ResolveServeListen(flag) = %q, want 0.0.0.0:8443", got)
	}

	// Applying a normal setting writes only config.toml keys, never runtime overrides.
	m, err := Open(Options{ConfigPath: ov.ConfigPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := m.Apply(t.Context(), map[string]any{"ui.theme": "dark"}, m.Snapshot().Revision); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	raw, err := os.ReadFile(ov.ConfigPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	text := string(raw)
	for _, forbidden := range []string{dataDir, "127.0.0.1:9999", "data_dir", "serve_listen"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("config.toml leaked runtime override %q:\n%s", forbidden, text)
		}
	}
}

func TestW1SameDirectoryIdentity(t *testing.T) {
	root := t.TempDir()
	dirA := filepath.Join(root, "lib-a")
	dirB := filepath.Join(root, "lib-b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}

	same, err := SameDirectoryIdentity(dirA, dirA)
	if err != nil || !same {
		t.Fatalf("SameDirectoryIdentity(dirA, dirA) = %v, %v; want true, nil", same, err)
	}
	same, err = SameDirectoryIdentity(dirA, dirB)
	if err != nil || same {
		t.Fatalf("SameDirectoryIdentity(dirA, dirB) = %v, %v; want false, nil", same, err)
	}

	symA := filepath.Join(root, "lib-a-sym")
	if err := os.Symlink(dirA, symA); err == nil {
		same, err = SameDirectoryIdentity(dirA, symA)
		if err != nil || !same {
			t.Fatalf("SameDirectoryIdentity(dirA, symA) = %v, %v; want true, nil", same, err)
		}
	}

	upperA := filepath.Join(root, strings.ToUpper("lib-a"))
	if fi1, e1 := os.Stat(dirA); e1 == nil {
		if fi2, e2 := os.Stat(upperA); e2 == nil && os.SameFile(fi1, fi2) {
			same, err = SameDirectoryIdentity(dirA, upperA)
			if err != nil || !same {
				t.Fatalf("SameDirectoryIdentity(dirA, upperA) = %v, %v; want true, nil", same, err)
			}
		}
	}
}
