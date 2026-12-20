package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/daemon"
	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/store"
)

// GlobalFlags holds the shared CLI flags across all commands (§21.2).
type GlobalFlags struct {
	Library    string
	LibraryDir string
	ConfigPath string
	DataDir    string
	RuntimeDir string
	JSON       bool
	Quiet      bool
	NoInput    bool
	Yes        bool
	DryRun     bool
}

// Invoker executes an operation on behalf of a CLI caller.
// By default, CLI uses DaemonInvoker which discovers/auto-starts the resident daemon.
type Invoker interface {
	Invoke(ctx context.Context, caller op.Caller, name string, rawInput []byte) ([]byte, error)
}

// RichInvoker is an optional extension of Invoker that also returns out-of-band
// binary attachments (such as rendered PNG bytes from paper.render).
type RichInvoker interface {
	Invoker
	InvokeRich(ctx context.Context, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error)
}

// RichInvokerFunc adapts a function returning op.InvokeResult to both Invoker and RichInvoker.
type RichInvokerFunc func(ctx context.Context, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error)

// Invoke calls f and returns only its JSON metadata payload.
func (f RichInvokerFunc) Invoke(ctx context.Context, caller op.Caller, name string, rawInput []byte) ([]byte, error) {
	res, err := f(ctx, caller, name, rawInput)
	if err != nil {
		return nil, err
	}
	return res.JSON, nil
}

// InvokeRich calls f(ctx, caller, name, rawInput).
func (f RichInvokerFunc) InvokeRich(ctx context.Context, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error) {
	return f(ctx, caller, name, rawInput)
}

func invokeRich(ctx context.Context, inv Invoker, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error) {
	if rich, ok := inv.(RichInvoker); ok {
		return rich.InvokeRich(ctx, caller, name, rawInput)
	}
	raw, err := inv.Invoke(ctx, caller, name, rawInput)
	if err != nil {
		return op.InvokeResult{}, err
	}
	return op.InvokeResult{JSON: raw}, nil
}

// InvokerFunc adapts a function to Invoker.
type InvokerFunc func(ctx context.Context, caller op.Caller, name string, rawInput []byte) ([]byte, error)

// Invoke calls f(ctx, caller, name, rawInput).
func (f InvokerFunc) Invoke(ctx context.Context, caller op.Caller, name string, rawInput []byte) ([]byte, error) {
	return f(ctx, caller, name, rawInput)
}

// Options configures NewRootCommand and Run.
type Options struct {
	Registry            *op.Registry
	Invoker             Invoker
	Stdin               io.Reader
	Stdout              io.Writer
	Stderr              io.Writer
	Version             string
	SourceURL           string
	IsTerminal          func(io.Writer) bool
	IsInputTerminal     func(io.Reader) bool
	ExtraCommands       func(root *cobra.Command, flags *GlobalFlags)
	ClientOptions       func(flags *GlobalFlags) daemon.ClientOptions
	ModelDownloadClient func(ctx context.Context, flags *GlobalFlags) (context.Context, *http.Client, error)
}

// DaemonInvoker forwards CLI operation calls to the resident daemon over UDS,
// auto-starting `armari serve --auto` when no instance is running (M-A-15, §21.3).
type DaemonInvoker struct {
	Options  func() daemon.ClientOptions
	Registry *op.Registry
	Stderr   io.Writer
	Quiet    func() bool
	warnOnce *sync.Once
}

type onceWriter struct {
	once *sync.Once
	w    io.Writer
}

func (o onceWriter) Write(p []byte) (int, error) {
	if o.once == nil {
		return o.w.Write(p)
	}
	n := len(p)
	var err error
	o.once.Do(func() {
		n, err = o.w.Write(p)
	})
	return n, err
}

// Invoke ensures the resident daemon is running and executes name with rawInput.
func (d DaemonInvoker) Invoke(ctx context.Context, caller op.Caller, name string, rawInput []byte) ([]byte, error) {
	res, err := d.InvokeRich(ctx, caller, name, rawInput)
	if err != nil {
		return nil, err
	}
	return res.JSON, nil
}

