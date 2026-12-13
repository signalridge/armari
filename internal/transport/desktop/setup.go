package desktop

import (
	"context"
	"sync"

	"github.com/signalridge/armari/internal/app/shell"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
)

var (
	setupBackendMu sync.RWMutex
	setupBackend   shell.SetupBackend
)

// SetSetupBackend installs or clears the backend behind the Setup service.
func SetSetupBackend(b shell.SetupBackend) {
	setupBackendMu.Lock()
	setupBackend = b
	setupBackendMu.Unlock()
}

func getSetupBackend() (shell.SetupBackend, error) {
	setupBackendMu.RLock()
	b := setupBackend
	setupBackendMu.RUnlock()
	if b == nil {
		return nil, errs.New(errs.CodeUnavailable, "desktop setup backend is not ready")
	}
	return b, nil
}

// Setup exposes the first-run wizard (spec.md §13.3, M-H-05). It is a separate
// service from Ops because no library, and therefore no operation registry,
// exists until the wizard has created one.
type Setup struct{}

// SetupStatus says whether the wizard must run and what it proposes.
type SetupStatus struct {
	// Needed is true while no library is bound on this device.
	Needed bool `json:"needed"`
	// DefaultLibraryDir is the proposed attachment folder.
	DefaultLibraryDir string `json:"defaultLibraryDir"`
	// DefaultNetworkMode is the preselected network mode.
	DefaultNetworkMode string `json:"defaultNetworkMode"`
	// DataDir is where armari keeps its device data.
	DataDir string `json:"dataDir"`
}

// SetupRequest carries the wizard's choices.
type SetupRequest struct {
	// LibraryName may be empty to keep the reserved default name.
	LibraryName string `json:"libraryName"`
	// LibraryDir is the attachment folder shown in the wizard.
	LibraryDir string `json:"libraryDir"`
	// NetworkMode is offline, no_upstream, identifiers_only or identifiers_and_title.
	NetworkMode string `json:"networkMode"`
}

// SetupResult names the library the wizard created.
type SetupResult struct {
	LibraryID string `json:"libraryId"`
}

// Status reports whether the first-run wizard is needed.
func (Setup) Status(ctx context.Context) (SetupStatus, error) {
	b, err := getSetupBackend()
	if err != nil {
		return SetupStatus{}, wrapDesktopOpError(err)
	}
	st, err := b.SetupStatus(ctx)
	if err != nil {
		return SetupStatus{}, wrapDesktopOpError(err)
	}
	return SetupStatus{
		Needed:             st.Needed,
		DefaultLibraryDir:  st.DefaultLibraryDir,
		DefaultNetworkMode: st.DefaultNetworkMode,
		DataDir:            st.DataDir,
	}, nil
}

// LibraryDirCheck describes a folder the user typed or picked in the wizard.
type LibraryDirCheck struct {
	// CloudSynced is true when the folder is inside iCloud Drive, OneDrive or a
	// similar cloud-synced location; the wizard then shows a warning.
	CloudSynced bool `json:"cloudSynced"`
}

// CheckLibraryDir reports whether dir is inside a cloud-synced folder.
func (Setup) CheckLibraryDir(_ context.Context, dir string) (LibraryDirCheck, error) {
	return LibraryDirCheck{CloudSynced: config.IsCloudSyncedDir(dir)}, nil
}

// Complete creates the first library from the wizard's choices.
func (Setup) Complete(ctx context.Context, in SetupRequest) (SetupResult, error) {
	b, err := getSetupBackend()
	if err != nil {
		return SetupResult{}, wrapDesktopOpError(err)
	}
	id, err := b.CompleteSetup(ctx, shell.SetupInput{
		LibraryName: in.LibraryName,
		LibraryDir:  in.LibraryDir,
		NetworkMode: in.NetworkMode,
	})
	if err != nil {
		return SetupResult{}, wrapDesktopOpError(err)
	}
	return SetupResult{LibraryID: id}, nil
}
