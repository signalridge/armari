package config

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable/edit"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
)

// EmptyRevision is the content-hash revision of a missing/empty config.toml.
var EmptyRevision = contentRevision(nil)

// Options configures a config Manager.
type Options struct {
	// ConfigPath overrides the path to config.toml (defaults to ConfigPath()).
	ConfigPath string
	// MustExist makes Open, Reload, and Apply fail if ConfigPath does not exist on disk.
	MustExist bool
	// Debounce specifies the fsnotify coalesce window when watching config.toml (default 50ms).
	Debounce time.Duration
	// Validator is an optional app-layer validation hook (e.g. checking service/model constraints)
	// invoked by Apply before writing anything to disk.
	Validator func(candidate Config) error
	// MCPToolDefaults optionally supplies the authoritative tool inventory and default
	// enablement from the app op registry. When nil, only explicit file values apply.
	MCPToolDefaults map[string]bool
	// EventBus optionally receives event.DomainConfig notifications when Generation advances.
	EventBus *event.Bus
	// ReadOnly makes Open and Reload never write: an older config.toml is loaded as-is
	// instead of being migrated (used by diagnostics such as `armari doctor`).
	ReadOnly bool
}

// Snapshot is an immutable point-in-time view of the active configuration state.
type Snapshot struct {
	Path          string
	Config        Config
	Revision      string
	DiskRevision  string
	Generation    uint64
	FileExists    bool
	HigherVersion bool
	// FileVersion is the config_version found in the file (0 when absent or unreadable).
	FileVersion int
	// Migration is set when this process upgraded (or failed to upgrade) an older file.
	Migration     *MigrationInfo
	Capabilities  Capabilities
	Warnings      []Warning
	SectionErrors map[string]string
	LastError     error
}

// KeyApplyResult reports the outcome and reload requirement for one key in Apply.
type KeyApplyResult struct {
	Key     string      `json:"key"`
	Applied bool        `json:"applied"`
	Reason  string      `json:"reason,omitempty"`
	Reload  ReloadClass `json:"reload"`
}

// ApplyResult is returned by Manager.Apply after an atomic config.toml update.
type ApplyResult struct {
	Revision         string                    `json:"revision"`
	PreviousRevision string                    `json:"previousRevision"`
	Generation       uint64                    `json:"generation"`
	Results          map[string]KeyApplyResult `json:"results"`
	Warnings         []Warning                 `json:"warnings,omitempty"`
	RestartRequired  bool                      `json:"restartRequired"`
}

// Manager owns loading, validating, atomically editing, and watching config.toml.
// Callers observe updates via channel-free Generation() and Snapshot() (R2 hooks
// Generation changes into internal/platform/event).
type Manager struct {
	path         string
	mustExist    bool
	readOnly     bool
	migration    *MigrationInfo
	debounce     time.Duration
	validator    func(Config) error
	toolDefaults map[string]bool
	bus          *event.Bus

	mu           sync.RWMutex
	lastGood     LoadResult
	diskRevision string
	exists       bool
	lastErr      error
	gen          uint64

	watchMu     sync.Mutex
	watchCtx    context.Context
	watchCancel context.CancelFunc
	watchDone   chan struct{}
	closed      bool

	beforeCommitHook func() // test-only hook before final revision re-check
}

// Open initializes a Manager from opts and loads config.toml from disk.
// A filesystem read failure (or missing file when opts.MustExist is true)
// always returns an error and never falls back to defaults.
func Open(opts Options) (*Manager, error) {
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		var err error
		cfgPath, err = ConfigPath()
		if err != nil {
			return nil, err
		}
	}
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = 50 * time.Millisecond
	}
	var toolDefaults map[string]bool
	if opts.MCPToolDefaults != nil {
		toolDefaults = maps.Clone(opts.MCPToolDefaults)
	}

	data, exists, err := readConfigFile(cfgPath, opts.MustExist)
	if err != nil {
		return nil, err
	}
	var mig *MigrationInfo
	if exists && !opts.ReadOnly {
		data, mig = migrateFile(cfgPath, data)
	}
	// An invalid file never stops startup (M-C-19): the invalid parts run on built-in
	// defaults, the diagnostics stay in LastError, and nothing is written back.
	loaded, lerr := loadFromBytesWithRegistry(data, toolDefaults)
	if lerr != nil && loaded.Revision == "" {
		loaded = failClosedDefaults(data, toolDefaults, lerr)
	} else if verr := repairForValidator(opts.Validator, &loaded, toolDefaults); verr != nil {
		if lerr == nil {
			lerr = verr
		} else {
			lerr = fmt.Errorf("%w; %w", lerr, verr)
		}
		if loaded.Revision == "" {
			loaded = failClosedDefaults(data, toolDefaults, verr)
		}
	}
	var lastErr error
	if lerr != nil {
		lastErr = wrapConfigReadErr(combineDiagnostics(lerr, loaded.SectionErrors))
	}

	return &Manager{
		path:         cfgPath,
		mustExist:    opts.MustExist,
		readOnly:     opts.ReadOnly,
		migration:    mig,
		debounce:     debounce,
		validator:    opts.Validator,
		toolDefaults: toolDefaults,
		bus:          opts.EventBus,
		lastGood:     loaded,
		diskRevision: loaded.Revision,
		exists:       exists,
		lastErr:      lastErr,
		gen:          1,
	}, nil
}