// InvokeRich ensures the resident daemon is running and executes name with
// rawInput, preserving any binary attachment returned by the operation.
func (d DaemonInvoker) InvokeRich(ctx context.Context, caller op.Caller, name string, rawInput []byte) (op.InvokeResult, error) {
	var clientOpts daemon.ClientOptions
	if d.Options != nil {
		clientOpts = d.Options()
	}
	isReadOnly := false
	if d.Registry != nil {
		if entry, ok := d.Registry.Get(name); ok && entry.Spec.Effect == op.EffectRead {
			isReadOnly = true
		}
	}
	if isReadOnly {
		clientOpts.AllowReadOnlyVersionMismatch = true
		if d.Stderr != nil && (d.Quiet == nil || !d.Quiet()) {
			if d.warnOnce != nil {
				clientOpts.WarningWriter = onceWriter{once: d.warnOnce, w: d.Stderr}
			} else {
				clientOpts.WarningWriter = d.Stderr
			}
		}
	}
	client, err := daemon.EnsureRunning(ctx, clientOpts)
	if err != nil {
		return op.InvokeResult{}, err
	}
	defer client.Close()

	resp, err := client.InvokeRich(ctx, daemon.Caller{
		Transport: string(caller.Transport),
		LibraryID: caller.LibraryID,
		Subject:   caller.Principal,
		ClientID:  caller.ClientID,
		Scopes: []string{
			string(op.ScopeRead),
			string(op.ScopeContent),
			string(op.ScopeWrite),
			string(op.ScopeOnline),
		},
	}, name, rawInput)
	if err != nil {
		info := client.RuntimeInfo()
		if isReadOnly && info.Role == daemon.RoleDesktop &&
			clientOpts.Version != "" && info.Version != "" && info.Version != clientOpts.Version {
			if coded, ok := errs.As(err); ok && coded.Code == errs.CodeNotFound && strings.Contains(coded.Message, "unknown operation") {
				return op.InvokeResult{}, errs.New(
					errs.CodeUnsupported,
					fmt.Sprintf("operation %q is not supported by desktop daemon %s (CLI %s); quit and relaunch the desktop app to upgrade", name, info.Version, clientOpts.Version),
				)
			}
		}
		return op.InvokeResult{}, err
	}
	out := op.InvokeResult{JSON: resp.JSON}
	if len(resp.AttachmentData) > 0 {
		out.Attachment = &op.Attachment{
			MIME: resp.AttachmentMIME,
			Data: resp.AttachmentData,
		}
	}
	return out, nil
}

// NewRootCommand constructs the Cobra command tree from opts.Registry without
// touching disk or contacting/starting the daemon (M-I-31).
func NewRootCommand(opts Options) (*cobra.Command, *GlobalFlags, error) {
	if opts.Registry == nil {
		return nil, nil, errs.New(errs.CodeInvalidArgument, "cli: op registry is required")
	}
	root, flags := newBaseRootCommand(&opts)
	addDaemonCommands(root, opts, flags)
	addHealthcheckCommand(root, opts, flags)
	addConfigCommands(root, opts, flags)
	addEmbedCommands(root, opts, flags)
	addDoctorCommand(root, opts, flags)
	addLibraryCommands(root, opts, flags)
	addBackupCommands(root, opts, flags)
	addEvalCommands(root, flags)
	addMCPCommand(root, opts, flags)
	if opts.ExtraCommands != nil {
		opts.ExtraCommands(root, flags)
	}
	if err := addRegistryCommands(root, opts, flags); err != nil {
		return nil, nil, err
	}
	return root, flags, nil
}

// RunHealthcheck executes the lightweight `armari healthcheck` subcommand
// without constructing ops.ContractRegistry or touching SQLite (spec.md §23.2).
func RunHealthcheck(ctx context.Context, opts Options, args []string) int {
	root, flags := newBaseRootCommand(&opts)
	addHealthcheckCommand(root, opts, flags)
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return executeCLI(probeCtx, root, flags, opts.Stderr, args)
}

func newBaseRootCommand(opts *Options) (*cobra.Command, *GlobalFlags) {
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.IsTerminal == nil {
		opts.IsTerminal = defaultIsTerminal
	}
	if opts.IsInputTerminal == nil {
		opts.IsInputTerminal = defaultIsInputTerminal
	}

	flags := &GlobalFlags{}
	if opts.Invoker == nil {
		opts.Invoker = DaemonInvoker{
			Options: func() daemon.ClientOptions {
				return buildDaemonClientOptions(*opts, flags)
			},
			Registry: opts.Registry,
			Stderr:   opts.Stderr,
			Quiet:    func() bool { return flags.Quiet },
			warnOnce: new(sync.Once),
		}
	}

	ver := strings.TrimSpace(opts.Version)
	if ver == "" {
		ver = "0.1.0"
	}
	sourceURL := strings.TrimSpace(opts.SourceURL)
	if sourceURL == "" {
		sourceURL = config.DefaultSourceURL
	}

	root := &cobra.Command{
		Use:           "armari",
		Short:         "Armari local-first literature manager",
		Version:       ver,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ArbitraryArgs,
		RunE:          RunParentHelpOrUnknown,
	}
	root.SetVersionTemplate(fmt.Sprintf(
		"armari {{.Version}}\nLicense: %s (GNU Affero General Public License v3.0 or later)\nSource: %s\n",
		config.DefaultLicense,
		sourceURL,
	))
	root.SetIn(opts.Stdin)
	root.SetOut(opts.Stdout)
	root.SetErr(opts.Stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	})

	pf := root.PersistentFlags()
	pf.StringVarP(&flags.Library, "library", "L", "", "target named library")
	pf.StringVar(&flags.LibraryDir, "library-dir", "", "override attachment library directory")
	pf.StringVar(&flags.ConfigPath, "config", "", "path to config.toml")
	pf.StringVar(&flags.DataDir, "data", "", "override application data directory")
	pf.StringVar(&flags.RuntimeDir, "runtime-dir", "", "override daemon runtime directory")
	pf.BoolVar(&flags.JSON, "json", false, "output machine-readable JSON")
	pf.BoolVarP(&flags.Quiet, "quiet", "q", false, "suppress non-essential diagnostic output")
	pf.BoolVar(&flags.NoInput, "no-input", false, "disable interactive prompts")
	pf.BoolVarP(&flags.Yes, "yes", "y", false, "confirm destructive operations in non-interactive mode")
	pf.BoolVar(&flags.DryRun, "dry-run", false, "preview changes without writing")

	return root, flags
}

