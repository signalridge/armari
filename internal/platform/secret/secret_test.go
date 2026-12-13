package secret

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeKeychain struct {
	mu      sync.Mutex
	items   map[string][]byte
	err     error
	getHook func(key string) ([]byte, error)
	calls   atomic.Int32
}

func (f *fakeKeychain) Get(key string) ([]byte, error) {
	f.calls.Add(1)
	if f.getHook != nil {
		return f.getHook(key)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.items[key]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (f *fakeKeychain) Set(key string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	if f.items == nil {
		f.items = make(map[string][]byte)
	}
	f.items[key] = append([]byte(nil), value...)
	return nil
}

func (f *fakeKeychain) Delete(key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	delete(f.items, key)
	return nil
}

func TestKeychainNoSilentFallbackWhenUnavailable(t *testing.T) {
	ctx := context.Background()

	// Nil client -> ErrUnavailable, status unavailable.
	sNil, err := Open(OpenOptions{
		Mode:   ModeDesktop,
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Open desktop nil keychain: %v", err)
	}
	if _, err := sNil.Get(ctx, SlotLLMAPIKey); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Get nil keychain err = %v, want ErrUnavailable", err)
	}
	if err := sNil.Set(ctx, SlotLLMAPIKey, "sk-123"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Set nil keychain err = %v, want ErrUnavailable", err)
	}
	if err := sNil.Delete(ctx, SlotLLMAPIKey); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Delete nil keychain err = %v, want ErrUnavailable", err)
	}
	st, err := sNil.Status(ctx, SlotLLMAPIKey)
	if err != nil {
		t.Fatalf("Status nil keychain err = %v", err)
	}
	if st.Status != StatusUnavailable {
		t.Fatalf("Status = %q, want %q", st.Status, StatusUnavailable)
	}

	// Backend returning errors.ErrUnsupported -> ErrUnavailable, NEVER falls back to memory.
	sUnsup, err := Open(OpenOptions{
		Mode: ModeDesktop,
		Keychain: KeychainOptions{
			Client: &fakeKeychain{err: errors.ErrUnsupported},
		},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Open unsupported keychain: %v", err)
	}
	if err := sUnsup.Set(ctx, SlotAnthropicAPIKey, "sk-ant"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Set unsupported keychain err = %v, want ErrUnavailable", err)
	}
	if _, err := sUnsup.Get(ctx, SlotAnthropicAPIKey); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Get unsupported keychain err = %v, want ErrUnavailable", err)
	}
}

func TestKeychainMutationFreshReadTimeoutAndCancel(t *testing.T) {
	// #7: a read started before Set/Delete must never be joined after Set/Delete returns.
	readStarted := make(chan struct{})
	releaseOldRead := make(chan struct{})
	var callNum atomic.Int32
	fk := &fakeKeychain{
		getHook: func(key string) ([]byte, error) {
			if callNum.Add(1) == 1 {
				close(readStarted)
				<-releaseOldRead
				return []byte("old-secret"), nil
			}
			return []byte("rotated-secret"), nil
		},
	}
	kb := NewKeychainBackend(KeychainOptions{
		Client:      fk,
		ReadTimeout: 2 * time.Second,
	})
	t.Cleanup(func() {
		select {
		case <-releaseOldRead:
		default:
			close(releaseOldRead)
		}
		kb.Wait()
	})

	store := NewStore(kb)
	oldDone := make(chan string, 1)
	go func() {
		v, _ := store.Get(context.Background(), SlotEmbeddingAPIKey)
		oldDone <- v
	}()
	<-readStarted

	if err := store.Set(context.Background(), SlotEmbeddingAPIKey, "rotated-secret"); err != nil {
		t.Fatalf("Set during slow read: %v", err)
	}
	if got, err := store.Get(context.Background(), SlotEmbeddingAPIKey); err != nil || got != "rotated-secret" {
		t.Fatalf("fresh Get after Set = (%q, %v), want (rotated-secret, nil)", got, err)
	}
	close(releaseOldRead)
	if old := <-oldDone; old != "old-secret" {
		t.Fatalf("old Get = %q, want old-secret", old)
	}

	// Timeout marks status as locked.
	block := make(chan struct{})
	kbSlow := NewKeychainBackend(KeychainOptions{
		Client: &fakeKeychain{
			getHook: func(string) ([]byte, error) {
				<-block
				return []byte("late"), nil
			},
		},
		ReadTimeout: 30 * time.Millisecond,
	})
	t.Cleanup(func() {
		kbSlow.Wait()
	})

	slowStore := NewStore(kbSlow)
	if _, err := slowStore.Get(context.Background(), SlotLLMAPIKey); !errors.Is(err, ErrLocked) {
		t.Fatalf("slow Get err = %v, want ErrLocked", err)
	}
	st, err := slowStore.Status(context.Background(), SlotLLMAPIKey)
	if err != nil {
		t.Fatalf("slow Status err = %v", err)
	}
	if st.Status != StatusLocked {
		t.Fatalf("slow Status = %q, want %q", st.Status, StatusLocked)
	}

	// Context cancellation returns promptly without waiting for ReadTimeout.
	kbCancel := NewKeychainBackend(KeychainOptions{
		Client: &fakeKeychain{
			getHook: func(string) ([]byte, error) {
				<-block
				return nil, nil
			},
		},
		ReadTimeout: 5 * time.Second,
	})
	t.Cleanup(func() {
		kbCancel.Wait()
	})
	// Register close(block) last so LIFO cleanup unblocks workers before Wait().
	t.Cleanup(func() {
		close(block)
	})

	cctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if _, err := kbCancel.Get(cctx, SlotMCPHTTPToken); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Get err = %v, want context.Canceled", err)
	}
}