// Path returns the managed config.toml path.
func (m *Manager) Path() string {
	return m.path
}

// Generation returns the monotonically increasing configuration generation counter.
func (m *Manager) Generation() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.gen
}

// CurrentDiskRevision returns the SHA-256 content revision currently on
// disk (falling back to Snapshot.Revision if unreadable).
func (m *Manager) CurrentDiskRevision() string {
	m.mu.RLock()
	path := m.path
	mustExist := m.mustExist
	fallback := cmp.Or(m.diskRevision, m.lastGood.Revision)
	m.mu.RUnlock()

	data, _, err := readConfigFile(path, mustExist)
	if err != nil {
		return fallback
	}
	return contentRevision(data)
}

// Snapshot returns the current last-known-good configuration snapshot and any reload error.
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshotLocked()
}

// LastError returns the most recent parse/validation/read error from Reload or Watch, if any.
func (m *Manager) LastError() error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastErr
}

// Get reads a deep-copied current effective value of a schema key path (e.g. "ui.theme",
// "ui.keymap.paper.open", or "mcp.tools.get_paper").
func (m *Manager) Get(key string) (any, bool) {
	spec, segs, _, isMapEntry, ok := ResolveKey(key)
	if !ok {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	if isMapEntry {
		switch spec.Path {
		case "ui.keymap":
			return m.lastGood.Config.UI.Keymap[segs[2]], true
		case "mcp.tools":
			return m.lastGood.Config.MCP.Tools[segs[2]], true
		case "discover.sources":
			return m.lastGood.Config.Discover.Sources[segs[2]], true
		}
	}
	val := getFieldValue(m.lastGood.Config, spec.indexChain)
	return cloneValue(val), true
}

// Reload re-reads config.toml from disk.
// On read or TOML syntax failure, it preserves the last good snapshot and records LastError.
// On syntactically valid TOML with ordinary validation errors, it preserves last good
// ordinary values while still applying valid security revocations and shutdowns and
// surfacing both diagnostics.
func (m *Manager) Reload(ctx context.Context) (Snapshot, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, errs.FromError(err)
		}
	}

	m.mu.Lock()
	data, exists, err := readConfigFile(m.path, m.mustExist)
	if err != nil {
		m.lastErr = err
		m.gen++
		snap := m.snapshotLocked()
		m.mu.Unlock()
		m.publishConfigEvent()
		return snap, err
	}
	if exists && !m.readOnly {
		var mig *MigrationInfo
		if data, mig = migrateFile(m.path, data); mig != nil {
			m.migration = mig
		} else if m.migration != nil && m.migration.Error != "" {
			// Nothing left to migrate (fixed by hand or by another process): the old
			// failure no longer applies.
			m.migration = nil
		}
	}
	m.diskRevision = contentRevision(data)

	loaded, err := loadFromBytesWithRegistry(data, m.toolDefaults)
	if err == nil && m.validator != nil {
		err = m.validator(cloneConfig(loaded.Config))
	}
	if err != nil {
		if loaded.Revision != "" {
			// Syntactically valid TOML with ordinary errors: still apply valid security
			// section updates/revocations and any security shutdowns.
			applySecurityState(&m.lastGood, loaded)
			diag := combineDiagnostics(err, loaded.SectionErrors)
			combined := errs.Wrap(errs.CodeInvalidArgument, diag.Error(), diag)
			m.lastErr = combined
			m.gen++
			snap := m.snapshotLocked()
			m.mu.Unlock()
			m.publishConfigEvent()
			return snap, combined
		}
		wrapped := wrapConfigReadErr(err)
		m.lastErr = wrapped
		m.gen++
		snap := m.snapshotLocked()
		m.mu.Unlock()
		m.publishConfigEvent()
		return snap, wrapped
	}

	changed := loaded.Revision != m.lastGood.Revision || exists != m.exists || m.lastErr != nil
	m.lastGood = loaded
	m.diskRevision = loaded.Revision
	m.exists = exists
	m.lastErr = nil
	if changed {
		m.gen++
	}
	snap := m.snapshotLocked()
	m.mu.Unlock()
	if changed {
		m.publishConfigEvent()
	}
	return snap, nil
}

func (m *Manager) publishConfigEvent() {
	if m.bus != nil {
		m.bus.Publish(event.DomainConfig)
	}
}