// Run executes the CLI with args and returns the CLI exit code mapped via
// errs.CLIExitCode (M-I-24, spec.md §21.4). On error, Stdout remains empty.
func Run(ctx context.Context, opts Options, args []string) int {
	if strings.TrimSpace(opts.SourceURL) == "" {
		opts.SourceURL = config.ReadEffectiveSourceURL(peekConfigFlag(args))
	}
	root, flags, err := NewRootCommand(opts)
	if err != nil {
		printError(opts.Stderr, false, err)
		return errs.CLIExitCode(err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return executeCLI(sigCtx, root, flags, opts.Stderr, args)
}

func executeCLI(ctx context.Context, root *cobra.Command, flags *GlobalFlags, stderr io.Writer, args []string) int {
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err != nil {
		// Cobra returns a plain error for unknown command; normalize to CodeInvalidArgument (exit 2).
		if _, ok := errs.As(err); !ok && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			if isCobraUsageError(err) {
				err = errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
			}
		}
		if stderr == nil {
			stderr = os.Stderr
		}
		printError(stderr, flags != nil && flags.JSON, err)
		return errs.CLIExitCode(err)
	}
	return 0
}

// RunParentHelpOrUnknown prints help when a parent command is invoked without
// subcommands, and rejects unknown subcommands with usage on stderr and exit 2.
func RunParentHelpOrUnknown(cmd *cobra.Command, args []string) error {
	if len(args) > 0 {
		if j, _ := cmd.Flags().GetBool("json"); !j {
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), cmd.UsageString())
		}
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath()))
	}
	return cmd.Help()
}

func isCobraUsageError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.HasPrefix(msg, "unknown command ") ||
		strings.HasPrefix(msg, "unknown flag:") ||
		strings.HasPrefix(msg, "unknown shorthand flag:") ||
		strings.HasPrefix(msg, "accepts ") ||
		strings.HasPrefix(msg, "requires ")
}

// ResolveDataDir resolves the effective data directory from CLI flags,
// ARMARI_DATA_DIR, or the OS default data directory.
func ResolveDataDir(flags *GlobalFlags) string {
	return resolveDoctorDataDir(flags)
}

// ResolveRuntimeDir resolves the effective daemon runtime directory from CLI
// flags, falling back to dataDir.
func ResolveRuntimeDir(flags *GlobalFlags, dataDir string) string {
	if flags != nil {
		if v := strings.TrimSpace(flags.RuntimeDir); v != "" {
			return v
		}
	}
	return dataDir
}

// PrintError writes a top-level startup or CLI error to stderr, surfacing
// schema mismatch errors with their machine-readable prefix.
func PrintError(err error) {
	if errors.Is(err, store.ErrSchemaMismatch) {
		fmt.Fprintf(os.Stderr, "armari [schema_mismatch]: %v\n", err)
		return
	}
	fmt.Fprintln(os.Stderr, "armari:", err)
}

func buildDaemonClientOptions(opts Options, flags *GlobalFlags) daemon.ClientOptions {
	if opts.ClientOptions != nil {
		return opts.ClientOptions(flags)
	}
	rtDir := strings.TrimSpace(flags.RuntimeDir)
	if rtDir == "" {
		rtDir = resolveDoctorDataDir(flags)
	}

	logCfg := config.ReadLoggingSettings(flags.ConfigPath)
	return daemon.ClientOptions{
		RuntimeDir:   rtDir,
		LogMaxSizeMB: logCfg.MaxSizeMB,
		LogMaxFiles:  logCfg.MaxFiles,
		Version:      opts.Version,
		SpawnArgs:    daemon.BuildServeAutoArgs(flags.DataDir, flags.RuntimeDir, flags.ConfigPath, flags.LibraryDir),
		LibraryDir:   flags.LibraryDir,
		Library:      flags.Library,
	}
}