func TestEnvAndReadOnlyFileBackendsAndHeadlessChain(t *testing.T) {
	ctx := context.Background()
	credDir := t.TempDir()

	// Exact normalized slot names are required in credential directories (no lossy fallback).
	if err := os.WriteFile(filepath.Join(credDir, SlotAnthropicAPIKey), []byte("ant-from-file\n"), 0o600); err != nil {
		t.Fatalf("write cred file: %v", err)
	}
	syncSlot, err := SyncRemoteTokenSlot("rem-42")
	if err != nil {
		t.Fatalf("SyncRemoteTokenSlot: %v", err)
	}
	// Colon-containing filenames (sync:remote:<id>:token) are illegal on Windows NTFS.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(credDir, syncSlot), []byte("sync-from-file\r\n"), 0o600); err != nil {
			t.Fatalf("write sync cred file: %v", err)
		}
	}

	env := map[string]string{
		"ARMARI_SECRET_LLM_API_KEY": "llm-from-env",
		EnvCredentialsDirectory:     credDir,
	}
	store, err := Open(OpenOptions{
		Mode:   ModeHeadless,
		Getenv: func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("Open headless: %v", err)
	}

	if got, err := store.Get(ctx, SlotLLMAPIKey); err != nil || got != "llm-from-env" {
		t.Fatalf("Get env = (%q, %v)", got, err)
	}
	if got, err := store.Get(ctx, SlotAnthropicAPIKey); err != nil || got != "ant-from-file" {
		t.Fatalf("Get file = (%q, %v)", got, err)
	}
	if runtime.GOOS != "windows" {
		if got, err := store.Get(ctx, syncSlot); err != nil || got != "sync-from-file" {
			t.Fatalf("Get sync file = (%q, %v)", got, err)
		}
	}
	// Non-existent (or non-local on Windows, e.g. colon-containing) slots in FileBackend
	// must resolve to ErrNotFound / StatusAbsent rather than a root-escape error.
	fbDirect := NewFileBackend(credDir)
	missingSyncSlot, err := SyncRemoteTokenSlot("missing-42")
	if err != nil {
		t.Fatalf("SyncRemoteTokenSlot(missing): %v", err)
	}
	if _, err := fbDirect.Get(ctx, missingSyncSlot); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FileBackend.Get(%q) err = %v, want ErrNotFound", missingSyncSlot, err)
	}
	if stMissing, err := fbDirect.Status(ctx, missingSyncSlot); err != nil || stMissing.Status != StatusAbsent {
		t.Fatalf("FileBackend.Status(%q) = (%+v, %v), want StatusAbsent", missingSyncSlot, stMissing, err)
	}
	if err := store.Set(ctx, SlotLLMAPIKey, "new"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Set headless err = %v, want ErrReadOnly", err)
	}
	if err := store.Delete(ctx, SlotLLMAPIKey); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Delete headless err = %v, want ErrReadOnly", err)
	}

	st, err := store.Status(ctx, SlotEmbeddingAPIKey)
	if err != nil || st.Status != StatusAbsent {
		t.Fatalf("Status missing = (%+v, %v), want absent", st, err)
	}

	// Path escape via symlink inside credDir must be rejected.
	outside := filepath.Join(t.TempDir(), "outside-secret")
	if err := os.WriteFile(outside, []byte("escaped"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(credDir, SlotEmbeddingAPIKey)); err == nil {
		if _, err := store.Get(ctx, SlotEmbeddingAPIKey); err == nil {
			t.Fatal("expected symlink escaping credential root to fail")
		}
	}
}

