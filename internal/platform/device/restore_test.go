package device

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// TestRestoringBackupWithEmptySecretsDoesNotClearLocalSecrets verifies M-C-24:
// restoring a backup with empty secrets/approvals does not clear local secrets
// or device-local outbound approvals.
func TestRestoringBackupWithEmptySecretsDoesNotClearLocalSecrets(t *testing.T) {
	ctx := context.Background()

	// 1. Create a source library DB and produce a clean backup with empty secrets
	//    (including empty configured_auth_flags in SQLite settings).
	srcData := t.TempDir()
	srcLib := t.TempDir()
	srcDB, err := store.Open(ctx, srcData, store.Options{})
	if err != nil {
		t.Fatalf("open source library db: %v", err)
	}
	if _, err := srcDB.Writer().ExecContext(ctx, `INSERT INTO settings(key, value) VALUES ('configured_auth_flags', '{}')`); err != nil {
		_ = srcDB.Close()
		t.Fatalf("seed empty configured_auth_flags: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "empty-secrets-backup")
	if _, err := srcDB.Backup(ctx, store.BackupOptions{
		DestDir:    backupDir,
		LibraryDir: srcLib,
	}); err != nil {
		_ = srcDB.Close()
		t.Fatalf("Backup: %v", err)
	}
	_ = srcDB.Close()

	// 2. Populate local secrets (in an explicit 0700/0600 plaintext store) and
	//    local device.db approvals in the target device dataDir.
	secretDir := filepath.Join(t.TempDir(), "local-secrets")
	secOpts := secret.OpenOptions{
		Mode:    secret.ModeDesktop,
		Backend: secret.BackendPlaintextFile,
		PlaintextFile: secret.PlaintextFileOptions{
			Dir:   secretDir,
			OptIn: true,
		},
		Getenv: func(string) string { return "" },
	}

	secStore, err := secret.Open(secOpts)
	if err != nil {
		t.Fatalf("secret.Open: %v", err)
	}
	if err := secStore.Set(ctx, secret.SlotLLMAPIKey, "sk-local-llm-keep"); err != nil {
		t.Fatalf("set local llm secret: %v", err)
	}
	syncSlot, err := secret.SyncRemoteTokenSlot("remote-1")
	if err != nil {
		t.Fatalf("SyncRemoteTokenSlot: %v", err)
	}
	if err := secStore.Set(ctx, syncSlot, "tok-local-sync-keep"); err != nil {
		t.Fatalf("set local sync secret: %v", err)
	}

	targetDataDir := t.TempDir()
	targetLibDir := filepath.Join(t.TempDir(), "restored-lib")
	dev, err := Open(ctx, targetDataDir, Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	lib, err := dev.RegisterLibrary(ctx, RegisterLibraryInput{
		Name:          "default",
		DBPath:        filepath.Join(targetDataDir, "armari.db"),
		AttachmentDir: targetLibDir,
		NetworkMode:   NetworkIdentifiersOnly,
	})
	if err != nil {
		_ = dev.Close()
		t.Fatalf("RegisterLibrary: %v", err)
	}
	if _, err := dev.ApproveOutbound(ctx, lib.ID, PurposeLLM, "https://api.example.com"); err != nil {
		_ = dev.Close()
		t.Fatalf("ApproveOutbound: %v", err)
	}
	_ = dev.Close()

	// 3. Restore the backup (with empty secrets) into targetDataDir.
	if err := store.Restore(ctx, backupDir, targetDataDir, store.RestoreOptions{
		LibraryDir: targetLibDir,
	}); err != nil {
		t.Fatalf("store.Restore: %v", err)
	}

	// 4. Verify local secrets are completely intact and live status reports configured.
	reopenedSecrets, err := secret.Open(secOpts)
	if err != nil {
		t.Fatalf("reopen secret store: %v", err)
	}
	if got, err := reopenedSecrets.Get(ctx, secret.SlotLLMAPIKey); err != nil || got != "sk-local-llm-keep" {
		t.Fatalf("local LLM secret after restore = (%q, %v), want sk-local-llm-keep", got, err)
	}
	if got, err := reopenedSecrets.Get(ctx, syncSlot); err != nil || got != "tok-local-sync-keep" {
		t.Fatalf("local sync secret after restore = (%q, %v), want tok-local-sync-keep", got, err)
	}
	if st, err := reopenedSecrets.Status(ctx, secret.SlotLLMAPIKey); err != nil || st.Status != secret.StatusConfigured {
		t.Fatalf("local LLM status after restore = (%+v, %v), want configured", st, err)
	}

	// 5. Verify device.db bindings and outbound approvals remain intact.
	reopenedDev, err := OpenExisting(ctx, targetDataDir, Options{})
	if err != nil {
		t.Fatalf("device.OpenExisting after restore: %v", err)
	}
	defer reopenedDev.Close()

	approved, err := reopenedDev.IsOutboundApproved(ctx, lib.ID, PurposeLLM, "https://api.example.com")
	if err != nil || !approved {
		t.Fatalf("local outbound approval after restore = (%v, %v), want true", approved, err)
	}
}

// TestDesktopTestEnvDataDirPlacesDeviceDBInTempDir confirms that setting
// ARMARI_DATA_DIR (as scripts/desktop-test.sh does) places device.db inside
// that temp directory via config.DataDir().
func TestDesktopTestEnvDataDirPlacesDeviceDBInTempDir(t *testing.T) {
	ctx := context.Background()
	tempData := filepath.Join(t.TempDir(), "desktop-test-data")
	t.Setenv(config.EnvDataDir, tempData)
	t.Setenv(secret.EnvSecretStore, "memory")

	resolved, err := config.DataDir()
	if err != nil {
		t.Fatalf("config.DataDir: %v", err)
	}
	if resolved != tempData {
		t.Fatalf("config.DataDir = %q, want %q", resolved, tempData)
	}

	dev, err := Open(ctx, resolved, Options{})
	if err != nil {
		t.Fatalf("device.Open: %v", err)
	}
	defer dev.Close()

	wantPath := filepath.Join(tempData, DBFileName)
	if dev.DBPath() != wantPath {
		t.Fatalf("device DBPath = %q, want %q", dev.DBPath(), wantPath)
	}
}
