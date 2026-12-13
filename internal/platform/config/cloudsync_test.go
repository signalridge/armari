package config

import "testing"

func TestIsCloudSyncedDirFor(t *testing.T) {
	synced := map[string]bool{"/Users/a/Documents": true}
	hasID := func(p string) bool { return synced[p] }
	mac := func(k string) string { return map[string]string{"HOME": "/Users/a"}[k] }
	win := func(k string) string {
		return map[string]string{"USERPROFILE": `C:\Users\a`, "OneDrive": `C:\Users\a\OneDrive`}[k]
	}
	cases := []struct {
		name, goos, path string
		want             bool
	}{
		{"mac synced documents", "darwin", "/Users/a/Documents/armari", true},
		{"mac local home folder", "darwin", "/Users/a/armari", false},
		{"mac iCloud container", "darwin", "/Users/a/Library/Mobile Documents/com~apple~CloudDocs/x", true},
		{"mac CloudStorage", "darwin", "/Users/a/Library/CloudStorage/Dropbox/x", true},
		{"mac iCloud container wrong case", "darwin", "/users/a/library/mobile documents/com~apple~CloudDocs/x", true},
		{"mac outside home", "darwin", "/Volumes/ext/armari", false},
		{"windows OneDrive", "windows", `C:\Users\a\OneDrive\Documents\armari`, true},
		{"windows local", "windows", `C:\Users\a\armari`, false},
		{"linux", "linux", "/home/a/Documents/armari", false},
	}
	for _, tc := range cases {
		getenv := mac
		if tc.goos == "windows" {
			getenv = win
		}
		if got := isCloudSyncedDirFor(tc.goos, getenv, hasID, tc.path); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
