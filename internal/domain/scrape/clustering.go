package scrape

import (
	"sort"
	"strings"

	"github.com/signalridge/armari/internal/domain/ident"
	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

type workCluster struct {
	patches    []Patch
	merged     Patch
	formalDOIs map[string]struct{}
	arxivIDs   map[string]struct{}
	pmids      map[string]struct{}
}

func newWorkCluster(p Patch) workCluster {
	c := workCluster{
		patches:    []Patch{p},
		formalDOIs: make(map[string]struct{}),
		arxivIDs:   make(map[string]struct{}),
		pmids:      make(map[string]struct{}),
	}
	fDOI, aid, pmid := patchIdentifiers(p)
	if fDOI != "" {
		c.formalDOIs[fDOI] = struct{}{}
	}
	if aid != "" {
		c.arxivIDs[aid] = struct{}{}
	}
	if pmid != "" {
		c.pmids[pmid] = struct{}{}
	}
	return c
}

func (c *workCluster) absorb(other workCluster) {
	c.patches = append(c.patches, other.patches...)
	for k := range other.formalDOIs {
		c.formalDOIs[k] = struct{}{}
	}
	for k := range other.arxivIDs {
		c.arxivIDs[k] = struct{}{}
	}
	for k := range other.pmids {
		c.pmids[k] = struct{}{}
	}
}

func clusterTitlePatches(patches []Patch, draft Draft, existing *model.Paper, cfg MergeConfig) []workCluster {
	if len(patches) == 0 {
		return nil
	}
	sorted := make([]Patch, len(patches))
	copy(sorted, patches)
	sort.SliceStable(sorted, func(i, j int) bool {
		di, ai, pi := patchIdentifiers(sorted[i])
		dj, aj, pj := patchIdentifiers(sorted[j])
		if di != dj {
			return di < dj
		}
		if ai != aj {
			return ai < aj
		}
		if pi != pj {
			return pi < pj
		}
		if sorted[i].Source != sorted[j].Source {
			return sorted[i].Source < sorted[j].Source
		}
		return sorted[i].Title < sorted[j].Title
	})

	clusters := make([]workCluster, len(sorted))
	for i, p := range sorted {
		clusters[i] = newWorkCluster(p)
	}

	// Pass 1: Merge clusters that share a strong identifier (formal DOI, arXiv ID, or PMID)
	// without introducing any identifier conflict.
	for {
		mergedAny := false
		for i := 0; i < len(clusters); i++ {
			if len(clusters[i].patches) == 0 {
				continue
			}
			for j := i + 1; j < len(clusters); j++ {
				if len(clusters[j].patches) == 0 {
					continue
				}
				if clustersShareStrongID(clusters[i], clusters[j]) && !clustersConflictOnID(clusters[i], clusters[j]) {
					clusters[i].absorb(clusters[j])
					clusters[j].patches = nil
					mergedAny = true
				}
			}
		}
		if !mergedAny {
			break
		}
	}
	clusters = compactClusters(clusters)

	// Pass 2: Merge clusters that are pairwise compatible and share the exact same
	// conflict neighborhood against all other clusters. This cleanly merges 3+
	// compatible sources (even without strong identifiers) while refusing to pick
	// sides in non-transitive cases (e.g., A~B, B~C, A!~C).
	for {
		n := len(clusters)
		if n <= 1 {
			break
		}
		compat := make([][]bool, n)
		for i := 0; i < n; i++ {
			compat[i] = make([]bool, n)
			compat[i][i] = true
		}
		for i := 0; i < n; i++ {
			for j := i + 1; j < n; j++ {
				ok := clustersCompatibleForMerge(clusters[i], clusters[j])
				compat[i][j] = ok
				compat[j][i] = ok
			}
		}

		sameNeighborhood := func(i, j int) bool {
			if !compat[i][j] {
				return false
			}
			for k := 0; k < n; k++ {
				if compat[i][k] != compat[j][k] {
					return false
				}
			}
			return true
		}

		mergedAny := false
		for i := 0; i < n; i++ {
			if len(clusters[i].patches) == 0 {
				continue
			}
			for j := i + 1; j < n; j++ {
				if len(clusters[j].patches) == 0 {
					continue
				}
				if sameNeighborhood(i, j) && clustersCompatibleForMerge(clusters[i], clusters[j]) {
					clusters[i].absorb(clusters[j])
					clusters[j].patches = nil
					mergedAny = true
				}
			}
		}
		if !mergedAny {
			break
		}
		clusters = compactClusters(clusters)
	}

	for i := range clusters {
		clusters[i].merged = MergePatches(existing, clusters[i].patches, cfg)
	}

	sort.SliceStable(clusters, func(i, j int) bool {
		return compareClusters(clusters[i], clusters[j], draft)
	})
	return clusters
}

func compactClusters(in []workCluster) []workCluster {
	out := make([]workCluster, 0, len(in))
	for _, c := range in {
		if len(c.patches) > 0 {
			out = append(out, c)
		}
	}
	return out
}

func clustersShareStrongID(a, b workCluster) bool {
	for k := range a.formalDOIs {
		if _, ok := b.formalDOIs[k]; ok {
			return true
		}
	}
	for k := range a.arxivIDs {
		if _, ok := b.arxivIDs[k]; ok {
			return true
		}
	}
	for k := range a.pmids {
		if _, ok := b.pmids[k]; ok {
			return true
		}
	}
	return false
}

func clustersConflictOnID(a, b workCluster) bool {
	if setsDisjointNonEmpty(a.formalDOIs, b.formalDOIs) {
		return true
	}
	if setsDisjointNonEmpty(a.arxivIDs, b.arxivIDs) {
		return true
	}
	if setsDisjointNonEmpty(a.pmids, b.pmids) {
		return true
	}
	return false
}

func setsDisjointNonEmpty(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	for k := range a {
		if _, ok := b[k]; ok {
			return false
		}
	}
	return true
}

func clustersCompatibleForMerge(a, b workCluster) bool {
	if clustersConflictOnID(a, b) {
		return false
	}
	for _, pa := range a.patches {
		for _, pb := range b.patches {
			if patchesConflict(pa, pb) {
				return false
			}
		}
	}
	return true
}

func patchesConflict(a, b Patch) bool {
	fa, aa, pa := patchIdentifiers(a)
	fb, ab, pb := patchIdentifiers(b)
	if fa != "" && fb != "" && fa != fb {
		return true
	}
	if aa != "" && ab != "" && aa != ab {
		return true
	}
	if pa != "" && pb != "" && pa != pb {
		return true
	}

	// If they share a strong identifier, metadata differences don't split the work.
	if (fa != "" && fa == fb) || (aa != "" && aa == ab) || (pa != "" && pa == pb) {
		return false
	}

	if !creatorsCompatible(a.Creators, b.Creators) {
		return true
	}

	if a.Year != nil && *a.Year > 0 && b.Year != nil && *b.Year > 0 {
		diff := *a.Year - *b.Year
		if diff < 0 {
			diff = -diff
		}
		aPre := a.IsPreprint || a.Type == "preprint" || a.Source == SourceArXiv
		bPre := b.IsPreprint || b.Type == "preprint" || b.Source == SourceArXiv
		if !aPre && !bPre && diff > 2 {
			return true
		}
		if (aPre || bPre) && diff > 6 {
			return true
		}
	}
	return false
}

func patchConflictsWithSet(p Patch, set []Patch, rejectedDOIs, rejectedArXiv map[string]bool) bool {
	if patchRejectedBySets(p, rejectedDOIs, rejectedArXiv) {
		return true
	}
	for _, existing := range set {
		if patchesConflict(p, existing) {
			return true
		}
	}
	return false
}

func patchRejectedBySets(p Patch, rejectedDOIs, rejectedArXiv map[string]bool) bool {
	if normDOI, ok := ident.NormalizeDOI(p.DOI); ok && rejectedDOIs[normDOI] {
		return true
	}
	_, aid, _ := patchIdentifiers(p)
	if aid != "" && rejectedArXiv[aid] {
		return true
	}
	return false
}

func existingIdentityRejected(existing *model.Paper, rejectedDOIs, rejectedArXiv map[string]bool) bool {
	if existing == nil {
		return false
	}
	if src := existing.FieldSources[FieldDOI]; src != SourceUser && src != SourceIdentify {
		if norm, ok := ident.NormalizeDOI(existing.DOI); ok && rejectedDOIs[norm] {
			return true
		}
	}
	if src := existing.FieldSources[FieldArXivID]; src != SourceUser && src != SourceIdentify {
		if aid, _, ok := ident.NormalizeArXiv(existing.ArXivID); ok && rejectedArXiv[aid] {
			return true
		}
	}
	return false
}

func existingIdentityPaper(existing *model.Paper, rejectedDOIs, rejectedArXiv map[string]bool) *model.Paper {
	if existing == nil {
		return nil
	}
	cp := *existing
	if existing.FieldSources != nil {
		cp.FieldSources = make(map[string]string, len(existing.FieldSources))
		for k, v := range existing.FieldSources {
			cp.FieldSources[k] = v
		}
	}
	if existing.Extra != nil {
		cp.Extra = make(map[string]any, len(existing.Extra))
		for k, v := range existing.Extra {
			cp.Extra[k] = v
		}
	}

	if existingIdentityRejected(&cp, rejectedDOIs, rejectedArXiv) {
		keepField := func(field string) bool {
			src := cp.FieldSources[field]
			return src == SourceUser || src == SourceIdentify
		}
		stripField := func(field string, dst *string) {
			if !keepField(field) {
				*dst = ""
				delete(cp.FieldSources, field)
			}
		}
		if cp.FieldSources[FieldType] != SourceUser {
			cp.Type = ""
			delete(cp.FieldSources, FieldType)
		}
		stripField(FieldTitle, &cp.Title)
		stripField(FieldAbstract, &cp.Abstract)
		if !keepField(FieldYear) {
			cp.Year = nil
			delete(cp.FieldSources, FieldYear)
		}
		stripField(FieldDate, &cp.Date)
		stripField(FieldVenue, &cp.Venue)
		stripField(FieldVenueShort, &cp.VenueShort)
		stripField(FieldVolume, &cp.Volume)
		stripField(FieldIssue, &cp.Issue)
		stripField(FieldPages, &cp.Pages)
		stripField(FieldPublisher, &cp.Publisher)
		stripField(FieldDOI, &cp.DOI)
		stripField(FieldArXivID, &cp.ArXivID)
		stripField(FieldPMID, &cp.PMID)
		stripField(FieldURL, &cp.URL)
		stripField(FieldLanguage, &cp.Language)
		if !keepField(FieldCreators) {
			cp.Creators = nil
			delete(cp.FieldSources, FieldCreators)
		}
		if cp.Extra != nil {
			delete(cp.Extra, model.ExtraKeyOpenAccessPDFURL)
			delete(cp.Extra, model.ExtraKeyOpenAccessEvidence)
			delete(cp.Extra, "oa_pdf_url")
			delete(cp.Extra, "arxiv_version")
			delete(cp.Extra, "dblp_key")
		}
	}

	if cp.FieldSources[FieldDOI] != SourceUser {
		norm, ok := ident.NormalizeDOI(cp.DOI)
		if cp.FieldSources[FieldDOI] == SourceIdentify || (ok && rejectedDOIs[norm]) {
			cp.DOI = ""
			delete(cp.FieldSources, FieldDOI)
		}
	}
	if cp.FieldSources[FieldArXivID] != SourceUser {
		aid, _, ok := ident.NormalizeArXiv(cp.ArXivID)
		if cp.FieldSources[FieldArXivID] == SourceIdentify || (ok && rejectedArXiv[aid]) {
			cp.ArXivID = ""
			delete(cp.FieldSources, FieldArXivID)
			delete(cp.Extra, "arxiv_version")
		}
	}
	return &cp
}

func mergeAdoptsAnyPatch(existing *model.Paper, patches []Patch) bool {
	var anchorDOI, anchorArXiv, anchorPMID string
	if existing != nil {
		anchorDOI, anchorArXiv, anchorPMID = paperIdentifiers(existing)
	}
	adopted := false
	for _, p := range patches {
		if p.Source == "" {
			continue
		}
		pDOI, pAx, pPMID := patchIdentifiers(p)
		if (anchorDOI != "" && pDOI != "" && pDOI != anchorDOI) ||
			(anchorArXiv != "" && pAx != "" && pAx != anchorArXiv) ||
			(anchorPMID != "" && pPMID != "" && pPMID != anchorPMID) {
			continue
		}
		adopted = true
		if anchorDOI == "" && pDOI != "" {
			anchorDOI = pDOI
		}
		if anchorArXiv == "" && pAx != "" {
			anchorArXiv = pAx
		}
		if anchorPMID == "" && pPMID != "" {
			anchorPMID = pPMID
		}
	}
	return adopted
}

func conflictsWithExistingIdentity(p Patch, existing *model.Paper) bool {
	if existing == nil {
		return false
	}
	fDOI, aid, pmid := patchIdentifiers(p)
	exDOI, exAx, exPMID := paperIdentifiers(existing)
	if exDOI != "" && fDOI != "" && fDOI != exDOI {
		return true
	}
	if exAx != "" && aid != "" && aid != exAx {
		return true
	}
	if exPMID != "" && pmid != "" && pmid != exPMID {
		return true
	}
	return false
}

func clusterIdentifiers(patches []Patch, rejectedDOIs, rejectedArXiv map[string]bool) (doi, arxiv string) {
	for _, p := range patches {
		fDOI, aid, _ := patchIdentifiers(p)
		if doi == "" && fDOI != "" && !rejectedDOIs[fDOI] {
			doi = fDOI
		}
		if arxiv == "" && aid != "" && !rejectedArXiv[aid] {
			arxiv = aid
		}
	}
	if doi == "" {
		for _, p := range patches {
			if normDOI, ok := ident.NormalizeDOI(p.DOI); ok && !rejectedDOIs[normDOI] {
				doi = normDOI
				break
			}
		}
	}
	return doi, arxiv
}

func conflictReasonForClusters(clusters []workCluster) string {
	formalDOIs := make(map[string]struct{})
	arxivIDs := make(map[string]struct{})
	for _, c := range clusters {
		for k := range c.formalDOIs {
			formalDOIs[k] = struct{}{}
		}
		for k := range c.arxivIDs {
			arxivIDs[k] = struct{}{}
		}
	}
	if len(formalDOIs) > 1 {
		return "ambiguous title matches with conflicting DOIs"
	}
	if len(arxivIDs) > 1 {
		return "ambiguous title matches with conflicting arXiv IDs"
	}
	return "ambiguous title matches for multiple candidate works"
}

func compareClusters(a, b workCluster, draft Draft) bool {
	aAuth := countDraftAuthorHits(a.merged.Creators, draft.Authors)
	bAuth := countDraftAuthorHits(b.merged.Creators, draft.Authors)
	if aAuth != bAuth {
		return aAuth > bAuth
	}
	aYearDist := draftYearDistance(a.merged.Year, draft.Year)
	bYearDist := draftYearDistance(b.merged.Year, draft.Year)
	if aYearDist != bYearDist {
		return aYearDist < bYearDist
	}
	if draft.Title != "" {
		sa := TitleSimilarity(a.merged.Title, draft.Title)
		sb := TitleSimilarity(b.merged.Title, draft.Title)
		if sa != sb {
			return sa > sb
		}
	}
	aFormal := len(a.formalDOIs) > 0
	bFormal := len(b.formalDOIs) > 0
	if aFormal != bFormal {
		return aFormal
	}
	if len(a.patches) != len(b.patches) {
		return len(a.patches) > len(b.patches)
	}
	return a.merged.DOI < b.merged.DOI
}

func countDraftAuthorHits(creators []model.Creator, draftAuthors []string) int {
	if len(creators) == 0 || len(draftAuthors) == 0 {
		return 0
	}
	want := make([]model.Creator, 0, len(draftAuthors))
	for _, name := range draftAuthors {
		if strings.TrimSpace(name) != "" {
			want = append(want, provider.SplitAuthorName(name, ""))
		}
	}
	hits := 0
	for _, c := range creators {
		toksC := creatorSurnameTokens(c)
		matched := false
		for _, w := range want {
			if tokenSliceOverlaps(toksC, creatorSurnameTokens(w)) {
				matched = true
				break
			}
		}
		if matched {
			hits++
		}
	}
	return hits
}

func draftYearDistance(y *int, draftYear int) int {
	if y == nil || *y <= 0 || draftYear <= 0 {
		return 9999
	}
	d := *y - draftYear
	if d < 0 {
		return -d
	}
	return d
}

func creatorsCompatibleWithSet(creators []model.Creator, set []Patch) bool {
	for _, existing := range set {
		if !creatorsCompatible(creators, existing.Creators) {
			return false
		}
	}
	return true
}

func creatorsCompatible(a, b []model.Creator) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	hasA := false
	hasB := false
	for _, cb := range b {
		if len(creatorSurnameTokens(cb)) > 0 {
			hasB = true
			break
		}
	}
	if !hasB {
		return true
	}
	for _, ca := range a {
		ta := creatorSurnameTokens(ca)
		if len(ta) == 0 {
			continue
		}
		hasA = true
		for _, cb := range b {
			if singleCreatorCompatible(ca, cb) {
				return true
			}
		}
	}
	return !hasA
}

