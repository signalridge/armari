package pipeline

import (
	"github.com/signalridge/armari/internal/domain/library"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/scrape"
)

func buildIdentifyEnrichmentPatch(paper model.Paper, idRes scrape.IdentifyResult) library.EnrichmentPatch {
	idSnap := idRes
	idSnap.FirstPage = scrape.IdentifyResult{}.FirstPage
	if len(idSnap.FirstPageText) > 4000 {
		idSnap.FirstPageText = idSnap.FirstPageText[:4000]
	}
	patch := library.EnrichmentPatch{
		Extra: map[string]any{
			"identify": idSnap,
		},
	}
	if title := idRes.BestTitle(); title != "" && paper.Status == model.StatusDraft && paper.FieldSources["title"] != "user" {
		patch.Title = &title
	}
	if creators := idRes.BestCreators(); len(creators) > 0 && paper.Status == model.StatusDraft && paper.FieldSources["creators"] != "user" && (len(paper.Creators) == 0 || paper.FieldSources["creators"] == "identify") {
		patch.Creators = &creators
	}
	if year := idRes.BestYear(); year > 0 && paper.Status == model.StatusDraft && paper.FieldSources["year"] != "user" && (paper.Year == nil || paper.FieldSources["year"] == "identify") {
		patch.Year = &year
	}
	if aid, ver := idRes.ConfidentArXiv(); aid != "" && paper.Status == model.StatusDraft && paper.FieldSources[scrape.FieldArXivID] != scrape.SourceUser && (paper.ArXivID == "" || paper.FieldSources[scrape.FieldArXivID] == scrape.SourceIdentify) {
		patch.ArXivID = &aid
		if ver != "" {
			patch.Extra["arxiv_version"] = ver
		}
	}
	return patch
}
