package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/modelstore"
	"github.com/signalridge/armari/internal/platform/store"
)

type doctorCheck struct {
	Name    string         `json:"name"`
	Status  string         `json:"status"` // "ok", "warn", "fail"
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitzero"`
}

type doctorReport struct {
	OK      bool              `json:"ok"`
	Checks  []doctorCheck     `json:"checks"`
	Paths   map[string]string `json:"paths"`
	Daemon  map[string]any    `json:"daemon,omitzero"`
	Library map[string]any    `json:"library,omitzero"`
}

func addDoctorCommand(root *cobra.Command, opts Options, flags *GlobalFlags) {
	var allowNetworkFS bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose local environment, config.toml, storage, daemon, and library bindings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			rep, failCode, failMsg := runDoctor(cmd.Context(), opts, flags, allowNetworkFS)
			if !rep.OK {
				if !flags.JSON && !flags.Quiet {
					_ = renderDoctorHuman(opts.Stderr, rep)
				}
				return errs.New(failCode, failMsg).
					WithDetail("ok", false).
					WithDetail("checks", rep.Checks).
					WithDetail("paths", rep.Paths)
			}
			if flags.JSON {
				raw, err := op.Marshal(rep)
				if err != nil {
					return err
				}
				_, werr := fmt.Fprintf(opts.Stdout, "%s\n", raw)
				return werr
			}
			if flags.Quiet {
				return nil
			}
			return renderDoctorHuman(opts.Stdout, rep)
		},
	}
	cmd.Flags().BoolVar(&allowNetworkFS, "allow-network-fs", false, "treat NFS/SMB data directories as permitted")
	root.AddCommand(cmd)
}