func wrapConfigReadErr(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errs.As(err); ok {
		return err
	}
	return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
}

func wrapApplyConflict(cause error) error {
	return errs.Wrap(errs.CodeRevisionConflict, cause.Error(), cause).WithCommitState(errs.CommitNotCommitted)
}

func wrapApplyInvalid(cause error) error {
	if e, ok := errs.As(cause); ok {
		return e.WithCommitState(errs.CommitNotCommitted)
	}
	return errs.Wrap(errs.CodeInvalidArgument, cause.Error(), cause).WithCommitState(errs.CommitNotCommitted)
}

// PreviewApply validates changes and expectedRevision with the exact runtime pipeline
// used by Apply without mutating config.toml or advancing Generation.
func (m *Manager) PreviewApply(ctx context.Context, changes map[string]any, expectedRevision string) (ApplyResult, error) {
	return m.applyChanges(ctx, changes, expectedRevision, true)
}

// Apply validates every changed key against the full schema and optional Validator hook,
// computes the effective configuration with the runtime loader before writing, stages the
// output and .bak in synced temp files, re-checks the on-disk revision immediately before
// rename, and atomically commits config.toml.
func (m *Manager) Apply(ctx context.Context, changes map[string]any, expectedRevision string) (ApplyResult, error) {
	return m.applyChanges(ctx, changes, expectedRevision, false)
}

