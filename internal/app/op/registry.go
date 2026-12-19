package op

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/platform/errs"
)

// SurfaceMode declares how an operation behaves on a given transport surface (M-A-06).
type SurfaceMode string

const (
	SurfaceOn        SurfaceMode = "on"
	SurfaceOff       SurfaceMode = "off"
	SurfaceLocalOnly SurfaceMode = "localOnly"
)

// OffReason enumerates allowed reasons for disabling an operation on a surface (M-A-06).
type OffReason string

const (
	ReasonNotYet       OffReason = "notYet"
	ReasonDesktopOnly  OffReason = "desktopOnly"
	ReasonNeedsHost    OffReason = "needsHost"
	ReasonLocalOnly    OffReason = "localOnly"
	ReasonSecurity     OffReason = "security"
	ReasonInteractive  OffReason = "interactive"
	ReasonCLIOnly      OffReason = "cliOnly"
	ReasonProtocolOnly OffReason = "protocolOnly"
)

var validOffReasons = map[OffReason]bool{
	ReasonNotYet:       true,
	ReasonDesktopOnly:  true,
	ReasonNeedsHost:    true,
	ReasonLocalOnly:    true,
	ReasonSecurity:     true,
	ReasonInteractive:  true,
	ReasonCLIOnly:      true,
	ReasonProtocolOnly: true,
}

// SurfacePolicy pairs a SurfaceMode with a required Reason when Mode == SurfaceOff.
type SurfacePolicy struct {
	Mode   SurfaceMode `json:"mode"`
	Reason OffReason   `json:"reason,omitzero"`
}

// On enables the operation on both local and remote instances of the surface.
func On() SurfacePolicy { return SurfacePolicy{Mode: SurfaceOn} }

// LocalOnly enables the operation only for local callers on the surface.
func LocalOnly() SurfacePolicy { return SurfacePolicy{Mode: SurfaceLocalOnly} }

// Off disables the operation on the surface with an explicit enumerated reason.
func Off(reason OffReason) SurfacePolicy { return SurfacePolicy{Mode: SurfaceOff, Reason: reason} }

// Surfaces declares explicit availability across all four armari surfaces (M-A-06).
type Surfaces struct {
	CLI     SurfacePolicy `json:"cli"`
	MCP     SurfacePolicy `json:"mcp"`
	Desktop SurfacePolicy `json:"desktop"`
	HTTP    SurfacePolicy `json:"http"`
}

// Effect classifies the side effects of an operation.
type Effect string

const (
	EffectRead    Effect = "read"
	EffectWrite   Effect = "write"
	EffectNetwork Effect = "network"
)

// BuildCapability names something a given binary may or may not contain (for
// example a platform-specific host service). A feature that lists it in
// FeatureFlag.RequiresBuild is unavailable unless the composition root
// provides it through Registry.SetBuildCapabilities (M-A-24).
type BuildCapability string

// FeatureFlag records metadata for a registered gated feature (M-A-24).
// An operation that names the flag in Spec.Feature is usable only while the
// flag is on (Enabled, the policy side) and every RequiresBuild capability is
// provided; Registry.Invoke checks both once, before the handler runs.
type FeatureFlag struct {
	Name             string `json:"name"`
	Owner            string `json:"owner"`
	RemovalCondition string `json:"removalCondition"`
	// Enabled reports whether the feature is switched on right now. It is
	// required: a feature without it is never available.
	Enabled func() bool `json:"-"`
	// RequiresBuild lists build capabilities the feature needs; empty means none.
	RequiresBuild []BuildCapability `json:"-"`
}

// CLICommandMapping declares an alternate CLI noun/verb command mapping for an
// operation so one transactional op can back multiple ergonomic commands
// (for example M-I-41: `tag add` and `tag remove` backing `tag.apply`).
type CLICommandMapping struct {
	Noun           string `json:"noun"`
	Verb           string `json:"verb"`
	Short          string `json:"short,omitzero"`
	PositionalArgs string `json:"positionalArgs,omitzero"`
}

