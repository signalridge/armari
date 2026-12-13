package gitremote

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	armsync "github.com/signalridge/armari/internal/domain/sync"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
)

var (
	processEmptyGitCfgMu   sync.Mutex
	processEmptyGitCfgPath string
)

// ensureEmptyGitConfigFile creates and returns an absolute path to a 0-byte
// regular file used for GIT_CONFIG_GLOBAL and core.hooksPath (portable across
// POSIX and Windows without os.DevNull).
func ensureEmptyGitConfigFile(repoDir string) (string, error) {
	if repoDir != "" {
		stateDir := repoDir
		if filepath.Base(repoDir) == "git-repo" {
			stateDir = filepath.Dir(repoDir)
		}
		absDir, err := filepath.Abs(stateDir)
		if err != nil {
			return "", fmt.Errorf("resolve git state dir: %w", err)
		}
		if err := os.MkdirAll(absDir, 0o755); err != nil {
			return "", fmt.Errorf("create git state dir: %w", err)
		}
		cfgPath := filepath.Join(absDir, "empty-gitconfig")
		if info, err := os.Stat(cfgPath); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
			return cfgPath, nil
		}
		if err := armsync.WriteFileAtomicFsync(cfgPath, nil); err != nil {
			return "", fmt.Errorf("create empty gitconfig %s: %w", cfgPath, err)
		}
		return cfgPath, nil
	}

	processEmptyGitCfgMu.Lock()
	defer processEmptyGitCfgMu.Unlock()
	if processEmptyGitCfgPath != "" {
		if info, err := os.Stat(processEmptyGitCfgPath); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
			return processEmptyGitCfgPath, nil
		}
	}
	cfgPath := filepath.Join(os.TempDir(), fmt.Sprintf("armari-empty-gitconfig-%d", os.Getpid()))
	absPath, err := filepath.Abs(cfgPath)
	if err != nil {
		return "", fmt.Errorf("resolve temp empty gitconfig: %w", err)
	}
	if err := armsync.WriteFileAtomicFsync(absPath, nil); err != nil {
		return "", fmt.Errorf("create temp empty gitconfig: %w", err)
	}
	processEmptyGitCfgPath = absPath
	return absPath, nil
}

// ProbeTools checks whether git and git-lfs are available on PATH and records their versions.
func ProbeTools(ctx context.Context) armsync.ToolStatus {
	var st armsync.ToolStatus
	_, env, envErr := (&gitRunner{skipLFS: true}).commandArgsAndEnv()
	if envErr != nil {
		env = cleanGitEnv(os.Environ())
	}
	if gitPath, err := exec.LookPath("git"); err == nil {
		st.GitPath = gitPath
		cmd := exec.CommandContext(ctx, gitPath, "--version")
		cmd.Env = env
		if out, err := cmd.Output(); err == nil {
			st.GitAvailable = true
			st.GitVersion = strings.TrimSpace(string(out))
		}
	}
	if lfsPath, err := exec.LookPath("git-lfs"); err == nil {
		st.LFSPath = lfsPath
		cmd := exec.CommandContext(ctx, lfsPath, "version")
		cmd.Env = env
		if out, err := cmd.Output(); err == nil {
			st.LFSAvailable = true
			st.LFSVersion = strings.TrimSpace(string(out))
		}
	} else if st.GitAvailable {
		cmd := exec.CommandContext(ctx, st.GitPath, "lfs", "version")
		cmd.Env = env
		if out, err := cmd.Output(); err == nil {
			st.LFSAvailable = true
			st.LFSPath = st.GitPath + " lfs"
			st.LFSVersion = strings.TrimSpace(string(out))
		}
	}
	return st
}

type gitRunner struct {
	repoDir      string
	creds        armsync.Credentials
	skipLFS      bool
	globalConfig string
	extraEnv     []string
}

func (g *gitRunner) run(ctx context.Context, args ...string) (string, error) {
	return g.runWithInput(ctx, nil, args...)
}