func validateExplicitConfigFile(flags *GlobalFlags) error {
	raw := strings.TrimSpace(flags.ConfigPath)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(config.EnvConfigFile))
	}
	if raw == "" {
		return nil
	}
	resolved, _, err := config.ResolveConfigPath(flags.ConfigPath)
	if err != nil {
		return errs.Wrap(errs.CodeInvalidArgument, "invalid config path", err)
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return errs.New(errs.CodeNotFound, fmt.Sprintf("config file does not exist: %s", resolved))
		}
		return errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("stat config file %s", resolved), statErr)
	}
	if info.IsDir() {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("config path %s is a directory", resolved))
	}
	return nil
}

func addRegistryCommands(root *cobra.Command, opts Options, flags *GlobalFlags) error {
	nounCmds := make(map[string]*cobra.Command)
	for _, existing := range root.Commands() {
		nounCmds[existing.Name()] = existing
	}

	ensureNoun := func(noun string) *cobra.Command {
		if parent, exists := nounCmds[noun]; exists {
			return parent
		}
		parent := &cobra.Command{
			Use:   noun,
			Short: fmt.Sprintf("Manage %s operations", noun),
			Args:  cobra.ArbitraryArgs,
			RunE:  RunParentHelpOrUnknown,
		}
		root.AddCommand(parent)
		nounCmds[noun] = parent
		return parent
	}

	for _, entry := range opts.Registry.List() {
		if entry.Spec.Surfaces.CLI.Mode == op.SurfaceOff {
			continue
		}
		noun, verb, ok := op.ParseName(entry.Spec.Name)
		if !ok {
			continue
		}
		parent := ensureNoun(noun)
		var cmd *cobra.Command
		var err error
		if entry.Spec.Name == "job.wait" {
			cmd = buildJobWaitCommand(entry, opts, flags)
		} else {
			cmd, err = buildOpCommandWithMapping(entry, opts, flags, verb, nil)
			if err != nil {
				return err
			}
			if entry.Spec.Name == "index.rebuild" {
				attachIndexOfflineFlags(cmd, opts, flags)
			}
		}
		parent.AddCommand(cmd)

		for _, mapping := range entry.Spec.CLICommands {
			mCopy := mapping
			aliasParent := ensureNoun(mCopy.Noun)
			aliasCmd, err := buildOpCommandWithMapping(entry, opts, flags, mCopy.Verb, &mCopy)
			if err != nil {
				return err
			}
			aliasParent.AddCommand(aliasCmd)
		}
	}

	// Expose top-level `armari search [query]` as an intuitive alias for
	// `paper.search` while preserving `armari search suggest` as a subcommand (#6).
	if searchEntry, ok := opts.Registry.Get("paper.search"); ok && searchEntry.Spec.Surfaces.CLI.Mode != op.SurfaceOff {
		searchCmd, err := buildOpCommandWithMapping(searchEntry, opts, flags, "search", nil)
		if err != nil {
			return err
		}
		searchParent := ensureNoun("search")
		searchParent.Use = "search [query]"
		searchParent.Short = "Search papers across the library (alias for 'paper search')"
		searchParent.Long = searchCmd.Long
		searchParent.Args = cobra.ArbitraryArgs
		origRunE := searchCmd.RunE
		searchParent.RunE = func(c *cobra.Command, args []string) error {
			hasSearchFlag := false
			for _, fn := range []string{
				"query", "searches", "input", "filter", "all", "ids", "collection",
				"recursive", "scope", "smart-filter-id", "mode", "limit", "cursor",
				"max-bytes", "semantic", "disable-semantic", "disable-keyword",
				"match-any", "all-libraries",
			} {
				if c.Flags().Changed(fn) {
					hasSearchFlag = true
					break
				}
			}
			if len(args) == 0 && !hasSearchFlag {
				return c.Help()
			}
			return origRunE(c, args)
		}
		searchParent.Flags().AddFlagSet(searchCmd.Flags())
	}

	return nil
}

const paperSearchLongHelp = `Search papers with two-stage L1+L2 hybrid retrieval, highlighted excerpts, or cross-paper RIT-RAG sub-forest (mode=forest).

Filter syntax (--filter or inline in query):
  tag:<name>  year:[=|>|>=|<|<=]<YYYY>  author:<name>  venue:<name|acronym>
  collection:<id|name>  rating:[=|>|>=|<|<=]<0-5>  type:<article|conference|preprint|...>
  is:<unread|reading|read|flagged|private|draft|needs_review|ok|retracted|concern>
  has:<pdf|attachment|note|abstract|doi|arxiv>  sha256:<hex8+>  origin:<user|mcp|...>
  Operators: AND, OR, -exclude, "exact phrase", (...)

Examples:
  armari search "diffusion forcing" --filter "venue:NeurIPS year:>=2024"
  armari paper search --all-libraries "residual quantization" --limit 10`