func (m *Manager) applyChanges(ctx context.Context, changes map[string]any, expectedRevision string, previewOnly bool) (ApplyResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return ApplyResult{}, errs.FromError(err).WithCommitState(errs.CommitNotCommitted)
		}
	}

	m.mu.Lock()
	currentBytes, existed, err := readConfigFile(m.path, m.mustExist)
	if err != nil {
		m.mu.Unlock()
		if e, ok := errs.As(err); ok {
			return ApplyResult{}, e.WithCommitState(errs.CommitNotCommitted)
		}
		return ApplyResult{}, errs.Wrap(errs.CodeInternal, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	}
	currentRev := contentRevision(currentBytes)
	if expectedRevision != currentRev {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyConflict(fmt.Errorf("%w: expected %q, current %q", ErrRevisionConflict, expectedRevision, currentRev))
	}

	if len(changes) == 0 {
		gen := m.gen
		m.mu.Unlock()
		return ApplyResult{
			Revision:         currentRev,
			PreviousRevision: currentRev,
			Generation:       gen,
			Results:          map[string]KeyApplyResult{},
		}, nil
	}

	var beforeRaw map[string]any
	if existed && len(currentBytes) > 0 {
		if err := toml.Unmarshal(currentBytes, &beforeRaw); err != nil {
			m.mu.Unlock()
			return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: existing file has syntax errors and will not be overwritten: %w", err))
		}
		if rawVer, ok := beforeRaw["config_version"]; ok {
			var verWrap struct {
				ConfigVersion int `toml:"config_version"`
			}
			if err := decodeRawSubset(map[string]any{"config_version": rawVer}, &verWrap); err == nil {
				if verWrap.ConfigVersion > activeConfigVersion {
					m.mu.Unlock()
					return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("%w: refusing to overwrite config_version %d", ErrUnsupportedVersion, verWrap.ConfigVersion))
				}
				if verWrap.ConfigVersion > 0 && verWrap.ConfigVersion < activeConfigVersion {
					m.mu.Unlock()
					return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: config_version %d is older than %d and has not been migrated; refusing to edit it", verWrap.ConfigVersion, activeConfigVersion))
				}
			}
		}
	} else {
		beforeRaw = map[string]any{}
	}

	type preparedChange struct {
		key        string
		spec       KeySpec
		segs       []string
		isMapEntry bool
		delete     bool
		typedVal   any
	}

	prepared := make([]preparedChange, 0, len(changes))
	ops := make([]editOp, 0, len(changes)+1)
	touchedRawPaths := make(map[string]bool, len(changes)+1)
	results := make(map[string]KeyApplyResult, len(changes))
	var applyWarnings []Warning

	keys := make([]string, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, key := range keys {
		val := changes[key]
		spec, segs, entryType, isMapEntry, ok := ResolveKey(key)
		if !ok {
			m.mu.Unlock()
			if sugg := nearestKey(key); sugg != "" {
				return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("%w: %q (did you mean %q?)", ErrUnknownKey, key, sugg))
			}
			return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("%w: %q", ErrUnknownKey, key))
		}

		if val == nil {
			if isMapEntry && spec.Path == "mcp.tools" && m.toolDefaults != nil {
				toolName := segs[2]
				if _, known := m.toolDefaults[toolName]; !known {
					results[key] = KeyApplyResult{Key: key, Applied: false, Reason: "unknownTool", Reload: spec.Reload}
					applyWarnings = append(applyWarnings, unknownToolWarning(toolName, m.toolDefaults))
					continue
				}
			}
			ops = append(ops, editOp{path: segs, delete: true})
			touchedRawPaths[rawPathKey(segs)] = true
			prepared = append(prepared, preparedChange{
				key:        key,
				spec:       spec,
				segs:       segs,
				isMapEntry: isMapEntry,
				delete:     true,
			})
			continue
		}

		typedVal, err := coerceFieldValue(entryType, val)
		if err != nil {
			m.mu.Unlock()
			return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("%w: %s: %v", ErrInvalidValue, key, err))
		}

		if isMapEntry && spec.Path == "mcp.tools" && m.toolDefaults != nil {
			toolName := segs[2]
			if _, known := m.toolDefaults[toolName]; !known {
				results[key] = KeyApplyResult{Key: key, Applied: false, Reason: "unknownTool", Reload: spec.Reload}
				applyWarnings = append(applyWarnings, unknownToolWarning(toolName, m.toolDefaults))
				continue
			}
		}

		if !isMapEntry && spec.Type == boolMapType {
			boolPatch := typedVal.(map[string]bool)
			if spec.Path == "mcp.tools" {
				filteredPatch := make(map[string]bool, len(boolPatch))
				for toolName, b := range boolPatch {
					if m.toolDefaults != nil {
						if _, known := m.toolDefaults[toolName]; !known {
							results["mcp.tools."+toolName] = KeyApplyResult{
								Key:     "mcp.tools." + toolName,
								Applied: false,
								Reason:  "unknownTool",
								Reload:  spec.Reload,
							}
							applyWarnings = append(applyWarnings, unknownToolWarning(toolName, m.toolDefaults))
							continue
						}
					}
					filteredPatch[toolName] = b
					touchedRawPaths[rawPathKey([]string{"mcp", "tools", toolName})] = true
				}
				if len(filteredPatch) == 0 && len(boolPatch) > 0 {
					results[key] = KeyApplyResult{Key: key, Applied: false, Reason: "unknownTool", Reload: spec.Reload}
					continue
				}
				typedVal = filteredPatch
			} else {
				for entryKey := range boolPatch {
					touchedRawPaths[rawPathKey(append(slices.Clone(spec.Segments), entryKey))] = true
				}
			}
		} else if !isMapEntry && spec.Type == stringMapType {
			kmPatch := typedVal.(map[string]string)
			for actionID := range kmPatch {
				touchedRawPaths[rawPathKey([]string{"ui", "keymap", actionID})] = true
			}
		} else {
			touchedRawPaths[rawPathKey(segs)] = true
		}

		ops = append(ops, editOp{path: segs, value: typedVal})
		prepared = append(prepared, preparedChange{
			key:        key,
			spec:       spec,
			segs:       segs,
			isMapEntry: isMapEntry,
			typedVal:   typedVal,
		})
	}

	if len(ops) == 0 {
		// Only unknownTool entries were requested; nothing written to disk.
		gen := m.gen
		m.mu.Unlock()
		return ApplyResult{
			Revision:         currentRev,
			PreviousRevision: currentRev,
			Generation:       gen,
			Results:          results,
			Warnings:         applyWarnings,
		}, nil
	}

	if !existed {
		if _, hasVer := changes["config_version"]; !hasVer {
			ops = append(ops, editOp{path: []string{"config_version"}, value: CurrentConfigVersion})
			touchedRawPaths[rawPathKey([]string{"config_version"})] = true
		}
	}

	newBytes, err := editTOML(currentBytes, ops)
	if err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(err)
	}

	// Load effective config with the SAME runtime loader before writing anything to disk.
	loaded, err := loadFromBytesWithRegistry(newBytes, m.toolDefaults)
	if err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(err)
	}
	if err := loaded.Config.Validate(); err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(err)
	}

	// Reject changes to any capability disabled by security-section diagnostics.
	for _, ch := range prepared {
		if capName := securityCapabilityForPath(ch.key, m.toolDefaults); capName != "" {
			if secErr, disabled := loaded.SectionErrors[capName]; disabled {
				m.mu.Unlock()
				return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("%w: capability %q is disabled: %s", ErrInvalidValue, capName, secErr))
			}
		}
	}

	// Run optional app-layer validation hook (E-06 domain/model constraints).
	if m.validator != nil {
		if err := m.validator(cloneConfig(loaded.Config)); err != nil {
			m.mu.Unlock()
			return ApplyResult{}, wrapApplyInvalid(err)
		}
	}

	// Verify requested sets, deletes, and untouched raw TOML paths (including unknown siblings).
	editedDoc, err := edit.Parse(newBytes)
	if err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: post-edit parse failed: %w", err))
	}
	for _, ch := range prepared {
		if ch.delete {
			if editedDoc.Has(ch.segs) {
				m.mu.Unlock()
				return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: verification failed: deleted key %q still present", ch.key))
			}
			continue
		}
		if !ch.isMapEntry && ch.spec.Type == stringMapType {
			patch := ch.typedVal.(map[string]string)
			for actionID, wantVal := range patch {
				gotVal, exists := loaded.Config.UI.Keymap[actionID]
				if !exists || gotVal != wantVal {
					m.mu.Unlock()
					return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: verification failed: ui.keymap.%s = (%q, %v), want (%q, true)", actionID, gotVal, exists, wantVal))
				}
			}
			continue
		}
		if !ch.isMapEntry && ch.spec.Type == boolMapType {
			patch := ch.typedVal.(map[string]bool)
			targetMap := loaded.Config.MCP.Tools
			if ch.spec.Path == "discover.sources" {
				targetMap = loaded.Config.Discover.Sources
			}
			for entryName, wantVal := range patch {
				gotVal, exists := targetMap[entryName]
				if !exists || gotVal != wantVal {
					m.mu.Unlock()
					return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: verification failed: %s.%s = (%v, %v), want (%v, true)", ch.spec.Path, entryName, gotVal, exists, wantVal))
				}
			}
			continue
		}
		got, exists := readEffectiveByPath(loaded.Config, ch.spec, ch.segs, ch.isMapEntry)
		if !exists || !valuesMatch(got, ch.typedVal) {
			m.mu.Unlock()
			return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: verification failed: %q effective value %#v (exists=%v) does not match requested %#v", ch.key, got, exists, ch.typedVal))
		}
	}

	var afterRaw map[string]any
	if err := toml.Unmarshal(newBytes, &afterRaw); err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(fmt.Errorf("config: post-edit raw unmarshal failed: %w", err))
	}
	if err := verifyUntouchedRawPaths(beforeRaw, afterRaw, nil, touchedRawPaths); err != nil {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyInvalid(err)
	}

	if previewOnly {
		restartRequired := false
		for _, ch := range prepared {
			if ch.spec.Reload == ReloadRestart {
				restartRequired = true
			}
			results[ch.key] = KeyApplyResult{
				Key:     ch.key,
				Applied: false,
				Reload:  ch.spec.Reload,
			}
		}
		applyWarnings = append(applyWarnings, loaded.Warnings...)
		gen := m.gen
		m.mu.Unlock()
		return ApplyResult{
			Revision:         loaded.Revision,
			PreviousRevision: currentRev,
			Generation:       gen,
			Results:          results,
			Warnings:         applyWarnings,
			RestartRequired:  restartRequired,
		}, nil
	}

	// Commit order: stage temp + fsync -> stage .bak + fsync -> final revision check -> rename .bak & config.
	tmpCfg, err := stageTempFile(m.path, newBytes, 0o600)
	if err != nil {
		m.mu.Unlock()
		return ApplyResult{}, errs.Wrap(errs.CodeInternal, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	}
	cleanupCfg := true
	defer func() {
		if cleanupCfg {
			_ = os.Remove(tmpCfg)
		}
	}()

	var tmpBak string
	cleanupBak := false
	if existed {
		tmpBak, err = stageTempFile(m.path+".bak", currentBytes, 0o600)
		if err != nil {
			m.mu.Unlock()
			return ApplyResult{}, errs.Wrap(errs.CodeInternal, fmt.Sprintf("config: stage backup: %v", err), err).WithCommitState(errs.CommitNotCommitted)
		}
		cleanupBak = true
		defer func() {
			if cleanupBak {
				_ = os.Remove(tmpBak)
			}
		}()
	}

	if m.beforeCommitHook != nil {
		m.beforeCommitHook()
	}

	diskBytes, diskExisted, err := readConfigFile(m.path, m.mustExist)
	if err != nil {
		m.mu.Unlock()
		if e, ok := errs.As(err); ok {
			return ApplyResult{}, e.WithCommitState(errs.CommitNotCommitted)
		}
		return ApplyResult{}, errs.Wrap(errs.CodeInternal, err.Error(), err).WithCommitState(errs.CommitNotCommitted)
	}
	if contentRevision(diskBytes) != currentRev || diskExisted != existed {
		m.mu.Unlock()
		return ApplyResult{}, wrapApplyConflict(fmt.Errorf("%w: file changed on disk during Apply", ErrRevisionConflict))
	}

	if existed {
		if err := os.Rename(tmpBak, m.path+".bak"); err != nil {
			m.mu.Unlock()
			return ApplyResult{}, errs.Wrap(errs.CodeInternal, fmt.Sprintf("config: commit backup: %v", err), err).WithCommitState(errs.CommitNotCommitted)
		}
		cleanupBak = false
	}
	if err := os.Rename(tmpCfg, m.path); err != nil {
		m.mu.Unlock()
		return ApplyResult{}, errs.Wrap(errs.CodeInternal, fmt.Sprintf("config: rename %q -> %q: %v", tmpCfg, m.path, err), err).WithCommitState(errs.CommitNotCommitted)
	}
	cleanupCfg = false

	restartRequired := false
	for _, ch := range prepared {
		if ch.spec.Reload == ReloadRestart {
			restartRequired = true
		}
		results[ch.key] = KeyApplyResult{
			Key:     ch.key,
			Applied: true,
			Reload:  ch.spec.Reload,
		}
	}
	applyWarnings = append(applyWarnings, loaded.Warnings...)

	m.lastGood = loaded
	m.diskRevision = loaded.Revision
	m.exists = true
	m.lastErr = nil
	m.gen++
	gen := m.gen
	m.mu.Unlock()

	m.publishConfigEvent()

	return ApplyResult{
		Revision:         loaded.Revision,
		PreviousRevision: currentRev,
		Generation:       gen,
		Results:          results,
		Warnings:         applyWarnings,
		RestartRequired:  restartRequired,
	}, nil
}

