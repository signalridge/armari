package modelstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	toml "github.com/pelletier/go-toml/v2"
)

// PreparedModelRecord is the persisted model.toml record for an installed model.
type PreparedModelRecord struct {
	Version          int          `toml:"version"`
	ModelID          string       `toml:"model_id"`
	Kind             ModelKind    `toml:"kind"`
	Provider         string       `toml:"provider"`
	ModelRevision    string       `toml:"model_revision,omitempty"`
	UpstreamRevision string       `toml:"upstream_revision,omitempty"`
	SourceDir        string       `toml:"source_dir,omitempty"`
	Files            []string     `toml:"files,omitempty"`
	ONNXFile         string       `toml:"onnx_file,omitempty"`
	SafetensorsFile  string       `toml:"safetensors_file,omitempty"`
	Dimension        int          `toml:"dimension,omitempty"`
	Pooling          ModelPooling `toml:"pooling,omitempty"`
	PreparedAtUnixMs int64        `toml:"prepared_at_unix_ms"`
}

// PreparedModelPaths resolves the concrete on-disk paths of an installed model.
type PreparedModelPaths struct {
	Spec            ModelSpec
	Record          PreparedModelRecord
	CacheDir        string
	ONNXPath        string
	SafetensorsPath string
	TokenizerPath   string
}

// ModelStatus describes the installation & verification state of a catalog model.
type ModelStatus struct {
	Spec       ModelSpec
	Installed  bool
	Verified   bool
	CacheDir   string
	RecordPath string
	Record     *PreparedModelRecord
	Verify     *ModelVerifyReport
	TotalBytes int64
}

// EnsureProgress reports live download/verification stages for a model install.
type EnsureProgress struct {
	ModelID     string
	Stage       string // "checking", "downloading", "verifying", "committed"
	CurrentFile string
	FilesDone   int
	FilesTotal  int
	BytesDone   int64
	BytesTotal  int64
}

// EnsureOptions controls EnsurePrepared behavior.
type EnsureOptions struct {
	// HTTPClient must already enforce any outbound consent gate (e.g. privacy.WrapClient).
	// Leaving HTTPClient nil makes EnsurePrepared strictly offline (returns ErrNotInstalled
	// if the model is not already installed on disk).
	HTTPClient      *http.Client
	BaseURL         string
	AllowLocalhost  bool
	ForceRedownload bool
	FullVerify      bool
	Progress        func(EnsureProgress)
}

func buildPreparedModelRecord(spec ModelSpec, sourceDir string, nowUnixMs int64) PreparedModelRecord {
	var dim int
	if spec.Profile != nil {
		dim = spec.Profile.Dimension
	}
	files := make([]string, len(spec.RequiredFiles))
	copy(files, spec.RequiredFiles)
	return PreparedModelRecord{
		Version:          1,
		ModelID:          spec.CanonicalID,
		Kind:             spec.Kind,
		Provider:         spec.Provider,
		ModelRevision:    spec.ModelRevision,
		UpstreamRevision: spec.UpstreamRevision,
		SourceDir:        sourceDir,
		Files:            files,
		ONNXFile:         spec.ONNXFile,
		SafetensorsFile:  spec.SafetensorsFile,
		Dimension:        dim,
		Pooling:          spec.Pooling,
		PreparedAtUnixMs: nowUnixMs,
	}
}

func resolvedPathsFromSpec(vaultRoot string, spec ModelSpec, rec PreparedModelRecord) (PreparedModelPaths, error) {
	cacheDir := OfflineModelCacheDir(vaultRoot, spec.CanonicalID)
	out := PreparedModelPaths{
		Spec:     spec,
		Record:   rec,
		CacheDir: cacheDir,
	}
	if spec.ONNXFile != "" {
		p, err := resolveCacheFilePath(cacheDir, spec.ONNXFile)
		if err != nil {
			return out, err
		}
		out.ONNXPath = p
	}
	if spec.SafetensorsFile != "" {
		p, err := resolveCacheFilePath(cacheDir, spec.SafetensorsFile)
		if err != nil {
			return out, err
		}
		out.SafetensorsPath = p
	}
	tokPath, err := resolveCacheFilePath(cacheDir, "tokenizer.json")
	if err == nil {
		out.TokenizerPath = tokPath
	}
	return out, nil
}

