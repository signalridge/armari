package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/spf13/cobra"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

type flagBindingKind int

const (
	bindScalar flagBindingKind = iota
	bindJSON
)

type schemaFlagSpec struct {
	flagName   string
	path       []string // JSON path in payload (len 1 for top-level, len 2 for nested object)
	schemaType string   // "string", "boolean", "integer", "number", "stringArray", "json"
	desc       string
	kind       flagBindingKind

	strVal      string
	boolVal     bool
	intVal      int64
	floatVal    float64
	strSliceVal []string
}

type schemaFlagBinder struct {
	entry         *op.Operation
	hasSelector   bool
	selectorProp  string
	hasSelectors  bool
	selectorsProp string
	hasScope      bool
	hasClear      bool

	selectorShorthand string
	selectorRawPaper  string
	selectorFlags     map[string]*string
	selectorPrefix    string

	selectorsJSON string
	selectorsIDs  []string
	selectorsID   []string

	scopeAll        bool
	scopeIDs        []string
	scopeCollection string
	scopeRecursive  bool
	scopeFilter     string
	scopeJSON       string
	scopePrefix     string

	rawInput  string
	clearKeys []string

	fields       []*schemaFlagSpec
	clearAliases map[string]string // alias (kebab/camel) -> camelCase JSON property
}

func newSchemaFlagBinder(entry *op.Operation) (*schemaFlagBinder, error) {
	b := &schemaFlagBinder{
		entry:         entry,
		selectorFlags: make(map[string]*string),
		clearAliases:  make(map[string]string),
	}

	sch := entry.InputSchema()
	if sch == nil || len(sch.Properties) == 0 {
		return b, nil
	}

	propNames := sortedMapKeys(sch.Properties)

	// Pass 1: identify top-level property names and special primitives (selector/scope),
	// and count leaf names across nested objects to avoid collisions.
	topSet := make(map[string]bool, len(propNames))
	leafCounts := make(map[string]int)
	for _, prop := range propNames {
		topSet[prop] = true
		leafCounts[toKebabCase(prop)]++
		b.clearAliases[prop] = prop
		b.clearAliases[toKebabCase(prop)] = prop

		ps := sch.Properties[prop]
		if ps == nil {
			continue
		}
		if (prop == "selector" || prop == "paper") && isSelectorSchema(ps) && !b.hasSelector {
			b.hasSelector = true
			b.selectorProp = prop
			continue
		}
		if prop == "papers" && isSelectorArraySchema(ps) && !b.hasSelectors {
			b.hasSelectors = true
			b.selectorsProp = prop
			continue
		}
		if prop == "scope" && isScopeSchema(ps) {
			b.hasScope = true
			continue
		}
		if isNullableSchema(ps) && entry.Spec.Effect != op.EffectRead {
			b.hasClear = true
		}
		if isNestedObjectSchema(ps) {
			for _, child := range sortedMapKeys(ps.Properties) {
				leafCounts[toKebabCase(child)]++
			}
		}
	}
	if entry.Spec.Effect == op.EffectWrite || strings.HasSuffix(entry.Spec.Name, ".update") {
		b.hasClear = true
	}

	usedFlags := map[string]bool{
		"library":     true,
		"library-dir": true,
		"config":      true,
		"data":        true,
		"runtime-dir": true,
		"json":        true,
		"quiet":       true,
		"no-input":    true,
		"yes":         true,
		"dry-run":     true,
		"input":       true,
		"clear":       true,
		"wait":        true,
		"timeout":     true,
	}

	if b.hasSelector {
		usedFlags["selector"] = true
		if b.selectorProp != "" && b.selectorProp != "selector" {
			usedFlags[toKebabCase(b.selectorProp)] = true
		}
		for _, k := range []string{"id", "doi", "arxiv", "citation-key", "sha256"} {
			if topSet[k] || topSet[toCamel(k)] {
				b.selectorPrefix = "selector-"
				break
			}
		}
		for _, k := range []string{"id", "doi", "arxiv", "citationKey", "sha256"} {
			v := ""
			b.selectorFlags[k] = &v
			usedFlags[b.selectorPrefix+toKebabCase(k)] = true
		}
	}

	if b.hasSelectors {
		usedFlags[toKebabCase(b.selectorsProp)] = true
		if !topSet["ids"] && !usedFlags["ids"] {
			usedFlags["ids"] = true
		}
		if !topSet["id"] && !usedFlags["id"] {
			usedFlags["id"] = true
		}
	}

	if b.hasScope {
		usedFlags["scope"] = true
		for _, k := range []string{"all", "ids", "collection", "recursive", "filter"} {
			if topSet[k] {
				b.scopePrefix = "scope-"
				break
			}
		}
		for _, k := range []string{"all", "ids", "collection", "recursive", "filter"} {
			usedFlags[b.scopePrefix+k] = true
		}
	}

	// Pass 2: create scalar/nested flag specs from InputSchema.
	for _, prop := range propNames {
		ps := sch.Properties[prop]
		if ps == nil {
			continue
		}
		if prop == b.selectorProp && b.hasSelector {
			continue
		}
		if prop == b.selectorsProp && b.hasSelectors {
			continue
		}
		if prop == "scope" && b.hasScope {
			continue
		}
		// dryRun is already bound as global --dry-run.
		if prop == "dryRun" {
			continue
		}

		if isNestedObjectSchema(ps) {
			for _, child := range sortedMapKeys(ps.Properties) {
				cs := ps.Properties[child]
				if cs == nil {
					continue
				}
				kebabLeaf := toKebabCase(child)
				flagName := kebabLeaf
				if leafCounts[kebabLeaf] > 1 || usedFlags[flagName] {
					flagName = toKebabCase(prop) + "-" + kebabLeaf
				}
				for usedFlags[flagName] {
					flagName += "-val"
				}
				usedFlags[flagName] = true
				b.fields = append(b.fields, makeFlagSpec(flagName, []string{prop, child}, cs))
			}
			continue
		}

		flagName := toKebabCase(prop)
		for usedFlags[flagName] {
			flagName += "-val"
		}
		usedFlags[flagName] = true
		b.fields = append(b.fields, makeFlagSpec(flagName, []string{prop}, ps))
	}

	return b, nil
}

