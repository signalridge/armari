package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/config"
	"github.com/signalridge/armari/internal/platform/errs"
)

func addConfigCommands(root *cobra.Command, opts Options, flags *GlobalFlags) {
	if opts.Registry == nil {
		return
	}
	if _, ok := opts.Registry.Get("setting.list"); !ok {
		return
	}
	if _, ok := opts.Registry.Get("setting.get"); !ok {
		return
	}
	if _, ok := opts.Registry.Get("setting.apply"); !ok {
		return
	}

	configCmd := &cobra.Command{
		Use:   "config",
		Short: "Inspect and update config.toml via the resident daemon",
		Args:  cobra.ArbitraryArgs,
		RunE:  RunParentHelpOrUnknown,
	}

	configCmd.AddCommand(
		newConfigListCmd(opts, flags),
		newConfigGetCmd(opts, flags),
		newConfigSetCmd(opts, flags),
		newConfigUnsetCmd(opts, flags),
	)
	root.AddCommand(configCmd)
}

func newConfigListCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var section string
	cmd := &cobra.Command{
		Use:   "list [section]",
		Short: "List configuration keys, values, and reload classes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			sec := strings.TrimSpace(section)
			if len(args) == 1 {
				if sec != "" {
					return errs.New(errs.CodeInvalidArgument, "specify section either as argument or --section, not both")
				}
				sec = strings.TrimSpace(args[0])
			}
			payload, err := op.Marshal(map[string]any{"section": sec})
			if err != nil {
				return err
			}
			raw, err := opts.Invoker.Invoke(cmd.Context(), newCLICaller(flags), "setting.list", payload)
			if err != nil {
				return err
			}
			if flags.JSON {
				_, werr := fmt.Fprintf(opts.Stdout, "%s\n", strings.TrimSpace(string(raw)))
				return werr
			}
			if flags.Quiet {
				return nil
			}
			return renderConfigListHuman(opts, raw)
		},
	}
	cmd.Flags().StringVar(&section, "section", "", "filter keys by config section (e.g. ui, privacy, services)")
	return cmd
}

func newConfigGetCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var keyFlag string
	cmd := &cobra.Command{
		Use:   "get [key]",
		Short: "Get one configuration key or the full effective snapshot",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			key := strings.TrimSpace(keyFlag)
			if len(args) == 1 {
				if key != "" {
					return errs.New(errs.CodeInvalidArgument, "specify key either as argument or --key, not both")
				}
				key = strings.TrimSpace(args[0])
			}
			payload, err := op.Marshal(map[string]any{"key": key})
			if err != nil {
				return err
			}
			raw, err := opts.Invoker.Invoke(cmd.Context(), newCLICaller(flags), "setting.get", payload)
			if err != nil {
				return err
			}
			if flags.JSON {
				_, werr := fmt.Fprintf(opts.Stdout, "%s\n", strings.TrimSpace(string(raw)))
				return werr
			}
			if flags.Quiet {
				return nil
			}
			return renderConfigGetHuman(opts, raw)
		},
	}
	cmd.Flags().StringVar(&keyFlag, "key", "", "dotted configuration key path")
	return cmd
}

func newConfigSetCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var expectedRev string
	cmd := &cobra.Command{
		Use:   "set <key> <value> | <key>=<value>...",
		Short: "Set one or more config.toml keys atomically via Manager.Apply",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			changes, err := parseConfigSetArgs(args)
			if err != nil {
				return err
			}
			return invokeConfigApply(cmd.Context(), opts, flags, changes, expectedRev, cmd.Flags().Changed("expected-revision"))
		},
	}
	cmd.Flags().StringVar(&expectedRev, "expected-revision", "", "expected config.toml revision hash for optimistic locking")
	return cmd
}

func newConfigUnsetCmd(opts Options, flags *GlobalFlags) *cobra.Command {
	var expectedRev string
	cmd := &cobra.Command{
		Use:   "unset <key>...",
		Short: "Remove one or more keys from config.toml via Manager.Apply",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateExplicitConfigFile(flags); err != nil {
				return err
			}
			changes := make(map[string]any, len(args))
			for _, rawKey := range args {
				k := strings.TrimSpace(rawKey)
				if k == "" {
					return errs.New(errs.CodeInvalidArgument, "config key cannot be empty").
						WithCommitState(errs.CommitNotCommitted)
				}
				changes[k] = nil
			}
			return invokeConfigApply(cmd.Context(), opts, flags, changes, expectedRev, cmd.Flags().Changed("expected-revision"))
		},
	}
	cmd.Flags().StringVar(&expectedRev, "expected-revision", "", "expected config.toml revision hash for optimistic locking")
	return cmd
}

