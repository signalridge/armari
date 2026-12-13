package ops

import (
	"context"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
)

// Values of DiscoverSourceInfo.Auth.
const (
	// DiscoverAuthConnected means credentials are stored and usable.
	DiscoverAuthConnected = "connected"
	// DiscoverAuthNotConnected means no credentials are stored.
	DiscoverAuthNotConnected = "not_connected"
	// DiscoverAuthExpired means credentials exist but need the user to reconnect.
	DiscoverAuthExpired = "expired"
)

// Values of DiscoverAuthWaitOut.State.
const (
	// DiscoverAuthStateConnected means the account is connected.
	DiscoverAuthStateConnected = "connected"
	// DiscoverAuthStateCancelled means the user denied access or the flow was cancelled.
	DiscoverAuthStateCancelled = "cancelled"
	// DiscoverAuthStateExpired means the browser never returned in time.
	DiscoverAuthStateExpired = "expired"
	// DiscoverAuthStateError means the flow failed; Reason says how.
	DiscoverAuthStateError = "error"
)

// DiscoverAlphaXivSource is the discover source name of the alphaXiv account.
const DiscoverAlphaXivSource = "alphaxiv"

// AlphaXivStatus is the connection state of the alphaXiv account, computed from
// stored credentials only (no network).
type AlphaXivStatus struct {
	// Auth is one of the DiscoverAuth* values.
	Auth string
	// Method is "oauth" or "api_key" when a credential exists.
	Method string
	// HasAPIKey reports whether a pasted API key is stored.
	HasAPIKey bool
	// HasOAuth reports whether an OAuth credential is stored, even when an API
	// key takes precedence.
	HasOAuth bool
	// CanConnect reports whether the OAuth connect flow is available here (it is
	// not on a read-only secret backend).
	CanConnect bool
}

// AlphaXivBegin is the result of starting the authorization flow.
type AlphaXivBegin struct {
	FlowID    string
	AuthURL   string
	ExpiresAt time.Time
}

// AlphaXivWait is the outcome of a finished authorization flow.
type AlphaXivWait struct {
	State  string
	Reason string
}

// AlphaXivDisconnect is the outcome of disconnecting the account.
type AlphaXivDisconnect struct {
	// Revoked reports whether the server accepted the token revocation.
	Revoked bool
	// APIKeyKept reports whether a pasted API key is still stored (it is cleared separately).
	APIKeyKept bool
}

// AlphaXivAuth is the alphaXiv account connection, implemented in app/wire. It
// owns the OAuth flows, the stored credential and every privacy check.
type AlphaXivAuth interface {
	Status(ctx context.Context) AlphaXivStatus
	Begin(ctx context.Context) (AlphaXivBegin, error)
	Wait(ctx context.Context, flowID string) (AlphaXivWait, error)
	Disconnect(ctx context.Context) (AlphaXivDisconnect, error)
}

// DiscoverAuthBeginIn is the input for discover-auth.begin.
type DiscoverAuthBeginIn struct {
	Source string `json:"source" jsonschema:"Discover source to connect; only alphaxiv"`
}

// DiscoverAuthBeginOut is the output for discover-auth.begin. It holds no secret.
type DiscoverAuthBeginOut struct {
	FlowID    string `json:"flowId"`
	AuthURL   string `json:"authUrl"`
	ExpiresAt int64  `json:"expiresAt" jsonschema:"Unix milliseconds when the flow expires"`
	Opened    bool   `json:"opened,omitzero" jsonschema:"True when armari opened the system browser"`
}

// DiscoverAuthWaitIn is the input for discover-auth.wait.
type DiscoverAuthWaitIn struct {
	FlowID string `json:"flowId" jsonschema:"Flow id returned by discover-auth.begin"`
}

// DiscoverAuthWaitOut is the output for discover-auth.wait.
type DiscoverAuthWaitOut struct {
	State  string `json:"state" jsonschema:"connected, cancelled, expired or error"`
	Reason string `json:"reason,omitzero" jsonschema:"Short machine-readable cause when state is error"`
}

// DiscoverAuthDisconnectIn is the input for discover-auth.disconnect.
type DiscoverAuthDisconnectIn struct {
	Source string `json:"source" jsonschema:"Discover source to disconnect; only alphaxiv"`
}

// DiscoverAuthDisconnectOut is the output for discover-auth.disconnect.
type DiscoverAuthDisconnectOut struct {
	Revoked    bool `json:"revoked" jsonschema:"False when the server did not confirm revocation; the account is still disconnected on this device"`
	APIKeyKept bool `json:"apiKeyKept,omitzero"`
}