func makeFlagSpec(flagName string, path []string, sch *jsonschema.Schema) *schemaFlagSpec {
	typ := primarySchemaType(sch)
	kind := bindScalar
	schemaType := typ
	switch typ {
	case "string", "boolean", "integer", "number":
	case "array":
		if sch.Items != nil && primarySchemaType(sch.Items) == "string" {
			schemaType = "stringArray"
		} else {
			schemaType = "json"
			kind = bindJSON
		}
	default:
		schemaType = "json"
		kind = bindJSON
	}
	return &schemaFlagSpec{
		flagName:   flagName,
		path:       path,
		schemaType: schemaType,
		desc:       sch.Description,
		kind:       kind,
	}
}

func (b *schemaFlagBinder) registerFlags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&b.rawInput, "input", "", "raw JSON input payload (or @file, or - for stdin)")

	if b.hasSelector {
		f.StringVar(&b.selectorShorthand, "selector", "", "paper selector shorthand (doi:, arxiv:, @key, sha256:, or id)")
		if b.selectorProp != "" && b.selectorProp != "selector" {
			f.StringVar(&b.selectorRawPaper, toKebabCase(b.selectorProp), "", "paper selector shorthand or JSON object")
		}
		for _, k := range []string{"id", "doi", "arxiv", "citationKey", "sha256"} {
			flagName := b.selectorPrefix + toKebabCase(k)
			f.StringVar(b.selectorFlags[k], flagName, "", "paper selector "+k)
		}
	}

	if b.hasSelectors {
		f.StringVar(&b.selectorsJSON, toKebabCase(b.selectorsProp), "", "paper selectors (JSON array)")
		if f.Lookup("ids") == nil {
			f.StringSliceVar(&b.selectorsIDs, "ids", nil, "paper selector(s) shorthand (doi:, arxiv:, @key, sha256:, or id)")
		}
		if f.Lookup("id") == nil {
			f.StringSliceVar(&b.selectorsID, "id", nil, "paper selector shorthand (repeatable)")
		}
	}

	if b.hasScope {
		f.BoolVar(&b.scopeAll, b.scopePrefix+"all", false, "target all visible papers")
		f.StringSliceVar(&b.scopeIDs, b.scopePrefix+"ids", nil, "explicit list of paper IDs")
		f.StringVar(&b.scopeCollection, b.scopePrefix+"collection", "", "collection ID scope")
		f.BoolVar(&b.scopeRecursive, b.scopePrefix+"recursive", false, "include descendant collections")
		f.StringVar(&b.scopeFilter, b.scopePrefix+"filter", "", "library query filter string")
		f.StringVar(&b.scopeJSON, "scope", "", "raw JSON scope object")
	}

	if b.hasClear {
		f.StringSliceVar(&b.clearKeys, "clear", nil, "clear nullable field(s) via JSON Merge Patch null")
	}

	for _, fs := range b.fields {
		switch fs.schemaType {
		case "string":
			f.StringVar(&fs.strVal, fs.flagName, "", fs.desc)
		case "boolean":
			f.BoolVar(&fs.boolVal, fs.flagName, false, fs.desc)
		case "integer":
			f.Int64Var(&fs.intVal, fs.flagName, 0, fs.desc)
		case "number":
			f.Float64Var(&fs.floatVal, fs.flagName, 0, fs.desc)
		case "stringArray":
			f.StringSliceVar(&fs.strSliceVal, fs.flagName, nil, fs.desc)
		case "json":
			f.StringVar(&fs.strVal, fs.flagName, "", fs.desc+" (JSON)")
		}
	}
}