// Spec declares an operation's name, surface policies, MCP mapping, and runtime flags.
type Spec struct {
	Name                    string              `json:"name"`
	Description             string              `json:"description,omitzero"`
	Surfaces                Surfaces            `json:"surfaces"`
	MCPTool                 string              `json:"mcpTool,omitzero"`
	Effect                  Effect              `json:"effect"`
	RequiredScopes          []AuthScope         `json:"requiredScopes,omitzero"`
	DryRun                  bool                `json:"dryRun,omitzero"`
	Destructive             bool                `json:"destructive,omitzero"`
	LongRunning             bool                `json:"longRunning,omitzero"`
	ShortWait               time.Duration       `json:"-"`
	RequiresDesktopRevision bool                `json:"requiresDesktopRevision,omitzero"`
	Feature                 string              `json:"feature,omitzero"`
	PositionalArgs          string              `json:"positionalArgs,omitzero"`
	CLICommands             []CLICommandMapping `json:"cliCommands,omitempty"`
}

// Handler is the typed domain operation function shared across all transports (M-A-01).
type Handler[In, Out any] func(ctx context.Context, caller Caller, in In) (Out, error)

// InvokeResult holds the single-encoded JSON payload produced by the op layer (M-A-10)
// plus an optional out-of-band binary Attachment (e.g. rendered PNG bytes).
type InvokeResult struct {
	JSON       []byte
	Attachment *Attachment
	Accepted   bool // True when a long-running op timed out of short-wait and returned JobRef (HTTP 202).
	DryRun     bool
}

// Operation represents a registered operation and its derived schemas/types.
type Operation struct {
	Spec       Spec
	InputType  reflect.Type
	OutputType reflect.Type
	invoke     func(ctx context.Context, caller Caller, rawInput []byte) (InvokeResult, error)

	// The JSON schemas are derived on first use, not kept from Register: about
	// 6 MB of retained heap across the registry, which only the CLI, HTTP and
	// MCP surfaces need. Register still derives them once to validate the types.
	schemaOnce sync.Once
	inSchema   *jsonschema.Schema
	outSchema  *jsonschema.Schema
}

func (o *Operation) loadSchemas() {
	o.schemaOnce.Do(func() {
		// Register derived both successfully for these types, so an error cannot
		// occur here; a nil schema is the safe fallback.
		o.inSchema, _ = deriveSchema(o.InputType)
		o.outSchema, _ = deriveSchema(o.OutputType)
	})
}

// HasBinaryOutput reports whether this operation's output type implements
// AttachmentCarrier to return an out-of-band binary attachment alongside JSON metadata.
func (o *Operation) HasBinaryOutput() bool {
	if o == nil {
		return false
	}
	return typeCarriesAttachment(o.OutputType)
}

// InputSchema returns the JSON schema of the operation's input, deriving it on first use.
// The returned schema is shared: callers must not mutate it.
func (o *Operation) InputSchema() *jsonschema.Schema {
	o.loadSchemas()
	return o.inSchema
}

// OutputSchema returns the JSON schema of the operation's output, deriving it on first use.
// The returned schema is shared: callers must not mutate it.
func (o *Operation) OutputSchema() *jsonschema.Schema {
	o.loadSchemas()
	return o.outSchema
}

// SetOutputSchemaForTest replaces the output schema; nil makes surfaces advertise a
// text-only result. It is meant for setup before the operation serves requests.
func (o *Operation) SetOutputSchemaForTest(sch *jsonschema.Schema) {
	o.loadSchemas()
	o.outSchema = sch
}

// Registry stores registered operations and the registered feature flag table.
type Registry struct {
	mu       sync.RWMutex
	ops      map[string]*Operation
	features map[string]FeatureFlag
	build    map[BuildCapability]bool
}

// NewRegistry creates an empty operation Registry.
func NewRegistry() *Registry {
	return &Registry{
		ops:      make(map[string]*Operation),
		features: make(map[string]FeatureFlag),
		build:    make(map[BuildCapability]bool),
	}
}

// SetBuildCapabilities records the build capabilities this binary provides.
func (r *Registry) SetBuildCapabilities(caps ...BuildCapability) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range caps {
		r.build[c] = true
	}
}

// checkFeature enforces the operation's declared feature: the flag must be
// on and its build capabilities provided (M-A-24). Operations without a
// Feature declaration have no extra requirements.
func (r *Registry) checkFeature(spec Spec) error {
	if spec.Feature == "" {
		return nil
	}
	r.mu.RLock()
	flag, ok := r.features[spec.Feature]
	var missing BuildCapability
	for _, c := range flag.RequiresBuild {
		if !r.build[c] {
			missing = c
			break
		}
	}
	r.mu.RUnlock()
	switch {
	case !ok || flag.Enabled == nil || !flag.Enabled():
		return errs.New(errs.CodePolicyDenied, spec.Feature+" feature is disabled")
	case missing != "":
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("%s feature is unavailable in this build (missing %s)", spec.Feature, missing))
	}
	return nil
}