func runDoctor(ctx context.Context, opts Options, flags *GlobalFlags, allowNetworkFS bool) (doctorReport, errs.Code, string) {
	rep := doctorReport{
		OK:     true,
		Checks: make([]doctorCheck, 0, 6),
		Paths:  make(map[string]string),
	}
	var firstFailCode errs.Code
	var firstFailMsg string
	recordFail := func(name string, code errs.Code, msg string, details map[string]any) {
		rep.OK = false
		if firstFailCode == "" {
			firstFailCode = code
			firstFailMsg = fmt.Sprintf("%s: %s", name, msg)
		}
		rep.Checks = append(rep.Checks, doctorCheck{
			Name:    name,
			Status:  "fail",
			Message: msg,
			Details: details,
		})
	}
	recordWarn := func(name, msg string, details map[string]any) {
		rep.Checks = append(rep.Checks, doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: msg,
			Details: details,
		})
	}
	recordOK := func(name, msg string, details map[string]any) {
		rep.Checks = append(rep.Checks, doctorCheck{
			Name:    name,
			Status:  "ok",
			Message: msg,
			Details: details,
		})
	}

	// 1. config.toml (read-only open; never writes or creates files).
	var cfgSnap config.Snapshot
	var cfgLoaded bool
	cfgPath, explicitCfg, cfgPathErr := config.ResolveConfigPath(flags.ConfigPath)
	if cfgPathErr != nil {
		recordFail("config", errs.CodeInvalidArgument, cfgPathErr.Error(), nil)
	} else {
		rep.Paths["config"] = cfgPath
		mgr, err := config.Open(config.Options{
			ConfigPath:      cfgPath,
			MustExist:       explicitCfg,
			ReadOnly:        true,
			Validator:       actions.ValidateConfig,
			MCPToolDefaults: mcpToolDefaultsFromRegistry(opts.Registry),
		})
		if err != nil {
			code := errs.CodeInvalidArgument
			if ce, ok := errs.As(err); ok {
				code = ce.Code
			}
			recordFail("config", code, err.Error(), map[string]any{"path": cfgPath})
		} else {
			cfgSnap = mgr.Snapshot()
			cfgLoaded = true
			_ = mgr.Close()

			verDetails := map[string]any{
				"path":          cfgPath,
				"configVersion": cfgSnap.FileVersion,
				"supported":     config.CurrentConfigVersion,
			}
			switch {
			case cfgSnap.LastError != nil:
				verDetails["error"] = cfgSnap.LastError.Error()
				recordFail("config", errs.CodeInvalidArgument, fmt.Sprintf("config.toml is invalid; the affected settings run on built-in defaults and the file is left untouched: %v", cfgSnap.LastError), verDetails)
			case cfgSnap.HigherVersion:
				// M-C-19: a newer file still runs (known fields only) but is never rewritten.
				recordWarn("config", fmt.Sprintf("config.toml has config_version %d, newer than the %d this armari supports: unknown settings are ignored and the file is never rewritten; upgrade armari", cfgSnap.FileVersion, config.CurrentConfigVersion), verDetails)
			case cfgSnap.FileVersion > 0 && cfgSnap.FileVersion < config.CurrentConfigVersion:
				recordWarn("config", fmt.Sprintf("config.toml has config_version %d; it is upgraded to %d (with a backup) the next time armari starts", cfgSnap.FileVersion, config.CurrentConfigVersion), verDetails)
			case len(cfgSnap.SectionErrors) > 0:
				recordFail("config", errs.CodeInvalidArgument, fmt.Sprintf("security section errors: %v", cfgSnap.SectionErrors), map[string]any{
					"path":          cfgPath,
					"sectionErrors": cfgSnap.SectionErrors,
				})
			case len(cfgSnap.Warnings) > 0:
				recordWarn("config", fmt.Sprintf("loaded with %d warning(s) (%s)", len(cfgSnap.Warnings), cfgSnap.Warnings[0].Message), map[string]any{
					"path":     cfgPath,
					"revision": cfgSnap.Revision,
					"warnings": cfgSnap.Warnings,
				})
			case !cfgSnap.FileExists:
				recordOK("config", "using built-in defaults (config.toml not yet created)", map[string]any{
					"path":       cfgPath,
					"fileExists": false,
					"revision":   cfgSnap.Revision,
				})
			default:
				recordOK("config", "valid config.toml", map[string]any{
					"path":       cfgPath,
					"fileExists": true,
					"revision":   cfgSnap.Revision,
				})
			}
		}
	}

	// 2. Secret backend configuration check (without triggering OS keychain prompts).
	envSecretStore := strings.TrimSpace(os.Getenv("ARMARI_SECRET_STORE"))
	if strings.EqualFold(envSecretStore, "memory") {
		recordOK("secrets", "override ARMARI_SECRET_STORE=memory", nil)
	} else {
		if envSecretStore != "" {
			recordWarn("secrets", fmt.Sprintf("ignoring unsupported ARMARI_SECRET_STORE=%s (only \"memory\" is supported; use [secrets] backend in config.toml)", envSecretStore), nil)
		}
		if cfgLoaded && cfgSnap.Config.Secrets.Backend == "plaintext_file" {
			fp := cfgSnap.Config.Secrets.FilePath
			if !filepath.IsAbs(fp) {
				recordFail("secrets", errs.CodeInvalidArgument, fmt.Sprintf("plaintext_file requires an absolute file_path (got %q)", fp), nil)
			} else if err := checkPlaintextSecretPerms(fp); err != nil {
				recordFail("secrets", errs.CodePolicyDenied, err.Error(), map[string]any{"filePath": fp})
			} else if envSecretStore == "" {
				recordOK("secrets", "plaintext_file permissions verified", map[string]any{"filePath": fp})
			}
		} else if envSecretStore == "" {
			backend := "default"
			if cfgLoaded && strings.TrimSpace(cfgSnap.Config.Secrets.Backend) != "" {
				backend = cfgSnap.Config.Secrets.Backend
			}
			recordOK("secrets", fmt.Sprintf("configured backend: %s", backend), nil)
		}
	}

	// 3. Data directory and network filesystem constraint (§23.3).
	dataDir := resolveDoctorDataDir(flags)
	if dataDir == "" {
		recordFail("data_dir", errs.CodeUnavailable, "could not resolve application data directory", nil)
	} else {
		rep.Paths["dataDir"] = dataDir
		fi, err := os.Stat(dataDir)
		switch {
		case err != nil && os.IsNotExist(err):
			if !allowNetworkFS {
				if nerr := store.CheckNotNetworkFS(dataDir); nerr != nil {
					recordFail("data_dir", errs.CodePolicyDenied, nerr.Error(), map[string]any{"path": dataDir})
					break
				}
			}
			recordWarn("data_dir", "data directory does not exist yet (run armari library init)", map[string]any{"path": dataDir})
		case err != nil:
			recordFail("data_dir", errs.CodeUnavailable, err.Error(), map[string]any{"path": dataDir})
		case !fi.IsDir():
			recordFail("data_dir", errs.CodeInvalidArgument, fmt.Sprintf("%s is not a directory", dataDir), map[string]any{"path": dataDir})
		default:
			if !allowNetworkFS {
				if nerr := store.CheckNotNetworkFS(dataDir); nerr != nil {
					recordFail("data_dir", errs.CodePolicyDenied, nerr.Error(), map[string]any{"path": dataDir})
					break
				}
			}
			recordOK("data_dir", "data directory accessible on local filesystem", map[string]any{"path": dataDir})
		}
	}

	// 4. Database files presence & sanity (stat-only; CLI never opens SQLite directly).
	if dataDir != "" {
		dbCheck := checkDoctorDatabases(dataDir)
		switch dbCheck.Status {
		case "ok":
			recordOK(dbCheck.Name, dbCheck.Message, dbCheck.Details)
		case "warn":
			recordWarn(dbCheck.Name, dbCheck.Message, dbCheck.Details)
		default:
			recordFail(dbCheck.Name, errs.CodeUnavailable, dbCheck.Message, dbCheck.Details)
		}
	}

	// 5. Resident daemon status (probed without starting).
	clientOpts := buildDaemonClientOptions(opts, flags)
	rep.Paths["runtimeDir"] = clientOpts.RuntimeDir
	st, stErr := daemon.DaemonStatus(ctx, clientOpts)
	if stErr != nil {
		recordFail("daemon", errs.CodeUnavailable, fmt.Sprintf("probe daemon status: %v", stErr), nil)
	} else {
		rep.Daemon = map[string]any{
			"running": st.Running,
			"ready":   st.Ready,
			"pid":     st.PID,
			"version": st.Version,
			"role":    st.Role,
			"socket":  st.Socket,
		}
		if !st.Running {
			recordWarn("daemon", "resident daemon is not running", rep.Daemon)
		} else if !st.Ready {
			recordFail("daemon", errs.CodeUnavailable, "resident daemon is running but /readyz failed", rep.Daemon)
		} else {
			recordOK("daemon", fmt.Sprintf("resident daemon ready (pid=%d, version=%s)", st.PID, st.Version), rep.Daemon)
			// Libraries the daemon could not open, e.g. a database whose
			// library UUID does not match its device binding (spec §20.3).
			if bad, _ := st.External["unavailableLibraries"].([]any); len(bad) > 0 {
				for _, raw := range bad {
					m, _ := raw.(map[string]any)
					name, _ := m["name"].(string)
					reason, _ := m["reason"].(string)
					code := errs.CodeUnavailable
					if c, _ := m["code"].(string); c != "" {
						code = errs.Code(c)
					}
					recordFail("library_open", code, fmt.Sprintf("library %q could not be opened: %s", name, reason), map[string]any{"library": name})
				}
			}
		}
	}

	// 6. Library binding & attachment directory check.
	if stErr == nil && st.Running && st.Ready {
		caller := newCLICaller(flags)
		appRaw, appErr := opts.Invoker.Invoke(ctx, caller, "app.get", []byte(`{}`))
		if appErr != nil {
			code := errs.CodeUnavailable
			if ce, ok := errs.As(appErr); ok {
				code = ce.Code
			}
			recordFail("library", code, fmt.Sprintf("resolve library binding via daemon: %v", appErr), nil)
		} else {
			var appOut struct {
				LibraryID  string         `json:"libraryId"`
				LibraryDir string         `json:"libraryDir"`
				DataDir    string         `json:"dataDir"`
				Caps       map[string]any `json:"capabilities"`
			}
			if uerr := json.Unmarshal(appRaw, &appOut); uerr != nil {
				recordFail("library", errs.CodeInternal, fmt.Sprintf("decode app.get: %v", uerr), nil)
			} else {
				rep.Paths["libraryDir"] = appOut.LibraryDir
				rep.Library = map[string]any{
					"libraryId":  appOut.LibraryID,
					"libraryDir": appOut.LibraryDir,
					"dataDir":    appOut.DataDir,
				}
				if appOut.LibraryDir == "" {
					recordFail("library", errs.CodeUnavailable, "daemon reported empty libraryDir", rep.Library)
				} else if lfi, lerr := os.Stat(appOut.LibraryDir); lerr != nil {
					code := errs.CodeNotFound
					if !os.IsNotExist(lerr) {
						code = errs.CodeUnavailable
					}
					recordFail("library", code, fmt.Sprintf("attachment directory %s: %v", appOut.LibraryDir, lerr), rep.Library)
				} else if !lfi.IsDir() {
					recordFail("library", errs.CodeInvalidArgument, fmt.Sprintf("attachment path %s is not a directory", appOut.LibraryDir), rep.Library)
				} else {
					recordOK("library", fmt.Sprintf("library %q bound to %s", appOut.LibraryID, appOut.LibraryDir), rep.Library)
				}
			}
		}
	} else {
		libDir := resolveDoctorLibraryDir(flags)
		if libDir != "" {
			rep.Paths["libraryDir"] = libDir
			fi, err := os.Stat(libDir)
			switch {
			case err != nil && os.IsNotExist(err):
				recordWarn("library", fmt.Sprintf("attachment directory %s does not exist yet", libDir), map[string]any{"libraryDir": libDir})
			case err != nil:
				recordFail("library", errs.CodeUnavailable, err.Error(), map[string]any{"libraryDir": libDir})
			case !fi.IsDir():
				recordFail("library", errs.CodeInvalidArgument, fmt.Sprintf("attachment path %s is not a directory", libDir), map[string]any{"libraryDir": libDir})
			default:
				recordOK("library", fmt.Sprintf("attachment directory exists: %s", libDir), map[string]any{"libraryDir": libDir})
			}
		}
	}

	if dir := rep.Paths["libraryDir"]; dir != "" && config.IsCloudSyncedDir(dir) {
		recordWarn("library_cloud_sync", config.CloudSyncWarning, map[string]any{"libraryDir": dir})
	}

	// 7. Embedding model store & built-in profile health check.
	if dataDir != "" && cfgLoaded {
		checkDoctorEmbeddings(dataDir, cfgSnap.Config.Services.Embedding, recordOK, recordWarn, recordFail)
	}

	// 8. AI services configuration checks (LLM, embedding, rerank — offline-safe).
	if cfgLoaded {
		for _, chk := range checkDoctorAIServices(dataDir, cfgSnap.Config.Services) {
			switch chk.Status {
			case "ok":
				recordOK(chk.Name, chk.Message, chk.Details)
			case "warn":
				recordWarn(chk.Name, chk.Message, chk.Details)
			default:
				recordFail(chk.Name, errs.CodeInvalidArgument, chk.Message, chk.Details)
			}
		}
	}

	return rep, firstFailCode, firstFailMsg
}