func (b *schemaFlagBinder) buildPayloadWithMapping(cmd *cobra.Command, args []string, global *GlobalFlags, stdin io.Reader, mapping *op.CLICommandMapping) ([]byte, error) {
	payload := make(map[string]any)
	var rawPassThrough []byte

	if strings.TrimSpace(b.rawInput) != "" {
		rawBytes, err := readInputSpec(b.rawInput, stdin)
		if err != nil {
			return nil, err
		}
		decoded, err := decodeJSONObjectWithNumbers(rawBytes)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, "invalid --input JSON object", err).
				WithCommitState(errs.CommitNotCommitted)
		}
		payload = decoded
		rawPassThrough = bytes.TrimSpace(rawBytes)
	}

	hasOverrides := false

	if global.DryRun && b.entry.Spec.DryRun {
		payload["dryRun"] = true
		hasOverrides = true
	}

	if mapping != nil && mapping.PositionalArgs != "" && len(args) > 0 {
		if err := assignMappedPositionalArgs(b.entry.InputSchema(), payload, mapping.PositionalArgs, args); err != nil {
			return nil, err
		}
		hasOverrides = true
	} else if b.hasSelector {
		sel, set, err := b.resolveSelector(cmd, args)
		if err != nil {
			return nil, err
		}
		if set {
			payload[b.selectorProp] = sel
			hasOverrides = true
		}
	} else if b.hasSelectors {
		sels, set, err := b.resolveSelectors(cmd, args)
		if err != nil {
			return nil, err
		}
		if set {
			payload[b.selectorsProp] = sels
			hasOverrides = true
		}
	}

	if b.hasScope {
		sc, set, err := b.resolveScope(cmd)
		if err != nil {
			return nil, err
		}
		if set {
			payload["scope"] = sc
			hasOverrides = true
		}
	}

	for _, fs := range b.fields {
		if !cmd.Flags().Changed(fs.flagName) {
			continue
		}
		hasOverrides = true
		var val any
		switch fs.schemaType {
		case "string":
			val = fs.strVal
		case "boolean":
			val = fs.boolVal
		case "integer":
			val = fs.intVal
		case "number":
			val = fs.floatVal
		case "stringArray":
			if fs.strSliceVal == nil {
				val = []string{}
			} else {
				val = fs.strSliceVal
			}
		case "json":
			parsed, err := decodeJSONValueWithNumbers([]byte(fs.strVal))
			if err != nil {
				return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid JSON for --%s", fs.flagName), err).
					WithCommitState(errs.CommitNotCommitted)
			}
			val = parsed
		}
		setNestedValue(payload, fs.path, val)
	}

	for _, rawKey := range b.clearKeys {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		hasOverrides = true
		if mapped, ok := b.clearAliases[k]; ok {
			k = mapped
		} else if mapped, ok := b.clearAliases[toKebabCase(k)]; ok {
			k = mapped
		}
		if k == "dryRun" || k == "requestId" {
			return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("control field %q cannot be cleared", k)).
				WithCommitState(errs.CommitNotCommitted)
		}
		payload[k] = nil
	}
	if global != nil && global.DryRun && b.entry.Spec.DryRun {
		payload["dryRun"] = true
	}

	if mapping != nil && mapping.PositionalArgs != "" && !hasNonEmptyFieldValue(payload[mapping.PositionalArgs]) {
		return nil, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("%s requires at least one %s argument", cmd.CommandPath(), mapping.PositionalArgs)).
			WithCommitState(errs.CommitNotCommitted)
	}

	if err := validateSchemaIntegerBounds(b.entry.InputSchema(), payload, ""); err != nil {
		return nil, err
	}

	resolvedPaths, err := resolveSchemaLocalPaths(b.entry.InputSchema(), payload)
	if err != nil {
		return nil, err
	}
	if resolvedPaths {
		hasOverrides = true
	}

	if !hasOverrides && len(rawPassThrough) > 0 {
		return rawPassThrough, nil
	}

	out, err := op.Marshal(payload)
	if err != nil {
		return nil, errs.Wrap(errs.CodeInternal, "encode CLI payload", err)
	}
	return out, nil
}

