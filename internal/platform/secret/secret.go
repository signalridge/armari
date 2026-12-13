package secret

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// EnvSecretStore is the test-only override; when set to "memory", Open
	// selects the in-memory backend (spec §20.1). All other values are ignored
	// and backend selection comes from OpenOptions.Backend.
	EnvSecretStore = "ARMARI_SECRET_STORE"

	// EnvCredentialsDirectory is the standard systemd LoadCredential directory.
	EnvCredentialsDirectory = "CREDENTIALS_DIRECTORY"

	// MaxSecretSize bounds the maximum size in bytes of any stored secret.
	MaxSecretSize = 64 * 1024

	// SlotEmbeddingAPIKey is the canonical device slot for the embedding API key.
	SlotEmbeddingAPIKey = "embedding_api_key"
	// SlotLLMAPIKey is the canonical device slot for the generic / OpenAI-compatible LLM API key.
	SlotLLMAPIKey = "llm_api_key"
	// SlotOpenAIAPIKey is the canonical device slot for the OpenAI API key.
	SlotOpenAIAPIKey = "openai_api_key"
	// SlotAnthropicAPIKey is the canonical device slot for the Anthropic API key.
	SlotAnthropicAPIKey = "anthropic_api_key"
	// SlotGeminiAPIKey is the canonical device slot for the Google Gemini API key.
	SlotGeminiAPIKey = "gemini_api_key"
	// SlotRerankAPIKey is the canonical device slot for the reranking service API key.
	SlotRerankAPIKey = "rerank_api_key"
	// SlotMCPHTTPToken is the canonical device slot for the local MCP HTTP bearer token.
	SlotMCPHTTPToken = "mcp_http_token"
	// SlotSemanticScholarAPIKey is the optional API key for Semantic Scholar.
	SlotSemanticScholarAPIKey = "semanticscholar_api_key"
	// SlotOpenAlexAPIKey is the optional API key for OpenAlex.
	SlotOpenAlexAPIKey = "openalex_api_key"
	// SlotPubMedAPIKey is the optional NCBI API key for PubMed E-utilities.
	SlotPubMedAPIKey = "pubmed_api_key"
	// SlotAlphaXivAPIKey is the alphaXiv API key a user pasted; it is sent as a Bearer token.
	SlotAlphaXivAPIKey = "alphaxiv_api_key"
	// SlotAlphaXivOAuth holds the alphaXiv OAuth credential (registered client and tokens) as
	// JSON. Only the resident process reads and writes it; transports see status only.
	SlotAlphaXivOAuth = "alphaxiv_oauth"

	// SlotMinerUAPIToken is the MinerU cloud (mineru.net) API token; it is sent as a Bearer
	// token to the MinerU API origin only, never to the presigned upload or download hosts.
	SlotMinerUAPIToken = "mineru_api_token"

	// SlotPaddleOCRAPIToken is the Baidu AI Studio access token for the PaddleOCR cloud; it is
	// sent as a Bearer token to the AI Studio API origin only, never to the result storage host.
	SlotPaddleOCRAPIToken = "paddleocr_api_token"

	// SyncRemoteSlotPrefix is the canonical slot prefix for remote sync tokens.
	SyncRemoteSlotPrefix = "sync:remote:"
	// LegacySyncRemoteSlotPrefix is normalized to SyncRemoteSlotPrefix.
	LegacySyncRemoteSlotPrefix = "sync_remote:"
)

var (
	// ErrNotFound indicates no secret is stored for the requested slot.
	ErrNotFound = errors.New("secret: not found")
	// ErrUnavailable indicates the configured secret backend is unavailable.
	ErrUnavailable = errors.New("secret: backend unavailable")
	// ErrLocked indicates the secret backend is locked, denied, or timed out.
	ErrLocked = errors.New("secret: backend locked or access denied")
	// ErrReadOnly indicates the active secret backend does not accept writes or deletes.
	ErrReadOnly = errors.New("secret: backend is read-only")
	// ErrInvalidSlot indicates a slot name is empty or contains disallowed characters.
	ErrInvalidSlot = errors.New("secret: invalid slot name")
	// ErrInvalidValue indicates a secret value is empty or exceeds MaxSecretSize.
	ErrInvalidValue = errors.New("secret: invalid secret value")
	// ErrInvalidRef indicates a configuration secret reference is malformed.
	ErrInvalidRef = errors.New("secret: invalid secret reference")
	// ErrCommandRefUnsupported indicates a {command=[...]} reference was encountered,
	// which is reserved but unsupported in v1 (M-C-23).
	ErrCommandRefUnsupported = errors.New("secret: command secret references are not supported")
	// ErrInsecurePermissions indicates a plaintext secret file or directory has
	// permissions or ownership broader than 0700/0600.
	ErrInsecurePermissions = errors.New("secret: insecure file or directory permissions")
)