func singleCreatorCompatible(a, b model.Creator) bool {
	sa := creatorSurnameTokens(a)
	sb := creatorSurnameTokens(b)
	if len(sa) == 0 || len(sb) == 0 || !tokenSliceOverlaps(sa, sb) {
		return false
	}
	ga := creatorGivenTokens(a)
	gb := creatorGivenTokens(b)
	if len(ga) == 0 || len(gb) == 0 {
		return true
	}
	return givenTokensCompatible(ga, gb)
}

func creatorGivenTokens(c model.Creator) []string {
	src := strings.TrimSpace(c.Given)
	if src == "" {
		return nil
	}
	norm := NormalizeTitle(src)
	if norm == "" {
		return nil
	}
	return strings.Fields(norm)
}

func givenTokensCompatible(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	ra := []rune(a[0])
	rb := []rune(b[0])
	if len(ra) == 0 || len(rb) == 0 {
		return true
	}
	if ra[0] != rb[0] {
		return false
	}
	if len(ra) == 1 || len(rb) == 1 {
		return true
	}
	return a[0] == b[0] || strings.HasPrefix(a[0], b[0]) || strings.HasPrefix(b[0], a[0])
}

func creatorSurnameTokens(c model.Creator) []string {
	var src string
	if strings.TrimSpace(c.Family) != "" {
		src = c.Family
	} else if strings.TrimSpace(c.Literal) != "" {
		src = c.Literal
	} else {
		src = c.Given
	}
	norm := NormalizeTitle(src)
	if norm == "" {
		return nil
	}
	fields := strings.Fields(norm)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if len([]rune(f)) >= 2 {
			out = append(out, f)
		}
	}
	if len(out) == 0 && norm != "" {
		out = append(out, norm)
	}
	return out
}