func resolveSchemaLocalPaths(sch *jsonschema.Schema, payload map[string]any) (bool, error) {
	if sch == nil || len(payload) == 0 || len(sch.Properties) == 0 {
		return false, nil
	}
	changed := false
	for name, prop := range sch.Properties {
		if prop == nil {
			continue
		}
		rawVal, exists := payload[name]
		if !exists || rawVal == nil {
			continue
		}
		switch {
		case prop.Format == "local-path":
			if s, ok := rawVal.(string); ok {
				trimmed := strings.TrimSpace(s)
				if trimmed != "" && !filepath.IsAbs(trimmed) {
					abs, err := filepath.Abs(trimmed)
					if err != nil {
						return false, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("resolve path for %s", name), err).
							WithCommitState(errs.CommitNotCommitted)
					}
					payload[name] = abs
					changed = true
				}
			}
		case prop.Items != nil && prop.Items.Format == "local-path":
			switch items := rawVal.(type) {
			case []string:
				out := make([]string, len(items))
				itemChanged := false
				for i, s := range items {
					trimmed := strings.TrimSpace(s)
					if trimmed != "" && !filepath.IsAbs(trimmed) {
						abs, err := filepath.Abs(trimmed)
						if err != nil {
							return false, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("resolve path for %s[%d]", name, i), err).
								WithCommitState(errs.CommitNotCommitted)
						}
						out[i] = abs
						itemChanged = true
					} else {
						out[i] = s
					}
				}
				if itemChanged {
					payload[name] = out
					changed = true
				}
			case []any:
				out := make([]any, len(items))
				itemChanged := false
				for i, v := range items {
					if s, ok := v.(string); ok {
						trimmed := strings.TrimSpace(s)
						if trimmed != "" && !filepath.IsAbs(trimmed) {
							abs, err := filepath.Abs(trimmed)
							if err != nil {
								return false, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("resolve path for %s[%d]", name, i), err).
									WithCommitState(errs.CommitNotCommitted)
							}
							out[i] = abs
							itemChanged = true
							continue
						}
					}
					out[i] = v
				}
				if itemChanged {
					payload[name] = out
					changed = true
				}
			}
		case len(prop.Properties) > 0:
			if sub, ok := rawVal.(map[string]any); ok {
				subChanged, err := resolveSchemaLocalPaths(prop, sub)
				if err != nil {
					return false, err
				}
				if subChanged {
					changed = true
				}
			}
		}
	}
	return changed, nil
}

func assignMappedPositionalArgs(sch *jsonschema.Schema, payload map[string]any, fieldPath string, args []string) error {
	var propSchema *jsonschema.Schema
	if sch != nil && sch.Properties != nil {
		propSchema = sch.Properties[fieldPath]
	}
	if propSchema != nil && primarySchemaType(propSchema) == "array" {
		payload[fieldPath] = slices.Clone(args)
		return nil
	}
	if len(args) > 1 {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("expected at most 1 positional argument for %s, got %d", fieldPath, len(args))).
			WithCommitState(errs.CommitNotCommitted)
	}
	payload[fieldPath] = args[0]
	return nil
}