func unknownToolWarning(toolName string, toolDefaults map[string]bool) Warning {
	sugg := nearestToolName(toolName, toolDefaults)
	msg := fmt.Sprintf("unknown MCP tool toggle %q", toolName)
	if sugg != "" {
		msg = fmt.Sprintf("unknown MCP tool toggle %q (did you mean %q?)", toolName, sugg)
	}
	return Warning{
		Code:       WarningUnknownKey,
		Key:        "mcp.tools." + toolName,
		Suggestion: sugg,
		Message:    msg,
	}
}

func (m *Manager) snapshotLocked() Snapshot {
	warnings := slices.Clone(m.lastGood.Warnings)
	var secErrs map[string]string
	if len(m.lastGood.SectionErrors) > 0 {
		secErrs = maps.Clone(m.lastGood.SectionErrors)
	}
	return Snapshot{
		Path:          m.path,
		Config:        cloneConfig(m.lastGood.Config),
		Revision:      m.lastGood.Revision,
		DiskRevision:  cmp.Or(m.diskRevision, m.lastGood.Revision),
		Generation:    m.gen,
		FileExists:    m.exists,
		HigherVersion: m.lastGood.HigherVersion,
		FileVersion:   m.lastGood.FileVersion,
		Migration:     cloneMigration(m.migration),
		Capabilities:  m.lastGood.Capabilities,
		Warnings:      warnings,
		SectionErrors: secErrs,
		LastError:     m.lastErr,
	}
}