func tokenSliceOverlaps(a, b []string) bool {
	for _, ta := range a {
		for _, tb := range b {
			if ta == tb {
				return true
			}
		}
	}
	return false
}

func creatorMatchSeed(c model.Creator) string {
	if strings.TrimSpace(c.Family) != "" && strings.TrimSpace(c.Given) != "" {
		return strings.TrimSpace(c.Given) + " " + strings.TrimSpace(c.Family)
	}
	if strings.TrimSpace(c.Family) != "" {
		return strings.TrimSpace(c.Family)
	}
	return strings.TrimSpace(c.Literal)
}

type needsReviewCandidateRecord struct {
	MetadataCandidate
	OpenAccessEvidence *model.OpenAccessEvidence `json:"openAccessEvidence,omitempty"`
}

func buildNeedsReviewCandidateRecords(patches []Patch, queryTitle string) []needsReviewCandidateRecord {
	out := make([]needsReviewCandidateRecord, 0, len(patches))
	for _, p := range patches {
		oaURL, oaEv := verifiedPatchOA(p)
		var sim float64
		if strings.TrimSpace(queryTitle) != "" && strings.TrimSpace(p.Title) != "" {
			sim = TitleSimilarity(p.Title, queryTitle)
		}
		var yr *int
		if p.Year != nil {
			v := *p.Year
			yr = &v
		}
		rec := needsReviewCandidateRecord{
			MetadataCandidate: MetadataCandidate{
				Source:           p.Source,
				QueryKind:        string(QueryTitle),
				Type:             p.Type,
				Title:            p.Title,
				Abstract:         p.Abstract,
				Year:             yr,
				Date:             p.Date,
				Venue:            p.Venue,
				VenueShort:       p.VenueShort,
				Volume:           p.Volume,
				Issue:            p.Issue,
				Pages:            p.Pages,
				Publisher:        p.Publisher,
				DOI:              p.DOI,
				ArXivID:          p.ArXivID,
				PMID:             p.PMID,
				URL:              p.URL,
				Language:         p.Language,
				Creators:         append([]model.Creator(nil), p.Creators...),
				OpenAccessPDFURL: oaURL,
				Similarity:       sim,
			},
			OpenAccessEvidence: oaEv,
		}
		out = append(out, rec)
	}
	return out
}

func verifiedPatchOA(p Patch) (string, *model.OpenAccessEvidence) {
	if ev, ok := model.VerifiedExtraOpenAccessEvidence(p.OpenAccessPDFURL, p.Extra, p.OpenAccessEvidence); ok {
		return ev.URL, &ev
	}
	return "", nil
}