func resolveDoctorDataDir(flags *GlobalFlags) string {
	if flags != nil && strings.TrimSpace(flags.DataDir) != "" {
		return strings.TrimSpace(flags.DataDir)
	}
	if v := strings.TrimSpace(os.Getenv(config.EnvDataDir)); v != "" {
		return v
	}
	d, err := config.DataDir()
	if err != nil {
		return ""
	}
	return d
}

func resolveDoctorLibraryDir(flags *GlobalFlags) string {
	if flags != nil && strings.TrimSpace(flags.LibraryDir) != "" {
		return strings.TrimSpace(flags.LibraryDir)
	}
	if v, ok := config.EnvLibraryDirOverride(); ok {
		return v
	}
	d, err := config.DefaultLibraryDir()
	if err != nil {
		return ""
	}
	return d
}

func mcpToolDefaultsFromRegistry(reg *op.Registry) map[string]bool {
	if reg == nil {
		return nil
	}
	out := make(map[string]bool)
	for _, entry := range reg.List() {
		if entry.Spec.Surfaces.MCP.Mode == op.SurfaceOff || entry.Spec.MCPTool == "" {
			continue
		}
		out[entry.Spec.MCPTool] = entry.Spec.Effect == op.EffectRead
	}
	return out
}

func checkDoctorDatabases(dataDir string) doctorCheck {
	armariDB := filepath.Join(dataDir, "armari.db")
	deviceDB := filepath.Join(dataDir, "device.db")
	aFI, aErr := os.Stat(armariDB)
	if aErr != nil && !os.IsNotExist(aErr) {
		return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("stat %s: %v", armariDB, aErr), Details: map[string]any{"path": armariDB}}
	}
	dFI, dErr := os.Stat(deviceDB)
	if dErr != nil && !os.IsNotExist(dErr) {
		return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("stat %s: %v", deviceDB, dErr), Details: map[string]any{"path": deviceDB}}
	}
	if aErr == nil && (aFI.IsDir() || aFI.Size() == 0) {
		return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("%s is empty or a directory", armariDB)}
	}
	if dErr == nil && (dFI.IsDir() || dFI.Size() == 0) {
		return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("%s is empty or a directory", deviceDB)}
	}

	hasPrimaryLib := aErr == nil
	libDBCount := 0
	if hasPrimaryLib {
		libDBCount++
	}
	libPaths, globErr := filepath.Glob(filepath.Join(dataDir, "libraries", "*", "armari.db"))
	if globErr != nil {
		return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("scan library databases: %v", globErr)}
	}
	for _, lp := range libPaths {
		lfi, lerr := os.Stat(lp)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				continue
			}
			return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("stat %s: %v", lp, lerr), Details: map[string]any{"path": lp}}
		}
		if lfi.IsDir() || lfi.Size() == 0 {
			return doctorCheck{Name: "databases", Status: "fail", Message: fmt.Sprintf("%s is empty or a directory", lp)}
		}
		libDBCount++
	}

	if libDBCount == 0 && os.IsNotExist(dErr) {
		return doctorCheck{Name: "databases", Status: "warn", Message: "no initialized databases found (run armari library init)"}
	}
	if libDBCount == 0 {
		return doctorCheck{
			Name:    "databases",
			Status:  "fail",
			Message: "device.db exists without an initialized library database (run armari library init)",
			Details: map[string]any{"armariDb": false, "deviceDb": dErr == nil},
		}
	}
	return doctorCheck{
		Name:    "databases",
		Status:  "ok",
		Message: "database files present and non-empty",
		Details: map[string]any{
			"armariDb": libDBCount > 0,
			"deviceDb": dErr == nil,
		},
	}
}