// RegisterFeature records a feature flag in the registry's explicit list (M-A-24).
func (r *Registry) RegisterFeature(flag FeatureFlag) error {
	if strings.TrimSpace(flag.Name) == "" {
		return errs.New(errs.CodeInvalidArgument, "feature name is required")
	}
	if strings.TrimSpace(flag.Owner) == "" {
		return errs.New(errs.CodeInvalidArgument, "feature owner is required")
	}
	if strings.TrimSpace(flag.RemovalCondition) == "" {
		return errs.New(errs.CodeInvalidArgument, "feature removalCondition is required")
	}
	if flag.Enabled == nil {
		return errs.New(errs.CodeInvalidArgument, "feature enabled func is required")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.features[flag.Name] = flag
	return nil
}

// Features returns all registered feature flag definitions sorted by Name.
func (r *Registry) Features() []FeatureFlag {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]FeatureFlag, 0, len(r.features))
	for _, f := range r.features {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

var (
	opSegmentRe = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	mcpToolRe   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// Register registers a typed handler under spec in r, validating surface
// declarations, naming rules, and deriving JSON schemas from In and Out (M-A-02, M-A-06).
func Register[In, Out any](r *Registry, spec Spec, fn Handler[In, Out]) error {
	if r == nil {
		return errs.New(errs.CodeInvalidArgument, "registry is required")
	}
	if fn == nil {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("handler for %q is required", spec.Name))
	}
	if err := validateSpec(r, &spec); err != nil {
		return err
	}

	inType := reflect.TypeFor[In]()
	outType := reflect.TypeFor[Out]()

	// Update operations carrying expectedRevision require it on the desktop surface (M-I-17).
	if !spec.RequiresDesktopRevision && isUpdateOpWithRevision(spec.Name, inType) {
		spec.RequiresDesktopRevision = true
	}

	inSchema, err := deriveSchema(inType)
	if err != nil {
		return fmt.Errorf("derive input schema for %s: %w", spec.Name, err)
	}
	outSchema, err := deriveSchema(outType)
	if err != nil {
		return fmt.Errorf("derive output schema for %s: %w", spec.Name, err)
	}
	if err := validateCLICommandMappings(spec, inSchema); err != nil {
		return err
	}
	_ = outSchema // derived only to validate the output type; see Operation.OutputSchema

	opEntry := &Operation{
		Spec:       spec,
		InputType:  inType,
		OutputType: outType,
		invoke: func(ctx context.Context, caller Caller, rawInput []byte) (InvokeResult, error) {
			return invokeTyped(ctx, spec, caller, rawInput, fn)
		},
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.ops[spec.Name]; exists {
		return errs.New(errs.CodeAlreadyExists, fmt.Sprintf("operation %q already registered", spec.Name))
	}
	if spec.MCPTool != "" {
		for _, existing := range r.ops {
			if existing.Spec.MCPTool == spec.MCPTool {
				return errs.New(errs.CodeAlreadyExists, fmt.Sprintf("MCP tool %q already registered on %q", spec.MCPTool, existing.Spec.Name))
			}
		}
	}
	if err := checkCLISpellingCollisionsLocked(r.ops, spec); err != nil {
		return err
	}
	r.ops[spec.Name] = opEntry
	return nil
}

func validateCLICommandMappings(spec Spec, inSchema *jsonschema.Schema) error {
	if spec.PositionalArgs != "" {
		if err := validatePositionalArgsTarget(spec.Name, spec.PositionalArgs, inSchema); err != nil {
			return err
		}
	}
	primaryNoun, primaryVerb, _ := ParseName(spec.Name)
	primaryKey := primaryNoun + "." + primaryVerb
	for _, m := range spec.CLICommands {
		key := m.Noun + "." + m.Verb
		if key == primaryKey {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q CLI mapping %q duplicates primary command", spec.Name, key))
		}
		if m.PositionalArgs == "" {
			continue
		}
		if err := validatePositionalArgsTarget(spec.Name, m.PositionalArgs, inSchema); err != nil {
			return err
		}
	}
	return nil
}

func validatePositionalArgsTarget(opName, field string, inSchema *jsonschema.Schema) error {
	if inSchema == nil || inSchema.Properties == nil {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q positionalArgs %q missing in empty input schema", opName, field))
	}
	prop, ok := inSchema.Properties[field]
	if !ok || prop == nil {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q positionalArgs %q not found in input schema", opName, field))
	}
	if !isStringOrStringSliceSchema(prop) {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q positionalArgs %q must target a string or string[] field", opName, field))
	}
	return nil
}

func isStringOrStringSliceSchema(s *jsonschema.Schema) bool {
	if s == nil {
		return false
	}
	typ := s.Type
	if typ == "" {
		for _, t := range s.Types {
			if t != "null" {
				typ = t
				break
			}
		}
	}
	if typ == "string" {
		return true
	}
	if typ == "array" && s.Items != nil {
		it := s.Items.Type
		if it == "" {
			for _, t := range s.Items.Types {
				if t != "null" {
					it = t
					break
				}
			}
		}
		return it == "string"
	}
	return false
}

func cliSpellingsForSpec(spec Spec) []string {
	if spec.Surfaces.CLI.Mode == SurfaceOff {
		return nil
	}
	var out []string
	if n, v, ok := ParseName(spec.Name); ok {
		out = append(out, n+" "+v)
	}
	for _, m := range spec.CLICommands {
		out = append(out, m.Noun+" "+m.Verb)
	}
	return out
}

func checkCLISpellingCollisionsLocked(existing map[string]*Operation, spec Spec) error {
	newSpellings := cliSpellingsForSpec(spec)
	if len(newSpellings) == 0 {
		return nil
	}
	taken := make(map[string]string)
	for _, opEntry := range existing {
		for _, sp := range cliSpellingsForSpec(opEntry.Spec) {
			taken[sp] = opEntry.Spec.Name
		}
	}
	for _, sp := range newSpellings {
		if owner, exists := taken[sp]; exists {
			return errs.New(errs.CodeAlreadyExists, fmt.Sprintf("CLI command spelling %q on %q collides with %q", sp, spec.Name, owner))
		}
	}
	return nil
}

// Get returns the registered Operation by name.
func (r *Registry) Get(name string) (*Operation, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	opEntry, ok := r.ops[name]
	return opEntry, ok
}

// List returns all registered operations sorted by Spec.Name.
func (r *Registry) List() []*Operation {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]*Operation, 0, len(r.ops))
	for _, opEntry := range r.ops {
		out = append(out, opEntry)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Spec.Name < out[j].Spec.Name
	})
	return out
}