func buildOpCommandWithMapping(entry *op.Operation, opts Options, flags *GlobalFlags, verb string, mapping *op.CLICommandMapping) (*cobra.Command, error) {
	binder, err := newSchemaFlagBinder(entry)
	if err != nil {
		return nil, fmt.Errorf("cli flags for %s: %w", entry.Spec.Name, err)
	}

	effectiveMapping := mapping
	if effectiveMapping == nil && strings.TrimSpace(entry.Spec.PositionalArgs) != "" {
		effectiveMapping = &op.CLICommandMapping{
			PositionalArgs: entry.Spec.PositionalArgs,
		}
	}

	isPaperSearch := entry.Spec.Name == "paper.search"
	use := verb
	desc := entry.Spec.Description
	longDesc := ""
	if isPaperSearch {
		use = verb + " [query]"
		longDesc = paperSearchLongHelp
	} else if effectiveMapping != nil && strings.TrimSpace(effectiveMapping.PositionalArgs) != "" {
		use = verb + " [" + toKebabCase(effectiveMapping.PositionalArgs) + "]"
	} else if binder.hasSelector {
		use = verb + " [selector]"
	} else if binder.hasSelectors {
		use = verb + " [selector...]"
	}
	if mapping != nil && strings.TrimSpace(mapping.Short) != "" {
		desc = mapping.Short
	}

	var waitFlag bool
	var waitTimeout time.Duration
	var outFileFlag string
	var allLibrariesFlag bool

	cmd := &cobra.Command{
		Use:   use,
		Short: desc,
		Long:  longDesc,
		Args: func(c *cobra.Command, args []string) error {
			if isPaperSearch || binder.hasSelectors {
				return nil
			}
			if effectiveMapping != nil && strings.TrimSpace(effectiveMapping.PositionalArgs) != "" {
				return nil
			}
			if binder.hasSelector {
				if len(args) > 1 {
					return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("expected at most 1 selector argument, got %d", len(args)))
				}
				return nil
			}
			if len(args) > 0 {
				return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("unexpected arguments: %v", args))
			}
			return nil
		},
		RunE: func(c *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			if flags.DryRun && !entry.Spec.DryRun {
				return errs.New(errs.CodeUnsupported, fmt.Sprintf("operation %q does not support dryRun", entry.Spec.Name)).
					WithCommitState(errs.CommitNotCommitted)
			}
			isInteractive := !flags.NoInput && opts.IsInputTerminal(opts.Stdin) && opts.IsTerminal(opts.Stdout)
			if entry.Spec.Destructive && !flags.Yes && !flags.DryRun && !isInteractive {
				return errs.New(errs.CodeConfirmationRequired, fmt.Sprintf("destructive operation %q requires --yes in non-interactive mode", entry.Spec.Name)).
					WithCommitState(errs.CommitNotCommitted)
			}

			binderArgs := args
			if isPaperSearch {
				binderArgs = nil
			}
			payload, err := binder.buildPayloadWithMapping(c, binderArgs, flags, opts.Stdin, effectiveMapping)
			if err != nil {
				return err
			}
			if isPaperSearch && len(args) > 0 {
				payload, err = injectPositionalSearchQuery(c, payload, args)
				if err != nil {
					return err
				}
			}
			if strings.HasPrefix(entry.Spec.Name, "skill.") {
				payload, err = injectSkillClientProjectDir(payload)
				if err != nil {
					return err
				}
			}

			caller := newCLICaller(flags)
			if isPaperSearch && allLibrariesFlag {
				resBytes, err := runAllLibrariesSearch(c.Context(), opts, flags, caller, payload)
				if err != nil {
					return err
				}
				return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, resBytes)
			}

			res, err := invokeRich(c.Context(), opts.Invoker, caller, entry.Spec.Name, payload)
			if err != nil {
				return err
			}
			resBytes := res.JSON

			if res.Attachment != nil && len(res.Attachment.Data) > 0 {
				outPath := strings.TrimSpace(outFileFlag)
				switch outPath {
				case "-":
					_, err := opts.Stdout.Write(res.Attachment.Data)
					return err
				case "":
					var meta map[string]any
					if json.Unmarshal(resBytes, &meta) == nil && meta != nil {
						meta["mime"] = res.Attachment.MIME
						meta["bytes"] = len(res.Attachment.Data)
						if flags.JSON {
							meta["dataBase64"] = base64.StdEncoding.EncodeToString(res.Attachment.Data)
						} else {
							meta["hint"] = "pass --out <file> (or --out -) to write image bytes, or --json to include dataBase64"
						}
						if encoded, merr := json.Marshal(meta); merr == nil {
							resBytes = encoded
						}
					}
					return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, resBytes)
				default:
					if wErr := os.WriteFile(outPath, res.Attachment.Data, 0o644); wErr != nil {
						return errs.Wrap(errs.CodeInternal, "write binary output file", wErr)
					}
					return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, resBytes)
				}
			}

			if entry.Spec.LongRunning && waitFlag {
				var jobRef op.JobRef
				if json.Unmarshal(resBytes, &jobRef) == nil && jobRef.JobID != "" {
					return waitAndStreamJob(c.Context(), opts, flags, caller, jobRef, waitTimeout)
				}
			}

			return renderSuccessOutput(opts.Stdout, opts.Stderr, flags, resBytes)
		},
	}

	binder.registerFlags(cmd)
	if isPaperSearch {
		cmd.Flags().BoolVar(&allLibrariesFlag, "all-libraries", false, "search across all available libraries and merge results")
	}
	if entry.HasBinaryOutput() {
		cmd.Flags().StringVar(&outFileFlag, "out", "", "write binary output (e.g. PNG) to file path; use '-' for stdout")
	}
	if entry.Spec.LongRunning {
		cmd.Flags().BoolVar(&waitFlag, "wait", false, "wait for background job completion")
		cmd.Flags().DurationVar(&waitTimeout, "timeout", 0, "maximum time to wait for completion")
	}

	return cmd, nil
}