func checkPlaintextSecretPerms(filePath string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir := filepath.Dir(filePath)
	dfi, err := os.Stat(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat plaintext secret directory %s: %w", dir, err)
		}
	} else if dfi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("plaintext secret directory %s permissions %o must not be group/world accessible (want 0700)", dir, dfi.Mode().Perm())
	}
	ffi, err := os.Stat(filePath)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat plaintext secret file %s: %w", filePath, err)
		}
	} else if ffi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("plaintext secret file %s permissions %o must not be group/world accessible (want 0600)", filePath, ffi.Mode().Perm())
	}
	return nil
}

func checkDoctorAIServices(dataDir string, svc config.ServicesSettings) []doctorCheck {
	llmTarget := config.ResolveLLMTarget(svc)
	embTarget := config.ResolveEmbeddingTarget(svc)
	rerankTarget := config.ResolveRerankTarget(svc)

	embCheck := checkDoctorAIService("ai_embedding", embTarget.Enabled, embTarget.Provider, embTarget.Preset, "", embTarget.Model, embTarget.URL)
	if embTarget.Enabled && embTarget.Provider == "builtin" {
		embCheck = checkDoctorBuiltinAIService("ai_embedding", dataDir, embTarget.Profile, embTarget.Model, "fast")
	}

	rerankCheck := checkDoctorAIService("ai_rerank", rerankTarget.Enabled, rerankTarget.Provider, "", "", rerankTarget.Model, rerankTarget.URL)
	if rerankTarget.Enabled && rerankTarget.Provider == "builtin" {
		rerankCheck = checkDoctorBuiltinAIService("ai_rerank", dataDir, "", rerankTarget.Model, modelstore.DefaultRerankerModel)
	}

	return []doctorCheck{
		checkDoctorAIService("ai_llm", llmTarget.Enabled, llmTarget.Provider, llmTarget.Preset, llmTarget.API, llmTarget.Model, llmTarget.URL),
		embCheck,
		rerankCheck,
	}
}