// repairForValidator runs the app-layer validator and, when it rejects the loaded
// config, resets only the sections it covers (ui.keymap, then services) to built-in
// defaults, keeping everything else the user set. It returns the validator's diagnostic
// (nil when the config was fine). If no reset makes the validator pass, Revision is
// cleared so the caller falls back to failClosedDefaults.
func repairForValidator(v func(Config) error, res *LoadResult, toolDefaults map[string]bool) error {
	if v == nil {
		return nil
	}
	first := v(cloneConfig(res.Config))
	if first == nil {
		return nil
	}
	def := DefaultConfigWithTools(toolDefaults)
	for _, reset := range []func(c *Config){
		func(c *Config) { c.UI.Keymap = def.UI.Keymap },
		func(c *Config) { c.Services = def.Services },
		func(c *Config) { c.UI.Keymap = def.UI.Keymap; c.Services = def.Services },
	} {
		cand := cloneConfig(res.Config)
		reset(&cand)
		if v(cloneConfig(cand)) == nil {
			res.Config = cand
			return first
		}
	}
	res.Revision = ""
	return first
}

func cloneMigration(mi *MigrationInfo) *MigrationInfo {
	if mi == nil {
		return nil
	}
	c := *mi
	return &c
}

func cloneConfig(cfg Config) Config {
	cfg.UI.Keymap = maps.Clone(cfg.UI.Keymap)
	cfg.Services.Embedding.APIKey.Command = slices.Clone(cfg.Services.Embedding.APIKey.Command)
	cfg.Services.Rerank.APIKey.Command = slices.Clone(cfg.Services.Rerank.APIKey.Command)
	cfg.Services.LLM.APIKey.Command = slices.Clone(cfg.Services.LLM.APIKey.Command)
	cfg.Services.Anthropic.APIKey.Command = slices.Clone(cfg.Services.Anthropic.APIKey.Command)
	cfg.Discover.Sources = maps.Clone(cfg.Discover.Sources)
	cfg.MCP.HTTPToken.Command = slices.Clone(cfg.MCP.HTTPToken.Command)
	cfg.MCP.AllowedOrigins = slices.Clone(cfg.MCP.AllowedOrigins)
	cfg.MCP.Tools = maps.Clone(cfg.MCP.Tools)
	cfg.Remote.TrustedProxies = slices.Clone(cfg.Remote.TrustedProxies)
	return cfg
}

