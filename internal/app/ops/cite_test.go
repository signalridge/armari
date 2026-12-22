package ops_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/signalridge/armari/internal/app/op"
	"github.com/signalridge/armari/internal/app/ops"
	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/platform/errs"
	"github.com/signalridge/armari/internal/testkit"
)

func newCiteTestRegistry(t *testing.T, seeded *testkit.SeededLibrary) *op.Registry {
	t.Helper()
	reg := op.NewRegistry()
	if err := ops.RegisterCite(reg, ops.CiteDeps{
		CommonDeps: ops.CommonDeps{DB: seeded.DB},
	}); err != nil {
		t.Fatalf("RegisterCite: %v", err)
	}
	return reg
}

func TestCiteOps(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := newCiteTestRegistry(t, seeded)
	ctx := context.Background()

	owner := localOwnerCaller()
	remote := remoteReadCaller()

	pubPaper := seeded.Papers[0].Paper
	privPaper := seeded.Papers[1].Paper

	// 1. citation.export (bibtex & csl-json) respects visibility.
	res, err := reg.Invoke(ctx, remote, "citation.export", mustMarshal(t, ops.CitationExportIn{
		Scope:  op.Scope{All: true},
		Format: "bibtex",
	}))
	if err != nil {
		t.Fatalf("citation.export remote: %v", err)
	}
	var expOut ops.CitationExportOut
	if err := json.Unmarshal(res.JSON, &expOut); err != nil {
		t.Fatalf("unmarshal CitationExportOut: %v", err)
	}
	if expOut.Count != 1 || len(expOut.PaperIDs) != 1 || expOut.PaperIDs[0] != pubPaper.ID || !strings.Contains(expOut.Text, "Synthetic Study 001") {
		t.Fatalf("unexpected remote citation export: %+v", expOut)
	}

	// Owner sees both public and private papers in RIS export.
	res, err = reg.Invoke(ctx, owner, "citation.export", mustMarshal(t, ops.CitationExportIn{
		Scope:  op.Scope{All: true},
		Format: "ris",
	}))
	if err != nil {
		t.Fatalf("citation.export owner ris: %v", err)
	}
	var expOwner ops.CitationExportOut
	if err := json.Unmarshal(res.JSON, &expOwner); err != nil {
		t.Fatalf("unmarshal owner CitationExportOut: %v", err)
	}
	if expOwner.Count != 2 || !strings.Contains(expOwner.Text, "TY  -") {
		t.Fatalf("unexpected owner ris export: %+v", expOwner)
	}

	// 2. citation.export csl-json preserves extra metadata subtype (webpage).
	if _, err := seeded.DB.Writer().ExecContext(ctx, `UPDATE papers SET type = 'other', extra = '{"bib_type":"webpage"}' WHERE id = ?`, pubPaper.ID); err != nil {
		t.Fatalf("set extra webpage: %v", err)
	}
	resCSL, err := reg.Invoke(ctx, remote, "citation.export", mustMarshal(t, ops.CitationExportIn{
		Scope:  op.Scope{IDs: []string{pubPaper.ID}},
		Format: "csl-json",
	}))
	if err != nil {
		t.Fatalf("citation.export csl-json: %v", err)
	}
	var cslOut ops.CitationExportOut
	if err := json.Unmarshal(resCSL.JSON, &cslOut); err != nil {
		t.Fatalf("unmarshal csl CitationExportOut: %v", err)
	}
	if !strings.Contains(cslOut.Text, `"webpage"`) {
		t.Fatalf("expected webpage CSL type preserved from papers.extra, got: %s", cslOut.Text)
	}

	// 3. citation.check hides private key from remote caller (marks missing).
	draft := `As shown in \cite{` + pubPaper.CitationKey + `,` + privPaper.CitationKey + `,nonexistentKey}.`
	res, err = reg.Invoke(ctx, remote, "citation.check", mustMarshal(t, ops.CitationCheckIn{
		Text: draft,
	}))
	if err != nil {
		t.Fatalf("citation.check remote: %v", err)
	}
	var chkRemote ops.CitationCheckOut
	if err := json.Unmarshal(res.JSON, &chkRemote); err != nil {
		t.Fatalf("unmarshal CitationCheckOut: %v", err)
	}
	if chkRemote.TotalKeys != 3 || chkRemote.FoundCount != 1 || len(chkRemote.MissingKeys) != 2 {
		t.Fatalf("unexpected remote citation.check: %+v", chkRemote)
	}

	// Owner sees private key as found.
	res, err = reg.Invoke(ctx, owner, "citation.check", mustMarshal(t, ops.CitationCheckIn{
		Keys: []string{pubPaper.CitationKey, privPaper.CitationKey},
	}))
	if err != nil {
		t.Fatalf("citation.check owner: %v", err)
	}
	var chkOwner ops.CitationCheckOut
	if err := json.Unmarshal(res.JSON, &chkOwner); err != nil {
		t.Fatalf("unmarshal owner CitationCheckOut: %v", err)
	}
	if chkOwner.FoundCount != 2 {
		t.Fatalf("expected owner to find 2 keys, got %+v", chkOwner)
	}

	// citation.check uses the domain parser: optional \cite arguments work, emails are not cites.
	res, err = reg.Invoke(ctx, owner, "citation.check", mustMarshal(t, ops.CitationCheckIn{
		Text: `See \cite[p. 42]{` + pubPaper.CitationKey + `}; mail me@example.com.`,
	}))
	if err != nil {
		t.Fatalf("citation.check optional arg: %v", err)
	}
	var chkParse ops.CitationCheckOut
	if err := json.Unmarshal(res.JSON, &chkParse); err != nil {
		t.Fatalf("unmarshal parse CitationCheckOut: %v", err)
	}
	if chkParse.TotalKeys != 1 || chkParse.FoundCount != 1 {
		t.Fatalf("expected one found key (no email cite), got %+v", chkParse)
	}

	// 4. citation-template.get / set
	res, err = reg.Invoke(ctx, owner, "citation-template.set", mustMarshal(t, ops.CitationTemplateSetIn{
		WriteMeta: op.WriteMeta{RequestID: "tmpl-1"},
		Template:  "{author}-{year}",
	}))
	if err != nil {
		t.Fatalf("citation-template.set: %v", err)
	}
	res, err = reg.Invoke(ctx, owner, "citation-template.get", mustMarshal(t, ops.CitationTemplateGetIn{}))
	if err != nil {
		t.Fatalf("citation-template.get: %v", err)
	}
	var tmplOut ops.CitationTemplateView
	if err := json.Unmarshal(res.JSON, &tmplOut); err != nil {
		t.Fatalf("unmarshal CitationTemplateView: %v", err)
	}
	if tmplOut.Template != "{author}-{year}" || tmplOut.IsDefault {
		t.Fatalf("unexpected template view: %+v", tmplOut)
	}

	// 5. citation.regenerate dryRun + idempotency + stale revision check
	res, err = reg.Invoke(ctx, owner, "citation.regenerate", mustMarshal(t, ops.CitationRegenerateIn{
		WriteMeta: op.WriteMeta{DryRun: true},
		Paper:     op.Selector{ID: pubPaper.ID},
	}))
	if err != nil || !res.DryRun {
		t.Fatalf("citation.regenerate dryRun: res=%+v err=%v", res, err)
	}

	var rev int64
	if err := seeded.DB.Reader().QueryRowContext(ctx, `SELECT revision FROM papers WHERE id = ?`, pubPaper.ID).Scan(&rev); err != nil {
		t.Fatalf("read initial revision: %v", err)
	}
	res, err = reg.Invoke(ctx, owner, "citation.regenerate", mustMarshal(t, ops.CitationRegenerateIn{
		WriteMeta: op.WriteMeta{RequestID: "regen-1", ExpectedRevision: &rev},
		Paper:     op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("citation.regenerate commit: %v", err)
	}
	var regenOut1 ops.CitationRegenerateOut
	if err := json.Unmarshal(res.JSON, &regenOut1); err != nil {
		t.Fatalf("unmarshal CitationRegenerateOut: %v", err)
	}
	if regenOut1.Revision != rev+1 || regenOut1.CitationKey == "" {
		t.Fatalf("unexpected regen output: %+v", regenOut1)
	}

	// Replay with same requestId returns identical result without bumping revision again.
	res, err = reg.Invoke(ctx, owner, "citation.regenerate", mustMarshal(t, ops.CitationRegenerateIn{
		WriteMeta: op.WriteMeta{RequestID: "regen-1", ExpectedRevision: &rev},
		Paper:     op.Selector{ID: pubPaper.ID},
	}))
	if err != nil {
		t.Fatalf("citation.regenerate replay: %v", err)
	}
	var regenOut2 ops.CitationRegenerateOut
	if err := json.Unmarshal(res.JSON, &regenOut2); err != nil {
		t.Fatalf("unmarshal replay CitationRegenerateOut: %v", err)
	}
	if regenOut2.Revision != regenOut1.Revision || regenOut2.CitationKey != regenOut1.CitationKey {
		t.Fatalf("expected identical replay result, got %+v vs %+v", regenOut2, regenOut1)
	}

	// Stale revision fails with CodeRevisionConflict.
	if _, err := reg.Invoke(ctx, owner, "citation.regenerate", mustMarshal(t, ops.CitationRegenerateIn{
		WriteMeta: op.WriteMeta{RequestID: "regen-2", ExpectedRevision: &rev},
		Paper:     op.Selector{ID: pubPaper.ID},
	})); !errors.Is(err, errs.New(errs.CodeRevisionConflict, "")) {
		t.Fatalf("expected CodeRevisionConflict on stale revision, got %v", err)
	}

	// 6. citation-style.list returns all four bundled CSL styles and locales.
	resStyles, err := reg.Invoke(ctx, remote, "citation-style.list", mustMarshal(t, ops.CitationStyleListIn{}))
	if err != nil {
		t.Fatalf("citation-style.list: %v", err)
	}
	var stylesOut ops.CitationStyleListOut
	if err := json.Unmarshal(resStyles.JSON, &stylesOut); err != nil {
		t.Fatalf("unmarshal CitationStyleListOut: %v", err)
	}
	if len(stylesOut.Styles) != 4 || len(stylesOut.Locales) < 5 {
		t.Fatalf("unexpected bundled styles/locales: %+v", stylesOut)
	}

	// 7. citation.format enforces visibility (remote sees only public paper, owner sees both).
	resFmtRemote, err := reg.Invoke(ctx, remote, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope:  op.Scope{All: true},
		Style:  "apa",
		Locale: "en-US",
	}))
	if err != nil {
		t.Fatalf("citation.format remote: %v", err)
	}
	var fmtRemote ops.CitationFormatOut
	if err := json.Unmarshal(resFmtRemote.JSON, &fmtRemote); err != nil {
		t.Fatalf("unmarshal remote CitationFormatOut: %v", err)
	}
	if fmtRemote.Count != 1 || len(fmtRemote.PaperIDs) != 1 || fmtRemote.PaperIDs[0] != pubPaper.ID || fmtRemote.Style != "apa" || fmtRemote.Locale != "en-US" {
		t.Fatalf("unexpected remote citation.format: %+v", fmtRemote)
	}
	if !strings.Contains(fmtRemote.Text, "Synthetic Study 001") || !strings.Contains(fmtRemote.HTML, `class="csl-entry"`) {
		t.Fatalf("expected formatted text and HTML, got text=%q html=%q", fmtRemote.Text, fmtRemote.HTML)
	}

	// Owner formats both papers in GB/T 7714-2015 (defaults to zh-CN) and in-text mode.
	resFmtGB, err := reg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope: op.Scope{All: true},
		Style: "china-national-standard-gb-t-7714-2015-numeric",
	}))
	if err != nil {
		t.Fatalf("citation.format owner gb-t-7714-2015: %v", err)
	}
	var fmtGB ops.CitationFormatOut
	if err := json.Unmarshal(resFmtGB.JSON, &fmtGB); err != nil {
		t.Fatalf("unmarshal gb CitationFormatOut: %v", err)
	}
	if fmtGB.Count != 2 || fmtGB.Style != "gb-t-7714-2015" || fmtGB.Locale != "zh-CN" || !strings.Contains(fmtGB.Text, "[1]") || !strings.Contains(fmtGB.Text, "[2]") {
		t.Fatalf("unexpected gb-t-7714-2015 format output: %+v", fmtGB)
	}

	// In-text citation mode works through the registry for IEEE and Chicago.
	resFmtCite, err := reg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope:  op.Scope{IDs: []string{pubPaper.ID}},
		Style:  "chicago-author-date",
		Locale: "en-US",
		Mode:   "citation",
	}))
	if err != nil {
		t.Fatalf("citation.format chicago citation mode: %v", err)
	}
	var fmtCite ops.CitationFormatOut
	if err := json.Unmarshal(resFmtCite.JSON, &fmtCite); err != nil {
		t.Fatalf("unmarshal citation mode out: %v", err)
	}
	if fmtCite.Mode != "citation" || !strings.HasPrefix(fmtCite.Text, "(") || !strings.HasSuffix(fmtCite.Text, ")") {
		t.Fatalf("unexpected chicago in-text citation: %+v", fmtCite)
	}

	// Validation errors: empty scope, unknown style, unknown locale, unknown mode.
	for _, tc := range []struct {
		name string
		in   ops.CitationFormatIn
	}{
		{"empty scope", ops.CitationFormatIn{Style: "apa"}},
		{"unknown style", ops.CitationFormatIn{Scope: op.Scope{All: true}, Style: "harvard-invalid"}},
		{"unknown locale", ops.CitationFormatIn{Scope: op.Scope{All: true}, Style: "apa", Locale: "zz-ZZ"}},
		{"unknown mode", ops.CitationFormatIn{Scope: op.Scope{All: true}, Style: "apa", Mode: "footnotes"}},
	} {
		if _, err := reg.Invoke(ctx, owner, "citation.format", mustMarshal(t, tc.in)); !errors.Is(err, errs.New(errs.CodeInvalidArgument, "")) {
			t.Fatalf("citation.format %s: expected CodeInvalidArgument, got %v", tc.name, err)
		}
	}

	// caller-specified scope.ids order is preserved (even when older paper is first)
	// across both citation.format (IEEE & GB/T 7714-2015) and citation.export (BibTeX).
	// pubPaper was created BEFORE privPaper (older added_at), so requesting [pubPaper, privPaper]
	// must assign [1] to pubPaper and [2] to privPaper.
	for _, styleID := range []string{"ieee", "gb-t-7714-2015"} {
		resOrd, err := reg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
			Scope: op.Scope{IDs: []string{pubPaper.ID, privPaper.ID, pubPaper.ID}},
			Style: styleID,
		}))
		if err != nil {
			t.Fatalf("citation.format ordered %s: %v", styleID, err)
		}
		var outOrd ops.CitationFormatOut
		if err := json.Unmarshal(resOrd.JSON, &outOrd); err != nil {
			t.Fatalf("unmarshal ordered %s: %v", styleID, err)
		}
		if len(outOrd.PaperIDs) != 2 || outOrd.PaperIDs[0] != pubPaper.ID || outOrd.PaperIDs[1] != privPaper.ID {
			t.Fatalf("%s did not preserve scope.ids order: got %v, want [%s %s]", styleID, outOrd.PaperIDs, pubPaper.ID, privPaper.ID)
		}
		if !strings.Contains(outOrd.Items[0].Text, "[1]") || !strings.Contains(outOrd.Items[0].Text, "Synthetic Study 001") {
			t.Fatalf("%s item[0] should be [1] pubPaper, got %q", styleID, outOrd.Items[0].Text)
		}
		if !strings.Contains(outOrd.Items[1].Text, "[2]") || !strings.Contains(outOrd.Items[1].Text, "Synthetic Study 002") {
			t.Fatalf("%s item[1] should be [2] privPaper, got %q", styleID, outOrd.Items[1].Text)
		}
	}

	resExpOrd, err := reg.Invoke(ctx, owner, "citation.export", mustMarshal(t, ops.CitationExportIn{
		Scope:  op.Scope{IDs: []string{pubPaper.ID, privPaper.ID}},
		Format: "bibtex",
	}))
	if err != nil {
		t.Fatalf("citation.export ordered: %v", err)
	}
	var expOrd ops.CitationExportOut
	if err := json.Unmarshal(resExpOrd.JSON, &expOrd); err != nil {
		t.Fatalf("unmarshal export ordered: %v", err)
	}
	if len(expOrd.PaperIDs) != 2 || expOrd.PaperIDs[0] != pubPaper.ID || expOrd.PaperIDs[1] != privPaper.ID {
		t.Fatalf("citation.export did not preserve scope.ids order: got %v, want [%s %s]", expOrd.PaperIDs, pubPaper.ID, privPaper.ID)
	}
	if strings.Index(expOrd.Text, "Synthetic Study 001") > strings.Index(expOrd.Text, "Synthetic Study 002") {
		t.Fatalf("citation.export text out of order:\n%s", expOrd.Text)
	}

	// locators flow end-to-end through citation.format.
	resLoc, err := reg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope:  op.Scope{IDs: []string{pubPaper.ID}},
		Style:  "apa",
		Locale: "en-US",
		Mode:   "citation",
		Locators: []ops.CitationLocatorIn{
			{PaperID: pubPaper.ID, Locator: "12-15", Label: "page", Prefix: "cf. "},
		},
	}))
	if err != nil {
		t.Fatalf("citation.format locator: %v", err)
	}
	var outLoc ops.CitationFormatOut
	if err := json.Unmarshal(resLoc.JSON, &outLoc); err != nil {
		t.Fatalf("unmarshal locator out: %v", err)
	}
	if !strings.Contains(outLoc.Text, "cf. ") || !strings.Contains(outLoc.Text, "pp. 12–15") {
		t.Fatalf("citation.format locator output = %q, want 'cf. ' and 'pp. 12–15'", outLoc.Text)
	}

	// onlyDeleted exports trash papers exclusively (never active papers).
	trashPaper := seeded.Papers[2].Paper
	resTrash, err := reg.Invoke(ctx, owner, "citation.export", mustMarshal(t, ops.CitationExportIn{
		Scope:       op.Scope{All: true},
		Format:      "bibtex",
		OnlyDeleted: true,
	}))
	if err != nil {
		t.Fatalf("citation.export onlyDeleted: %v", err)
	}
	var outTrash ops.CitationExportOut
	if err := json.Unmarshal(resTrash.JSON, &outTrash); err != nil {
		t.Fatalf("unmarshal onlyDeleted: %v", err)
	}
	if outTrash.Count != 1 || len(outTrash.PaperIDs) != 1 || outTrash.PaperIDs[0] != trashPaper.ID {
		t.Fatalf("onlyDeleted export got %+v, want only trashed paper %s", outTrash, trashPaper.ID)
	}

	// RegisterAll populates deps.Cite.DB from deps.Common.DB when CiteDeps.DB is nil.
	allReg := op.NewRegistry()
	if err := ops.RegisterAll(allReg, ops.Deps{Common: ops.CommonDeps{DB: seeded.DB}}); err != nil {
		t.Fatalf("RegisterAll: %v", err)
	}
	if _, err := allReg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope: op.Scope{IDs: []string{pubPaper.ID}},
		Style: "apa",
	})); err != nil {
		t.Fatalf("citation.format via RegisterAll Common.DB fallback: %v", err)
	}

	// Swappable cite.CSLEngine boundary allows replacing the engine (e.g. citeproc-go) cleanly.
	stubReg := op.NewRegistry()
	if err := ops.RegisterCite(stubReg, ops.CiteDeps{
		CommonDeps: ops.CommonDeps{DB: seeded.DB},
		CSL:        stubCSLEngine{},
	}); err != nil {
		t.Fatalf("RegisterCite with stub CSLEngine: %v", err)
	}
	stubRes, err := stubReg.Invoke(ctx, owner, "citation.format", mustMarshal(t, ops.CitationFormatIn{
		Scope:  op.Scope{IDs: []string{pubPaper.ID}},
		Style:  "apa",
		Locale: "en-US",
	}))
	if err != nil {
		t.Fatalf("citation.format stub engine: %v", err)
	}
	var stubOut ops.CitationFormatOut
	if err := json.Unmarshal(stubRes.JSON, &stubOut); err != nil {
		t.Fatalf("unmarshal stub CitationFormatOut: %v", err)
	}
	if stubOut.Text != "stub:apa:en-US:1" {
		t.Fatalf("expected stub engine output 'stub:apa:en-US:1', got %q", stubOut.Text)
	}
}