func parseConfigSetArgs(args []string) (map[string]any, error) {
	changes := make(map[string]any)
	if len(args) == 2 && !strings.Contains(args[0], "=") {
		k := strings.TrimSpace(args[0])
		if k == "" {
			return nil, errs.New(errs.CodeInvalidArgument, "config key cannot be empty").
				WithCommitState(errs.CommitNotCommitted)
		}
		v, err := coerceCLIKeyValue(k, args[1])
		if err != nil {
			return nil, err
		}
		changes[k] = v
		return changes, nil
	}

	for _, item := range args {
		k, rawVal, ok := strings.Cut(item, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("expected <key> <value> or <key>=<value>, got %q", item)).
				WithCommitState(errs.CommitNotCommitted)
		}
		v, err := coerceCLIKeyValue(k, rawVal)
		if err != nil {
			return nil, err
		}
		changes[k] = v
	}
	return changes, nil
}

func coerceCLIKeyValue(key, rawVal string) (any, error) {
	_, _, entryType, _, ok := config.ResolveKey(key)
	if !ok {
		// Forward unknown keys verbatim so setting.apply / config.Manager.Apply
		// returns the canonical nearest-key suggestion error.
		return rawVal, nil
	}
	if entryType == reflect.TypeOf(config.SecretRef{}) ||
		entryType == reflect.TypeOf(map[string]string{}) ||
		entryType == reflect.TypeOf(map[string]bool{}) {
		obj, err := parseCLIObjectValue(rawVal)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid object for %s (expected JSON or TOML inline table)", key), err).
				WithCommitState(errs.CommitNotCommitted)
		}
		return obj, nil
	}
	if entryType == reflect.TypeOf(config.NetworkMode("")) {
		return rawVal, nil
	}
	switch entryType.Kind() {
	case reflect.String:
		return rawVal, nil
	case reflect.Bool:
		b, err := strconv.ParseBool(strings.TrimSpace(rawVal))
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid boolean for %s: %q", key, rawVal), err).
				WithCommitState(errs.CommitNotCommitted)
		}
		return b, nil
	case reflect.Int:
		iv, err := strconv.ParseInt(strings.TrimSpace(rawVal), 10, 64)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid integer for %s: %q", key, rawVal), err).
				WithCommitState(errs.CommitNotCommitted)
		}
		return iv, nil
	case reflect.Slice:
		if entryType.Elem().Kind() == reflect.String {
			trimmed := strings.TrimSpace(rawVal)
			if strings.HasPrefix(trimmed, "[") {
				v, err := decodeJSONValueWithNumbers([]byte(trimmed))
				if err != nil {
					return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid JSON array for %s", key), err).
						WithCommitState(errs.CommitNotCommitted)
				}
				return v, nil
			}
			if trimmed == "" {
				return []string{}, nil
			}
			parts := strings.Split(trimmed, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if s := strings.TrimSpace(p); s != "" {
					out = append(out, s)
				}
			}
			return out, nil
		}
	}
	return rawVal, nil
}

func invokeConfigApply(
	ctx context.Context,
	opts Options,
	flags *GlobalFlags,
	changes map[string]any,
	expectedRev string,
	hasExpectedRev bool,
) error {
	caller := newCLICaller(flags)
	if !hasExpectedRev {
		getRaw, err := opts.Invoker.Invoke(ctx, caller, "setting.get", []byte(`{}`))
		if err != nil {
			return err
		}
		var snap struct {
			Revision     string `json:"revision"`
			DiskRevision string `json:"diskRevision"`
		}
		if err := json.Unmarshal(getRaw, &snap); err != nil {
			return errs.Wrap(errs.CodeInternal, "decode setting.get revision", err)
		}
		expectedRev = snap.DiskRevision
		if expectedRev == "" {
			expectedRev = snap.Revision
		}
	}

	req := map[string]any{
		"changes":          changes,
		"expectedRevision": expectedRev,
	}
	if flags != nil && flags.DryRun {
		req["dryRun"] = true
	}
	payload, err := op.Marshal(req)
	if err != nil {
		return err
	}
	raw, err := opts.Invoker.Invoke(ctx, caller, "setting.apply", payload)
	if err != nil {
		return err
	}
	if flags != nil && flags.JSON {
		_, werr := fmt.Fprintf(opts.Stdout, "%s\n", strings.TrimSpace(string(raw)))
		return werr
	}
	if flags != nil && flags.Quiet {
		return nil
	}
	return renderConfigApplyHuman(opts, raw)
}