func checkDoctorBuiltinAIService(name, dataDir, profile, modelName, fallbackTarget string) doctorCheck {
	target := strings.TrimSpace(modelName)
	if target == "" {
		target = strings.TrimSpace(profile)
	}
	if target == "" {
		target = fallbackTarget
	}
	details := map[string]any{
		"enabled":  true,
		"provider": "builtin",
		"loopback": true,
	}
	if profile != "" {
		details["profile"] = profile
	}
	spec, ok := modelstore.LookupSpec(target)
	if !ok {
		details["model"] = target
		return doctorCheck{
			Name:    name,
			Status:  "fail",
			Message: fmt.Sprintf("unknown builtin model/profile %q", target),
			Details: details,
		}
	}
	details["model"] = spec.CanonicalID
	if dataDir == "" {
		return doctorCheck{
			Name:    name,
			Status:  "ok",
			Message: fmt.Sprintf("builtin model=%s (local)", spec.CanonicalID),
			Details: details,
		}
	}
	vaultRoot := modelstore.VaultRootFromDataDir(dataDir)
	statuses, err := modelstore.Status(vaultRoot, spec.CanonicalID)
	if err != nil || len(statuses) == 0 {
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("unable to inspect built-in model %s: %v", spec.CanonicalID, err),
			Details: details,
		}
	}
	st := statuses[0]
	details["installed"] = st.Installed
	details["verified"] = st.Verified
	switch {
	case st.Installed && st.Verified:
		return doctorCheck{
			Name:    name,
			Status:  "ok",
			Message: fmt.Sprintf("builtin model=%s installed and verified (local)", spec.CanonicalID),
			Details: details,
		}
	case st.Installed && !st.Verified, st.Verify != nil && st.Verify.Error != "":
		errMsg := "verification failed"
		if st.Verify != nil && st.Verify.Error != "" {
			errMsg = st.Verify.Error
		}
		return doctorCheck{
			Name:    name,
			Status:  "fail",
			Message: fmt.Sprintf("builtin model=%s integrity failure: %s", spec.CanonicalID, errMsg),
			Details: details,
		}
	default:
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("builtin model=%s not yet downloaded (run 'armari embed fetch %s')", spec.CanonicalID, spec.CanonicalID),
			Details: details,
		}
	}
}