func (g *gitRunner) runWithInput(ctx context.Context, stdin io.Reader, args ...string) (string, error) {
	var stdout bytes.Buffer
	err := g.runWithIO(ctx, stdin, &stdout, args...)
	if err != nil {
		return sanitizeToken(stdout.String(), g.creds.Token), err
	}
	return stdout.String(), nil
}

func (g *gitRunner) commandArgsAndEnv(args ...string) ([]string, []string, error) {
	emptyCfg, err := ensureEmptyGitConfigFile(g.repoDir)
	if err != nil {
		return nil, nil, err
	}
	fullArgs := make([]string, 0, len(args)+26)
	fullArgs = append(fullArgs,
		"-c", "user.name=armari",
		"-c", "user.email=sync@armari.invalid",
		"-c", "core.hooksPath="+emptyCfg,
		"-c", "core.autocrlf=false",
		"-c", "core.safecrlf=false",
		"-c", "commit.gpgsign=false",
		"-c", "tag.gpgsign=false",
		"-c", "credential.helper=",
		"-c", "http.followRedirects=false",
		"-c", "protocol.allow=never",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.http.allow=always",
		"-c", "protocol.file.allow=always",
	)
	fullArgs = append(fullArgs, args...)

	globalCfg := emptyCfg
	if g.globalConfig != "" {
		globalCfg = g.globalConfig
	}

	env := cleanGitEnv(os.Environ())
	env = append(env,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+globalCfg,
		"GIT_AUTHOR_NAME=armari",
		"GIT_AUTHOR_EMAIL=sync@armari.invalid",
		"GIT_COMMITTER_NAME=armari",
		"GIT_COMMITTER_EMAIL=sync@armari.invalid",
	)
	if g.skipLFS {
		env = append(env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	if len(g.extraEnv) > 0 {
		env = append(env, g.extraEnv...)
	}
	return fullArgs, env, nil
}

func (g *gitRunner) runWithIO(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	fullArgs, env, err := g.commandArgsAndEnv(args...)
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = g.repoDir
	cmd.Stdin = stdin

	var cleanupAskPass func()
	if g.creds.Token != "" {
		askEnv, cleanup, err := prepareAskPassEnv(g.creds)
		if err != nil {
			return fmt.Errorf("prepare GIT_ASKPASS: %w", err)
		}
		cleanupAskPass = cleanup
		env = append(env, askEnv...)
	}
	if cleanupAskPass != nil {
		defer cleanupAskPass()
	}
	cmd.Env = env

	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr

	err = cmd.Run()
	if err != nil {
		errText := sanitizeToken(strings.TrimSpace(stderr.String()), g.creds.Token)
		if errText == "" {
			errText = sanitizeToken(err.Error(), g.creds.Token)
		}
		return fmt.Errorf("git %s: %s: %w", strings.Join(args, " "), errText, err)
	}
	return nil
}

func cleanGitEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "GIT_TRACE") || k == "GIT_CURL_VERBOSE" {
			continue
		}
		switch k {
		case "GIT_ASKPASS", "SSH_ASKPASS", "GIT_TERMINAL_PROMPT", "GIT_LFS_SKIP_SMUDGE",
			"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_CONFIG", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
			"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL":
			continue
		}
		out = append(out, kv)
	}
	return out
}