func renderConfigListHuman(opts Options, raw []byte) error {
	var out struct {
		Revision   string `json:"revision"`
		Generation uint64 `json:"generation"`
		Items      []struct {
			Key        string `json:"key"`
			Section    string `json:"section"`
			Reload     string `json:"reload"`
			Sensitive  bool   `json:"sensitive"`
			Value      any    `json:"value"`
			Configured bool   `json:"configured"`
		} `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return renderSuccessOutput(opts.Stdout, opts.Stderr, nil, raw)
	}
	tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tVALUE\tRELOAD\tSENSITIVE")
	for _, it := range out.Items {
		val := it.Value
		if it.Sensitive && !it.Configured {
			val = nil
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%v\n", it.Key, formatScalar(val), it.Reload, it.Sensitive)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(opts.Stdout, "revision: %s (generation %d)\n", out.Revision, out.Generation)
	return err
}

func renderConfigGetHuman(opts Options, raw []byte) error {
	var out struct {
		Key           string            `json:"key"`
		Value         any               `json:"value"`
		Revision      string            `json:"revision"`
		Generation    uint64            `json:"generation"`
		Path          string            `json:"path"`
		FileExists    bool              `json:"fileExists"`
		HigherVersion bool              `json:"higherVersion"`
		Warnings      []config.Warning  `json:"warnings"`
		SectionErrors map[string]string `json:"sectionErrors"`
		Items         map[string]any    `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return renderSuccessOutput(opts.Stdout, opts.Stderr, nil, raw)
	}
	for _, w := range out.Warnings {
		_, _ = fmt.Fprintf(opts.Stderr, "warning [%s]: %s\n", w.Code, w.Message)
	}
	for sec, msg := range out.SectionErrors {
		_, _ = fmt.Fprintf(opts.Stderr, "warning [section:%s]: %s\n", sec, msg)
	}
	if out.Key != "" {
		tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintf(tw, "key:\t%s\n", out.Key)
		_, _ = fmt.Fprintf(tw, "value:\t%s\n", formatScalar(out.Value))
		_, _ = fmt.Fprintf(tw, "revision:\t%s\n", out.Revision)
		_, _ = fmt.Fprintf(tw, "generation:\t%d\n", out.Generation)
		if out.Path != "" {
			_, _ = fmt.Fprintf(tw, "path:\t%s\n", out.Path)
		}
		return tw.Flush()
	}

	keys := make([]string, 0, len(out.Items))
	for k := range out.Items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tVALUE")
	for _, k := range keys {
		_, _ = fmt.Fprintf(tw, "%s\t%s\n", k, formatScalar(out.Items[k]))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := fmt.Fprintf(opts.Stdout, "revision: %s (generation %d)\n", out.Revision, out.Generation)
	return err
}

func renderConfigApplyHuman(opts Options, raw []byte) error {
	var out struct {
		Revision         string                           `json:"revision"`
		PreviousRevision string                           `json:"previousRevision"`
		Generation       uint64                           `json:"generation"`
		Results          map[string]config.KeyApplyResult `json:"results"`
		Warnings         []config.Warning                 `json:"warnings"`
		RestartRequired  bool                             `json:"restartRequired"`
		DryRun           bool                             `json:"dryRun"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return renderSuccessOutput(opts.Stdout, opts.Stderr, nil, raw)
	}
	for _, w := range out.Warnings {
		_, _ = fmt.Fprintf(opts.Stderr, "warning [%s]: %s\n", w.Code, w.Message)
	}

	keys := make([]string, 0, len(out.Results))
	for k := range out.Results {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tw := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "KEY\tOUTCOME\tRELOAD\tREASON")
	for _, k := range keys {
		kr := out.Results[k]
		outcome := "rejected"
		if out.DryRun {
			outcome = "dry-run"
		} else if kr.Applied {
			outcome = "applied"
		}
		reason := kr.Reason
		if reason == "" {
			reason = "-"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", kr.Key, outcome, kr.Reload, reason)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(opts.Stdout, "revision: %s (generation %d, restartRequired=%v)\n", out.Revision, out.Generation, out.RestartRequired); err != nil {
		return err
	}
	return nil
}

func parseCLIObjectValue(rawVal string) (map[string]any, error) {
	if obj, err := decodeJSONObjectWithNumbers([]byte(rawVal)); err == nil {
		return obj, nil
	}
	trimmed := strings.TrimSpace(rawVal)
	if !strings.HasPrefix(trimmed, "{") || strings.ContainsAny(trimmed, "\r\n") {
		return nil, fmt.Errorf("expected JSON object or single-line TOML inline table")
	}
	var wrap struct {
		Value map[string]any `toml:"v"`
	}
	if err := toml.Unmarshal([]byte("v = "+trimmed), &wrap); err != nil {
		return nil, err
	}
	if wrap.Value == nil {
		return nil, fmt.Errorf("expected table value")
	}
	return wrap.Value, nil
}