// LoadPreparedModelRecord loads model.toml for spec if present and valid.
func LoadPreparedModelRecord(vaultRoot string, spec ModelSpec) (*PreparedModelRecord, error) {
	recPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)
	data, _, err := readBoundedRegularFile(recPath, MaxPreparedModelRecordBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rec PreparedModelRecord
	if err := toml.Unmarshal(data, &rec); err != nil {
		return nil, formatVerificationErr("corrupt model.toml for %s: %v", spec.CanonicalID, err)
	}
	if rec.Version != 1 || rec.ModelID != spec.CanonicalID {
		return nil, formatVerificationErr("model.toml mismatch for %s", spec.CanonicalID)
	}
	return &rec, nil
}

func checkExistingInstallLocked(vaultRoot string, spec ModelSpec, fullVerify, forceRedownload bool) (PreparedModelPaths, bool, error) {
	cacheDir := OfflineModelCacheDir(vaultRoot, spec.CanonicalID)
	recPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)

	rec, recErr := LoadPreparedModelRecord(vaultRoot, spec)
	hasAnyLocal := rec != nil || recErr != nil || dirExistsAny(cacheDir) || fileExistsAny(recPath)

	if !forceRedownload && hasAnyLocal {
		if recErr != nil {
			return PreparedModelPaths{}, false, recErr
		}
		if rec == nil {
			return PreparedModelPaths{}, false, formatVerificationErr("model cache exists without valid model.toml for %s", spec.CanonicalID)
		}
		if rec.ModelRevision != spec.ModelRevision || rec.Provider != spec.Provider {
			return PreparedModelPaths{}, false, formatVerificationErr("installed revision %q != pinned %q for %s", rec.ModelRevision, spec.ModelRevision, spec.CanonicalID)
		}
		if _, vErr := VerifyModelFiles(cacheDir, spec, fullVerify); vErr != nil {
			return PreparedModelPaths{}, false, vErr
		}
		paths, pErr := resolvedPathsFromSpec(vaultRoot, spec, *rec)
		if pErr != nil {
			return PreparedModelPaths{}, false, pErr
		}
		return paths, true, nil
	}
	return PreparedModelPaths{}, false, nil
}

// EnsurePrepared verifies an already-installed model under vaultRoot or downloads it
// if not installed and opts.HTTPClient is non-nil.
// Install locks are never held across network I/O; corrupt existing installations always
// fail closed with ErrVerification unless opts.ForceRedownload is true.
func EnsurePrepared(ctx context.Context, vaultRoot, modelIDOrProfile string, opts EnsureOptions) (PreparedModelPaths, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	spec, ok := LookupSpec(modelIDOrProfile)
	if !ok {
		return PreparedModelPaths{}, fmt.Errorf("%w: %q", ErrUnsupportedModel, modelIDOrProfile)
	}
	if !spec.Preparable {
		return PreparedModelPaths{}, fmt.Errorf("%w: %s cannot be prepared locally", ErrUnsupportedModel, spec.CanonicalID)
	}

	var existing PreparedModelPaths
	var found bool
	if err := withModelInstallLockCtx(ctx, vaultRoot, spec.CanonicalID, func() error {
		if recErr := recoverPendingJournalLocked(vaultRoot, spec.CanonicalID); recErr != nil {
			return recErr
		}
		p, ok, cErr := checkExistingInstallLocked(vaultRoot, spec, opts.FullVerify, opts.ForceRedownload)
		if cErr != nil {
			return cErr
		}
		existing = p
		found = ok
		return nil
	}); err != nil {
		return PreparedModelPaths{}, err
	}
	if found {
		return existing, nil
	}

	if opts.HTTPClient == nil {
		return PreparedModelPaths{}, fmt.Errorf("%w: %s", ErrNotInstalled, spec.CanonicalID)
	}

	var out PreparedModelPaths
	err := withModelDownloadLockCtx(ctx, vaultRoot, spec.CanonicalID, func() error {
		// Re-check quickly under lock in case another downloader finished just before us.
		var reFound bool
		if err := withModelInstallLockCtx(ctx, vaultRoot, spec.CanonicalID, func() error {
			p, ok, cErr := checkExistingInstallLocked(vaultRoot, spec, opts.FullVerify, opts.ForceRedownload)
			if cErr != nil {
				return cErr
			}
			out = p
			reFound = ok
			return nil
		}); err != nil {
			return err
		}
		if reFound {
			return nil
		}

		// Perform network download strictly outside the install lock so Status() / doctor never block.
		stagingDir, dlErr := downloadModelFiles(ctx, opts.HTTPClient, opts.BaseURL, opts.AllowLocalhost, vaultRoot, spec, opts.Progress)
		if dlErr != nil {
			return dlErr
		}
		cleanupStaging := true
		defer func() {
			if cleanupStaging {
				_ = os.RemoveAll(stagingDir)
			}
		}()

		if opts.Progress != nil {
			opts.Progress(EnsureProgress{ModelID: spec.CanonicalID, Stage: "verifying"})
		}
		if _, vErr := VerifyModelFiles(stagingDir, spec, false); vErr != nil {
			return vErr
		}

		rec := buildPreparedModelRecord(spec, "", time.Now().UnixMilli())
		if cErr := withModelInstallLockCtx(ctx, vaultRoot, spec.CanonicalID, func() error {
			if recErr := recoverPendingJournalLocked(vaultRoot, spec.CanonicalID); recErr != nil {
				return recErr
			}
			return commitPreparedInstallLocked(vaultRoot, spec, stagingDir, rec)
		}); cErr != nil {
			return cErr
		}
		cleanupStaging = false

		_ = os.RemoveAll(filepath.Join(vaultRoot, "downloads", SafeModelDir(spec.CanonicalID)))

		paths, pErr := resolvedPathsFromSpec(vaultRoot, spec, rec)
		if pErr != nil {
			return pErr
		}
		out = paths
		if opts.Progress != nil {
			opts.Progress(EnsureProgress{ModelID: spec.CanonicalID, Stage: "committed"})
		}
		return nil
	})
	return out, err
}

