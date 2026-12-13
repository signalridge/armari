package parity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/signalridge/armari/internal/app/op"
)

func seedSyncParityRemote(t *testing.T, ctx context.Context, reg *op.Registry) string {
	t.Helper()
	caller := localOwnerProfile()
	caller.Transport = op.TransportDesktop
	res, err := reg.Invoke(ctx, caller, "sync-remote.create", []byte(`{"kind":"webdav","url":"https://dav.example.com/parity"}`))
	if err != nil {
		t.Fatalf("seed sync remote via op: %v", err)
	}
	var seeded struct {
		Remote struct {
			ID string `json:"id"`
		} `json:"remote"`
	}
	if err := json.Unmarshal(res.JSON, &seeded); err != nil || seeded.Remote.ID == "" {
		t.Fatalf("decode seeded sync remote: %s err=%v", res.JSON, err)
	}
	return seeded.Remote.ID
}

func syncParityOpInput(h *parityHarness, name string, mustJSON func(any) string) (string, bool) {
	switch name {
	case "sync.get", "sync-remote.list", "sync-conflict.list":
		return `{}`, true
	case "sync.run":
		return mustJSON(map[string]any{"requestId": "parity-sync-run", "remoteId": h.sampleSyncRemoteID}), true
	case "sync.download":
		return mustJSON(map[string]any{"remoteId": h.sampleSyncRemoteID, "collectionId": h.sampleColID}), true
	case "sync-remote.create":
		return mustJSON(map[string]any{"kind": "webdav", "url": "https://dav.example.com/new", "dryRun": true}), true
	case "sync-remote.update":
		return mustJSON(map[string]any{"id": h.sampleSyncRemoteID, "expectedRevision": 1, "enabled": true, "dryRun": true}), true
	case "sync-remote.delete":
		return mustJSON(map[string]any{"id": h.sampleSyncRemoteID, "dryRun": true}), true
	case "sync-remote.check":
		return mustJSON(map[string]any{"id": h.sampleSyncRemoteID}), true
	case "sync-conflict.resolve":
		return mustJSON(map[string]any{"id": 1, "choice": "kept", "dryRun": true}), true
	default:
		return "", false
	}
}

func synthesizeOpInput(entry *op.Operation, samplePaperID string) string {
	obj := make(map[string]any)
	if entry.Spec.DryRun {
		obj["dryRun"] = true
	}
	if entry.Spec.RequiresDesktopRevision {
		obj["expectedRevision"] = 1
	}
	sch := entry.InputSchema()
	if sch != nil && len(sch.Properties) > 0 {
		for _, reqName := range sch.Required {
			prop := sch.Properties[reqName]
			if prop == nil {
				continue
			}
			switch reqName {
			case "selector":
				obj["selector"] = map[string]any{"id": samplePaperID}
			case "scope":
				obj["scope"] = map[string]any{"ids": []string{samplePaperID}}
			case "paperId", "id":
				obj[reqName] = samplePaperID
			default:
				obj[reqName] = synthDefaultValue(prop)
			}
		}
	}
	b, err := op.Marshal(obj)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func synthDefaultValue(s *jsonschema.Schema) any {
	if s == nil {
		return "sample"
	}
	if len(s.Enum) > 0 {
		return s.Enum[0]
	}
	typ := s.Type
	if typ == "" && len(s.Types) > 0 {
		for _, t := range s.Types {
			if t != "null" {
				typ = t
				break
			}
		}
	}
	switch typ {
	case "string":
		return "sample"
	case "integer":
		if s.Minimum != nil {
			return int64(*s.Minimum)
		}
		return 1
	case "number":
		if s.Minimum != nil {
			return *s.Minimum
		}
		return 1.0
	case "boolean":
		return false
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return map[string]any{}
	}
}

type parityRoundTripFunc func(*http.Request) (*http.Response, error)

func (f parityRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