// overlayAlphaXivSource adds the account state to the alphaXiv entry of
// discover.list. The source can be selected only while the account is
// connected; otherwise it stays disabled with a connect prompt. A backend that
// does not list alphaXiv gets an entry appended.
func overlayAlphaXivSource(items []DiscoverSourceInfo, st AlphaXivStatus) []DiscoverSourceInfo {
	idx := -1
	for i := range items {
		if items[i].Name == DiscoverAlphaXivSource {
			idx = i
		}
	}
	if idx < 0 {
		items = append(items, DiscoverSourceInfo{
			Name:           DiscoverAlphaXivSource,
			Description:    "alphaXiv paper search over your alphaXiv account (uses your alphaXiv assistant quota)",
			EndpointOrigin: "https://api.alphaxiv.org",
		})
		idx = len(items) - 1
	}
	it := &items[idx]
	it.HasAPIKey = st.HasAPIKey
	it.HasOAuth = st.HasOAuth
	it.Auth = st.Auth
	it.AuthMethod = st.Method
	it.CanConnect = st.CanConnect
	it.QuotaNote = "discoverAlphaxivQuotaNote"
	if st.Auth != DiscoverAuthConnected {
		it.Enabled = false
		it.DisabledReason = "alphaXiv account is not connected"
	}
	return items
}

func registerDiscoverAuth(r *op.Registry, deps DiscoverDeps) error {
	surfaces := op.Surfaces{Desktop: op.On(), CLI: op.On(), MCP: op.Off(op.ReasonInteractive), HTTP: op.LocalOnly()}

	if err := op.Register(r, op.Spec{
		Name:           "discover-auth.begin",
		Description:    "Start connecting an alphaXiv account: returns the browser authorization URL (and opens the browser when the caller can).",
		Surfaces:       surfaces,
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in DiscoverAuthBeginIn) (DiscoverAuthBeginOut, error) {
		auth, err := alphaXivAuthFor(deps, caller, in.Source)
		if err != nil {
			return DiscoverAuthBeginOut{}, err
		}
		b, err := auth.Begin(ctx)
		if err != nil {
			return DiscoverAuthBeginOut{}, err
		}
		out := DiscoverAuthBeginOut{FlowID: b.FlowID, AuthURL: b.AuthURL, ExpiresAt: b.ExpiresAt.UnixMilli()}
		// Open the browser the way the Scholar entry does; a headless host or a
		// failure just leaves the URL for the caller to open.
		if deps.Shell != nil && (caller.Host.Dialogs || caller.Transport == op.TransportCLI) {
			out.Opened = deps.Shell.OpenExternal(ctx, b.AuthURL) == nil
		}
		return out, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "discover-auth.wait",
		Description:    "Wait (up to 5 minutes) for the browser authorization started by discover-auth.begin to finish.",
		Surfaces:       surfaces,
		Effect:         op.EffectNetwork,
		RequiredScopes: []op.AuthScope{op.ScopeWrite, op.ScopeOnline},
	}, func(ctx context.Context, caller op.Caller, in DiscoverAuthWaitIn) (DiscoverAuthWaitOut, error) {
		auth, err := alphaXivAuthFor(deps, caller, DiscoverAlphaXivSource)
		if err != nil {
			return DiscoverAuthWaitOut{}, err
		}
		if strings.TrimSpace(in.FlowID) == "" {
			return DiscoverAuthWaitOut{}, errs.New(errs.CodeInvalidArgument, "flowId is required")
		}
		w, err := auth.Wait(ctx, strings.TrimSpace(in.FlowID))
		if err != nil {
			return DiscoverAuthWaitOut{}, err
		}
		return DiscoverAuthWaitOut{State: w.State, Reason: w.Reason}, nil
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "discover-auth.disconnect",
		Description:    "Disconnect the alphaXiv account on this device and, best effort, revoke its tokens at alphaXiv.",
		Surfaces:       surfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
	}, func(ctx context.Context, caller op.Caller, in DiscoverAuthDisconnectIn) (DiscoverAuthDisconnectOut, error) {
		auth, err := alphaXivAuthFor(deps, caller, in.Source)
		if err != nil {
			return DiscoverAuthDisconnectOut{}, err
		}
		d, err := auth.Disconnect(ctx)
		if err != nil {
			return DiscoverAuthDisconnectOut{}, err
		}
		return DiscoverAuthDisconnectOut{Revoked: d.Revoked, APIKeyKept: d.APIKeyKept}, nil
	})
}

// alphaXivAuthFor checks the caller and source of a discover-auth op.
func alphaXivAuthFor(deps DiscoverDeps, caller op.Caller, source string) (AlphaXivAuth, error) {
	if caller.IsRemote() {
		return nil, errs.New(errs.CodePolicyDenied, "connecting an account is only allowed from this device")
	}
	if !strings.EqualFold(strings.TrimSpace(source), DiscoverAlphaXivSource) {
		return nil, errs.New(errs.CodeInvalidArgument, "source must be alphaxiv")
	}
	if deps.AlphaXiv == nil {
		return nil, errs.New(errs.CodeUnavailable, "account connection is not configured")
	}
	return deps.AlphaXiv, nil
}