func TestCitationExportAndFormat_DenyOnlyDeletedWithoutTrashAccess(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := newCiteTestRegistry(t, seeded)
	ctx := context.Background()

	// Soft-delete the public paper so it lives in trash.
	pubPaper := seeded.Papers[0].Paper
	if _, err := seeded.DB.Writer().ExecContext(ctx, `UPDATE papers SET deleted_at = 1700000000000 WHERE id = ?`, pubPaper.ID); err != nil {
		t.Fatalf("soft-delete paper: %v", err)
	}

	callers := map[string]op.Caller{
		"remote": remoteReadCaller(),
		"local-mcp": {
			Transport: op.TransportMCPStdio,
			Locality:  op.LocalityLocal,
			Scopes:    map[op.AuthScope]bool{op.ScopeRead: true},
		},
	}

	for name, caller := range callers {
		t.Run(name+"/export", func(t *testing.T) {
			_, err := reg.Invoke(ctx, caller, "citation.export", mustMarshal(t, ops.CitationExportIn{
				Scope:       op.Scope{All: true},
				Format:      "bibtex",
				OnlyDeleted: true,
			}))
			e, ok := errs.As(err)
			if !ok || e.Code != errs.CodePolicyDenied {
				t.Fatalf("citation.export(onlyDeleted=true) err = %v, want CodePolicyDenied", err)
			}
		})
		t.Run(name+"/format", func(t *testing.T) {
			_, err := reg.Invoke(ctx, caller, "citation.format", mustMarshal(t, ops.CitationFormatIn{
				Scope:       op.Scope{All: true},
				Style:       "apa",
				OnlyDeleted: true,
			}))
			e, ok := errs.As(err)
			if !ok || e.Code != errs.CodePolicyDenied {
				t.Fatalf("citation.format(onlyDeleted=true) err = %v, want CodePolicyDenied", err)
			}
		})
	}
}