func injectPositionalSearchQuery(cmd *cobra.Command, payload []byte, args []string) ([]byte, error) {
	posQuery := strings.TrimSpace(strings.Join(args, " "))
	if posQuery == "" {
		return payload, nil
	}
	if cmd.Flags().Changed("query") || cmd.Flags().Changed("searches") {
		return nil, errs.New(errs.CodeInvalidArgument, "cannot combine positional query with --query or --searches").
			WithCommitState(errs.CommitNotCommitted)
	}
	m, err := decodeJSONObjectWithNumbers(payload)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "decode search payload", err)
	}
	if hasNonEmptyFieldValue(m["query"]) || hasNonEmptyFieldValue(m["searches"]) {
		return nil, errs.New(errs.CodeInvalidArgument, "cannot combine positional query with --query or --searches").
			WithCommitState(errs.CommitNotCommitted)
	}
	m["query"] = posQuery
	return op.Marshal(m)
}

func runAllLibrariesSearch(
	ctx context.Context,
	opts Options,
	flags *GlobalFlags,
	caller op.Caller,
	payload []byte,
) ([]byte, error) {
	if flags != nil && strings.TrimSpace(flags.Library) != "" {
		return nil, errs.New(errs.CodeInvalidArgument, "--all-libraries cannot be combined with --library/-L")
	}
	reqObj, err := decodeJSONObjectWithNumbers(payload)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid search payload", err)
	}
	limit := op.DefaultPageLimit
	if pageObj, ok := reqObj["page"].(map[string]any); ok {
		if cur, _ := pageObj["cursor"].(string); strings.TrimSpace(cur) != "" {
			return nil, errs.New(errs.CodeInvalidArgument, "--all-libraries cannot be combined with --cursor")
		}
		if rawLim, exists := pageObj["limit"]; exists {
			if iv, lerr := parseStrictInt64(rawLim); lerr == nil && iv > 0 {
				limit = int(iv)
			}
		}
	}
	maxBytes := 0
	if budgetObj, ok := reqObj["budget"].(map[string]any); ok {
		if rawMB, exists := budgetObj["maxBytes"]; exists {
			if iv, berr := parseStrictInt64(rawMB); berr == nil {
				if iv < 0 {
					return nil, errs.New(errs.CodeInvalidArgument, "budget.maxBytes must be >= 0")
				}
				maxBytes = int(iv)
			}
		}
	}

	listRes, err := invokeRich(ctx, opts.Invoker, caller, "library.list", []byte("{}"))
	if err != nil {
		return nil, err
	}
	var libList struct {
		Libraries []struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Available bool   `json:"available"`
		} `json:"libraries"`
	}
	if err := json.Unmarshal(listRes.JSON, &libList); err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "decode library.list output", err)
	}

	mergedData := make([]map[string]any, 0)
	mergedForest := make([]map[string]any, 0)
	mergedWarnings := make([]any, 0)
	seenWarnings := make(map[string]bool)
	total := 0
	isForest := false
	if mode, _ := reqObj["mode"].(string); strings.EqualFold(strings.TrimSpace(mode), "forest") {
		isForest = true
	}

	for _, lib := range libList.Libraries {
		if !lib.Available {
			continue
		}
		libCaller := caller
		libCaller.LibraryID = lib.ID
		if libCaller.LibraryID == "" {
			libCaller.LibraryID = lib.Name
		}
		res, serr := invokeRich(ctx, opts.Invoker, libCaller, "paper.search", payload)
		if serr != nil {
			return nil, serr
		}
		var out map[string]any
		if uerr := json.Unmarshal(res.JSON, &out); uerr != nil {
			return nil, errs.Wrap(errs.CodeInternal, "decode paper.search output", uerr)
		}
		if t, ok := out["total"].(float64); ok {
			total += int(t)
		}
		if ws, ok := out["warnings"].([]any); ok {
			for _, w := range ws {
				wb, _ := json.Marshal(w)
				key := string(wb)
				if !seenWarnings[key] {
					seenWarnings[key] = true
					mergedWarnings = append(mergedWarnings, w)
				}
			}
		}
		if data, ok := out["data"].([]any); ok {
			for _, item := range data {
				if m, ok := item.(map[string]any); ok {
					m["library"] = lib.Name
					if lib.ID != "" {
						m["libraryId"] = lib.ID
					}
					mergedData = append(mergedData, m)
				}
			}
		}
		if forest, ok := out["forest"].([]any); ok {
			for _, item := range forest {
				if m, ok := item.(map[string]any); ok {
					m["library"] = lib.Name
					if lib.ID != "" {
						m["libraryId"] = lib.ID
					}
					mergedForest = append(mergedForest, m)
				}
			}
		}
	}

	sortByScore := func(items []map[string]any) {
		sort.SliceStable(items, func(i, j int) bool {
			si, _ := items[i]["score"].(float64)
			sj, _ := items[j]["score"].(float64)
			return si > sj
		})
	}
	sortByScore(mergedData)
	if len(mergedData) > limit {
		mergedData = mergedData[:limit]
	}
	sortByScore(mergedForest)
	if len(mergedForest) > limit {
		mergedForest = mergedForest[:limit]
	}

	buildMerged := func(data []map[string]any, forest []map[string]any, trunc bool) map[string]any {
		if data == nil {
			data = []map[string]any{}
		}
		out := map[string]any{
			"data":  data,
			"total": total,
		}
		if isForest {
			if forest == nil {
				forest = []map[string]any{}
			}
			out["forest"] = forest
		}
		ws := append([]any(nil), mergedWarnings...)
		if trunc {
			hasTrunc := false
			for _, w := range ws {
				if m, ok := w.(map[string]any); ok && m["code"] == string(errs.CodeTruncatedByBudget) {
					hasTrunc = true
					break
				}
			}
			if !hasTrunc {
				ws = append(ws, map[string]any{"code": string(errs.CodeTruncatedByBudget)})
			}
		}
		if len(ws) > 0 {
			out["warnings"] = ws
		}
		return out
	}

	if maxBytes > 0 {
		if isForest {
			_, encoded, _, err := op.PackWithinBudget(mergedForest, maxBytes, func(prefix []map[string]any, trunc bool) (any, error) {
				return buildMerged([]map[string]any{}, prefix, trunc), nil
			})
			if err != nil {
				stripped := stripMergedForestSnippets(mergedForest)
				_, encoded, _, err = op.PackWithinBudget(stripped, maxBytes, func(prefix []map[string]any, trunc bool) (any, error) {
					return buildMerged([]map[string]any{}, prefix, true), nil
				})
				if err != nil {
					return nil, err
				}
			}
			return encoded, nil
		}
		_, encoded, _, err := op.PackWithinBudget(mergedData, maxBytes, func(prefix []map[string]any, trunc bool) (any, error) {
			return buildMerged(prefix, nil, trunc), nil
		})
		if err != nil {
			stripped := stripMergedDataSnippets(mergedData)
			_, encoded, _, err = op.PackWithinBudget(stripped, maxBytes, func(prefix []map[string]any, trunc bool) (any, error) {
				return buildMerged(prefix, nil, true), nil
			})
			if err != nil {
				return nil, err
			}
		}
		return encoded, nil
	}

	return op.Marshal(buildMerged(mergedData, mergedForest, false))
}

