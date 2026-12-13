package ops

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/platform/event"
	"github.com/signalridge/armari/internal/platform/secret"
	"github.com/signalridge/armari/internal/platform/store"
)

// SecretBackend abstracts write-only secret storage and slot status checks.
type SecretBackend interface {
	BackendName() string
	Set(ctx context.Context, slot, value string) error
	Delete(ctx context.Context, slot string) error
	Status(ctx context.Context, slot string) (secret.SlotStatus, error)
	Statuses(ctx context.Context, slots []string) ([]secret.SlotStatus, error)
}

// SecretDeps holds dependencies for secret.* operations.
type SecretDeps struct {
	Secrets     SecretBackend
	DB          *store.DB
	Receipts    op.ReceiptStore
	Bus         *event.Bus
	OnChanged   func(context.Context, string)
	memReceipts *memReceiptStore
}

// SecretListIn is the input for secret.list.
type SecretListIn struct {
	Slots []string `json:"slots,omitzero" jsonschema:"Optional list of secret slot names to query"`
}

// SecretListOut is the output for secret.list (never includes plaintext values).
type SecretListOut struct {
	Backend string              `json:"backend"`
	Items   []secret.SlotStatus `json:"items"`
}

// SecretGetIn is the input for secret.get.
type SecretGetIn struct {
	Slot string `json:"slot" jsonschema:"Credential slot name"`
}

// SecretSetIn is the input for secret.set.
type SecretSetIn struct {
	IdempotentMeta
	Slot  string `json:"slot" jsonschema:"Credential slot name"`
	Value string `json:"value" jsonschema:"Secret plaintext value (write-only, never echoed back)"`
}

// SecretSetOut is returned by secret.set and secret.rotate.
// Plaintext values are never persisted in receipts; Token is only returned once
// to the initial local caller when rotating mcp_http_token.
type SecretSetOut struct {
	Slot    string             `json:"slot"`
	Backend string             `json:"backend"`
	Status  secret.StatusState `json:"status"`
	Token   string             `json:"token,omitzero"`
	DryRun  bool               `json:"dryRun,omitzero"`
}

// SecretDeleteIn is the input for secret.delete.
type SecretDeleteIn struct {
	IdempotentMeta
	Slot string `json:"slot" jsonschema:"Credential slot name to remove"`
}

// SecretDeleteOut is returned by secret.delete.
type SecretDeleteOut struct {
	Slot    string `json:"slot"`
	Deleted bool   `json:"deleted"`
	DryRun  bool   `json:"dryRun,omitzero"`
}

// SecretRotateIn is the input for secret.rotate.
type SecretRotateIn struct {
	IdempotentMeta
	Slot     string `json:"slot" jsonschema:"Credential slot name"`
	Value    string `json:"value,omitzero" jsonschema:"Replacement secret value (optional when generate=true)"`
	Generate bool   `json:"generate,omitzero" jsonschema:"Generate a new cryptographically random token in the slot"`
}

// RegisterSecret registers write-only secret.* operations on r.
func RegisterSecret(r *op.Registry, deps SecretDeps) error {
	if deps.memReceipts == nil {
		deps.memReceipts = newMemReceiptStore()
	}
	secSurfaces := op.Surfaces{
		Desktop: op.On(),
		CLI:     op.On(),
		MCP:     op.Off(op.ReasonSecurity),
		HTTP:    op.LocalOnly(),
	}

	if err := op.Register(r, op.Spec{
		Name:           "secret.list",
		Description:    "Inspect status of configured secret slots without returning plaintext values.",
		Surfaces:       secSurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, in SecretListIn) (SecretListOut, error) {
		if deps.Secrets == nil {
			return SecretListOut{}, errs.New(errs.CodeUnavailable, "secret service is not configured")
		}
		slots := in.Slots
		if len(slots) == 0 {
			slots = secret.KnownSlots()
		}
		items, err := deps.Secrets.Statuses(ctx, slots)
		if err != nil {
			return SecretListOut{}, mapSecretErr(err)
		}
		if items == nil {
			items = []secret.SlotStatus{}
		}
		return SecretListOut{
			Backend: deps.Secrets.BackendName(),
			Items:   items,
		}, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "secret.get",
		Description:    "Check whether a single secret slot is configured without returning its value.",
		Surfaces:       secSurfaces,
		Effect:         op.EffectRead,
		RequiredScopes: []op.AuthScope{op.ScopeRead},
	}, func(ctx context.Context, _ op.Caller, in SecretGetIn) (secret.SlotStatus, error) {
		if deps.Secrets == nil {
			return secret.SlotStatus{}, errs.New(errs.CodeUnavailable, "secret service is not configured")
		}
		slot := strings.TrimSpace(in.Slot)
		if slot == "" {
			return secret.SlotStatus{}, errs.New(errs.CodeInvalidArgument, "slot is required")
		}
		st, err := deps.Secrets.Status(ctx, slot)
		if err != nil {
			return secret.SlotStatus{}, mapSecretErr(err)
		}
		return st, nil
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "secret.set",
		Description:    "Write a secret value to a slot in the OS keychain or configured secret store.",
		Surfaces:       secSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
	}, func(ctx context.Context, caller op.Caller, in SecretSetIn) (SecretSetOut, error) {
		return handleSecretSetOrRotate(ctx, deps, caller, "secret.set", in.IdempotentMeta, in.Slot, in.Value, false, in.DryRun)
	}); err != nil {
		return err
	}

	if err := op.Register(r, op.Spec{
		Name:           "secret.delete",
		Description:    "Delete a secret from a slot.",
		Surfaces:       secSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in SecretDeleteIn) (SecretDeleteOut, error) {
		return handleSecretDelete(ctx, deps, caller, in)
	}); err != nil {
		return err
	}

	return op.Register(r, op.Spec{
		Name:           "secret.rotate",
		Description:    "Rotate a secret slot with a supplied or generated token without echoing stored credentials.",
		Surfaces:       secSurfaces,
		Effect:         op.EffectWrite,
		RequiredScopes: []op.AuthScope{op.ScopeWrite},
		DryRun:         true,
		Destructive:    true,
	}, func(ctx context.Context, caller op.Caller, in SecretRotateIn) (SecretSetOut, error) {
		return handleSecretSetOrRotate(ctx, deps, caller, "secret.rotate", in.IdempotentMeta, in.Slot, in.Value, in.Generate, in.DryRun)
	})
}