// StatusState reports the live availability of a secret slot without exposing its value.
type StatusState string

const (
	// StatusConfigured indicates a non-empty secret is present and readable.
	StatusConfigured StatusState = "configured"
	// StatusAbsent indicates no secret is present for the slot.
	StatusAbsent StatusState = "absent"
	// StatusLocked indicates the backend is locked, denied, or timed out.
	StatusLocked StatusState = "locked"
	// StatusUnavailable indicates the backend itself is unavailable.
	StatusUnavailable StatusState = "unavailable"
)

// SlotStatus describes the live status of one credential slot (never includes plaintext).
type SlotStatus struct {
	Slot    string      `json:"slot"`
	Service string      `json:"service"`
	Backend string      `json:"backend"`
	Status  StatusState `json:"status"`
	Error   string      `json:"error,omitempty"`
}

// Backend implements credential storage and live status probing for one backend.
type Backend interface {
	Name() string
	Get(ctx context.Context, slot string) (string, error)
	Set(ctx context.Context, slot, value string) error
	Delete(ctx context.Context, slot string) error
	Status(ctx context.Context, slot string) (SlotStatus, error)
}

// KnownSlots returns the fixed device-level credential slot names that users
// manage directly, in stable order. SlotAlphaXivOAuth is not listed: it holds a
// JSON credential only the resident process writes (alphaXiv connect and
// disconnect), so it never appears as an editable slot.
func KnownSlots() []string {
	return []string{
		SlotEmbeddingAPIKey,
		SlotLLMAPIKey,
		SlotOpenAIAPIKey,
		SlotAnthropicAPIKey,
		SlotGeminiAPIKey,
		SlotRerankAPIKey,
		SlotMCPHTTPToken,
		SlotSemanticScholarAPIKey,
		SlotOpenAlexAPIKey,
		SlotPubMedAPIKey,
		SlotAlphaXivAPIKey,
		SlotMinerUAPIToken,
		SlotPaddleOCRAPIToken,
	}
}

// SyncRemoteTokenSlot returns the canonical device-level slot name for remoteID.
func SyncRemoteTokenSlot(remoteID string) (string, error) {
	id := strings.TrimSpace(remoteID)
	if id == "" {
		return "", fmt.Errorf("%w: empty remote id", ErrInvalidSlot)
	}
	return NormalizeSlot(SyncRemoteSlotPrefix + id + ":token")
}

// NormalizeSlot validates and canonicalizes a secret slot name, unifying the
// legacy "sync_remote:" prefix to "sync:remote:".
func NormalizeSlot(slot string) (string, error) {
	s := strings.TrimSpace(slot)
	if s == "" {
		return "", fmt.Errorf("%w: empty slot", ErrInvalidSlot)
	}
	if strings.HasPrefix(s, LegacySyncRemoteSlotPrefix) {
		rest := strings.TrimPrefix(s, LegacySyncRemoteSlotPrefix)
		if rest == "" {
			return "", fmt.Errorf("%w: empty remote id in %q", ErrInvalidSlot, slot)
		}
		s = SyncRemoteSlotPrefix + rest
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, "/\\\x00") {
		return "", fmt.Errorf("%w: %q contains forbidden path characters", ErrInvalidSlot, slot)
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: %q contains whitespace or control characters", ErrInvalidSlot, slot)
		}
	}
	if strings.HasPrefix(s, SyncRemoteSlotPrefix) && len(s) == len(SyncRemoteSlotPrefix) {
		return "", fmt.Errorf("%w: missing remote id in %q", ErrInvalidSlot, slot)
	}
	return s, nil
}