func cloneValue(val any) any {
	switch v := val.(type) {
	case []string:
		return slices.Clone(v)
	case map[string]string:
		return maps.Clone(v)
	case map[string]bool:
		return maps.Clone(v)
	case SecretRef:
		v.Command = slices.Clone(v.Command)
		return v
	default:
		return v
	}
}

func applySecurityState(dst *LoadResult, fresh LoadResult) {
	dst.Capabilities = fresh.Capabilities
	dst.Config.Privacy = fresh.Config.Privacy
	dst.Config.MCP = fresh.Config.MCP
	dst.Config.MCP.AllowedOrigins = slices.Clone(fresh.Config.MCP.AllowedOrigins)
	dst.Config.MCP.Tools = maps.Clone(fresh.Config.MCP.Tools)
	dst.Config.Secrets = fresh.Config.Secrets
	dst.Config.Remote = fresh.Config.Remote
	dst.Config.Remote.TrustedProxies = slices.Clone(fresh.Config.Remote.TrustedProxies)
	if len(fresh.SectionErrors) > 0 {
		dst.SectionErrors = maps.Clone(fresh.SectionErrors)
	} else {
		dst.SectionErrors = nil
	}
	dst.Warnings = slices.Clone(fresh.Warnings)
}

func combineDiagnostics(baseErr error, secErrs map[string]string) error {
	if len(secErrs) == 0 {
		return baseErr
	}
	parts := make([]string, 0, len(secErrs))
	for k, v := range secErrs {
		parts = append(parts, fmt.Sprintf("%s: %s", k, v))
	}
	sort.Strings(parts)
	return fmt.Errorf("%w; security diagnostics: %s", baseErr, strings.Join(parts, "; "))
}

func readEffectiveByPath(cfg Config, spec KeySpec, segs []string, isMapEntry bool) (any, bool) {
	if isMapEntry {
		switch spec.Path {
		case "ui.keymap":
			v, ok := cfg.UI.Keymap[segs[2]]
			return v, ok
		case "mcp.tools":
			v, ok := cfg.MCP.Tools[segs[2]]
			return v, ok
		case "discover.sources":
			v, ok := cfg.Discover.Sources[segs[2]]
			return v, ok
		}
	}
	return getFieldValue(cfg, spec.indexChain), true
}

func valuesMatch(a, b any) bool {
	if sa, okA := a.([]string); okA {
		if sb, okB := b.([]string); okB {
			if len(sa) == 0 && len(sb) == 0 {
				return true
			}
			return slices.Equal(sa, sb)
		}
	}
	if ma, okA := a.(map[string]string); okA {
		if mb, okB := b.(map[string]string); okB {
			if len(ma) == 0 && len(mb) == 0 {
				return true
			}
			return maps.Equal(ma, mb)
		}
	}
	if mbA, okA := a.(map[string]bool); okA {
		if mbB, okB := b.(map[string]bool); okB {
			if len(mbA) == 0 && len(mbB) == 0 {
				return true
			}
			return maps.Equal(mbA, mbB)
		}
	}
	return reflect.DeepEqual(a, b)
}

func rawPathKey(segs []string) string {
	return strings.Join(segs, "\x00")
}

func verifyUntouchedRawPaths(before, after map[string]any, prefix []string, touched map[string]bool) error {
	for k, bv := range before {
		segs := append(slices.Clone(prefix), k)
		if touched[rawPathKey(segs)] {
			continue
		}
		av, exists := after[k]
		if bSub, okB := bv.(map[string]any); okB {
			if !exists {
				if hasUntouchedDescendant(bSub, segs, touched) {
					return fmt.Errorf("config: verification failed: untouched key %q disappeared", strings.Join(segs, "."))
				}
				continue
			}
			aSub, okA := av.(map[string]any)
			if !okA {
				return fmt.Errorf("config: verification failed: untouched table %q changed type", strings.Join(segs, "."))
			}
			if err := verifyUntouchedRawPaths(bSub, aSub, segs, touched); err != nil {
				return err
			}
			continue
		}
		if !exists {
			return fmt.Errorf("config: verification failed: untouched key %q disappeared", strings.Join(segs, "."))
		}
		if !reflect.DeepEqual(bv, av) {
			return fmt.Errorf("config: verification failed: untouched key %q changed from %#v to %#v", strings.Join(segs, "."), bv, av)
		}
	}
	return nil
}