func handleSecretDelete(ctx context.Context, deps SecretDeps, caller op.Caller, in SecretDeleteIn) (SecretDeleteOut, error) {
	if deps.Secrets == nil {
		return SecretDeleteOut{}, errs.New(errs.CodeUnavailable, "secret service is not configured")
	}
	norm, err := secret.NormalizeSlot(in.Slot)
	if err != nil {
		return SecretDeleteOut{}, mapSecretErr(err)
	}
	if in.DryRun {
		return SecretDeleteOut{Slot: norm, Deleted: false, DryRun: true}, nil
	}
	inputHash, err := hashOpInput(struct{ Slot string }{norm})
	if err != nil {
		return SecretDeleteOut{}, err
	}
	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, "secret.delete", in.IdempotentMeta),
		inputHash,
		func() (SecretDeleteOut, SecretDeleteOut, error) {
			if err := deps.Secrets.Delete(ctx, norm); err != nil {
				return SecretDeleteOut{}, SecretDeleteOut{}, mapSecretErr(err)
			}
			out := SecretDeleteOut{Slot: norm, Deleted: true}
			return out, out, nil
		},
	)
	if err == nil && !replayed {
		if deps.OnChanged != nil {
			deps.OnChanged(ctx, norm)
		}
		emitDomainEvent(deps.Bus, event.DomainConfig)
	}
	return out, err
}

func handleSecretSetOrRotate(
	ctx context.Context,
	deps SecretDeps,
	caller op.Caller,
	opName string,
	meta IdempotentMeta,
	rawSlot, suppliedVal string,
	generate, dryRun bool,
) (SecretSetOut, error) {
	if deps.Secrets == nil {
		return SecretSetOut{}, errs.New(errs.CodeUnavailable, "secret service is not configured")
	}
	norm, err := secret.NormalizeSlot(rawSlot)
	if err != nil {
		return SecretSetOut{}, mapSecretErr(err)
	}
	if !generate && strings.TrimSpace(suppliedVal) == "" {
		return SecretSetOut{}, errs.New(errs.CodeInvalidArgument, "secret value cannot be empty")
	}
	if dryRun {
		return SecretSetOut{
			Slot:    norm,
			Backend: deps.Secrets.BackendName(),
			Status:  secret.StatusConfigured,
			DryRun:  true,
		}, nil
	}

	inputHash, err := hashOpInput(struct {
		Slot     string
		Generate bool
		HasValue bool
	}{norm, generate, strings.TrimSpace(suppliedVal) != ""})
	if err != nil {
		return SecretSetOut{}, err
	}

	out, replayed, err := runExternalIdempotent(
		ctx,
		deps.DB,
		deps.Receipts,
		deps.memReceipts,
		newIdempotentReceiptKey(caller, opName, meta),
		inputHash,
		func() (SecretSetOut, SecretSetOut, error) {
			val := suppliedVal
			if generate {
				var b [32]byte
				if _, err := rand.Read(b[:]); err != nil {
					return SecretSetOut{}, SecretSetOut{}, errs.Wrap(errs.CodeInternal, "generate random secret token", err)
				}
				val = base64.RawURLEncoding.EncodeToString(b[:])
			}
			if err := deps.Secrets.Set(ctx, norm, val); err != nil {
				return SecretSetOut{}, SecretSetOut{}, mapSecretErr(err)
			}
			st, err := deps.Secrets.Status(ctx, norm)
			if err != nil {
				return SecretSetOut{}, SecretSetOut{}, mapSecretErr(err)
			}
			sanitized := SecretSetOut{
				Slot:    st.Slot,
				Backend: st.Backend,
				Status:  st.Status,
			}
			resp := sanitized
			if opName == "secret.rotate" && norm == secret.SlotMCPHTTPToken && !caller.IsRemote() {
				resp.Token = val
			}
			// Persist sanitized receipt (Token: "" - never stored in SQLite/memory receipts).
			return resp, sanitized, nil
		},
	)
	if err == nil && !replayed {
		if deps.OnChanged != nil {
			deps.OnChanged(ctx, norm)
		}
		emitDomainEvent(deps.Bus, event.DomainConfig)
	}
	return out, err
}

func mapSecretErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, secret.ErrInvalidSlot), errors.Is(err, secret.ErrInvalidValue), errors.Is(err, secret.ErrInvalidRef):
		return errs.Wrap(errs.CodeInvalidArgument, err.Error(), err)
	case errors.Is(err, secret.ErrNotFound):
		return errs.Wrap(errs.CodeNotFound, err.Error(), err)
	case errors.Is(err, secret.ErrLocked), errors.Is(err, secret.ErrUnavailable):
		return errs.Wrap(errs.CodeUnavailable, err.Error(), err)
	case errors.Is(err, secret.ErrReadOnly):
		return errs.Wrap(errs.CodePolicyDenied, err.Error(), err)
	default:
		return errs.Wrap(errs.CodeInternal, err.Error(), err)
	}
}