func prepareAskPassEnv(creds armsync.Credentials) ([]string, func(), error) {
	dir, err := os.MkdirTemp("", "armari-askpass-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
	}

	user := creds.Username
	if user == "" {
		user = "x-access-token"
	}
	userFile := filepath.Join(dir, "user")
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(userFile, []byte(user+"\n"), 0o600); err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := os.WriteFile(tokenFile, []byte(creds.Token+"\n"), 0o600); err != nil {
		cleanup()
		return nil, nil, err
	}

	var scriptPath string
	var scriptBody string
	if runtime.GOOS == "windows" {
		scriptPath = filepath.Join(dir, "askpass.bat")
		scriptBody = windowsAskPassScript()
	} else {
		scriptPath = filepath.Join(dir, "askpass.sh")
		scriptBody = "#!/bin/sh\ncase \"$1\" in\n  [Uu]sername*) cat \"$ARMARI_ASKPASS_USER\" ;;\n  *) cat \"$ARMARI_ASKPASS_TOKEN\" ;;\nesac\n"
	}
	if err := os.WriteFile(scriptPath, []byte(scriptBody), 0o700); err != nil {
		cleanup()
		return nil, nil, err
	}

	env := []string{
		"GIT_ASKPASS=" + scriptPath,
		"ARMARI_ASKPASS_USER=" + userFile,
		"ARMARI_ASKPASS_TOKEN=" + tokenFile,
	}
	return env, cleanup, nil
}

func windowsAskPassScript() string {
	// Quote assignment under DisableDelayedExpansion so cmd metacharacters
	// (&, |, >, <, ^, !) in the git prompt are never executed as commands, then
	// inspect the prefix with EnableDelayedExpansion so the expanded value is
	// not re-parsed by cmd.exe.
	return "@echo off\r\n" +
		"setlocal DisableDelayedExpansion\r\n" +
		"set \"p=%~1\"\r\n" +
		"setlocal EnableDelayedExpansion\r\n" +
		"if /i \"!p:~0,8!\"==\"Username\" (\r\n" +
		"  type \"!ARMARI_ASKPASS_USER!\"\r\n" +
		") else (\r\n" +
		"  type \"!ARMARI_ASKPASS_TOKEN!\"\r\n" +
		")\r\n"
}

func defaultLFSEndpoint(remoteURL string) string {
	u := strings.TrimRight(strings.TrimSpace(remoteURL), "/")
	if armsync.IsLocalFileURL(u) {
		return u
	}
	if strings.HasSuffix(u, ".git") {
		return u + "/info/lfs"
	}
	return u + ".git/info/lfs"
}