type stubCSLEngine struct{}

func (stubCSLEngine) Format(style, locale string, items []cite.Entry, opts cite.CSLFormatOptions) (cite.CSLFormatResult, error) {
	outItems := make([]cite.CSLFormattedItem, len(items))
	for i, it := range items {
		outItems[i] = cite.CSLFormattedItem{PaperID: it.ID, CitationKey: it.CitationKey, Text: it.Title, HTML: it.Title}
	}
	return cite.CSLFormatResult{
		Style:  style,
		Locale: locale,
		Mode:   opts.Mode,
		Text:   "stub:" + style + ":" + locale + ":" + strconv.Itoa(len(items)),
		HTML:   "<span>stub</span>",
		Items:  outItems,
	}, nil
}

func TestCitationStyleAddAndRemove(t *testing.T) {
	seeded := testkit.VisibilityFixture(t)
	reg := op.NewRegistry()
	if err := ops.RegisterCite(reg, ops.CiteDeps{
		CommonDeps: ops.CommonDeps{DB: seeded.DB},
		Styles:     cite.NewUserStyles(filepath.Join(t.TempDir(), "styles")),
	}); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "journal.csl")
	if err := os.WriteFile(src, []byte(`<style xmlns="http://purl.org/net/xbiblio/csl" class="in-text" version="1.0">
		<info><title>My Journal</title><id>my-journal</id></info>
		<citation><layout><text variable="title"/></layout></citation>
		<bibliography><layout suffix="!"><text variable="title"/></layout></bibliography></style>`), 0o600); err != nil {
		t.Fatal(err)
	}
	owner := localOwnerCaller()
	if _, err := invokeOp[ops.CitationStyleView](t, reg, remoteReadCaller(), "citation-style.add", ops.CitationStyleAddIn{Path: src}); err == nil {
		t.Fatal("a remote caller added a style")
	}
	added, err := invokeOp[ops.CitationStyleView](t, reg, owner, "citation-style.add", ops.CitationStyleAddIn{Path: src})
	if err != nil || added.ID != "my-journal" || !added.UserAdded {
		t.Fatalf("citation-style.add = %+v, %v", added, err)
	}
	list, err := invokeOp[ops.CitationStyleListOut](t, reg, owner, "citation-style.list", ops.CitationStyleListIn{})
	if err != nil || len(list.Styles) != 5 || list.Styles[4].ID != "my-journal" {
		t.Fatalf("citation-style.list = %+v, %v", list.Styles, err)
	}
	out, err := invokeOp[ops.CitationFormatOut](t, reg, owner, "citation.format", ops.CitationFormatIn{Scope: op.Scope{All: true}, Style: "my-journal"})
	if err != nil || out.Style != "my-journal" || out.Count == 0 || !strings.Contains(out.Text, "!") {
		t.Fatalf("citation.format = %+v, %v", out, err)
	}
	if _, err := invokeOp[ops.CitationStyleRemoveOut](t, reg, owner, "citation-style.remove", ops.CitationStyleRemoveIn{ID: "my-journal"}); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeOp[ops.CitationStyleRemoveOut](t, reg, owner, "citation-style.remove", ops.CitationStyleRemoveIn{ID: "my-journal"}); err == nil || err.Code != errs.CodeNotFound {
		t.Fatalf("second remove: %v", err)
	}
}
