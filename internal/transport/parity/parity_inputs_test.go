package parity_test

import (
	"path/filepath"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/platform/device"
	"github.com/signalridge/armari/internal/platform/secret"
)

func synthesizeOpInputForHarness(h *parityHarness, entry *op.Operation, samplePaperID, sampleCiteKey string) string {
	mustJSON := func(v any) string {
		b, err := op.Marshal(v)
		if err != nil {
			h.t.Fatalf("marshal parity input for %s: %v", entry.Spec.Name, err)
		}
		return string(b)
	}
	switch entry.Spec.Name {
	case "graph.get":
		return mustJSON(map[string]any{"seeds": []map[string]any{{"id": samplePaperID}}, "depth": 1})
	case "graph.neighbors":
		return mustJSON(map[string]any{"selector": map[string]any{"id": samplePaperID}})
	case "graph.paths":
		return mustJSON(map[string]any{"from": map[string]any{"id": samplePaperID}, "to": map[string]any{"id": h.seeded.Papers[1].Paper.ID}})
	case "graph.context":
		return mustJSON(map[string]any{"selector": map[string]any{"id": samplePaperID}})
	case "graph.expand":
		return mustJSON(map[string]any{"seeds": []map[string]any{{"id": samplePaperID}}, "providers": []string{"openalex"}, "dryRun": true})
	case "citation.export":
		return mustJSON(map[string]any{
			"scope":  map[string]any{"ids": []string{samplePaperID}},
			"format": "bibtex",
		})
	case "citation.format":
		return mustJSON(map[string]any{
			"scope":  map[string]any{"ids": []string{samplePaperID}},
			"style":  "apa",
			"locale": "en-US",
		})
	case "citation-style.list":
		return `{}`
	case "citation-style.add":
		return mustJSON(map[string]any{"path": filepath.Join(h.importDir, "sample.csl")})
	case "citation-style.remove":
		return mustJSON(map[string]any{"id": removableStyleID})
	case "citation.check":
		return mustJSON(map[string]any{"keys": []string{sampleCiteKey}})
	case "citation.regenerate":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}, "dryRun": true})
	case "citation-template.set":
		return mustJSON(map[string]any{"template": "{author}-{year}", "dryRun": true})
	case "locale.set":
		return mustJSON(map[string]any{"tag": "en", "dryRun": true})
	case "model.download":
		return mustJSON(map[string]any{"model": "fast", "consent": true, "dryRun": true})
	case "model.cancel":
		return mustJSON(map[string]any{"model": "fast", "dryRun": true})
	case "model.validate":
		return mustJSON(map[string]any{"model": "fast"})
	case "model.reindex":
		return mustJSON(map[string]any{"dryRun": true})
	case "llm.test":
		return `{}`
	case "privacy.get":
		return mustJSON(map[string]any{"libraryId": h.libraryID})
	case "privacy.set":
		return mustJSON(map[string]any{
			"libraryId":          h.libraryID,
			"defaultNetworkMode": "offline",
			"dryRun":             true,
		})
	case "mcp-policy.get":
		return mustJSON(map[string]any{"libraryId": h.libraryID})
	case "mcp-policy.set":
		return mustJSON(map[string]any{"libraryId": h.libraryID, "writeEnabled": true, "dryRun": true})
	case "approval.list":
		return mustJSON(map[string]any{"libraryId": h.libraryID})
	case "approval.grant":
		return mustJSON(map[string]any{
			"libraryId": h.libraryID,
			"purpose":   "llm",
			"targetUrl": "https://api.example.com",
			"dryRun":    true,
		})
	case "approval.deny":
		return mustJSON(map[string]any{
			"libraryId": h.libraryID,
			"purpose":   "metadata",
			"targetUrl": "https://api.example.com",
			"dryRun":    true,
		})
	case "approval.revoke":
		return mustJSON(map[string]any{
			"approvalId": h.approvalID,
			"dryRun":     true,
		})
	case "token.create":
		return mustJSON(map[string]any{
			"libraryId": h.libraryID,
			"label":     "parity-created",
			"scopes":    []string{device.ScopeRead},
			"ttlDays":   30,
			"dryRun":    true,
		})
	case "token.issue":
		return mustJSON(map[string]any{
			"parentTokenId": h.sampleTokenID,
			"scopes":        []string{device.ScopeRead},
			"ttlSeconds":    3600,
			"dryRun":        true,
		})
	case "token.list":
		return mustJSON(map[string]any{"libraryId": h.libraryID})
	case "token.revoke":
		return mustJSON(map[string]any{"tokenId": h.sampleTokenID, "dryRun": true})
	case "passkey.list":
		return `{}`
	case "passkey.revoke":
		return mustJSON(map[string]any{"passkeyId": h.samplePasskeyID, "dryRun": true})
	case "passkey.bootstrap":
		return mustJSON(map[string]any{"label": "parity-boot", "ttlSeconds": 600, "dryRun": true})
	case "audit.list":
		return mustJSON(map[string]any{"libraryId": h.libraryID, "limit": 10})
	case "oauth-client.list":
		return `{}`
	case "oauth-client.create":
		return mustJSON(map[string]any{
			"name":         "Parity OAuth Client",
			"redirectUris": []string{"http://localhost:8787/callback"},
			"confidential": true,
			"dryRun":       true,
		})
	case "oauth-client.revoke":
		return mustJSON(map[string]any{
			"clientId": h.sampleOAuthClientID,
			"dryRun":   true,
		})
	case "secret.get":
		return mustJSON(map[string]any{"slot": string(secret.SlotLLMAPIKey)})
	case "secret.set":
		return mustJSON(map[string]any{"slot": string(secret.SlotLLMAPIKey), "value": "test-secret", "dryRun": true})
	case "secret.delete":
		return mustJSON(map[string]any{"slot": string(secret.SlotLLMAPIKey), "dryRun": true})
	case "secret.rotate":
		return mustJSON(map[string]any{"slot": string(secret.SlotLLMAPIKey), "generate": true, "dryRun": true})
	case "setting.get":
		return mustJSON(map[string]any{"key": "ui.theme"})
	case "library.move":
		return mustJSON(map[string]any{"targetDir": h.seeded.LibraryDir})
	case "library.switch":
		return mustJSON(map[string]any{"library": h.libraryID})
	case "library.rename":
		return mustJSON(map[string]any{"library": h.libraryID, "name": "renamed-parity", "dryRun": true})
	case "library.delete":
		return mustJSON(map[string]any{"library": "parity-secondary-lib", "dryRun": true})
	case "setting.apply":
		return mustJSON(map[string]any{"changes": map[string]any{"ui.theme": "light"}, "expectedRevision": h.cfgRevision, "dryRun": true})
	case "library-setting.get":
		return `{}`
	case "library-setting.set":
		return mustJSON(map[string]any{"key": "citekey_template", "value": "{author}-{year}", "dryRun": true})
	case "scrape.apply":
		return mustJSON(map[string]any{
			"paper":  map[string]any{"id": samplePaperID},
			"source": "crossref",
			"title":  "Updated Parity Title",
			"dryRun": true,
		})
	case "scrape.site":
		return mustJSON(map[string]any{"url": h.siteURL})
	case "scrape.run":
		return mustJSON(map[string]any{"requestId": "parity-scrape-run", "scope": map[string]any{"ids": []string{samplePaperID}}})
	case "discover-auth.begin", "discover-auth.disconnect":
		return mustJSON(map[string]any{"source": "alphaxiv"})
	case "discover-auth.wait":
		return mustJSON(map[string]any{"flowId": "parity-unknown-flow"})
	case "discover.search":
		return mustJSON(map[string]any{"keywords": "parity", "limit": 2})
	case "extraction.get":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}})
	case "comparison.get":
		return mustJSON(map[string]any{"scope": map[string]any{"ids": []string{samplePaperID}}})
	case "extraction.run":
		return mustJSON(map[string]any{"requestId": "parity-extract-run", "paper": map[string]any{"id": samplePaperID}})
	case "extraction.export":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}, "format": "json"})
	case "extraction.confirm":
		return mustJSON(map[string]any{
			"requestId":     "parity-extract-confirm",
			"paper":         map[string]any{"id": samplePaperID},
			"path":          "problem",
			"schemaVersion": 1,
			"locator":       map[string]any{"attachmentId": h.sampleAttID, "page": 1, "quote": "Parity problem"},
		})
	case "extraction-edit.set":
		return mustJSON(map[string]any{"requestId": "parity-edit-set", "paper": map[string]any{"id": samplePaperID}, "path": "problem", "value": "Updated problem"})
	case "extraction-edit.add":
		return mustJSON(map[string]any{"requestId": "parity-edit-add", "paper": map[string]any{"id": samplePaperID}, "path": "findings", "value": "Finding B"})
	case "extraction-edit.remove":
		return mustJSON(map[string]any{"requestId": "parity-edit-remove", "paper": map[string]any{"id": samplePaperID}, "path": "problem"})
	case "extraction-edit.keep":
		return mustJSON(map[string]any{"requestId": "parity-edit-keep", "paper": map[string]any{"id": samplePaperID}, "path": "problem", "schemaVersion": 1})
	case "extraction-edit.discard":
		return mustJSON(map[string]any{"requestId": "parity-edit-discard", "paper": map[string]any{"id": samplePaperID}, "path": "problem"})
	case "subscription.get":
		return mustJSON(map[string]any{"id": h.sampleSubID})
	case "subscription.create":
		return mustJSON(map[string]any{"requestId": "parity-sub-create", "name": "Parity Created Feed", "kind": "rss", "feedUrl": h.siteURL + "/created.xml"})
	case "subscription.update":
		return mustJSON(map[string]any{"requestId": "parity-sub-update", "expectedRevision": 1, "id": h.sampleSubID, "name": "Parity Updated Feed"})
	case "subscription.delete":
		return mustJSON(map[string]any{"id": h.sampleSubID, "dryRun": true})
	case "subscription.refresh":
		return mustJSON(map[string]any{"requestId": "parity-sub-refresh", "id": h.sampleSubID})
	case "feed.add":
		return mustJSON(map[string]any{"entryId": h.sampleFeedEntryID, "dryRun": true})
	case "feed.update":
		return mustJSON(map[string]any{"requestId": "parity-feed-update", "ids": []string{h.sampleFeedEntryID}, "read": true})
	case "job.get", "job.wait":
		return mustJSON(map[string]any{"id": h.sampleDoneJobID})
	case "job.cancel":
		return mustJSON(map[string]any{"id": h.sampleCancelJobID})
	case "job.retry":
		return mustJSON(map[string]any{"id": h.sampleRetryJobID})
	case "index.rebuild":
		return mustJSON(map[string]any{"dryRun": true})
	case "metadata.apply":
		return mustJSON(map[string]any{
			"requestId":        "parity-meta-apply",
			"expectedRevision": 1,
			"selector":         map[string]any{"id": h.sampleMetaTargetID},
			"candidateToken":   h.sampleCandidateToken,
			"source":           "crossref",
			"candidate":        map[string]any{"title": "Parity Applied Title"},
		})
	case "attachment.open", "attachment.reveal":
		return mustJSON(map[string]any{"id": h.sampleAttID})
	case "scholar.search":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}})
	case "collection-bib.list", "collection-bib.sync":
		return mustJSON(map[string]any{"libraryId": h.libraryID})
	case "collection-bib.get":
		return mustJSON(map[string]any{"libraryId": h.libraryID, "collectionId": h.sampleColID})
	case "collection-bib.set":
		return mustJSON(map[string]any{
			"libraryId":    h.libraryID,
			"collectionId": h.sampleColID,
			"targetPath":   filepath.Join(h.importDir, "parity-col.bib"),
			"dryRun":       true,
		})
	case "collection-bib.delete":
		return mustJSON(map[string]any{
			"libraryId":    h.libraryID,
			"collectionId": h.sampleColID,
			"dryRun":       true,
		})
	case "skill.list":
		return mustJSON(map[string]any{"targetDir": filepath.Join(h.importDir, "skills")})
	case "skill.install", "skill.uninstall":
		return mustJSON(map[string]any{"targetDir": filepath.Join(h.importDir, "skills"), "dryRun": true})
	case "paper.search":
		return mustJSON(map[string]any{"query": "paper"})
	case "paper.related", "paper.outline", "scrape.search":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}})
	case "paper.get-content":
		return mustJSON(map[string]any{"paper": map[string]any{"id": samplePaperID}, "pages": "1"})
	case "paper.grep":
		return mustJSON(map[string]any{"papers": []map[string]any{{"id": samplePaperID}}, "query": "retrieval"})
	case "paper.render":
		return mustJSON(map[string]any{
			"paper":        map[string]any{"id": h.sampleAttachID},
			"attachmentId": h.sampleRealPDFAttID,
			"page":         1,
			"maxEdge":      512,
		})
	case "search.suggest":
		return mustJSON(map[string]any{"prefix": "p"})
	// Positive four-transport parity smoke cases:
	case "annotation.list":
		return mustJSON(map[string]any{"attachmentId": h.sampleAttID})
	case "annotation.get", "annotation.export":
		if entry.Spec.Name == "annotation.export" {
			return mustJSON(map[string]any{"attachmentId": h.sampleAttID})
		}
		return mustJSON(map[string]any{"id": h.sampleAnnID})
	case "annotation.create":
		return mustJSON(map[string]any{"requestId": "parity-ann-create", "attachmentId": h.sampleAttID, "type": "highlight", "page": 1, "text": "Parity annotation"})
	case "annotation.update":
		return mustJSON(map[string]any{"requestId": "parity-ann-update", "expectedRevision": 1, "id": h.sampleAnnID, "comment": "Updated comment"})
	case "annotation.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleAnnID})
	case "annotation.import-pdf":
		return mustJSON(map[string]any{"dryRun": true, "attachmentId": h.sampleRealPDFAttID})
	case "annotation.export-pdf":
		return mustJSON(map[string]any{"dryRun": true, "attachmentId": h.sampleRealPDFAttID, "destPath": filepath.Join(h.importDir, "parity-annotated.pdf")})
	case "attachment.get":
		return mustJSON(map[string]any{"id": h.sampleAttID})
	case "attachment.check":
		return mustJSON(map[string]any{"requestId": "parity-att-check", "id": h.sampleAttID})
	case "attachment.convert":
		return mustJSON(map[string]any{"requestId": "parity-att-convert", "id": h.sampleLinkedAttID})
	case "attachment.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleAttID})
	case "attachment.download":
		return mustJSON(map[string]any{"id": h.sampleAttID})
	case "attachment.import":
		return mustJSON(map[string]any{
			"requestId": "parity-att-import",
			"selector":  map[string]any{"id": h.sampleAttachID},
			"path":      filepath.Join(h.importDir, "sample.pdf"),
			"role":      "other",
			"linkMode":  "linked",
		})
	case "attachment.relink":
		return mustJSON(map[string]any{
			"requestId": "parity-att-relink",
			"id":        h.sampleRelinkAttID,
			"path":      filepath.Join(h.importDir, "relink_target.pdf"),
		})
	case "attachment.parse":
		// A linked PDF without a text layer analysis: attachment.parse only takes scanned PDFs.
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleLinkedAttID})
	case "attachment.rename":
		return mustJSON(map[string]any{"requestId": "parity-att-rename", "id": h.sampleAttID, "template": "{citekey}"})
	case "attachment.resolve-link":
		return mustJSON(map[string]any{"url": "armari://open?attachment_id=" + h.sampleAttID})
	case "collection.get":
		return mustJSON(map[string]any{"id": h.sampleColID})
	case "collection.create":
		return mustJSON(map[string]any{"requestId": "parity-col-create", "name": "Parity Created Collection"})
	case "collection.update":
		return mustJSON(map[string]any{"requestId": "parity-col-update", "expectedRevision": 1, "id": h.sampleColID, "name": "Parity Col Updated"})
	case "collection.move":
		return mustJSON(map[string]any{"expectedRevision": 1, "id": h.seeded.Collections[1].ID, "parentId": h.sampleColID})
	case "collection.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleColID})
	case "collection.add", "collection.remove":
		return mustJSON(map[string]any{"dryRun": true, "collectionId": h.sampleColID, "scope": map[string]any{"ids": []string{samplePaperID}}})
	case "import.bibliography":
		return mustJSON(map[string]any{"requestId": "parity-import-bib", "path": filepath.Join(h.importDir, "sample.bib")})
	case "import.file":
		return mustJSON(map[string]any{"requestId": "parity-import-file", "paths": []string{filepath.Join(h.importDir, "sample.pdf")}, "linkMode": "managed"})
	case "import.identifier":
		return mustJSON(map[string]any{"requestId": "parity-import-ident", "identifier": "10.1000/parity-new-doi"})
	case "import.text":
		return mustJSON(map[string]any{"requestId": "parity-import-text", "text": "@article{paritytxt2025, title={Parity Text Paper}, author={Lee, A.}, year={2025}}"})
	case "import.zotero":
		return mustJSON(map[string]any{"dryRun": true, "path": filepath.Join(h.importDir, "sample_zotero.csv")})
	case "note.get":
		return mustJSON(map[string]any{"id": h.sampleNoteID})
	case "note.create":
		return mustJSON(map[string]any{"requestId": "parity-note-create", "selector": map[string]any{"id": h.sampleAttachID}, "bodyMd": "Parity note"})
	case "note.update":
		return mustJSON(map[string]any{"requestId": "parity-note-update", "expectedRevision": 1, "id": h.sampleNoteID, "bodyMd": "Updated parity note"})
	case "note.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleNoteID})
	case "note.from-attachment":
		return mustJSON(map[string]any{"requestId": "parity-note-from-att", "attachmentId": h.sampleMDAttID})
	case "paper.confirm":
		return mustJSON(map[string]any{"requestId": "parity-paper-confirm", "selector": map[string]any{"id": h.sampleConfirmID}})
	case "paper.create":
		return mustJSON(map[string]any{"requestId": "parity-paper-create", "title": "Parity Created Paper"})
	case "paper.update":
		return mustJSON(map[string]any{"requestId": "parity-paper-update", "expectedRevision": 1, "selector": map[string]any{"id": h.sampleUpdateID}, "title": "Updated Parity Paper"})
	case "paper.duplicates":
		return mustJSON(map[string]any{"selector": map[string]any{"id": samplePaperID}})
	case "paper.merge":
		return mustJSON(map[string]any{"dryRun": true, "keepId": samplePaperID, "sourceId": h.seeded.Papers[1].Paper.ID})
	case "paper.purge":
		return mustJSON(map[string]any{"dryRun": true, "selector": map[string]any{"id": h.sampleTrashID}})
	case "paper.restore":
		return mustJSON(map[string]any{"dryRun": true, "selector": map[string]any{"id": h.sampleTrashID}})
	case "reference.rematch":
		return mustJSON(map[string]any{"requestId": "parity-ref-rematch"})
	case "smart-filter.get":
		return mustJSON(map[string]any{"id": h.sampleSmartFiltID})
	case "smart-filter.create":
		return mustJSON(map[string]any{"requestId": "parity-sf-create", "name": "Parity Created SF", "query": "tag:ml"})
	case "smart-filter.update":
		return mustJSON(map[string]any{"requestId": "parity-sf-update", "expectedRevision": 1, "id": h.sampleSmartFiltID, "query": "tag:ml"})
	case "smart-filter.move":
		return mustJSON(map[string]any{"dryRun": true, "expectedRevision": 1, "id": h.sampleSmartFiltID})
	case "smart-filter.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleSmartFiltID})
	case "tag.get":
		return mustJSON(map[string]any{"id": h.sampleTagID})
	case "tag.create":
		return mustJSON(map[string]any{"requestId": "parity-tag-create", "name": "parity-created-tag"})
	case "tag.update":
		return mustJSON(map[string]any{"requestId": "parity-tag-update", "expectedRevision": 1, "id": h.sampleTagID, "color": "#112233"})
	case "tag.delete":
		return mustJSON(map[string]any{"dryRun": true, "id": h.sampleTagID})
	case "tag.apply":
		return mustJSON(map[string]any{"dryRun": true, "scope": map[string]any{"ids": []string{samplePaperID}}, "add": []string{"parity-applied"}})
	case "tag.set":
		return mustJSON(map[string]any{"dryRun": true, "selector": map[string]any{"id": samplePaperID}, "tags": []string{"ml"}})
	}
	if input, ok := syncParityOpInput(h, entry.Spec.Name, mustJSON); ok {
		return input
	}
	return synthesizeOpInput(entry, samplePaperID)
}
