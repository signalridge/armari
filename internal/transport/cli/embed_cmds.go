package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/actions"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/modelstore"
)

func addEmbedCommands(root *cobra.Command, opts Options, flags *GlobalFlags) {
	embedCmd := &cobra.Command{
		Use:   "embed",
		Short: "Inspect, download, import, and verify local built-in embedding & reranker models",
		Args:  cobra.ArbitraryArgs,
		RunE:  RunParentHelpOrUnknown,
	}

	embedCmd.AddCommand(
		newEmbedProfilesCmd(opts, flags),
		newEmbedStatusCmd(opts, flags),
		newEmbedFetchCmd(opts, flags),
		newEmbedImportCmd(opts, flags),
		newEmbedVerifyCmd(opts, flags),
	)
	root.AddCommand(embedCmd)
}

func resolveEmbedDataAndConfig(opts Options, flags *GlobalFlags) (vaultRoot string, cfg config.EmbeddingServiceSettings, err error) {
	dataDir := resolveDoctorDataDir(flags)
	if dataDir == "" {
		return "", cfg, errs.New(errs.CodeInvalidArgument, "unable to resolve data directory")
	}
	vaultRoot = modelstore.VaultRootFromDataDir(dataDir)

	cfgPath, explicit, pathErr := config.ResolveConfigPath(flags.ConfigPath)
	if pathErr != nil {
		return vaultRoot, config.DefaultConfig().Services.Embedding, nil
	}
	mgr, openErr := config.Open(config.Options{
		ConfigPath:      cfgPath,
		MustExist:       explicit,
		ReadOnly:        true,
		Validator:       actions.ValidateConfig,
		MCPToolDefaults: mcpToolDefaultsFromRegistry(opts.Registry),
	})
	if openErr != nil {
		if explicit {
			return "", cfg, openErr
		}
		return vaultRoot, config.DefaultConfig().Services.Embedding, nil
	}
	defer func() { _ = mgr.Close() }()
	return vaultRoot, mgr.Snapshot().Config.Services.Embedding, nil
}

func resolveTargetEmbedArg(args []string, emb config.EmbeddingServiceSettings) string {
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		return strings.TrimSpace(args[0])
	}
	if strings.TrimSpace(emb.Model) != "" {
		return strings.TrimSpace(emb.Model)
	}
	if strings.TrimSpace(emb.Profile) != "" {
		return strings.TrimSpace(emb.Profile)
	}
	return "fast"
}

func writeJSONOrHuman(flags *GlobalFlags, stdout io.Writer, payload any, renderHuman func() error) error {
	if flags != nil && flags.JSON {
		raw, err := op.Marshal(payload)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "%s\n", raw)
		return err
	}
	if flags != nil && flags.Quiet {
		return nil
	}
	return renderHuman()
}

func newEmbedProfilesCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "profiles",
		Short: "List built-in embedding profiles and active configuration",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			vaultRoot, cfg, err := resolveEmbedDataAndConfig(opts, flags)
			if err != nil {
				return err
			}
			profiles := modelstore.BuiltinProfiles()
			statuses, _ := modelstore.Status(vaultRoot, "")
			statusByID := make(map[string]modelstore.ModelStatus, len(statuses))
			for _, st := range statuses {
				statusByID[st.Spec.CanonicalID] = st
			}

			type profileDTO struct {
				Profile     string `json:"profile"`
				Model       string `json:"model"`
				Revision    string `json:"revision"`
				Dimension   int    `json:"dimension"`
				LowPriority bool   `json:"lowPriority"`
				Installed   bool   `json:"installed"`
				Verified    bool   `json:"verified"`
				QueryPrefix string `json:"queryPrefix,omitempty"`
			}
			rows := make([]profileDTO, 0, len(profiles))
			for _, p := range profiles {
				st := statusByID[p.Model]
				rows = append(rows, profileDTO{
					Profile:     p.Name,
					Model:       p.Model,
					Revision:    p.ModelRevision,
					Dimension:   p.Dimension,
					LowPriority: p.LowPriority,
					Installed:   st.Installed,
					Verified:    st.Verified,
					QueryPrefix: p.QueryPrefix,
				})
			}

			payload := map[string]any{
				"activeProvider": cfg.Provider,
				"activeProfile":  cfg.Profile,
				"activeModel":    cfg.Model,
				"rerankEnabled":  cfg.RerankEnabled,
				"rerankModel":    cfg.RerankModel,
				"rerankTopK":     cfg.EffectiveRerankTopK(),
				"profiles":       rows,
			}
			return writeJSONOrHuman(flags, opts.Stdout, payload, func() error {
				tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "PROFILE\tMODEL\tDIM\tPRIORITY\tINSTALLED\tVERIFIED")
				for _, r := range rows {
					prio := "background"
					if r.LowPriority {
						prio = "low"
					}
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%t\t%t\n", r.Profile, r.Model, r.Dimension, prio, r.Installed, r.Verified)
				}
				return tw.Flush()
			})
		},
	}
}

func newEmbedStatusCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "status [model-or-profile]",
		Short: "Show installation and verification status of built-in models",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			vaultRoot, cfg, err := resolveEmbedDataAndConfig(opts, flags)
			if err != nil {
				return err
			}
			filter := ""
			if len(args) > 0 {
				filter = strings.TrimSpace(args[0])
			}
			statuses, err := modelstore.Status(vaultRoot, filter)
			if err != nil {
				return wrapModelStoreErr(err)
			}

			type statusDTO struct {
				Model      string `json:"model"`
				Kind       string `json:"kind"`
				Revision   string `json:"revision"`
				Commit     string `json:"commit"`
				TotalBytes int64  `json:"totalBytes"`
				Installed  bool   `json:"installed"`
				Verified   bool   `json:"verified"`
				CacheDir   string `json:"cacheDir"`
				Error      string `json:"error,omitempty"`
			}
			items := make([]statusDTO, 0, len(statuses))
			for _, st := range statuses {
				errMsg := ""
				if st.Verify != nil && st.Installed && !st.Verified {
					errMsg = st.Verify.Error
				}
				items = append(items, statusDTO{
					Model:      st.Spec.CanonicalID,
					Kind:       string(st.Spec.Kind),
					Revision:   st.Spec.ModelRevision,
					Commit:     st.Spec.UpstreamRevision,
					TotalBytes: st.TotalBytes,
					Installed:  st.Installed,
					Verified:   st.Verified,
					CacheDir:   st.CacheDir,
					Error:      errMsg,
				})
			}

			payload := map[string]any{
				"vaultRoot":      vaultRoot,
				"activeProvider": cfg.Provider,
				"activeProfile":  cfg.Profile,
				"models":         items,
			}
			return writeJSONOrHuman(flags, opts.Stdout, payload, func() error {
				tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
				_, _ = fmt.Fprintln(tw, "MODEL\tKIND\tBYTES\tINSTALLED\tVERIFIED")
				for _, it := range items {
					_, _ = fmt.Fprintf(tw, "%s\t%s\t%d\t%t\t%t\n", it.Model, it.Kind, it.TotalBytes, it.Installed, it.Verified)
				}
				return tw.Flush()
			})
		},
	}
}

func newEmbedFetchCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var (
		force          bool
		baseURL        string
		allowLocalhost bool
	)
	cmd := &cobra.Command{
		Use:     "fetch [model-or-profile]",
		Aliases: []string{"install"},
		Short:   "Download and verify a pinned built-in embedding or reranker model (subject to privacy consent)",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			vaultRoot, cfg, err := resolveEmbedDataAndConfig(opts, flags)
			if err != nil {
				return err
			}
			target := resolveTargetEmbedArg(args, cfg)
			if opts.ModelDownloadClient == nil {
				return errs.New(errs.CodePolicyDenied, "model download refused: no consent-enforcing HTTP client configured (offline mode)")
			}
			dlCtx, httpClient, cErr := opts.ModelDownloadClient(cmd.Context(), flags)
			if cErr != nil {
				return cErr
			}
			if httpClient == nil {
				return errs.New(errs.CodePolicyDenied, "model download refused by privacy policy")
			}

			var lastStage string
			paths, err := modelstore.EnsurePrepared(dlCtx, vaultRoot, target, modelstore.EnsureOptions{
				HTTPClient:      httpClient,
				BaseURL:         strings.TrimSpace(baseURL),
				AllowLocalhost:  allowLocalhost,
				ForceRedownload: force,
				Progress: func(p modelstore.EnsureProgress) {
					if flags != nil && (flags.JSON || flags.Quiet) {
						return
					}
					if p.Stage != lastStage || p.FilesDone == p.FilesTotal {
						lastStage = p.Stage
						_, _ = fmt.Fprintf(opts.Stderr, "[%s] %s %s (%d/%d files, %d/%d bytes)\n",
							p.ModelID, p.Stage, p.CurrentFile, p.FilesDone, p.FilesTotal, p.BytesDone, p.BytesTotal)
					}
				},
			})
			if err != nil {
				return wrapModelStoreErr(err)
			}

			payload := map[string]any{
				"model":    paths.Spec.CanonicalID,
				"revision": paths.Record.ModelRevision,
				"cacheDir": paths.CacheDir,
				"verified": true,
			}
			return writeJSONOrHuman(flags, opts.Stdout, payload, func() error {
				_, werr := fmt.Fprintf(opts.Stdout, "Installed and verified %s at %s\n", paths.Spec.CanonicalID, paths.CacheDir)
				return werr
			})
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "force redownload even if local cache is verified")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "override model download base URL (tests only)")
	cmd.Flags().BoolVar(&allowLocalhost, "allow-localhost", false, "allow HTTP localhost download URLs (tests only)")
	_ = cmd.Flags().MarkHidden("base-url")
	_ = cmd.Flags().MarkHidden("allow-localhost")
	return cmd
}

func newEmbedImportCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var fromDir string
	cmd := &cobra.Command{
		Use:   "import <model-or-profile>",
		Short: "Import and SHA-256 verify a model directory offline from local disk",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			vaultRoot, _, err := resolveEmbedDataAndConfig(opts, flags)
			if err != nil {
				return err
			}
			rec, err := modelstore.ImportLocalModel(vaultRoot, args[0], fromDir)
			if err != nil {
				return wrapModelStoreErr(err)
			}
			payload := map[string]any{
				"model":    rec.ModelID,
				"revision": rec.ModelRevision,
				"cacheDir": modelstore.OfflineModelCacheDir(vaultRoot, rec.ModelID),
				"verified": true,
			}
			return writeJSONOrHuman(flags, opts.Stdout, payload, func() error {
				_, werr := fmt.Fprintf(opts.Stdout, "Imported and verified %s from %s\n", rec.ModelID, fromDir)
				return werr
			})
		},
	}
	cmd.Flags().StringVar(&fromDir, "from", "", "local directory containing model files to import")
	_ = cmd.MarkFlagRequired("from")
	return cmd
}

func newEmbedVerifyCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var full bool
	cmd := &cobra.Command{
		Use:   "verify [model-or-profile]",
		Short: "Verify installed model files against pinned SHA-256 digests",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			vaultRoot, cfg, err := resolveEmbedDataAndConfig(opts, flags)
			if err != nil {
				return err
			}

			var targets []string
			if len(args) > 0 {
				targets = []string{strings.TrimSpace(args[0])}
			} else {
				statuses, err := modelstore.Status(vaultRoot, "")
				if err != nil {
					return wrapModelStoreErr(err)
				}
				for _, st := range statuses {
					if st.Installed || (st.Verify != nil && st.Verify.Error != "") {
						targets = append(targets, st.Spec.CanonicalID)
					}
				}
				if len(targets) == 0 {
					targets = []string{resolveTargetEmbedArg(nil, cfg)}
				}
			}

			reports := make([]modelstore.ModelVerifyReport, 0, len(targets))
			var firstErr error
			for _, t := range targets {
				rep, vErr := modelstore.VerifyInstalled(vaultRoot, t, full)
				reports = append(reports, rep)
				if vErr != nil && firstErr == nil {
					firstErr = vErr
				}
			}

			if firstErr != nil {
				if (flags == nil || !flags.JSON) && (flags == nil || !flags.Quiet) {
					renderVerifyTable(opts.Stderr, reports)
				}
				wrapped := wrapModelStoreErr(firstErr)
				if ce, ok := errs.As(wrapped); ok {
					return ce.WithDetail("ok", false).
						WithDetail("full", full).
						WithDetail("reports", reports)
				}
				return errs.Wrap(errs.CodeInternal, firstErr.Error(), firstErr).
					WithDetail("ok", false).
					WithDetail("full", full).
					WithDetail("reports", reports)
			}

			if flags != nil && flags.JSON {
				raw, mErr := op.Marshal(map[string]any{
					"ok":      true,
					"full":    full,
					"reports": reports,
				})
				if mErr != nil {
					return mErr
				}
				_, _ = fmt.Fprintf(opts.Stdout, "%s\n", raw)
			} else if flags == nil || !flags.Quiet {
				renderVerifyTable(opts.Stdout, reports)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&full, "full", false, "recompute SHA-256 digests instead of relying on ctime/inode memo")
	return cmd
}

func renderVerifyTable(w io.Writer, reports []modelstore.ModelVerifyReport) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "MODEL\tVERIFIED\tFILES\tMEMO\tERROR")
	for _, r := range reports {
		_, _ = fmt.Fprintf(tw, "%s\t%t\t%d/%d\t%t\t%s\n",
			r.ModelID, r.Verified, r.VerifiedFiles, r.ExpectedFiles, r.FastMemoUsed, r.Error)
	}
	_ = tw.Flush()
}

func wrapModelStoreErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, modelstore.ErrUnsupportedModel):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, modelstore.ErrDownloadUnavailable):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	case errors.Is(err, modelstore.ErrNotInstalled):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, modelstore.ErrVerification):
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	case errors.Is(err, modelstore.ErrProviderUnavailable):
		return errs.Wrap(errs.CodeUnavailable, err.Error(), err)
	case errors.Is(err, modelstore.ErrInterrupted):
		return errs.Wrap(errs.CodeUnavailable, err.Error(), err)
	default:
		return err
	}
}

// Unused http import guard when no direct http ref outside Option signature exists in this file.
var _ *http.Client