func TestPlaintextFileBackendOptInAndPermissions(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "secrets-dir")

	// Must require explicit opt-in.
	if _, err := NewPlaintextFileBackend(PlaintextFileOptions{Dir: dir, OptIn: false}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("OptIn=false err = %v, want ErrUnavailable", err)
	}

	b, err := NewPlaintextFileBackend(PlaintextFileOptions{Dir: dir, OptIn: true})
	if err != nil {
		t.Fatalf("NewPlaintextFileBackend: %v", err)
	}
	s := NewStore(b)

	if err := s.SetFromReader(ctx, SlotLLMAPIKey, strings.NewReader("sk-plain-123\n")); err != nil {
		t.Fatalf("SetFromReader: %v", err)
	}
	if err := s.Set(ctx, "sync_remote:r1:token", "tok-r1"); err != nil {
		t.Fatalf("Set legacy sync_remote: %v", err)
	}

	// Verify 0700 dir and 0600 file permissions on Unix.
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat dir: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("dir perm = %04o, want 0700", dirInfo.Mode().Perm())
		}
		fileInfo, err := os.Stat(filepath.Join(dir, defaultPlaintextFileName))
		if err != nil {
			t.Fatalf("stat file: %v", err)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("file perm = %04o, want 0600", fileInfo.Mode().Perm())
		}
	}

	// Re-open and read back via unified prefix.
	b2, err := NewPlaintextFileBackend(PlaintextFileOptions{Dir: dir, OptIn: true})
	if err != nil {
		t.Fatalf("reopen plaintext: %v", err)
	}
	s2 := NewStore(b2)
	if got, err := s2.Get(ctx, SlotLLMAPIKey); err != nil || got != "sk-plain-123" {
		t.Fatalf("Get after reopen = (%q, %v)", got, err)
	}
	if got, err := s2.Get(ctx, "sync:remote:r1:token"); err != nil || got != "tok-r1" {
		t.Fatalf("Get unified sync slot = (%q, %v)", got, err)
	}

	if err := s2.Delete(ctx, SlotLLMAPIKey); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if st, err := s2.Status(ctx, SlotLLMAPIKey); err != nil || st.Status != StatusAbsent {
		t.Fatalf("Status after Delete = (%+v, %v), want absent", st, err)
	}

	// Widening permissions on Unix must fail closed with ErrInsecurePermissions.
	if runtime.GOOS != "windows" {
		secFile := filepath.Join(dir, defaultPlaintextFileName)
		if err := os.Chmod(secFile, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		if _, err := s2.Get(ctx, "sync:remote:r1:token"); !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("Get with 0644 file err = %v, want ErrInsecurePermissions", err)
		}
		_ = os.Chmod(secFile, 0o600)
		if err := os.Chmod(dir, 0o755); err != nil {
			t.Fatalf("chmod dir 0755: %v", err)
		}
		if _, err := s2.Get(ctx, "sync:remote:r1:token"); !errors.Is(err, ErrInsecurePermissions) {
			t.Fatalf("Get with 0755 dir err = %v, want ErrInsecurePermissions", err)
		}
	}
}