func stripMergedDataSnippets(in []map[string]any) []map[string]any {
	out := make([]map[string]any, len(in))
	for i, m := range in {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			if k == "snippets" {
				continue
			}
			cp[k] = v
		}
		out[i] = cp
	}
	return out
}

func stripMergedForestSnippets(in []map[string]any) []map[string]any {
	out := make([]map[string]any, len(in))
	for i, m := range in {
		cp := make(map[string]any, len(m))
		for k, v := range m {
			if k == "nodes" {
				if nodes, ok := v.([]any); ok {
					strippedNodes := make([]any, len(nodes))
					for ni, rawNode := range nodes {
						if nm, ok := rawNode.(map[string]any); ok {
							ncp := make(map[string]any, len(nm))
							for nk, nv := range nm {
								if nk == "snippet" {
									continue
								}
								ncp[nk] = nv
							}
							strippedNodes[ni] = ncp
						} else {
							strippedNodes[ni] = rawNode
						}
					}
					cp[k] = strippedNodes
					continue
				}
			}
			cp[k] = v
		}
		out[i] = cp
	}
	return out
}

func waitAndStreamJob(
	ctx context.Context,
	opts Options,
	flags *GlobalFlags,
	caller op.Caller,
	ref op.JobRef,
	timeout time.Duration,
) error {
	waitCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	emitStatus := func(raw []byte) {
		if flags.JSON {
			_, _ = opts.Stdout.Write(append(bytesTrimNL(raw), '\n'))
		} else if !flags.Quiet {
			_, _ = fmt.Fprintf(opts.Stderr, "job %s: %s\n", ref.JobID, strings.TrimSpace(string(raw)))
		}
	}

	initialBytes, _ := op.Marshal(ref)
	emitStatus(initialBytes)
	count := 1

	emitEnd := func(status, errMsg string) {
		if !flags.JSON {
			return
		}
		endObj := map[string]any{
			"status": status,
			"count":  count,
		}
		if errMsg != "" {
			endObj["error"] = errMsg
		}
		endLine, _ := op.Marshal(map[string]any{"_end": endObj})
		_, _ = opts.Stdout.Write(append(endLine, '\n'))
	}

	if _, hasJobGet := opts.Registry.Get("job.get"); !hasJobGet {
		emitEnd("error", "job.get operation is not available")
		return errs.New(errs.CodeUnavailable, "cannot wait for job: job.get operation is not registered")
	}

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.Canceled) {
				emitEnd("canceled", "canceled")
				// M-I-30: Ctrl-C stops observing ONLY; does not cancel the job.
				return errs.Wrap(errs.CodeCanceled, "stopped waiting (job continues in background)", waitCtx.Err())
			}
			emitEnd("timeout", "timeout")
			return errs.Wrap(errs.CodeTimeout, "timed out waiting for job", waitCtx.Err())
		case <-ticker.C:
			reqBytes, _ := op.Marshal(map[string]any{"id": ref.JobID})
			raw, err := opts.Invoker.Invoke(waitCtx, caller, "job.get", reqBytes)
			if err != nil {
				switch {
				case errors.Is(err, context.Canceled):
					emitEnd("canceled", "canceled")
					return errs.Wrap(errs.CodeCanceled, "stopped waiting (job continues in background)", err)
				case errors.Is(err, context.DeadlineExceeded):
					emitEnd("timeout", "timeout")
					return errs.Wrap(errs.CodeTimeout, "timed out waiting for job", err)
				default:
					e := errs.FromError(err)
					emitEnd("error", e.Message)
					return err
				}
			}
			count++
			emitStatus(raw)
			if status := extractJobStatus(raw); status != "" {
				switch status {
				case "done", "succeeded", "completed", "skipped":
					emitEnd(status, "")
					return nil
				case "canceled":
					emitEnd(status, status)
					return errs.JobNotSucceeded(errs.New(errs.CodeCanceled, fmt.Sprintf("job %s ended with status %s", ref.JobID, status)))
				case "failed":
					emitEnd(status, status)
					return errs.JobNotSucceeded(errs.New(errs.CodeInternal, fmt.Sprintf("job %s ended with status %s", ref.JobID, status)))
				}
			}
		}
	}
}