func hasNonEmptyFieldValue(v any) bool {
	switch tv := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(tv) != ""
	case []string:
		return len(tv) > 0
	case []any:
		return len(tv) > 0
	default:
		return true
	}
}

func decodeJSONObjectWithNumbers(raw []byte) (map[string]any, error) {
	v, err := decodeJSONValueWithNumbers(raw)
	if err != nil {
		return nil, err
	}
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("top-level value must be a JSON object")
	}
	return m, nil
}

func decodeJSONValueWithNumbers(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON token")
	}
	return v, nil
}

func validateSchemaIntegerBounds(sch *jsonschema.Schema, val any, path string) error {
	if sch == nil || val == nil {
		return nil
	}
	switch primarySchemaType(sch) {
	case "object":
		m, ok := val.(map[string]any)
		if !ok || sch.Properties == nil {
			return nil
		}
		for k, propSch := range sch.Properties {
			if child, exists := m[k]; exists {
				nextPath := k
				if path != "" {
					nextPath = path + "." + k
				}
				if err := validateSchemaIntegerBounds(propSch, child, nextPath); err != nil {
					return err
				}
			}
		}
	case "array":
		if sch.Items == nil {
			return nil
		}
		if arr, ok := val.([]any); ok {
			for idx, elem := range arr {
				elemPath := fmt.Sprintf("%s[%d]", path, idx)
				if err := validateSchemaIntegerBounds(sch.Items, elem, elemPath); err != nil {
					return err
				}
			}
		}
	case "integer":
		iv, err := parseStrictInt64(val)
		if err != nil {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid integer for %s: %v", pathOrRoot(path), err)).
				WithCommitState(errs.CommitNotCommitted)
		}
		fv := float64(iv)
		if sch.Minimum != nil && (fv < *sch.Minimum || (int64(*sch.Minimum) > iv)) {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("%s (%d) is below minimum %v", pathOrRoot(path), iv, *sch.Minimum)).
				WithCommitState(errs.CommitNotCommitted)
		}
		if sch.ExclusiveMinimum != nil && fv <= *sch.ExclusiveMinimum {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("%s (%d) must be > %v", pathOrRoot(path), iv, *sch.ExclusiveMinimum)).
				WithCommitState(errs.CommitNotCommitted)
		}
		if sch.Maximum != nil && (fv > *sch.Maximum || (float64(int64(*sch.Maximum)) == *sch.Maximum && iv > int64(*sch.Maximum))) {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("%s (%d) exceeds maximum %v", pathOrRoot(path), iv, *sch.Maximum)).
				WithCommitState(errs.CommitNotCommitted)
		}
		if sch.ExclusiveMaximum != nil && fv >= *sch.ExclusiveMaximum {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("%s (%d) must be < %v", pathOrRoot(path), iv, *sch.ExclusiveMaximum)).
				WithCommitState(errs.CommitNotCommitted)
		}
	}
	return nil
}

func pathOrRoot(p string) string {
	if p == "" {
		return "input"
	}
	return p
}

func parseStrictInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int64:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case json.Number:
		s := strings.TrimSpace(x.String())
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i, nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return 0, fmt.Errorf("not an integer (%s)", s)
		}
		if f < float64(math.MinInt64) || f > float64(math.MaxInt64) {
			return 0, fmt.Errorf("integer out of int64 range (%s)", s)
		}
		return int64(f), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x || x < float64(math.MinInt64) || x > float64(math.MaxInt64) {
			return 0, fmt.Errorf("not a valid integer (%v)", x)
		}
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected integer, got %T", v)
	}
}