// ServiceForSlot returns the logical service category for a slot name.
func ServiceForSlot(slot string) string {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "other"
	}
	switch norm {
	case SlotEmbeddingAPIKey:
		return "embedding"
	case SlotLLMAPIKey:
		return "llm"
	case SlotOpenAIAPIKey:
		return "openai"
	case SlotAnthropicAPIKey:
		return "anthropic"
	case SlotGeminiAPIKey:
		return "gemini"
	case SlotRerankAPIKey:
		return "rerank"
	case SlotMCPHTTPToken:
		return "mcp"
	case SlotSemanticScholarAPIKey, SlotOpenAlexAPIKey, SlotPubMedAPIKey, SlotAlphaXivAPIKey, SlotAlphaXivOAuth:
		return "discover"
	case SlotMinerUAPIToken:
		return "mineru"
	case SlotPaddleOCRAPIToken:
		return "paddleocr"
	default:
		if strings.HasPrefix(norm, SyncRemoteSlotPrefix) {
			return "sync"
		}
		return "other"
	}
}

// Store wraps a Backend for internal Go consumers (supports Get and ResolveRef)
// and provides a transport-safe Service view (set/delete/status only).
type Store struct {
	backend Backend
	getenv  func(string) string
}

// NewStore wraps backend in a Store.
func NewStore(backend Backend) *Store {
	return &Store{backend: backend}
}

// Service returns a transport-safe view of the Store that intentionally omits Get.
func (s *Store) Service() *Service {
	return &Service{store: s}
}

// BackendName returns the active backend's identifier.
func (s *Store) BackendName() string {
	if s == nil || s.backend == nil {
		return ""
	}
	return s.backend.Name()
}

// Get retrieves the secret stored at slot for internal backend use.
func (s *Store) Get(ctx context.Context, slot string) (string, error) {
	if s == nil || s.backend == nil {
		return "", ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return "", err
	}
	return s.backend.Get(ctx, norm)
}

// Set stores or replaces value at slot. Empty values are rejected; callers
// must use Delete to remove a secret.
func (s *Store) Set(ctx context.Context, slot, value string) error {
	if s == nil || s.backend == nil {
		return ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}
	if err := validateSecretValue(value); err != nil {
		return err
	}
	return s.backend.Set(ctx, norm, value)
}

// SetFromReader reads a secret value from r (such as stdin) and stores it at slot.
func (s *Store) SetFromReader(ctx context.Context, slot string, r io.Reader) error {
	val, err := ReadSecretFromReader(r)
	if err != nil {
		return err
	}
	return s.Set(ctx, slot, val)
}

// Delete removes slot from the backend (idempotent when absent).
func (s *Store) Delete(ctx context.Context, slot string) error {
	if s == nil || s.backend == nil {
		return ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return err
	}
	return s.backend.Delete(ctx, norm)
}