func TestConfigRefResolutionAndPrefixUnification(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryBackend()
	if err := mem.Set(ctx, "sync:remote:abc:token", "sync-tok-abc"); err != nil {
		t.Fatalf("mem.Set: %v", err)
	}

	refFile := filepath.Join(t.TempDir(), "api.key")
	if err := os.WriteFile(refFile, []byte("file-key-xyz\n"), 0o600); err != nil {
		t.Fatalf("write ref file: %v", err)
	}

	store := &Store{
		backend: mem,
		getenv: func(k string) string {
			if k == "MY_API_KEY" {
				return "env-key-999"
			}
			return ""
		},
	}

	if got, err := store.ResolveRef(ctx, Ref{Env: "MY_API_KEY"}); err != nil || got != "env-key-999" {
		t.Fatalf("ResolveRef env = (%q, %v)", got, err)
	}
	if got, err := store.ResolveRef(ctx, Ref{File: refFile}); err != nil || got != "file-key-xyz" {
		t.Fatalf("ResolveRef file = (%q, %v)", got, err)
	}
	// Legacy sync_remote: resolves to unified sync:remote: slot.
	if got, err := store.ResolveRef(ctx, Ref{Store: "sync_remote:abc:token"}); err != nil || got != "sync-tok-abc" {
		t.Fatalf("ResolveRef unified store = (%q, %v)", got, err)
	}
	if got := ServiceForSlot("sync_remote:abc:token"); got != "sync" {
		t.Fatalf("ServiceForSlot(sync_remote:...) = %q, want sync", got)
	}

	// {command=...} must fail explicitly with ErrCommandRefUnsupported.
	if _, err := store.ResolveRef(ctx, Ref{Command: []string{"pass", "show", "armari"}}); !errors.Is(err, ErrCommandRefUnsupported) {
		t.Fatalf("command ref err = %v, want ErrCommandRefUnsupported", err)
	}
	// Empty ref must be rejected.
	if _, err := store.ResolveRef(ctx, Ref{}); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("empty ref err = %v, want ErrInvalidRef", err)
	}
	// Ambiguous ref with two fields must be rejected.
	if err := (Ref{Env: "A", Store: "B"}).Validate(); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("ambiguous ref err = %v, want ErrInvalidRef", err)
	}
}

func TestServiceHasNoGetMethod(t *testing.T) {
	t.Parallel()
	svType := reflect.TypeOf(&Service{})
	for i := 0; i < svType.NumMethod(); i++ {
		name := svType.Method(i).Name
		if strings.Contains(strings.ToLower(name), "get") {
			t.Fatalf("Service must not expose any Get method over transports, found %q", name)
		}
	}
}

func TestMemoryBackendSelectionViaEnv(t *testing.T) {
	t.Setenv(EnvSecretStore, "memory")
	store, err := Open(OpenOptions{Mode: ModeDesktop})
	if err != nil {
		t.Fatalf("Open memory: %v", err)
	}
	if store.BackendName() != "memory" {
		t.Fatalf("BackendName = %q, want memory", store.BackendName())
	}

	sv := store.Service()
	if err := sv.SetFromReader(context.Background(), SlotMCPHTTPToken, strings.NewReader("mcp-tok\n")); err != nil {
		t.Fatalf("Service.SetFromReader: %v", err)
	}
	statuses, err := sv.Statuses(context.Background(), nil)
	if err != nil {
		t.Fatalf("Service.Statuses: %v", err)
	}
	var found bool
	for _, st := range statuses {
		if st.Slot == SlotMCPHTTPToken {
			found = true
			if st.Status != StatusConfigured {
				t.Fatalf("MCP token status = %q, want configured", st.Status)
			}
		}
	}
	if !found {
		t.Fatal("mcp_http_token missing from Statuses")
	}
}