// Invoke dispatches name with caller and rawInput through the shared op pipeline (M-A-01, M-A-10).
func (r *Registry) Invoke(ctx context.Context, caller Caller, name string, rawInput []byte) (InvokeResult, error) {
	opEntry, ok := r.Get(name)
	if !ok {
		return InvokeResult{}, errs.New(errs.CodeNotFound, fmt.Sprintf("unknown operation %q", name)).
			WithCommitState(errs.CommitNotCommitted)
	}
	if err := r.checkFeature(opEntry.Spec); err != nil {
		return InvokeResult{}, annotateWriteErr(opEntry.Spec, "", err, errs.CommitNotCommitted)
	}
	return opEntry.invoke(ctx, caller, rawInput)
}

type requestIDProvider interface {
	GetRequestID() string
}

type requestIDSetter interface {
	SetRequestID(string)
}

type dryRunProvider interface {
	IsDryRun() bool
}

type expectedRevisionProvider interface {
	GetExpectedRevision() *int64
}

type asyncOutcomeMarker interface {
	asyncResult() (accepted bool, payload any)
}

// asyncResult implements asyncOutcomeMarker on AsyncOutcome[T].
func (o AsyncOutcome[T]) asyncResult() (bool, any) {
	if o.Accepted {
		return true, o.Job
	}
	return false, o.Result
}