// CheckPreparedLocal returns verified on-disk paths without performing any network I/O.
func CheckPreparedLocal(vaultRoot, modelIDOrProfile string, fullVerify bool) (PreparedModelPaths, error) {
	return EnsurePrepared(context.Background(), vaultRoot, modelIDOrProfile, EnsureOptions{
		HTTPClient: nil,
		FullVerify: fullVerify,
	})
}

// VerifyInstalled runs verification (using fast ctime/inode memo unless fullHash is true)
// for a single installed model and returns its full report.
func VerifyInstalled(vaultRoot, modelIDOrProfile string, fullHash bool) (ModelVerifyReport, error) {
	return VerifyInstalledContext(context.Background(), vaultRoot, modelIDOrProfile, fullHash)
}

// VerifyInstalledContext is the context-aware variant of VerifyInstalled.
func VerifyInstalledContext(ctx context.Context, vaultRoot, modelIDOrProfile string, fullHash bool) (ModelVerifyReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ModelVerifyReport{ModelID: modelIDOrProfile, Error: err.Error()}, err
	}
	spec, ok := LookupSpec(modelIDOrProfile)
	if !ok {
		return ModelVerifyReport{ModelID: modelIDOrProfile}, fmt.Errorf("%w: %q", ErrUnsupportedModel, modelIDOrProfile)
	}

	var report ModelVerifyReport
	err := withModelInstallLock(vaultRoot, spec.CanonicalID, func() error {
		if err := ctx.Err(); err != nil {
			report = ModelVerifyReport{ModelID: spec.CanonicalID, ExpectedFiles: len(spec.ExpectedFiles), Error: err.Error()}
			return err
		}
		if recErr := recoverPendingJournalLocked(vaultRoot, spec.CanonicalID); recErr != nil {
			return recErr
		}
		cacheDir := OfflineModelCacheDir(vaultRoot, spec.CanonicalID)
		recPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)
		rec, recErr := LoadPreparedModelRecord(vaultRoot, spec)
		if recErr != nil {
			r, _ := VerifyModelFilesContext(ctx, cacheDir, spec, fullHash)
			r.Installed = true
			r.Verified = false
			r.RecordMismatches = append(r.RecordMismatches, recErr.Error())
			r.Error = recErr.Error()
			report = r
			return recErr
		}
		if rec == nil {
			if dirExistsAny(cacheDir) || fileExistsAny(recPath) {
				r, _ := VerifyModelFilesContext(ctx, cacheDir, spec, fullHash)
				r.Installed = true
				r.Verified = false
				err := formatVerificationErr("missing model.toml for %s", spec.CanonicalID)
				r.RecordMismatches = append(r.RecordMismatches, err.Error())
				if r.Error == "" {
					r.Error = err.Error()
				}
				report = r
				return err
			}
			report = ModelVerifyReport{ModelID: spec.CanonicalID, ExpectedFiles: len(spec.ExpectedFiles), Error: "not installed"}
			return fmt.Errorf("%w: %s", ErrNotInstalled, spec.CanonicalID)
		}

		r, vErr := VerifyModelFilesContext(ctx, cacheDir, spec, fullHash)
		r.Installed = true
		if rec.ModelRevision != spec.ModelRevision {
			r.Verified = false
			r.RecordMismatches = append(r.RecordMismatches, fmt.Sprintf("revision %q != pinned %q", rec.ModelRevision, spec.ModelRevision))
			if vErr == nil {
				vErr = formatVerificationErr("model.toml revision mismatch for %s", spec.CanonicalID)
			}
		}
		report = r
		return vErr
	})
	return report, err
}