func newCLICaller(flags *GlobalFlags) op.Caller {
	var lib string
	if flags != nil {
		lib = strings.TrimSpace(flags.Library)
	}
	return op.Caller{
		Transport:    op.TransportCLI,
		Locality:     op.LocalityLocal,
		LibraryID:    lib,
		Principal:    "local-owner",
		ClientID:     "armari-cli",
		Scopes:       op.NewScopes(op.ScopeRead, op.ScopeContent, op.ScopeWrite, op.ScopeOnline),
		Host:         op.HostCapabilities{Paths: true, ReadLocalFiles: true, Dialogs: false},
		AllowPrivate: true,
		AllowTrash:   true,
	}
}

func injectSkillClientProjectDir(payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		return payload, nil
	}
	scope, _ := m["scope"].(string)
	proj, _ := m["projectDir"].(string)
	if strings.EqualFold(strings.TrimSpace(scope), "project") && strings.TrimSpace(proj) == "" {
		wd, err := os.Getwd()
		if err != nil || strings.TrimSpace(wd) == "" {
			return nil, errs.New(errs.CodeInvalidArgument, "cannot determine current working directory for --scope project; pass --project-dir")
		}
		m["projectDir"] = wd
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		return raw, nil
	}
	return payload, nil
}

func extractJobStatus(raw []byte) string {
	var st struct {
		Status string `json:"status"`
		Job    struct {
			Status string `json:"status"`
		} `json:"job"`
	}
	if json.Unmarshal(raw, &st) != nil {
		return ""
	}
	if st.Status != "" {
		return st.Status
	}
	return st.Job.Status
}

func bytesTrimNL(b []byte) []byte {
	return []byte(strings.TrimRight(string(b), "\r\n"))
}

func peekConfigFlag(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return ""
		}
		if a == "--config" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, "--config="); ok {
			return v
		}
	}
	return ""
}