func invokeTyped[In, Out any](
	ctx context.Context,
	spec Spec,
	caller Caller,
	rawInput []byte,
	fn Handler[In, Out],
) (InvokeResult, error) {
	if ctx != nil && ctx.Err() != nil {
		return InvokeResult{}, annotateWriteErr(spec, "", errs.FromError(ctx.Err()), errs.CommitNotCommitted)
	}
	if err := authorizeCaller(spec, caller); err != nil {
		return InvokeResult{}, annotateWriteErr(spec, "", err, errs.CommitNotCommitted)
	}

	var in In
	if err := Unmarshal(rawInput, &in); err != nil {
		return InvokeResult{}, annotateWriteErr(spec, "", errs.Wrap(errs.CodeInvalidArgument, "invalid operation input", err), errs.CommitNotCommitted)
	}

	var reqID string
	if p, ok := any(in).(requestIDProvider); ok {
		reqID = strings.TrimSpace(p.GetRequestID())
	}

	var isDryRun bool
	if p, ok := any(in).(dryRunProvider); ok && p.IsDryRun() {
		if !spec.DryRun {
			return InvokeResult{}, annotateWriteErr(spec, reqID, errs.New(errs.CodeUnsupported, fmt.Sprintf("operation %q does not support dryRun", spec.Name)), errs.CommitNotCommitted)
		}
		isDryRun = true
	}

	if spec.RequiresDesktopRevision && caller.Transport == TransportDesktop {
		if p, ok := any(in).(expectedRevisionProvider); ok && p.GetExpectedRevision() == nil {
			return InvokeResult{}, annotateWriteErr(spec, reqID, errs.New(errs.CodeInvalidArgument, "expectedRevision is required for desktop updates"), errs.CommitNotCommitted)
		}
	}

	// Auto-generate requestId at the shared calling boundary when omitted on writes (M-I-18, §11.3).
	if spec.Effect == EffectWrite && !isDryRun && reqID == "" {
		if setter, ok := any(&in).(requestIDSetter); ok {
			uid, err := uuid.NewV7()
			if err != nil {
				return InvokeResult{}, annotateWriteErr(spec, "", errs.Wrap(errs.CodeInternal, "generate requestId", err), errs.CommitNotCommitted)
			}
			reqID = uid.String()
			setter.SetRequestID(reqID)
		}
	}

	out, err := fn(ctx, caller, in)
	if err != nil {
		// Unclassified post-dispatch write errors default to CommitUnknown; handlers
		// that roll back cleanly (such as RunIdempotentTx / CheckRevision) explicitly
		// annotate CommitNotCommitted.
		return InvokeResult{}, annotateWriteErr(spec, reqID, err, errs.CommitUnknown)
	}

	att := extractAttachment(out)

	if pe, ok := any(out).(preEncodedProvider); ok {
		if raw, ok := pe.preEncodedJSON(); ok {
			return InvokeResult{
				JSON:       raw,
				Attachment: att,
				DryRun:     isDryRun,
			}, nil
		}
	}

	var payload any = out
	var accepted bool
	if m, ok := any(out).(asyncOutcomeMarker); ok {
		accepted, payload = m.asyncResult()
	}

	encoded, err := Marshal(payload)
	if err != nil {
		return InvokeResult{}, annotateWriteErr(spec, reqID, errs.Wrap(errs.CodeInternal, "encode operation result", err), errs.CommitUnknown)
	}
	return InvokeResult{
		JSON:       encoded,
		Attachment: att,
		Accepted:   accepted,
		DryRun:     isDryRun,
	}, nil
}

func annotateWriteErr(spec Spec, reqID string, err error, defaultState errs.CommitState) *errs.Error {
	e := errs.FromError(err)
	if spec.Effect != EffectRead && e.CommitState == "" {
		e = e.WithCommitState(defaultState)
	}
	if reqID != "" && e.RequestID == "" {
		e = e.WithRequestID(reqID)
	}
	return e
}

func authorizeCaller(spec Spec, caller Caller) error {
	pol := surfaceForTransport(spec.Surfaces, caller.Transport)
	switch pol.Mode {
	case SurfaceOff:
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("operation %q is disabled on %s (%s)", spec.Name, caller.Transport, pol.Reason))
	case SurfaceLocalOnly:
		if caller.IsRemote() {
			return errs.New(errs.CodePolicyDenied, fmt.Sprintf("operation %q is local-only", spec.Name))
		}
	case SurfaceOn:
	default:
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("operation %q has invalid surface policy", spec.Name))
	}

	if (caller.Transport == TransportMCPStdio || caller.Transport == TransportMCPHTTP) && spec.MCPTool != "" {
		if !caller.AllowsMCPTool(spec.MCPTool) {
			return errs.New(errs.CodeForbidden, fmt.Sprintf("MCP tool %q is not permitted for this token", spec.MCPTool))
		}
	}

	if len(caller.Scopes) > 0 || caller.IsRemote() || caller.Transport == TransportHTTP || caller.Transport == TransportMCPHTTP {
		for _, needed := range EffectiveScopes(spec) {
			if !caller.HasScope(needed) {
				return errs.New(errs.CodeInsufficientScope, fmt.Sprintf("missing required scope %q", needed)).
					WithDetail("requiredScope", string(needed))
			}
		}
	}

	return nil
}