// Status probes the live status of slot without returning any secret value.
func (s *Store) Status(ctx context.Context, slot string) (SlotStatus, error) {
	norm, err := NormalizeSlot(slot)
	if err != nil {
		return SlotStatus{}, err
	}
	if s == nil || s.backend == nil {
		return SlotStatus{
			Slot:    norm,
			Service: ServiceForSlot(norm),
			Status:  StatusUnavailable,
			Error:   ErrUnavailable.Error(),
		}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.backend.Status(ctx, norm)
}

// Statuses probes live status for each slot (or KnownSlots when slots is empty).
func (s *Store) Statuses(ctx context.Context, slots []string) ([]SlotStatus, error) {
	if len(slots) == 0 {
		slots = KnownSlots()
	}
	out := make([]SlotStatus, 0, len(slots))
	for _, slot := range slots {
		st, err := s.Status(ctx, slot)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

// Service is the transport-safe secret management API (set, delete, status).
// It intentionally exposes no Get method over any transport (M-C-23).
type Service struct {
	store *Store
}

// BackendName returns the active backend's identifier.
func (sv *Service) BackendName() string {
	if sv == nil || sv.store == nil {
		return ""
	}
	return sv.store.BackendName()
}

// SetFromReader reads a secret from r (e.g. stdin) and stores it at slot.
func (sv *Service) SetFromReader(ctx context.Context, slot string, r io.Reader) error {
	if sv == nil || sv.store == nil {
		return ErrUnavailable
	}
	return sv.store.SetFromReader(ctx, slot, r)
}

// Set stores value at slot.
func (sv *Service) Set(ctx context.Context, slot, value string) error {
	if sv == nil || sv.store == nil {
		return ErrUnavailable
	}
	return sv.store.Set(ctx, slot, value)
}

// Delete removes slot from the backend.
func (sv *Service) Delete(ctx context.Context, slot string) error {
	if sv == nil || sv.store == nil {
		return ErrUnavailable
	}
	return sv.store.Delete(ctx, slot)
}

// Status returns the live status of slot without exposing any secret value.
func (sv *Service) Status(ctx context.Context, slot string) (SlotStatus, error) {
	if sv == nil || sv.store == nil {
		return SlotStatus{}, ErrUnavailable
	}
	return sv.store.Status(ctx, slot)
}

// Statuses returns the live status for each requested slot (or KnownSlots).
func (sv *Service) Statuses(ctx context.Context, slots []string) ([]SlotStatus, error) {
	if sv == nil || sv.store == nil {
		return nil, ErrUnavailable
	}
	return sv.store.Statuses(ctx, slots)
}

// ReadSecretFromReader reads a single secret from r (such as os.Stdin),
// rejecting oversized input with a sentinel byte and stripping at most one
// complete trailing LF or CRLF.
func ReadSecretFromReader(r io.Reader) (string, error) {
	return readBoundedSecret(r, "stdin", false)
}

func readBoundedSecret(r io.Reader, source string, emptyAsNotFound bool) (string, error) {
	if r == nil {
		return "", fmt.Errorf("%w: nil input reader", ErrInvalidValue)
	}
	// Read MaxSecretSize + 2 (optional "\r\n") + 1 sentinel byte so oversized
	// inputs are rejected instead of silently truncated.
	raw, err := io.ReadAll(io.LimitReader(r, MaxSecretSize+3))
	if err != nil {
		return "", fmt.Errorf("secret: read %s: %w", source, err)
	}
	if len(raw) > MaxSecretSize+2 {
		return "", fmt.Errorf("%w: %s exceeds max size (%d bytes)", ErrInvalidValue, source, MaxSecretSize)
	}
	val := stripSingleTrailingLineEnding(string(raw))
	if len(val) > MaxSecretSize {
		return "", fmt.Errorf("%w: %s exceeds max size (%d bytes)", ErrInvalidValue, source, MaxSecretSize)
	}
	if strings.TrimSpace(val) == "" {
		if emptyAsNotFound {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("%w: empty secret value", ErrInvalidValue)
	}
	return val, nil
}

func stripSingleTrailingLineEnding(s string) string {
	if strings.HasSuffix(s, "\r\n") {
		return strings.TrimSuffix(s, "\r\n")
	}
	return strings.TrimSuffix(s, "\n")
}

func validateSecretValue(value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: empty secret value", ErrInvalidValue)
	}
	if len(value) > MaxSecretSize {
		return fmt.Errorf("%w: exceeds max size (%d bytes)", ErrInvalidValue, MaxSecretSize)
	}
	return nil
}

func statusFromErr(slot, backendName string, err error) (SlotStatus, error) {
	st := SlotStatus{
		Slot:    slot,
		Service: ServiceForSlot(slot),
		Backend: backendName,
	}
	if err == nil {
		st.Status = StatusConfigured
		return st, nil
	}
	switch {
	case errors.Is(err, ErrNotFound):
		st.Status = StatusAbsent
		return st, nil
	case errors.Is(err, ErrLocked):
		st.Status = StatusLocked
		st.Error = err.Error()
		return st, nil
	case errors.Is(err, ErrUnavailable):
		st.Status = StatusUnavailable
		st.Error = err.Error()
		return st, nil
	case errors.Is(err, context.Canceled):
		return SlotStatus{}, err
	case errors.Is(err, context.DeadlineExceeded):
		st.Status = StatusLocked
		st.Error = err.Error()
		return st, nil
	default:
		st.Status = StatusUnavailable
		st.Error = err.Error()
		return st, nil
	}
}