func TestRegression(t *testing.T) {
	ctx := context.Background()

	// #8: ARMARI_SECRET_STORE=env must not hijack desktop backend selection.
	t.Setenv(EnvSecretStore, "env")
	sDesktop, err := Open(OpenOptions{Mode: ModeDesktop})
	if err != nil {
		t.Fatalf("Open desktop: %v", err)
	}
	if sDesktop.BackendName() != "keychain" {
		t.Fatalf("BackendName with ARMARI_SECRET_STORE=env = %q, want keychain", sDesktop.BackendName())
	}

	// #8: Present but empty Command slice in Ref must fail validation.
	if err := (Ref{Env: "EXAMPLE", Command: []string{}}).Validate(); !errors.Is(err, ErrInvalidRef) {
		t.Fatalf("Ref{Env, Command: []string{}} err = %v, want ErrInvalidRef", err)
	}
	if err := (Ref{Command: []string{}}).Validate(); !errors.Is(err, ErrCommandRefUnsupported) {
		t.Fatalf("Ref{Command: []string{}} err = %v, want ErrCommandRefUnsupported", err)
	}

	// #9: Oversized stdin and credential files must fail, never silently truncate.
	oversized := strings.Repeat("a", MaxSecretSize+7)
	if _, err := ReadSecretFromReader(strings.NewReader(oversized)); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("oversized stdin err = %v, want ErrInvalidValue", err)
	}
	if _, err := ReadSecretFromReader(strings.NewReader(strings.Repeat("a", MaxSecretSize+1))); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("MaxSecretSize+1 stdin err = %v, want ErrInvalidValue", err)
	}
	if _, err := ReadSecretFromReader(strings.NewReader(strings.Repeat("a", MaxSecretSize) + "\n\n")); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("MaxSecretSize+double-LF stdin err = %v, want ErrInvalidValue", err)
	}
	exactCRLF := strings.Repeat("a", MaxSecretSize) + "\r\n"
	if got, err := ReadSecretFromReader(strings.NewReader(exactCRLF)); err != nil || len(got) != MaxSecretSize {
		t.Fatalf("exact MaxSecretSize+CRLF = (len=%d, %v), want (len=%d, nil)", len(got), err, MaxSecretSize)
	}
	if got, err := ReadSecretFromReader(strings.NewReader("abc\r")); err != nil || got != "abc\r" {
		t.Fatalf("lone CR = (%q, %v), want (abc\\r, nil)", got, err)
	}

	// #8: Caller selects plaintext backend from config (not env).
	pfStore, err := Open(OpenOptions{
		Backend: BackendPlaintextFile,
		PlaintextFile: PlaintextFileOptions{
			Dir:   filepath.Join(t.TempDir(), "cfg-plain"),
			OptIn: true,
		},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatalf("Open BackendPlaintextFile: %v", err)
	}
	if pfStore.BackendName() != "plaintext_file" {
		t.Fatalf("BackendName = %q, want plaintext_file", pfStore.BackendName())
	}
	credDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir, SlotLLMAPIKey), []byte(oversized), 0o600); err != nil {
		t.Fatalf("write oversized cred: %v", err)
	}
	fb := NewFileBackend(credDir)
	if _, err := fb.Get(ctx, SlotLLMAPIKey); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("oversized file backend err = %v, want ErrInvalidValue", err)
	}

	// #10: No lossy punctuation->underscore mapping across distinct slots.
	eb := NewEnvBackend(func(k string) string {
		if k == "ARMARI_SECRET_PROVIDER_A" {
			return "secret-for-underscore"
		}
		return ""
	})
	if _, err := eb.Get(ctx, "provider.a"); !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrInvalidSlot) {
		t.Fatalf("EnvBackend(provider.a) got unexpected err=%v (must not resolve ARMARI_SECRET_PROVIDER_A)", err)
	}

	credDir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(credDir2, "provider_a"), []byte("file-underscore\n"), 0o600); err != nil {
		t.Fatalf("write provider_a: %v", err)
	}
	fb2 := NewFileBackend(credDir2)
	if _, err := fb2.Get(ctx, "provider.a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("FileBackend(provider.a) err = %v, want ErrNotFound", err)
	}
}
