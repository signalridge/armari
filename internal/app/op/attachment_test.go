package op

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

type sampleBinaryIn struct {
	Page int `json:"page"`
}

type sampleBinaryOut struct {
	Page       int    `json:"page"`
	MIME       string `json:"mime"`
	Bytes      int    `json:"bytes"`
	attachment *Attachment
}

func (o sampleBinaryOut) OpAttachment() *Attachment {
	return o.attachment
}

func TestAttachmentCarrierBypass(t *testing.T) {
	reg := NewRegistry()
	pngStub := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3}

	if err := Register(reg, Spec{
		Name:    "sample.render",
		MCPTool: "render_sample",
		Effect:  EffectRead,
		Surfaces: Surfaces{
			CLI:     On(),
			MCP:     On(),
			HTTP:    On(),
			Desktop: Off(ReasonProtocolOnly),
		},
	}, func(_ context.Context, _ Caller, in sampleBinaryIn) (sampleBinaryOut, error) {
		return sampleBinaryOut{
			Page:       in.Page,
			MIME:       "image/png",
			Bytes:      len(pngStub),
			attachment: &Attachment{MIME: "image/png", Data: pngStub},
		}, nil
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	entry, ok := reg.Get("sample.render")
	if !ok {
		t.Fatalf("expected sample.render registered")
	}
	if !entry.HasBinaryOutput() {
		t.Fatalf("expected HasBinaryOutput() == true for AttachmentCarrier output")
	}

	caller := Caller{
		Transport: TransportMCPStdio,
		Locality:  LocalityLocal,
		Scopes:    NewScopes(ScopeRead),
	}
	res, err := reg.Invoke(context.Background(), caller, "sample.render", []byte(`{"page":2}`))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	if res.Attachment == nil {
		t.Fatalf("expected non-nil InvokeResult.Attachment")
	}
	if res.Attachment.MIME != "image/png" || !bytes.Equal(res.Attachment.Data, pngStub) {
		t.Fatalf("attachment mismatch: got MIME=%q len=%d", res.Attachment.MIME, len(res.Attachment.Data))
	}

	var meta map[string]any
	if err := json.Unmarshal(res.JSON, &meta); err != nil {
		t.Fatalf("unmarshal metadata JSON: %v", err)
	}
	if meta["page"] != float64(2) || meta["mime"] != "image/png" || meta["bytes"] != float64(len(pngStub)) {
		t.Fatalf("unexpected metadata JSON: %v", meta)
	}
	if _, hasRaw := meta["attachment"]; hasRaw {
		t.Fatalf("unexported attachment must not appear in JSON payload: %s", string(res.JSON))
	}
}
