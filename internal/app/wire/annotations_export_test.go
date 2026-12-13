package wire

import (
	"context"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/platform/secret"
)

func TestAnnotationsExportMarkdownIncludesCitationKey(t *testing.T) {
	ctx := context.Background()
	c, err := Open(ctx, nil, ContainerOptions{
		DataDir:    t.TempDir(),
		LibraryDir: t.TempDir(),
		Secrets:    secret.NewStore(secret.NewMemoryBackend()),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer c.Close(context.Background())

	samplePDF := "../../../testdata/pdf/sample_paper.pdf"
	impItem := mustImportTestFileInternal(t, ctx, c, samplePDF)
	paperID := impItem.PaperID
	attID := impItem.AttachmentID

	citeKey := "review2026test"
	title := "Review Citation Paper"
	if _, err := c.Library.UpdatePaper(ctx, paperID, library.PaperUpdate{
		Title:       &title,
		CitationKey: &citeKey,
	}); err != nil {
		t.Fatalf("UpdatePaper: %v", err)
	}

	reg, caller := newTestOpRegistryInternal(t, ctx, c)
	_ = invokeTestOpInternal[ops.AnnotationCreateIn, ops.AnnotationView](t, ctx, reg, caller, "annotation.create", ops.AnnotationCreateIn{
		AttachmentID: attID,
		Type:         "highlight",
		Text:         "key quote from paper",
		Comment:      "my note",
		Color:        "yellow",
		Page:         1,
		PageLabel:    "1",
		Rects:        []model.Rect{{72, 200, 300, 220}},
	})

	md := invokeTestOpInternal[ops.AnnotationExportIn, ops.AnnotationExportOut](t, ctx, reg, caller, "annotation.export", ops.AnnotationExportIn{
		AttachmentID: attID,
	}).Markdown
	if !strings.Contains(md, "@review2026test") {
		t.Fatalf("expected citation key @review2026test in export, got:\n%s", md)
	}
	if !strings.Contains(md, "Review Citation Paper") {
		t.Fatalf("expected paper title in export, got:\n%s", md)
	}

	_ = invokeTestOpInternal[ops.AnnotationTemplateSetIn, ops.AnnotationTemplateView](t, ctx, reg, caller, "annotation-template.set", ops.AnnotationTemplateSetIn{
		Template: "## {{title}} [{{citationKey}}]",
	})
	tpl := invokeTestOpInternal[ops.AnnotationTemplateGetIn, ops.AnnotationTemplateView](t, ctx, reg, caller, "annotation-template.get", ops.AnnotationTemplateGetIn{}).Template
	if tpl != "## {{title}} [{{citationKey}}]" {
		t.Fatalf("annotation-template.get = %q", tpl)
	}
	customMd := invokeTestOpInternal[ops.AnnotationExportIn, ops.AnnotationExportOut](t, ctx, reg, caller, "annotation.export", ops.AnnotationExportIn{
		AttachmentID: attID,
	}).Markdown
	if !strings.HasPrefix(customMd, "## Review Citation Paper [@review2026test]") {
		t.Fatalf("expected custom template header in export, got:\n%s", customMd)
	}
}