func (b *schemaFlagBinder) resolveSelector(cmd *cobra.Command, args []string) (any, bool, error) {
	var posArg string
	if len(args) > 0 {
		posArg = strings.TrimSpace(args[0])
	}
	flagShort := ""
	if cmd.Flags().Changed("selector") {
		flagShort = strings.TrimSpace(b.selectorShorthand)
	}
	rawPaper := ""
	if b.selectorProp != "" && b.selectorProp != "selector" && cmd.Flags().Changed(toKebabCase(b.selectorProp)) {
		rawPaper = strings.TrimSpace(b.selectorRawPaper)
	}

	var explicitKind string
	var explicitCount int
	var sel op.Selector
	for _, k := range []string{"id", "doi", "arxiv", "citationKey", "sha256"} {
		fn := b.selectorPrefix + toKebabCase(k)
		if cmd.Flags().Changed(fn) {
			explicitCount++
			explicitKind = k
			v := strings.TrimSpace(*b.selectorFlags[k])
			switch k {
			case "id":
				sel.ID = v
			case "doi":
				sel.DOI = v
			case "arxiv":
				sel.ArXiv = v
			case "citationKey":
				sel.CitationKey = v
			case "sha256":
				sel.SHA256 = v
			}
		}
	}

	sources := explicitCount
	if posArg != "" {
		sources++
	}
	if flagShort != "" {
		sources++
	}
	if rawPaper != "" {
		sources++
	}
	if sources == 0 {
		return nil, false, nil
	}
	if sources > 1 {
		return nil, false, errs.New(errs.CodeInvalidArgument, "specify at most one selector argument or flag").
			WithCommitState(errs.CommitNotCommitted)
	}

	if rawPaper != "" {
		if strings.HasPrefix(rawPaper, "{") {
			parsed, err := decodeJSONValueWithNumbers([]byte(rawPaper))
			if err != nil {
				return nil, false, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid JSON for --%s", toKebabCase(b.selectorProp)), err).
					WithCommitState(errs.CommitNotCommitted)
			}
			return parsed, true, nil
		}
		parsed, err := op.ParseSelectorCLI(rawPaper)
		if err != nil {
			return nil, false, err
		}
		return parsed, true, nil
	}
	if posArg != "" {
		parsed, err := op.ParseSelectorCLI(posArg)
		if err != nil {
			return nil, false, err
		}
		return parsed, true, nil
	}
	if flagShort != "" {
		parsed, err := op.ParseSelectorCLI(flagShort)
		if err != nil {
			return nil, false, err
		}
		return parsed, true, nil
	}
	if explicitKind != "" {
		if _, _, err := sel.Validate(); err != nil {
			return nil, false, err
		}
	}
	return sel, true, nil
}

func (b *schemaFlagBinder) resolveSelectors(cmd *cobra.Command, args []string) (any, bool, error) {
	propFlag := toKebabCase(b.selectorsProp)
	changedJSON := cmd.Flags().Changed(propFlag)
	changedIDs := cmd.Flags().Lookup("ids") != nil && cmd.Flags().Changed("ids")
	changedID := cmd.Flags().Lookup("id") != nil && cmd.Flags().Changed("id")
	hasPos := len(args) > 0

	if changedJSON && (changedIDs || changedID || hasPos) {
		return nil, false, errs.New(errs.CodeInvalidArgument, fmt.Sprintf("cannot combine --%s with --id, --ids, or positional selectors", propFlag)).
			WithCommitState(errs.CommitNotCommitted)
	}
	if changedJSON {
		parsed, err := decodeJSONValueWithNumbers([]byte(b.selectorsJSON))
		if err != nil {
			return nil, false, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("invalid JSON for --%s", propFlag), err).
				WithCommitState(errs.CommitNotCommitted)
		}
		return parsed, true, nil
	}
	if !changedIDs && !changedID && !hasPos {
		return nil, false, nil
	}
	rawList := make([]string, 0, len(b.selectorsIDs)+len(b.selectorsID)+len(args))
	rawList = append(rawList, b.selectorsIDs...)
	rawList = append(rawList, b.selectorsID...)
	rawList = append(rawList, args...)
	out := make([]op.Selector, 0, len(rawList))
	for _, raw := range rawList {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		sel, err := op.ParseSelectorCLI(trimmed)
		if err != nil {
			return nil, false, err
		}
		out = append(out, sel)
	}
	return out, true, nil
}