func sanitizeToken(s, token string) string {
	s = armsync.RedactURLCredentials(s)
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

// ensureGitRepo initializes or validates the internal git repository under
// <dataDir>/sync/<remoteID>/git-repo. Git NEVER runs inside libraryDir.
func ensureGitRepo(ctx context.Context, gitRepoDir, remoteURL, branch string) error {
	if branch == "" {
		branch = armsync.DefaultBranch
	}
	if err := armsync.ValidateGitBranchName(branch); err != nil {
		return err
	}
	cleanURL, err := armsync.ValidateRemoteURL(remoteURL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(gitRepoDir, 0o755); err != nil {
		return fmt.Errorf("create git state repo dir: %w", err)
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}

	gitDir := filepath.Join(gitRepoDir, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		if _, err := g.run(ctx, "init", "-b", branch); err != nil {
			return err
		}
	} else {
		removeStaleGitLocks(gitRepoDir)
	}
	emptyCfg, err := ensureEmptyGitConfigFile(gitRepoDir)
	if err != nil {
		return err
	}
	existing, err := g.run(ctx, "remote", "get-url", "origin")
	if err != nil {
		if _, err := g.run(ctx, "remote", "add", "origin", cleanURL); err != nil {
			return err
		}
	} else if strings.TrimSpace(existing) != cleanURL {
		if _, err := g.run(ctx, "remote", "set-url", "origin", cleanURL); err != nil {
			return err
		}
	}

	// L4: Skip redundant repo-local `git config` subprocesses once the marker
	// confirms this repo was already configured with the current emptyCfg and
	// pinned LFS endpoint (preventing remote .lfsconfig from redirecting LFS
	// traffic or credentials to another host).
	lfsEndpoint := defaultLFSEndpoint(cleanURL)
	configStampPath := filepath.Join(gitDir, "armari-config-stamp")
	wantStamp := "v2\n" + emptyCfg + "\n" + lfsEndpoint + "\n"
	if curStamp, sErr := os.ReadFile(configStampPath); sErr != nil || string(curStamp) != wantStamp {
		// Configure LFS filters and safe repo-local defaults without installing any
		// client git hooks (hooks are disabled via core.hooksPath; LFS objects are
		// pushed explicitly via `git lfs push` in pushRemoteBranch).
		for _, kv := range [][2]string{
			{"user.name", "armari"},
			{"user.email", "sync@armari.invalid"},
			{"core.autocrlf", "false"},
			{"core.safecrlf", "false"},
			{"core.hooksPath", emptyCfg},
			{"commit.gpgsign", "false"},
			{"tag.gpgsign", "false"},
			{"http.followRedirects", "false"},
			{"lfs.url", lfsEndpoint},
			{"lfs.pushurl", lfsEndpoint},
			{"remote.origin.lfsurl", lfsEndpoint},
			{"remote.origin.lfspushurl", lfsEndpoint},
			{"filter.lfs.clean", "git-lfs clean -- %f"},
			{"filter.lfs.smudge", "git-lfs smudge -- %f"},
			{"filter.lfs.process", "git-lfs filter-process"},
			{"filter.lfs.required", "true"},
		} {
			if _, err := g.run(ctx, "config", "--local", kv[0], kv[1]); err != nil {
				return fmt.Errorf("configure local git %s: %w", kv[0], err)
			}
		}
		_ = armsync.WriteFileAtomicFsync(configStampPath, []byte(wantStamp))
	}

	headRef, err := g.run(ctx, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || strings.TrimSpace(headRef) != "refs/heads/"+branch {
		if hasHeadCommit(ctx, g) {
			if _, err := g.run(ctx, "checkout", "-B", branch); err != nil {
				return err
			}
		} else {
			if _, err := g.run(ctx, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
				return err
			}
		}
	}
	return nil
}

func hasHeadCommit(ctx context.Context, g *gitRunner) bool {
	_, err := g.run(ctx, "rev-parse", "--verify", "--quiet", "HEAD")
	return err == nil
}

func removeStaleGitLocks(gitRepoDir string) {
	gitDir := filepath.Join(gitRepoDir, ".git")
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return
	}
	topLocks := []string{
		"index.lock",
		"HEAD.lock",
		"packed-refs.lock",
		"config.lock",
		"shallow.lock",
	}
	for _, name := range topLocks {
		_ = os.Remove(filepath.Join(gitDir, name))
	}
	refsDir := filepath.Join(gitDir, "refs")
	_ = filepath.WalkDir(refsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(d.Name(), ".lock") {
			_ = os.Remove(path)
		}
		return nil
	})
}

func readGitImportedRev(ctx context.Context, q armsync.SQLQuerier, remoteID string) (string, error) {
	var val string
	err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, armsync.MetaKeyGitImportedRev(remoteID)).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(val), nil
}

// recoverGitRepo resets the internal state-dir git repository cleanly to the
// last SQLite-committed revision (meta['sync:git_imported_rev:<remoteID>']), clearing any
// stale lock files or leftover MERGE_* state. Because gitRepoDir is separate
// from libraryDir, this NEVER touches user PDFs in libraryDir.
func recoverGitRepo(ctx context.Context, q armsync.SQLQuerier, remoteID, gitRepoDir, branch string) (string, error) {
	if branch == "" {
		branch = armsync.DefaultBranch
	}
	removeStaleGitLocks(gitRepoDir)
	_ = os.Remove(filepath.Join(gitRepoDir, ".git", "MERGE_HEAD"))
	_ = os.Remove(filepath.Join(gitRepoDir, ".git", "MERGE_MSG"))
	_ = os.Remove(filepath.Join(gitRepoDir, ".git", "MERGE_MODE"))

	importedRev, err := readGitImportedRev(ctx, q, remoteID)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", armsync.MetaKeyGitImportedRev(remoteID), err)
	}

	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	if importedRev != "" {
		if _, verifyErr := g.run(ctx, "rev-parse", "--verify", "--quiet", importedRev+"^{commit}"); verifyErr == nil {
			if err := updateGitRepoHead(ctx, gitRepoDir, branch, importedRev); err != nil {
				return "", err
			}
			return importedRev, nil
		}
	}

	// No previously imported commit exists in SQLite (or unreachable): reset
	// internal git repo to unborn state cleanly.
	if err := resetGitRepoUnborn(ctx, g, gitRepoDir, branch); err != nil {
		return "", err
	}
	return "", nil
}