func hasUntouchedDescendant(m map[string]any, prefix []string, touched map[string]bool) bool {
	for k, v := range m {
		segs := append(slices.Clone(prefix), k)
		if touched[rawPathKey(segs)] {
			continue
		}
		if sub, ok := v.(map[string]any); ok {
			if hasUntouchedDescendant(sub, segs, touched) {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func readConfigFile(path string, mustExist bool) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if mustExist {
				return nil, false, errs.Wrap(errs.CodeNotFound, fmt.Sprintf("config file %q does not exist", path), fmt.Errorf("config: file %q does not exist: %w", path, err))
			}
			return nil, false, nil
		}
		return nil, false, errs.Wrap(errs.CodeInternal, fmt.Sprintf("read config file %q failed", path), fmt.Errorf("config: read %q: %w", path, err))
	}
	return data, true, nil
}

func contentRevision(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func getFieldValue(cfg Config, chain []int) any {
	v := reflect.ValueOf(cfg)
	for _, idx := range chain {
		v = v.Field(idx)
	}
	return v.Interface()
}

func coerceFieldValue(targetType reflect.Type, val any) (any, error) {
	if targetType == secretRefType {
		return coerceSecretRef(val)
	}
	if targetType == reflect.TypeOf(NetworkMode("")) {
		s, ok := val.(string)
		if !ok {
			if nm, ok2 := val.(NetworkMode); ok2 {
				return nm, nil
			}
			return nil, fmt.Errorf("expected string, got %T", val)
		}
		return NetworkMode(s), nil
	}
	if targetType == stringMapType {
		return coerceStringMap(val)
	}
	if targetType == boolMapType {
		return coerceBoolMap(val)
	}

	switch targetType.Kind() {
	case reflect.String:
		s, ok := val.(string)
		if !ok {
			return nil, fmt.Errorf("expected string, got %T", val)
		}
		return s, nil
	case reflect.Bool:
		b, ok := val.(bool)
		if !ok {
			return nil, fmt.Errorf("expected bool, got %T", val)
		}
		return b, nil
	case reflect.Int:
		return coerceInt(val)
	case reflect.Slice:
		if targetType.Elem().Kind() == reflect.String {
			return coerceStringSlice(val)
		}
	}
	return nil, fmt.Errorf("unsupported field type %s", targetType)
}

func coerceInt(val any) (int, error) {
	switch x := val.(type) {
	case int:
		return x, nil
	case int8:
		return int(x), nil
	case int16:
		return int(x), nil
	case int32:
		return int(x), nil
	case int64:
		if x > math.MaxInt || x < math.MinInt {
			return 0, fmt.Errorf("integer overflow: %d", x)
		}
		return int(x), nil
	case uint:
		if x > math.MaxInt {
			return 0, fmt.Errorf("integer overflow: %d", x)
		}
		return int(x), nil
	case uint64:
		if x > math.MaxInt {
			return 0, fmt.Errorf("integer overflow: %d", x)
		}
		return int(x), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x > float64(math.MaxInt) || x < float64(math.MinInt) {
			return 0, fmt.Errorf("expected integer, got %v", x)
		}
		return int(x), nil
	default:
		return 0, fmt.Errorf("expected int, got %T", val)
	}
}

func coerceStringSlice(val any) ([]string, error) {
	switch x := val.(type) {
	case []string:
		return slices.Clone(x), nil
	case []any:
		out := make([]string, len(x))
		for i, item := range x {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("element %d: expected string, got %T", i, item)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected []string, got %T", val)
	}
}

func coerceStringMap(val any) (map[string]string, error) {
	switch x := val.(type) {
	case map[string]string:
		return maps.Clone(x), nil
	case map[string]any:
		out := make(map[string]string, len(x))
		for k, v := range x {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("entry %q: expected string, got %T", k, v)
			}
			out[k] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected map[string]string, got %T", val)
	}
}

func coerceBoolMap(val any) (map[string]bool, error) {
	switch x := val.(type) {
	case map[string]bool:
		return maps.Clone(x), nil
	case map[string]any:
		out := make(map[string]bool, len(x))
		for k, v := range x {
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("entry %q: expected bool, got %T", k, v)
			}
			out[k] = b
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected map[string]bool, got %T", val)
	}
}

func coerceSecretRef(val any) (SecretRef, error) {
	switch x := val.(type) {
	case SecretRef:
		if len(x.Command) > 0 {
			return SecretRef{}, fmt.Errorf("%w: secret reference \"command\" is not supported in v1; use env, file, or store", ErrInvalidValue)
		}
		if x.IsZero() {
			return SecretRef{}, fmt.Errorf("%w: present secret reference must set one nonempty source (env, file, or store); use nil to remove", ErrInvalidValue)
		}
		return x, nil
	case *SecretRef:
		if x == nil {
			return SecretRef{}, fmt.Errorf("%w: present secret reference cannot be nil", ErrInvalidValue)
		}
		return coerceSecretRef(*x)
	case map[string]any:
		if err := validateSecretRefRaw("secret_ref", x); err != nil {
			return SecretRef{}, err
		}
		var ref SecretRef
		for k, v := range x {
			s := v.(string)
			switch k {
			case "env":
				ref.Env = s
			case "file":
				ref.File = s
			case "store":
				ref.Store = s
			}
		}
		return ref, nil
	default:
		return SecretRef{}, fmt.Errorf("expected SecretRef ({env=...}, {file=...}, or {store=...}), got %T", val)
	}
}