func (b *schemaFlagBinder) resolveScope(cmd *cobra.Command) (any, bool, error) {
	if cmd.Flags().Changed("scope") {
		parsed, err := decodeJSONValueWithNumbers([]byte(b.scopeJSON))
		if err != nil {
			return nil, false, errs.Wrap(errs.CodeInvalidArgument, "invalid --scope JSON", err).
				WithCommitState(errs.CommitNotCommitted)
		}
		return parsed, true, nil
	}

	changedAll := cmd.Flags().Changed(b.scopePrefix + "all")
	changedIDs := cmd.Flags().Changed(b.scopePrefix + "ids")
	changedCol := cmd.Flags().Changed(b.scopePrefix + "collection")
	changedRec := cmd.Flags().Changed(b.scopePrefix + "recursive")
	changedFlt := cmd.Flags().Changed(b.scopePrefix + "filter")

	if !changedAll && !changedIDs && !changedCol && !changedRec && !changedFlt {
		return nil, false, nil
	}

	m := make(map[string]any)
	if changedAll {
		m["all"] = b.scopeAll
	}
	if changedIDs {
		if b.scopeIDs == nil {
			m["ids"] = []string{}
		} else {
			m["ids"] = b.scopeIDs
		}
	}
	if changedCol {
		m["collection"] = map[string]any{"id": b.scopeCollection}
	}
	if changedRec {
		m["recursive"] = b.scopeRecursive
	}
	if changedFlt {
		m["filter"] = b.scopeFilter
	}
	return m, true, nil
}

func setNestedValue(root map[string]any, path []string, val any) {
	cur := root
	for i := 0; i < len(path)-1; i++ {
		next, ok := cur[path[i]].(map[string]any)
		if !ok {
			next = make(map[string]any)
			cur[path[i]] = next
		}
		cur = next
	}
	cur[path[len(path)-1]] = val
}

func readInputSpec(spec string, stdin io.Reader) ([]byte, error) {
	s := strings.TrimSpace(spec)
	if s == "-" {
		b, err := io.ReadAll(io.LimitReader(stdin, 16<<20))
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, "read stdin input", err)
		}
		return b, nil
	}
	if strings.HasPrefix(s, "@") {
		p := strings.TrimSpace(strings.TrimPrefix(s, "@"))
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, errs.Wrap(errs.CodeInvalidArgument, fmt.Sprintf("read input file %s", p), err)
		}
		return b, nil
	}
	return []byte(s), nil
}

func isSelectorSchema(s *jsonschema.Schema) bool {
	if s == nil || len(s.OneOf) != 5 {
		return false
	}
	want := map[string]bool{"id": true, "doi": true, "arxiv": true, "citationKey": true, "sha256": true}
	for _, br := range s.OneOf {
		if br == nil || len(br.Required) != 1 || !want[br.Required[0]] {
			return false
		}
	}
	return true
}

func isSelectorArraySchema(s *jsonschema.Schema) bool {
	return s != nil && primarySchemaType(s) == "array" && isSelectorSchema(s.Items)
}

func isScopeSchema(s *jsonschema.Schema) bool {
	if s == nil || len(s.OneOf) != 4 {
		return false
	}
	want := map[string]bool{"all": true, "ids": true, "collection": true, "filter": true}
	for _, br := range s.OneOf {
		if br == nil || len(br.Required) != 1 || !want[br.Required[0]] {
			return false
		}
	}
	return true
}

func isNullableSchema(s *jsonschema.Schema) bool {
	if s == nil {
		return false
	}
	return slices.Contains(s.Types, "null")
}

func isNestedObjectSchema(s *jsonschema.Schema) bool {
	return s != nil && primarySchemaType(s) == "object" && len(s.Properties) > 0 && len(s.OneOf) == 0
}

func primarySchemaType(s *jsonschema.Schema) string {
	if s == nil {
		return ""
	}
	if s.Type != "" {
		return s.Type
	}
	for _, t := range s.Types {
		if t != "null" {
			return t
		}
	}
	return ""
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func toKebabCase(s string) string {
	var b strings.Builder
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('-')
			}
			b.WriteRune(unicode.ToLower(r))
		} else if r == '_' {
			b.WriteByte('-')
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func toCamel(kebab string) string {
	parts := strings.Split(kebab, "-")
	for i := 1; i < len(parts); i++ {
		if len(parts[i]) > 0 {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}