func checkDoctorAIService(name string, enabled bool, provider, preset, api, modelName, rawURL string) doctorCheck {
	details := map[string]any{
		"enabled":  enabled,
		"provider": provider,
	}
	if preset != "" {
		details["preset"] = preset
	}
	if api != "" {
		details["api"] = api
	}
	if modelName != "" {
		details["model"] = modelName
	}
	if rawURL != "" {
		details["url"] = rawURL
	}
	if !enabled {
		return doctorCheck{
			Name:    name,
			Status:  "ok",
			Message: "disabled",
			Details: details,
		}
	}

	label := provider
	if preset != "" {
		label = provider + "/" + preset
	}
	if api != "" {
		label += " (" + api + ")"
	}
	if modelName == "" {
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("%s enabled without model configured", label),
			Details: details,
		}
	}
	if rawURL == "" {
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("%s (%s) enabled without endpoint URL", label, modelName),
			Details: details,
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("%s has invalid endpoint URL %q", label, rawURL),
			Details: details,
		}
	}
	loopback := isDoctorLoopbackHost(u.Hostname())
	details["loopback"] = loopback
	if !loopback && !strings.EqualFold(u.Scheme, "https") {
		return doctorCheck{
			Name:    name,
			Status:  "warn",
			Message: fmt.Sprintf("%s non-loopback endpoint %s requires https", label, rawURL),
			Details: details,
		}
	}
	locality := "remote"
	if loopback {
		locality = "loopback"
	}
	return doctorCheck{
		Name:    name,
		Status:  "ok",
		Message: fmt.Sprintf("%s model=%s endpoint=%s (%s)", label, modelName, rawURL, locality),
		Details: details,
	}
}

func isDoctorLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "" {
		return false
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func renderDoctorHuman(w interface{ Write([]byte) (int, error) }, rep doctorReport) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "CHECK\tSTATUS\tMESSAGE")
	for _, c := range rep.Checks {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Name, strings.ToUpper(c.Status), c.Message)
	}
	return tw.Flush()
}

func checkDoctorEmbeddings(
	dataDir string,
	emb config.EmbeddingServiceSettings,
	recordOK func(string, string, map[string]any),
	recordWarn func(string, string, map[string]any),
	recordFail func(string, errs.Code, string, map[string]any),
) {
	provider := strings.ToLower(strings.TrimSpace(emb.Provider))
	switch provider {
	case "", "none", "disabled":
		recordWarn("embedding", "embedding provider disabled; semantic search is inactive", map[string]any{"provider": emb.Provider})
		return
	case "builtin":
		target := strings.TrimSpace(emb.Model)
		if target == "" {
			target = strings.TrimSpace(emb.Profile)
		}
		if target == "" {
			target = "fast"
		}
		spec, ok := modelstore.LookupSpec(target)
		if !ok {
			recordFail("embedding", errs.CodeInvalidArgument, fmt.Sprintf("unknown builtin embedding profile/model %q", target), map[string]any{"provider": "builtin", "model": target})
			return
		}
		vaultRoot := modelstore.VaultRootFromDataDir(dataDir)
		statuses, err := modelstore.Status(vaultRoot, spec.CanonicalID)
		if err != nil || len(statuses) == 0 {
			recordWarn("embedding", fmt.Sprintf("unable to inspect built-in model %s: %v", spec.CanonicalID, err), map[string]any{"vaultRoot": vaultRoot})
			return
		}
		st := statuses[0]
		details := map[string]any{
			"provider":  "builtin",
			"profile":   emb.Profile,
			"model":     spec.CanonicalID,
			"installed": st.Installed,
			"verified":  st.Verified,
			"cacheDir":  st.CacheDir,
		}
		switch {
		case st.Installed && st.Verified:
			recordOK("embedding", fmt.Sprintf("built-in model %s installed and verified", spec.CanonicalID), details)
		case st.Installed && !st.Verified, st.Verify != nil && st.Verify.Error != "":
			errMsg := "verification failed"
			if st.Verify != nil && st.Verify.Error != "" {
				errMsg = st.Verify.Error
			}
			recordFail("embedding", errs.CodeInternal, fmt.Sprintf("built-in model %s integrity failure: %s (re-run armari embed fetch %s)", spec.CanonicalID, errMsg, spec.CanonicalID), details)
		default:
			recordWarn("embedding", fmt.Sprintf("built-in model %s not yet downloaded; run 'armari embed fetch %s' or allow online first use", spec.CanonicalID, spec.CanonicalID), details)
		}
	default:
		recordOK("embedding", fmt.Sprintf("remote embedding provider %s configured (model=%s)", emb.Provider, emb.Model), map[string]any{
			"provider": emb.Provider,
			"model":    emb.Model,
			"url":      emb.URL,
		})
	}
}