// EffectiveScopes returns the canonical required authorization scopes for spec,
// including ScopeOnline whenever spec.Effect == EffectNetwork (M-R-06..08).
func EffectiveScopes(spec Spec) []AuthScope {
	var scopes []AuthScope
	if len(spec.RequiredScopes) > 0 {
		scopes = append([]AuthScope(nil), spec.RequiredScopes...)
	} else {
		switch spec.Effect {
		case EffectRead:
			scopes = []AuthScope{ScopeRead}
		case EffectWrite:
			scopes = []AuthScope{ScopeWrite}
		case EffectNetwork:
			scopes = []AuthScope{ScopeOnline}
		default:
			scopes = []AuthScope{ScopeRead}
		}
	}
	if spec.Effect == EffectNetwork && !slices.Contains(scopes, ScopeOnline) {
		scopes = append(scopes, ScopeOnline)
	}
	return scopes
}

// CheckMCPToolPolicy enforces the single canonical MCP surface, per-tool toggle,
// and caller tool-allowlist policy shared by the HTTP /mcp pre-dispatch gate and
// the MCP RegistryServer (M-I-07, M-R-08).
func CheckMCPToolPolicy(spec Spec, toggles map[string]bool, caller Caller) error {
	switch spec.Surfaces.MCP.Mode {
	case SurfaceOff:
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q is disabled (%s)", spec.MCPTool, spec.Surfaces.MCP.Reason))
	case SurfaceLocalOnly:
		if caller.IsRemote() {
			return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q is local-only", spec.MCPTool))
		}
	case SurfaceOn:
	default:
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q has invalid surface policy", spec.MCPTool))
	}

	if enabled, present := toggles[spec.MCPTool]; present {
		if !enabled {
			return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q is disabled in configuration", spec.MCPTool))
		}
	} else if spec.Effect != EffectRead {
		return errs.New(errs.CodePolicyDenied, fmt.Sprintf("MCP tool %q is disabled by default", spec.MCPTool))
	}

	if !caller.AllowsMCPTool(spec.MCPTool) {
		return errs.New(errs.CodeForbidden, fmt.Sprintf("MCP tool %q is not permitted for this token", spec.MCPTool))
	}
	return nil
}

func surfaceForTransport(s Surfaces, t Transport) SurfacePolicy {
	switch t {
	case TransportCLI:
		return s.CLI
	case TransportMCPStdio, TransportMCPHTTP:
		return s.MCP
	case TransportDesktop:
		return s.Desktop
	case TransportHTTP:
		return s.HTTP
	default:
		return SurfacePolicy{}
	}
}

func isUpdateOpWithRevision(name string, inType reflect.Type) bool {
	if !strings.HasSuffix(name, ".update") {
		return false
	}
	for inType.Kind() == reflect.Pointer {
		inType = inType.Elem()
	}
	if inType.Kind() != reflect.Struct {
		return false
	}
	return reflect.PointerTo(inType).Implements(reflect.TypeFor[expectedRevisionProvider]()) ||
		inType.Implements(reflect.TypeFor[expectedRevisionProvider]())
}

func validateSpec(r *Registry, spec *Spec) error {
	noun, _, ok := ParseName(spec.Name)
	if !ok {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid operation name %q (want singular noun.verb)", spec.Name))
	}
	if strings.HasSuffix(noun, "s") && !allowedPluralNouns[noun] {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation noun %q must be singular", noun))
	}

	for _, entry := range []struct {
		name string
		pol  SurfacePolicy
	}{
		{"cli", spec.Surfaces.CLI},
		{"mcp", spec.Surfaces.MCP},
		{"desktop", spec.Surfaces.Desktop},
		{"http", spec.Surfaces.HTTP},
	} {
		if err := validateSurfacePolicy(spec.Name, entry.name, entry.pol); err != nil {
			return err
		}
	}

	if spec.Surfaces.MCP.Mode != SurfaceOff {
		if spec.MCPTool == "" {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q enables MCP without MCPTool name", spec.Name))
		}
		if !mcpToolRe.MatchString(spec.MCPTool) {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q MCPTool %q must be snake_case", spec.Name, spec.MCPTool))
		}
	} else if spec.MCPTool != "" {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q has MCP off but sets MCPTool %q", spec.Name, spec.MCPTool))
	}

	switch spec.Effect {
	case EffectRead, EffectWrite, EffectNetwork:
	default:
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q has invalid effect %q", spec.Name, spec.Effect))
	}

	if spec.LongRunning && spec.ShortWait <= 0 {
		spec.ShortWait = DefaultShortWait
	}

	if spec.Feature != "" {
		r.mu.RLock()
		_, exists := r.features[spec.Feature]
		r.mu.RUnlock()
		if !exists {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q references unregistered feature %q", spec.Name, spec.Feature))
		}
	}

	seenAliases := make(map[string]bool, len(spec.CLICommands))
	for _, mapping := range spec.CLICommands {
		if !opSegmentRe.MatchString(mapping.Noun) || !opSegmentRe.MatchString(mapping.Verb) {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q has invalid CLI command mapping %q.%q", spec.Name, mapping.Noun, mapping.Verb))
		}
		key := mapping.Noun + "." + mapping.Verb
		if seenAliases[key] {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q has duplicate CLI command mapping %q", spec.Name, key))
		}
		seenAliases[key] = true
	}

	return nil
}

