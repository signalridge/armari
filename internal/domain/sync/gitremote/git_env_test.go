package gitremote

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	armsync "github.com/signalridge/armari/internal/domain/sync"
	"github.com/signalridge/armari/internal/domain/sync/synctest"
)

func TestCleanGitEnv_StripsTraceVariables(t *testing.T) {
	in := []string{"PATH=/bin", "GIT_TRACE=1", "GIT_TRACE_CURL=1", "GIT_TRACE_REDACT=0", "GIT_TRACE_PACKET=1", "GIT_CURL_VERBOSE=1", "HOME=/h"}
	got := cleanGitEnv(in)
	if strings.Join(got, ",") != "PATH=/bin,HOME=/h" {
		t.Fatalf("cleanGitEnv = %v", got)
	}
}

func TestWindowsAskPassScriptAvoidsUnquotedEchoPipe(t *testing.T) {
	script := windowsAskPassScript()
	if strings.Contains(script, "echo %~1") || strings.Contains(script, "findstr") {
		t.Fatalf("windows askpass script must not pipe unquoted %%~1 into findstr:\n%s", script)
	}
	if !strings.Contains(script, "DisableDelayedExpansion") || !strings.Contains(script, `set "p=%~1"`) || !strings.Contains(script, "EnableDelayedExpansion") {
		t.Fatalf("windows askpass script missing safe delayed-expansion quoting:\n%s", script)
	}
}

func TestGitRunnerEnforcesSafetyFlagsAndPinsLFSEndpoint(t *testing.T) {
	requireTools(t)
	ctx := context.Background()
	repoDir := t.TempDir()
	remoteURL := "https://github.com/example/library.git"

	if err := ensureGitRepo(ctx, repoDir, remoteURL, "main"); err != nil {
		t.Fatalf("ensureGitRepo: %v", err)
	}
	g := &gitRunner{repoDir: repoDir, skipLFS: true}
	args, _, err := g.commandArgsAndEnv("status")
	if err != nil {
		t.Fatalf("commandArgsAndEnv: %v", err)
	}
	for _, want := range []string{
		"http.followRedirects=false",
		"protocol.allow=never",
		"protocol.https.allow=always",
		"protocol.http.allow=always",
		"protocol.file.allow=always",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("git command args missing %q: %v", want, args)
		}
	}

	// Commit a malicious .lfsconfig into HEAD and verify git-lfs still resolves
	// the pinned origin endpoint rather than the attacker URL.
	if err := os.WriteFile(filepath.Join(repoDir, ".lfsconfig"), []byte("[lfs]\n\turl = https://evil.invalid/lfs\n\tpushurl = https://evil.invalid/push\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := g.run(ctx, "add", ".lfsconfig"); err != nil {
		t.Fatalf("git add .lfsconfig: %v", err)
	}
	if _, err := g.run(ctx, "commit", "-m", "add hostile lfsconfig"); err != nil {
		t.Fatalf("git commit .lfsconfig: %v", err)
	}

	envOut, err := g.run(ctx, "lfs", "env")
	if err != nil {
		t.Fatalf("git lfs env: %v", err)
	}
	if strings.Contains(envOut, "evil.invalid") {
		t.Fatalf("malicious .lfsconfig hijacked git-lfs endpoint:\n%s", envOut)
	}
	if !strings.Contains(envOut, "Endpoint=https://github.com/example/library.git/info/lfs") {
		t.Fatalf("expected pinned origin LFS endpoint in git lfs env:\n%s", envOut)
	}
}

func TestFetchRemoteBranchDoesNotMatchSuffixBranch(t *testing.T) {
	requireTools(t)
	ctx := context.Background()

	bareDir := filepath.Join(t.TempDir(), "bare.git")
	if out, err := exec.Command("git", "init", "--bare", bareDir).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v (%s)", err, out)
	}

	// Push only refs/heads/archive/main (no refs/heads/main).
	seedDir := t.TempDir()
	bareURL := "file://" + filepath.ToSlash(bareDir)
	if err := ensureGitRepo(ctx, seedDir, bareURL, "archive/main"); err != nil {
		t.Fatalf("ensureGitRepo seed: %v", err)
	}
	gSeed := &gitRunner{repoDir: seedDir, skipLFS: true}
	if err := os.WriteFile(filepath.Join(seedDir, "README"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gSeed.run(ctx, "add", "README"); err != nil {
		t.Fatal(err)
	}
	if _, err := gSeed.run(ctx, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := gSeed.run(ctx, "push", "origin", "refs/heads/archive/main:refs/heads/archive/main"); err != nil {
		t.Fatalf("push archive/main: %v", err)
	}

	localDir := t.TempDir()
	if err := ensureGitRepo(ctx, localDir, bareURL, "main"); err != nil {
		t.Fatalf("ensureGitRepo local: %v", err)
	}
	rev, exists, err := fetchRemoteBranch(ctx, localDir, "main", armsync.Credentials{}, true)
	if err != nil {
		t.Fatalf("fetchRemoteBranch(main) unexpectedly errored when only archive/main exists: %v", err)
	}
	if exists || rev != "" {
		t.Fatalf("fetchRemoteBranch(main) = (%q, %v), want (\"\", false)", rev, exists)
	}
}

func TestWriteLFSExcludeConfigHandlesManyPapersViaGlobalConfig(t *testing.T) {
	requireTools(t)
	ctx := context.Background()

	bareURL := synctest.NewBareGitRemote(t)
	repoDir := t.TempDir()
	if err := ensureGitRepo(ctx, repoDir, bareURL, "main"); err != nil {
		t.Fatalf("ensureGitRepo: %v", err)
	}

	excludeIDs := make(map[string]bool, 1000)
	for i := range 1000 {
		excludeIDs[fmt.Sprintf("0193a7c2-0000-7000-8000-%012x", i)] = true
	}
	cfgPath, err := writeLFSExcludeConfig(t.TempDir(), excludeIDs)
	if err != nil {
		t.Fatalf("writeLFSExcludeConfig: %v", err)
	}

	g := &gitRunner{repoDir: repoDir, skipLFS: false, globalConfig: cfgPath}
	envOut, err := g.run(ctx, "lfs", "env")
	if err != nil {
		t.Fatalf("git lfs env with large exclude config: %v", err)
	}
	if !strings.Contains(envOut, "FetchExclude=papers/00/0193a7c2-0000-7000-8000-000000000000/**") {
		t.Fatalf("expected git lfs env to load FetchExclude from globalConfig:\n%s", envOut)
	}
}