// Status returns the non-blocking read-only inspection state of catalog models
// without acquiring exclusive install locks or mutating files on disk.
func Status(vaultRoot string, modelIDOrProfile string) ([]ModelStatus, error) {
	var specs []ModelSpec
	if modelIDOrProfile != "" {
		spec, ok := LookupSpec(modelIDOrProfile)
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrUnsupportedModel, modelIDOrProfile)
		}
		specs = []ModelSpec{spec}
	} else {
		specs = Catalog()
	}

	out := make([]ModelStatus, 0, len(specs))
	for _, spec := range specs {
		st := ModelStatus{
			Spec:       spec,
			CacheDir:   OfflineModelCacheDir(vaultRoot, spec.CanonicalID),
			RecordPath: PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID),
		}
		var total int64
		for _, f := range spec.ExpectedFiles {
			total += f.Size
		}
		st.TotalBytes = total

		rec, recErr := LoadPreparedModelRecord(vaultRoot, spec)
		hasCacheDir := dirExistsAny(st.CacheDir)
		hasRecordFile := fileExistsAny(st.RecordPath)

		rep, vErr := verifyModelFilesInternal(context.Background(), st.CacheDir, spec, false, false)
		switch {
		case recErr != nil:
			st.Installed = true
			st.Verified = false
			rep.Installed = true
			rep.Verified = false
			rep.RecordMismatches = append(rep.RecordMismatches, recErr.Error())
			rep.Error = recErr.Error()
			st.Verify = &rep
		case rec != nil:
			st.Installed = true
			st.Record = rec
			rep.Installed = true
			if rec.ModelRevision != spec.ModelRevision {
				rep.Verified = false
				rep.RecordMismatches = append(rep.RecordMismatches, fmt.Sprintf("revision %q != pinned %q", rec.ModelRevision, spec.ModelRevision))
				if rep.Error == "" {
					rep.Error = "model.toml revision mismatch"
				}
			}
			st.Verified = vErr == nil && rec.ModelRevision == spec.ModelRevision
			st.Verify = &rep
		case hasCacheDir || hasRecordFile:
			st.Installed = true
			st.Verified = false
			rep.Installed = true
			rep.Verified = false
			if rep.Error == "" {
				rep.Error = "incomplete or unregistered model cache (missing valid model.toml)"
			}
			st.Verify = &rep
		default:
			rep.Installed = false
			rep.Verified = false
			st.Verify = &rep
		}
		out = append(out, st)
	}
	return out, nil
}

// DeletePreparedModel atomically removes an installed model and its record via the install journal.
func DeletePreparedModel(vaultRoot, modelIDOrProfile string) error {
	spec, ok := LookupSpec(modelIDOrProfile)
	if !ok {
		return fmt.Errorf("%w: %q", ErrUnsupportedModel, modelIDOrProfile)
	}
	return withModelInstallLock(vaultRoot, spec.CanonicalID, func() error {
		if recErr := recoverPendingJournalLocked(vaultRoot, spec.CanonicalID); recErr != nil {
			return recErr
		}
		journalPath := modelInstallJournalPath(vaultRoot, spec.CanonicalID)
		targetCacheDir := OfflineModelCacheDir(vaultRoot, spec.CanonicalID)
		targetRecordPath := PreparedModelRecordPath(vaultRoot, spec.Kind, spec.CanonicalID)
		j := installJournal{
			Version:          1,
			Operation:        journalOpRemove,
			ModelID:          spec.CanonicalID,
			Kind:             spec.Kind,
			Provider:         spec.Provider,
			Stage:            journalStageRemoving,
			TargetCacheDir:   targetCacheDir,
			TargetRecordPath: targetRecordPath,
		}
		if err := saveInstallJournal(journalPath, j); err != nil {
			return err
		}
		if err := os.RemoveAll(targetCacheDir); err != nil {
			return err
		}
		if err := os.Remove(targetRecordPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		_ = os.RemoveAll(filepath.Join(vaultRoot, "downloads", SafeModelDir(spec.CanonicalID)))
		_ = os.Remove(journalPath)
		return nil
	})
}
