package modelstore

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

func syntheticModelSpec(t *testing.T, id string, files map[string][]byte) ModelSpec {
	t.Helper()
	expected := make([]ModelFileSpec, 0, len(files))
	required := make([]string, 0, len(files))
	for rel, data := range files {
		expected = append(expected, ModelFileSpec{
			Path:   rel,
			Size:   int64(len(data)),
			SHA256: hashBytesSHA256(data),
		})
		required = append(required, rel)
	}
	return ModelSpec{
		CanonicalID:      id,
		Aliases:          []string{id},
		Kind:             KindEmbedding,
		Provider:         "builtin",
		ModelRevision:    id + "@1",
		UpstreamRevision: "1111111111111111111111111111111111111111",
		RequiredFiles:    required,
		ExpectedFiles:    expected,
		Pooling:          PoolingNone,
		Preparable:       true,
		Downloadable:     true,
		Loadable:         true,
		Profile: &ModelProfileSpec{
			Name:          id,
			Provider:      "builtin",
			Model:         id,
			ModelRevision: "1111111111111111111111111111111111111111",
			Dimension:     256,
			Pooling:       PoolingNone,
		},
	}
}

func withTempCatalogSpec(t *testing.T, spec ModelSpec) {
	t.Helper()
	orig := append([]ModelSpec(nil), catalogSpecs...)
	t.Cleanup(func() {
		catalogSpecs = orig
	})
	catalogSpecs = append([]ModelSpec{spec}, orig...)
}

func writeSourceDirFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for rel, data := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestImportVerifyMemoAndTamperDetection(t *testing.T) {
	vaultRoot := filepath.Join(t.TempDir(), "models")
	srcDir := filepath.Join(t.TempDir(), "src")

	files := map[string][]byte{
		"config.json":     []byte(`{"hidden_size": 256}`),
		"tokenizer.json":  []byte(`{"model":{"type":"Unigram"}}`),
		"onnx/model.onnx": []byte("fake-onnx-binary-payload-0123456789"),
	}
	writeSourceDirFiles(t, srcDir, files)

	spec := syntheticModelSpec(t, "test/synth-embed", files)
	withTempCatalogSpec(t, spec)

	rec, err := ImportLocalModel(vaultRoot, spec.CanonicalID, srcDir)
	if err != nil {
		t.Fatalf("ImportLocalModel failed: %v", err)
	}
	if rec.ModelID != spec.CanonicalID {
		t.Fatalf("unexpected record model ID %q", rec.ModelID)
	}

	// First full verify updates/uses digests; second non-full verify hits fast memo on unix.
	repFull, err := VerifyInstalled(vaultRoot, spec.CanonicalID, true)
	if err != nil || !repFull.Verified || repFull.VerifiedFiles != 3 {
		t.Fatalf("full verify failed: rep=%+v err=%v", repFull, err)
	}
	repFast, err := VerifyInstalled(vaultRoot, spec.CanonicalID, false)
	if err != nil || !repFast.Verified {
		t.Fatalf("fast verify failed: rep=%+v err=%v", repFast, err)
	}
	if trustworthyFileIdentity && !repFast.FastMemoUsed {
		t.Fatalf("expected fast digest memo hit on unix")
	}

	// Tamper with a single byte while keeping identical file length.
	targetFile := filepath.Join(OfflineModelCacheDir(vaultRoot, spec.CanonicalID), "onnx", "model.onnx")
	mutated := append([]byte(nil), files["onnx/model.onnx"]...)
	mutated[0] ^= 0xff
	if err := os.WriteFile(targetFile, mutated, 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := VerifyInstalled(vaultRoot, spec.CanonicalID, false); !errors.Is(err, ErrVerification) {
		t.Fatalf("expected ErrVerification after content tamper (ctime/mtime invalidated memo), got %v", err)
	}

	// Repair and add an unexpected file.
	if err := os.WriteFile(targetFile, files["onnx/model.onnx"], 0o644); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(OfflineModelCacheDir(vaultRoot, spec.CanonicalID), "stray.bin")
	if err := os.WriteFile(extra, []byte("stray"), 0o644); err != nil {
		t.Fatal(err)
	}
	repExtra, err := VerifyInstalled(vaultRoot, spec.CanonicalID, true)
	if !errors.Is(err, ErrVerification) || len(repExtra.UnexpectedFiles) != 1 {
		t.Fatalf("expected unexpected file failure, rep=%+v err=%v", repExtra, err)
	}
	_ = os.Remove(extra)

	if runtime.GOOS != "windows" {
		// Symlink injection in source directory must be rejected.
		badSrc := filepath.Join(t.TempDir(), "bad-src")
		writeSourceDirFiles(t, badSrc, files)
		tok := filepath.Join(badSrc, "tokenizer.json")
		_ = os.Remove(tok)
		if err := os.Symlink(filepath.Join(srcDir, "tokenizer.json"), tok); err != nil {
			t.Fatal(err)
		}
		if _, err := ImportLocalModel(vaultRoot, spec.CanonicalID, badSrc); !errors.Is(err, ErrVerification) {
			t.Fatalf("expected ErrVerification rejecting source symlink, got %v", err)
		}
	}

	if err := DeletePreparedModel(vaultRoot, spec.CanonicalID); err != nil {
		t.Fatalf("DeletePreparedModel failed: %v", err)
	}
	if _, err := CheckPreparedLocal(vaultRoot, spec.CanonicalID, false); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("expected ErrNotInstalled after deletion, got %v", err)
	}
}

func TestJournalRecoveryPreparedAndSwappedBackup(t *testing.T) {
	vaultRoot := filepath.Join(t.TempDir(), "models")
	srcV1 := filepath.Join(t.TempDir(), "v1")
	filesV1 := map[string][]byte{
		"config.json":    []byte(`{"v":1}`),
		"tokenizer.json": []byte(`{"tok":1}`),
	}
	writeSourceDirFiles(t, srcV1, filesV1)
	spec := syntheticModelSpec(t, "test/journal-model", filesV1)
	withTempCatalogSpec(t, spec)

	if _, err := ImportLocalModel(vaultRoot, spec.CanonicalID, srcV1); err != nil {
		t.Fatal(err)
	}

	// Simulate crash during journalStagePrepared: stray staging dir + journal.
	journalPath := modelInstallJournalPath(vaultRoot, spec.CanonicalID)
	strayStaging := filepath.Join(vaultRoot, "staging", "stale-dir")
	if err := os.MkdirAll(strayStaging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := saveInstallJournal(journalPath, installJournal{
		Version:          1,
		Operation:        journalOpInstall,
		ModelID:          spec.CanonicalID,
		Kind:             spec.Kind,
		Provider:         spec.Provider,
		Stage:            journalStagePrepared,
		StagingCacheDir:  strayStaging,
		TargetCacheDir:   OfflineModelCacheDir(vaultRoot, spec.CanonicalID),
		TargetRecordPath: PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := CheckPreparedLocal(vaultRoot, spec.CanonicalID, false); err != nil {
		t.Fatalf("recovery from prepared stage should keep v1 intact, got %v", err)
	}
	if _, err := os.Stat(strayStaging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stray staging dir cleaned up")
	}

	// Concurrent imports under withModelInstallLock must never corrupt the vault.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ImportLocalModel(vaultRoot, spec.CanonicalID, srcV1)
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent import failed: %v", err)
	}
	if rep, err := VerifyInstalled(vaultRoot, spec.CanonicalID, true); err != nil || !rep.Verified {
		t.Fatalf("verify after concurrent imports failed: rep=%+v err=%v", rep, err)
	}
}