// resetGitRepoUnborn deletes refs/heads/<branch>, removes .git/index, and
// points HEAD at unborn refs/heads/<branch> when HEAD currently resolves to a
// commit. Fails closed on any ref-reset or index removal error.
func resetGitRepoUnborn(ctx context.Context, g *gitRunner, gitRepoDir, branch string) error {
	if !hasHeadCommit(ctx, g) {
		return nil
	}
	if _, err := g.run(ctx, "update-ref", "-d", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("delete unpushed git state branch %s: %w", branch, err)
	}
	if err := os.Remove(filepath.Join(gitRepoDir, ".git", "index")); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove git state index: %w", err)
	}
	if _, err := g.run(ctx, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("reset unborn git state HEAD to %s: %w", branch, err)
	}
	return nil
}

// resolveRemoteKnownGitParent ensures a new local Git commit is never parented
// on an unpushed commit (such as an unpushed merge commit recorded in
// meta['sync:git_imported_rev:<remoteID>'], L3/N1). If rev is not already reachable from the
// remote-tracking ref (or remote.LastSyncRev), fall back to their merge-base
// (or unborn state if none) and reset the state repo branch to it so unpushed
// commits and their LFS objects are never pushed to the remote. Fails closed on
// any ref-reset error.
func resolveRemoteKnownGitParent(ctx context.Context, gitRepoDir, branch, rev, lastSyncRev string) (string, error) {
	if rev == "" {
		return "", nil
	}
	if branch == "" {
		branch = armsync.DefaultBranch
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	known := ""
	if out, err := g.run(ctx, "rev-parse", "--verify", "--quiet", "refs/remotes/origin/"+branch+"^{commit}"); err == nil {
		known = strings.TrimSpace(out)
	}
	if known == "" {
		known = strings.TrimSpace(lastSyncRev)
		if known != "" {
			if _, err := g.run(ctx, "rev-parse", "--verify", "--quiet", known+"^{commit}"); err != nil {
				known = ""
			}
		}
	}
	if known == "" {
		if err := resetGitRepoUnborn(ctx, g, gitRepoDir, branch); err != nil {
			return "", err
		}
		return "", nil
	}
	if rev == known || isAncestorCommit(ctx, gitRepoDir, rev, known) {
		return rev, nil
	}
	mb := mergeBaseCommit(ctx, gitRepoDir, rev, known)
	if mb != "" {
		if err := updateGitRepoHead(ctx, gitRepoDir, branch, mb); err != nil {
			return "", err
		}
	} else {
		if err := resetGitRepoUnborn(ctx, g, gitRepoDir, branch); err != nil {
			return "", err
		}
	}
	return mb, nil
}

// updateGitRepoHead advances refs/heads/<branch> inside gitRepoDir (NEVER
// libraryDir) and resets gitRepoDir's pointer-only working tree cleanly.
func updateGitRepoHead(ctx context.Context, gitRepoDir, branch, rev string) error {
	if branch == "" {
		branch = armsync.DefaultBranch
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	if _, err := g.run(ctx, "update-ref", "refs/heads/"+branch, rev); err != nil {
		return fmt.Errorf("update git state branch %s to %s: %w", branch, rev, err)
	}
	if _, err := g.run(ctx, "symbolic-ref", "HEAD", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("point git state HEAD to %s: %w", branch, err)
	}
	if _, err := g.run(ctx, "reset", "--hard", rev); err != nil {
		return fmt.Errorf("reset git state repo to %s: %w", rev, err)
	}
	return nil
}

func fetchRemoteBranch(ctx context.Context, gitRepoDir, branch string, creds armsync.Credentials, onDemandPDF bool) (remoteRev string, exists bool, err error) {
	g := &gitRunner{
		repoDir: gitRepoDir,
		creds:   creds,
		skipLFS: onDemandPDF,
	}

	// Check whether remote has the exact branch ref before fetching so a
	// suffix-matching ref such as refs/heads/archive/<branch> is never matched.
	lsOut, err := g.run(ctx, "ls-remote", "--heads", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", false, err
	}
	if strings.TrimSpace(lsOut) == "" {
		return "", false, nil
	}

	refspec := fmt.Sprintf("refs/heads/%s:refs/remotes/origin/%s", branch, branch)
	if _, err := g.run(ctx, "fetch", "origin", refspec); err != nil {
		return "", false, err
	}
	revOut, err := g.run(ctx, "rev-parse", "refs/remotes/origin/"+branch)
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(revOut), true, nil
}

func isAncestorCommit(ctx context.Context, gitRepoDir, ancestor, descendant string) bool {
	if ancestor == "" || descendant == "" {
		return false
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	_, err := g.run(ctx, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

func mergeBaseCommit(ctx context.Context, gitRepoDir, revA, revB string) string {
	if revA == "" || revB == "" {
		return ""
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	out, err := g.run(ctx, "merge-base", revA, revB)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func remoteDeviceNameFromCommit(ctx context.Context, gitRepoDir, rev string) string {
	if rev == "" {
		return "remote"
	}
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	out, err := g.run(ctx, "log", "-1", "--format=%an", rev)
	if err != nil {
		return "remote"
	}
	author := strings.TrimSpace(out)
	if author == "" {
		return "remote"
	}
	if strings.HasPrefix(author, "armari (") && strings.HasSuffix(author, ")") {
		inner := strings.TrimSpace(author[len("armari (") : len(author)-1])
		if inner != "" {
			return inner
		}
	}
	return author
}

// gitTreeReader reads metadata and note blobs from a specific git commit revision
// using `git ls-tree -r -z` and `git cat-file --batch`.
type gitTreeReader struct {
	repoDir string
	rev     string
	blobs   map[string]string // relPath -> git object hash
	files   []string
	cache   map[string][]byte
}

func newGitTreeReader(ctx context.Context, gitRepoDir, rev string) (*gitTreeReader, error) {
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	out, err := g.run(ctx, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %w", rev, err)
	}
	blobs := make(map[string]string)
	var files []string
	var metaTargets []string
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		oid := fields[2]
		blobs[relPath] = oid
		files = append(files, relPath)
		if strings.HasSuffix(relPath, ".json") || strings.HasSuffix(relPath, ".md") ||
			relPath == ".gitattributes" || relPath == ".gitignore" {
			metaTargets = append(metaTargets, relPath)
		}
	}

	cache := make(map[string][]byte, len(metaTargets))
	if len(metaTargets) > 0 {
		if err := batchCatFiles(ctx, gitRepoDir, blobs, metaTargets, cache); err != nil {
			return nil, err
		}
	}

	return &gitTreeReader{
		repoDir: gitRepoDir,
		rev:     rev,
		blobs:   blobs,
		files:   files,
		cache:   cache,
	}, nil
}

func batchCatFiles(ctx context.Context, repoDir string, blobs map[string]string, paths []string, cache map[string][]byte) error {
	var inBuf bytes.Buffer
	for _, p := range paths {
		inBuf.WriteString(blobs[p])
		inBuf.WriteByte('\n')
	}

	fullArgs, env, err := (&gitRunner{repoDir: repoDir, skipLFS: true}).commandArgsAndEnv("cat-file", "--batch")
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = repoDir
	cmd.Stdin = &inBuf
	cmd.Env = env

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}

	r := bufio.NewReader(stdout)
	for _, p := range paths {
		header, err := r.ReadString('\n')
		if err != nil {
			_ = cmd.Wait()
			return fmt.Errorf("read cat-file header for %s: %w", p, err)
		}
		header = strings.TrimSuffix(header, "\n")
		parts := strings.Split(header, " ")
		if len(parts) < 3 || parts[1] == "missing" {
			continue
		}
		size, err := strconv.Atoi(parts[2])
		if err != nil {
			_ = cmd.Wait()
			return fmt.Errorf("parse cat-file size %q: %w", header, err)
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			_ = cmd.Wait()
			return fmt.Errorf("read cat-file body for %s: %w", p, err)
		}
		// Consume trailing newline after object contents.
		if _, err := r.ReadByte(); err != nil {
			_ = cmd.Wait()
			return err
		}
		cache[p] = data
	}

	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git cat-file --batch: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

func (t *gitTreeReader) ListFiles() ([]string, error) {
	return t.files, nil
}

func (t *gitTreeReader) ReadFile(relPath string) ([]byte, bool, error) {
	b, ok := t.cache[relPath]
	return b, ok, nil
}

type gitTreeEntry struct {
	mode string
	oid  string
}

func listGitTreeEntries(ctx context.Context, gitRepoDir, rev string) (map[string]gitTreeEntry, error) {
	g := &gitRunner{repoDir: gitRepoDir, skipLFS: true}
	out, err := g.run(ctx, "ls-tree", "-r", "-z", rev)
	if err != nil {
		return nil, fmt.Errorf("ls-tree %s: %w", rev, err)
	}
	entries := make(map[string]gitTreeEntry)
	for _, entry := range strings.Split(out, "\x00") {
		if entry == "" {
			continue
		}
		meta, relPath, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		entries[relPath] = gitTreeEntry{
			mode: fields[0],
			oid:  fields[2],
		}
	}
	return entries, nil
}

func extractOpaqueGitTreeEntries(ctx context.Context, gitRepoDir, rev string, opaquePaperIDs map[string]bool) (map[string]gitTreeEntry, error) {
	if rev == "" || len(opaquePaperIDs) == 0 {
		return nil, nil
	}
	entries, err := listGitTreeEntries(ctx, gitRepoDir, rev)
	if err != nil {
		return nil, err
	}
	out := make(map[string]gitTreeEntry)
	for rel, entry := range entries {
		if pid := armsync.PaperIDFromRelPath(rel); pid != "" && opaquePaperIDs[pid] {
			out[rel] = entry
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

func gitBlobOID(data []byte) string {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func hasAnyCachedLFSObject(gitRepoDir string) bool {
	root := filepath.Join(gitRepoDir, ".git", "lfs", "objects")
	found := false
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func pushRemoteBranch(ctx context.Context, gitRepoDir, branch string, creds armsync.Credentials) (rejected bool, err error) {
	g := &gitRunner{
		repoDir: gitRepoDir,
		creds:   creds,
	}
	// Client git hooks are disabled (core.hooksPath=<empty-gitconfig>, --no-verify), so
	// upload any cached LFS objects explicitly before pushing the git ref.
	if hasAnyCachedLFSObject(gitRepoDir) {
		if _, err = g.run(ctx, "lfs", "push", "origin", "HEAD"); err != nil {
			return false, err
		}
	}
	_, err = g.run(ctx, "push", "--no-verify", "origin", "HEAD:refs/heads/"+branch)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "non-fast-forward") ||
			strings.Contains(msg, "fetch first") ||
			strings.Contains(msg, "[rejected]") {
			return true, err
		}
		return false, err
	}
	return false, nil
}

// pruneLFSCache cleans up pushed LFS objects inside gitRepoDir. MUST only be
// invoked while Engine.syncMu is held (never concurrently from DownloadAttachment).
func pruneLFSCache(ctx context.Context, gitRepoDir string) error {
	g := &gitRunner{repoDir: gitRepoDir}
	_, err := g.run(ctx, "lfs", "prune", "--force")
	return err
}