var allowedPluralNouns = map[string]bool{
	"status": true,
	"rss":    true,
}

func validateSurfacePolicy(opName, surfaceName string, pol SurfacePolicy) error {
	switch pol.Mode {
	case SurfaceOn, SurfaceLocalOnly:
		if pol.Reason != "" {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q surface %s mode %s must not set OffReason", opName, surfaceName, pol.Mode))
		}
		return nil
	case SurfaceOff:
		if !validOffReasons[pol.Reason] {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q surface %s is off without valid OffReason %q", opName, surfaceName, pol.Reason))
		}
		return nil
	default:
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("operation %q missing surface declaration for %s", opName, surfaceName))
	}
}

// ParseName splits "noun.verb" into noun and verb and validates both segments.
func ParseName(name string) (noun, verb string, ok bool) {
	parts := strings.Split(name, ".")
	if len(parts) != 2 {
		return "", "", false
	}
	if !opSegmentRe.MatchString(parts[0]) || !opSegmentRe.MatchString(parts[1]) {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func deriveSchema(t reflect.Type) (*jsonschema.Schema, error) {
	if sch, ok := jsonSchemaForAsyncOutcome(t); ok {
		return sch, nil
	}
	if sch, ok := jsonSchemaForSelector(t); ok {
		return sch, nil
	}
	if sch, ok := jsonSchemaForScope(t); ok {
		return sch, nil
	}
	typeSchemas := map[reflect.Type]*jsonschema.Schema{}
	collectCustomSchemas(t, typeSchemas, map[reflect.Type]bool{})
	sch, err := jsonschema.ForType(t, &jsonschema.ForOptions{
		TypeSchemas: typeSchemas,
	})
	if err != nil {
		return nil, err
	}
	applyLocalPathFormats(t, sch)
	return sch, nil
}

func applyLocalPathFormats(t reflect.Type, sch *jsonschema.Schema) {
	if sch == nil || t == nil {
		return
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		if sch.Items != nil {
			applyLocalPathFormats(t.Elem(), sch.Items)
		}
		return
	}
	if t.Kind() != reflect.Struct {
		return
	}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			applyLocalPathFormats(f.Type, sch)
			continue
		}
		propName := jsonFieldName(f)
		if propName == "" {
			continue
		}
		prop := sch.Properties[propName]
		if prop == nil {
			continue
		}
		if hasArmariTagOption(f.Tag.Get("armari"), "localPath") {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Slice || ft.Kind() == reflect.Array {
				if prop.Items != nil {
					prop.Items.Format = "local-path"
				}
			} else if ft.Kind() == reflect.String {
				prop.Format = "local-path"
			}
		}
		applyLocalPathFormats(f.Type, prop)
	}
}

func jsonFieldName(f reflect.StructField) string {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return ""
	}
	if name, _, _ := strings.Cut(tag, ","); name != "" {
		return name
	}
	return f.Name
}

func hasArmariTagOption(tag, target string) bool {
	for _, opt := range strings.Split(tag, ",") {
		if strings.TrimSpace(opt) == target {
			return true
		}
	}
	return false
}

