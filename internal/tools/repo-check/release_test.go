package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBinaryVersionLDFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build in -short mode")
	}

	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "armari")
	wantVer := "9.8.7-rc.1"

	buildCmd := exec.Command("go", "build", "-trimpath", "-ldflags=-X main.appVersion="+wantVer, "-o", bin, ".")
	buildCmd.Dir = root
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	runCmd := exec.Command(bin, "--version")
	runCmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmp,
		"ARMARI_DATA_DIR=" + filepath.Join(tmp, "data"),
		"ARMARI_CONFIG=" + filepath.Join(tmp, "config.toml"),
	}
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("armari --version failed: %v\n%s", err, out)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if want := "armari " + wantVer; firstLine != want {
		t.Fatalf("armari --version first line = %q, want %q (full output: %q)", firstLine, want, string(out))
	}
}

func TestBinaryVersionDefaultWithoutLDFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary build in -short mode")
	}

	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "armari")

	buildCmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-o", bin, ".")
	buildCmd.Dir = root
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, out)
	}

	runCmd := exec.Command(bin, "--version")
	runCmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + tmp,
		"ARMARI_DATA_DIR=" + filepath.Join(tmp, "data"),
		"ARMARI_CONFIG=" + filepath.Join(tmp, "config.toml"),
	}
	out, err := runCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("armari --version failed: %v\n%s", err, out)
	}
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if want := "armari 0.0.0-dev"; firstLine != want {
		t.Fatalf("armari --version first line = %q, want %q (full output: %q)", firstLine, want, string(out))
	}

	// With VCS build info enabled, version comes from debug.ReadBuildInfo (never stale 0.1.0).
	buildVCS := exec.Command("go", "build", "-trimpath", "-o", bin, ".")
	buildVCS.Dir = root
	buildVCS.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildVCS.CombinedOutput(); err != nil {
		t.Fatalf("go build (vcs) failed: %v\n%s", err, out)
	}
	runVCS := exec.Command(bin, "--version")
	runVCS.Env = runCmd.Env
	outVCS, err := runVCS.CombinedOutput()
	if err != nil {
		t.Fatalf("armari --version (vcs) failed: %v\n%s", err, outVCS)
	}
	vcsLine, _, _ := strings.Cut(strings.TrimSpace(string(outVCS)), "\n")
	if !strings.HasPrefix(vcsLine, "armari ") || vcsLine == "armari 0.1.0" {
		t.Fatalf("armari --version (vcs) first line = %q, unexpected stale/empty version", vcsLine)
	}
}

func TestMacOSReleaseBuildInjectsAppVersion(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	releaseYML, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatalf("read release.yml: %v", err)
	}
	relText := string(releaseYML)
	if !strings.Contains(relText, "MYGO_LDFLAGS: -X main.appVersion=${{ needs.verify.outputs.version }}") {
		t.Fatalf("release.yml desktop-macos build must set MYGO_LDFLAGS to -X main.appVersion=${{ needs.verify.outputs.version }}")
	}
	if !strings.Contains(relText, `Contents/MacOS/armari" --version`) {
		t.Fatalf("release.yml desktop-macos build must verify built binary --version matches tag version")
	}

	makefileRaw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatalf("read Makefile: %v", err)
	}
	mkText := string(makefileRaw)
	if !strings.Contains(mkText, `MYGO_LDFLAGS="-X main.appVersion=$(VERSION)`) {
		t.Fatalf("Makefile build target must inject -X main.appVersion=$(VERSION) via MYGO_LDFLAGS")
	}
	if !strings.Contains(mkText, `-X main.appVersion=$(VERSION)`) || !strings.Contains(mkText, `-ldflags="-s -w -X main.appVersion=$(VERSION)"`) {
		t.Fatalf("Makefile build-headless target must inject -X main.appVersion=$(VERSION)")
	}
}

func TestReleaseArtifactsIncludeLicenseAndNotices(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	dockerfileRaw, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	df := string(dockerfileRaw)
	for _, want := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"} {
		if !strings.Contains(df, want) {
			t.Fatalf("Dockerfile must copy %s into the container image", want)
		}
	}

	if runtime.GOOS != "darwin" {
		return
	}

	tmp := t.TempDir()
	scriptSrc, err := os.ReadFile(filepath.Join(root, "scripts", "release", "package-macos.sh"))
	if err != nil {
		t.Fatalf("read package-macos.sh: %v", err)
	}
	scriptDst := filepath.Join(tmp, "scripts", "release", "package-macos.sh")
	if err := os.MkdirAll(filepath.Dir(scriptDst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptDst, scriptSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.md"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(tmp, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	appBin := filepath.Join(tmp, "build", "darwin-arm64", "armari.app", "Contents", "MacOS", "armari")
	if err := os.MkdirAll(filepath.Dir(appBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(appBin, []byte("#!/bin/sh\necho armari\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(tmp, "out")
	pkgCmd := exec.Command("bash", scriptDst, "0.2.0", "arm64", outDir)
	if out, err := pkgCmd.CombinedOutput(); err != nil {
		t.Fatalf("package-macos.sh failed: %v\n%s", err, out)
	}

	zipPath := filepath.Join(outDir, "armari_0.2.0_darwin_arm64.zip")
	listCmd := exec.Command("unzip", "-Z1", zipPath)
	listOut, err := listCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unzip -Z1 failed: %v\n%s", err, listOut)
	}
	entries := string(listOut)
	for _, want := range []string{
		"armari.app/Contents/MacOS/armari",
		"LICENSE",
		"NOTICE",
		"THIRD_PARTY_NOTICES.md",
	} {
		if !strings.Contains(entries, want) {
			t.Fatalf("macOS release zip missing %q; entries:\n%s", want, entries)
		}
	}
}