func collectCustomSchemas(t reflect.Type, out map[reflect.Type]*jsonschema.Schema, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array {
		t = t.Elem()
	}
	if seen[t] {
		return
	}
	seen[t] = true
	if sch, ok := jsonSchemaForPatch(t); ok {
		out[t] = sch
		return
	}
	if sch, ok := jsonSchemaForSelector(t); ok {
		out[t] = sch
		return
	}
	if sch, ok := jsonSchemaForScope(t); ok {
		out[t] = sch
		return
	}
	if sch, ok := jsonSchemaForAsyncOutcome(t); ok {
		out[t] = sch
		return
	}
	switch t.Kind() {
	case reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			if f.IsExported() {
				collectCustomSchemas(f.Type, out, seen)
			}
		}
	case reflect.Map:
		collectCustomSchemas(t.Elem(), out, seen)
	}
}

// VerbSynonymBlacklist maps forbidden common-action verb synonyms to their
// canonical verbs while allowing domain-specific verbs per M-I-02.
var VerbSynonymBlacklist = map[string]string{
	"fetch":    "get",
	"read":     "get",
	"show":     "get",
	"lookup":   "get",
	"load":     "get",
	"inspect":  "get",
	"view":     "get",
	"info":     "get",
	"query":    "search",
	"browse":   "list",
	"find":     "search",
	"ls":       "list",
	"new":      "create",
	"make":     "create",
	"insert":   "create",
	"edit":     "update",
	"modify":   "update",
	"patch":    "update",
	"change":   "update",
	"del":      "delete",
	"rm":       "delete",
	"erase":    "delete",
	"destroy":  "delete",
	"trash":    "delete",
	"undelete": "restore",
	"recover":  "restore",
	"append":   "add",
	"attach":   "add",
	"detach":   "remove",
	"unlink":   "remove",
	"exec":     "run",
	"execute":  "run",
	"start":    "run",
	"trigger":  "run",
	"stop":     "cancel",
	"abort":    "cancel",
	"rerun":    "retry",
	"dump":     "export",
	"ingest":   "import",
	"put":      "set",
	"save":     "set",
	"write":    "set",
	"verify":   "validate",
}

// AntonymPairs defines paired inverse verbs; a noun must not mix verbs across
// pairs (e.g. create+remove without delete, or add+delete without remove) (M-I-02).
var AntonymPairs = [][2]string{
	{"create", "delete"},
	{"add", "remove"},
	{"delete", "restore"},
	{"export", "import"},
	{"enable", "disable"},
	{"lock", "unlock"},
	{"pause", "resume"},
	{"open", "close"},
}

// CheckVerb validates verb against VerbSynonymBlacklist (targeted common-action
// synonyms) while permitting non-synonymous domain verbs (M-I-02).
func CheckVerb(verb string) error {
	if canonical, banned := VerbSynonymBlacklist[verb]; banned {
		return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("verb %q is blacklisted; use canonical verb %q", verb, canonical))
	}
	return nil
}

// ValidateRegistryContracts checks every registered operation against naming,
// synonym blacklist, and AntonymPairs consistency rules (M-I-02, M-A-20).
func ValidateRegistryContracts(r *Registry) error {
	ops := r.List()
	if len(ops) == 0 {
		return errs.New(errs.CodeInvalidArgument, "registry has no operations")
	}
	byNoun := make(map[string]map[string]bool)
	for _, opEntry := range ops {
		noun, verb, ok := ParseName(opEntry.Spec.Name)
		if !ok {
			return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("invalid operation name %q", opEntry.Spec.Name))
		}
		if err := CheckVerb(verb); err != nil {
			return fmt.Errorf("%s: %w", opEntry.Spec.Name, err)
		}
		if byNoun[noun] == nil {
			byNoun[noun] = make(map[string]bool)
		}
		byNoun[noun][verb] = true
	}

	// Enforce AntonymPairs consistency: for pairs that share an overlapping action
	// family (e.g. create/delete vs add/remove), don't cross-pair create+remove or add+delete.
	crossPairForbidden := map[string]struct {
		badInverse   string
		expectedPair [2]string
	}{
		"create": {badInverse: "remove", expectedPair: AntonymPairs[0]},
		"add":    {badInverse: "delete", expectedPair: AntonymPairs[1]},
	}
	for noun, verbs := range byNoun {
		for _, pair := range AntonymPairs {
			a, b := pair[0], pair[1]
			if spec, checkCross := crossPairForbidden[a]; checkCross {
				if verbs[a] && verbs[spec.badInverse] && !verbs[b] {
					return errs.New(errs.CodeInvalidArgument, fmt.Sprintf("noun %q mixes %s/%s instead of %s/%s antonym pair", noun, a, spec.badInverse, spec.expectedPair[0], spec.expectedPair[1]))
				}
			}
		}
	}
	return nil
}
