package sync

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// AttachmentCopyInstruction describes where an attachment file in the merged
// sync tree should be sourced from (local or remote) and whether it was renamed
// due to a filename collision.
type AttachmentCopyInstruction struct {
	PaperID      string
	AttachmentID string
	SourceSide   string // "local" or "remote"
	SourcePath   string // path in SourceSide tree
	TargetPath   string // path in merged tree
}

// MergeResult contains the merged snapshot, attachment copy instructions,
// paths to delete from local workspace, and recorded sync conflicts.
type MergeResult struct {
	Snapshot         *SyncDirSnapshot
	MergedFiles      map[string][]byte // deterministic JSON / markdown files to write
	DeletedFiles     []string          // non-attachment or deleted paper files to remove
	AttachmentCopies []AttachmentCopyInstruction
	Conflicts        []SyncConflict
}

// ThreeWayMerge merges base (common ancestor, may be nil), local, and remote
// snapshots according to spec.md §19.6.
func ThreeWayMerge(baseTree, localTree, remoteTree TreeReader, localDevice, remoteDevice string) (*MergeResult, error) {
	var baseSnap *SyncDirSnapshot
	var err error
	if baseTree != nil {
		baseSnap, err = ParseSnapshot(baseTree)
		if err != nil {
			return nil, fmt.Errorf("parse base snapshot: %w", err)
		}
	} else {
		baseSnap = &SyncDirSnapshot{
			Meta:   ArmariMeta{FormatVersion: SyncFormatVersion},
			Papers: make(map[string]*SyncPaperBundle),
		}
	}
	localSnap, err := ParseSnapshot(localTree)
	if err != nil {
		return nil, fmt.Errorf("parse local snapshot: %w", err)
	}
	remoteSnap, err := ParseSnapshot(remoteTree)
	if err != nil {
		return nil, fmt.Errorf("parse remote snapshot: %w", err)
	}

	if localDevice == "" {
		localDevice = "local"
	}
	if remoteDevice == "" {
		remoteDevice = "remote"
	}

	now := time.Now().UTC().UnixMilli()
	res := &MergeResult{
		Snapshot: &SyncDirSnapshot{
			Meta:   mergeMeta(baseSnap.Meta, localSnap.Meta, remoteSnap.Meta),
			Papers: make(map[string]*SyncPaperBundle),
		},
		MergedFiles: make(map[string][]byte),
	}

	// Merge global collections, tags, smart filters, extraction schemas.
	var conflicts []SyncConflict
	res.Snapshot.Collections, conflicts = mergeCollections(baseSnap.Collections, localSnap.Collections, remoteSnap.Collections, localDevice, remoteDevice, now)
	res.Conflicts = append(res.Conflicts, conflicts...)

	var tagRemap map[string]string
	res.Snapshot.Tags, tagRemap, conflicts = mergeTags(baseSnap.Tags, localSnap.Tags, remoteSnap.Tags, localDevice, remoteDevice, now)
	res.Conflicts = append(res.Conflicts, conflicts...)

	res.Snapshot.SmartFilters, conflicts = mergeSmartFilters(baseSnap.SmartFilters, localSnap.SmartFilters, remoteSnap.SmartFilters, localDevice, remoteDevice, now)
	res.Conflicts = append(res.Conflicts, conflicts...)

	res.Snapshot.ExtractionSchemas, conflicts = mergeExtractionSchemas(baseSnap.ExtractionSchemas, localSnap.ExtractionSchemas, remoteSnap.ExtractionSchemas, localDevice, remoteDevice, now)
	res.Conflicts = append(res.Conflicts, conflicts...)

	// Merge papers.
	paperIDs := unionKeys(baseSnap.Papers, localSnap.Papers, remoteSnap.Papers)
	for _, pid := range paperIDs {
		bb := baseSnap.Papers[pid]
		lb := localSnap.Papers[pid]
		rb := remoteSnap.Papers[pid]
		merged, copies, pConflicts, err := mergePaperBundle(pid, bb, lb, rb, tagRemap, localDevice, remoteDevice, now)
		if err != nil {
			return nil, fmt.Errorf("merge paper %s: %w", pid, err)
		}
		res.Conflicts = append(res.Conflicts, pConflicts...)
		if merged != nil {
			res.Snapshot.Papers[pid] = merged
			res.AttachmentCopies = append(res.AttachmentCopies, copies...)
		}
	}

	// Deduplicate any identical active citation_key across distinct papers
	// deterministically before rendering MergedFiles so all devices converge
	// without silent blanking or cross-device divergence (#4).
	res.Conflicts = append(res.Conflicts, deduplicateCitationKeys(res.Snapshot.Papers, localSnap.Papers, remoteSnap.Papers, localDevice, remoteDevice, now)...)

	// Render deterministic files for MergedFiles and detect deletions relative to localTree.
	if err := renderMergedFiles(res, localTree); err != nil {
		return nil, fmt.Errorf("render merged files: %w", err)
	}

	return res, nil
}

func mergeMeta(base, local, remote ArmariMeta) ArmariMeta {
	out := ArmariMeta{
		FormatVersion: max(SyncFormatVersion, max(local.FormatVersion, remote.FormatVersion)),
		LibraryID:     base.LibraryID,
	}
	if remote.LibraryID != "" && out.LibraryID == "" {
		out.LibraryID = remote.LibraryID
	}
	if local.LibraryID != "" && out.LibraryID == "" {
		out.LibraryID = local.LibraryID
	}
	// Prefer remote library_id on initial un-ancestored join so all devices converge to the remote's ID.
	if base.LibraryID == "" && remote.LibraryID != "" {
		out.LibraryID = remote.LibraryID
	}
	return out
}

func mergeCollections(baseList, localList, remoteList []SyncCollection, localDev, remoteDev string, now int64) ([]SyncCollection, []SyncConflict) {
	baseM := sliceToMap(baseList, func(c SyncCollection) string { return c.ID })
	localM := sliceToMap(localList, func(c SyncCollection) string { return c.ID })
	remoteM := sliceToMap(remoteList, func(c SyncCollection) string { return c.ID })

	var conflicts []SyncConflict
	mergedM := make(map[string]SyncCollection)
	for _, id := range unionKeys(baseM, localM, remoteM) {
		b, inB := baseM[id]
		l, inL := localM[id]
		r, inR := remoteM[id]

		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(b, l), equalJSON(b, r), "collection", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			mergedM[id] = l
		case keepRemote:
			mergedM[id] = r
		case keepMerge:
			out := l
			var c SyncConflict
			var ok bool
			if out.Name, ok, c = mergeScalar(inB, b.Name, l.Name, r.Name, 0, 0, "collection", id, "name", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if out.ParentID, ok, c = mergeScalar(inB, b.ParentID, l.ParentID, r.ParentID, 0, 0, "collection", id, "parent_id", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if out.Position, ok, c = mergeScalar(inB, b.Position, l.Position, r.Position, 0, 0, "collection", id, "position", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			mergedM[id] = out
		}
	}

	// Guard against parent_id cycles introduced by concurrent moves on two devices.
	ids := SortedMapKeys(mergedM)
	for _, id := range ids {
		c := mergedM[id]
		if c.ParentID == "" {
			continue
		}
		if _, parentExists := mergedM[c.ParentID]; !parentExists {
			c.ParentID = ""
			mergedM[id] = c
			continue
		}
		if hasCollectionCycle(id, mergedM) {
			discarded := c.ParentID
			c.ParentID = ""
			mergedM[id] = c
			conflicts = append(conflicts, SyncConflict{
				Entity:        "collection",
				EntityID:      id,
				Field:         "parent_id_cycle",
				Kept:          `""`,
				Discarded:     mustCanonical(discarded),
				DiscardedFrom: remoteDev,
				CreatedAt:     now,
			})
		}
	}

	out := make([]SyncCollection, 0, len(mergedM))
	for _, id := range SortedMapKeys(mergedM) {
		out = append(out, mergedM[id])
	}
	return out, conflicts
}

func hasCollectionCycle(startID string, cols map[string]SyncCollection) bool {
	visited := map[string]bool{startID: true}
	cur := cols[startID].ParentID
	for cur != "" {
		if visited[cur] {
			return true
		}
		visited[cur] = true
		parent, ok := cols[cur]
		if !ok {
			return false
		}
		cur = parent.ParentID
	}
	return false
}

func mergeTags(baseList, localList, remoteList []SyncTag, localDev, remoteDev string, now int64) ([]SyncTag, map[string]string, []SyncConflict) {
	baseM := sliceToMap(baseList, func(t SyncTag) string { return t.ID })
	localM := sliceToMap(localList, func(t SyncTag) string { return t.ID })
	remoteM := sliceToMap(remoteList, func(t SyncTag) string { return t.ID })

	var conflicts []SyncConflict
	mergedM := make(map[string]SyncTag)
	for _, id := range unionKeys(baseM, localM, remoteM) {
		b, inB := baseM[id]
		l, inL := localM[id]
		r, inR := remoteM[id]

		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(b, l), equalJSON(b, r), "tag", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			mergedM[id] = l
		case keepRemote:
			mergedM[id] = r
		case keepMerge:
			out := l
			if v, ok, c := mergeScalar(inB, b.Name, l.Name, r.Name, 0, 0, "tag", id, "name", localDev, remoteDev, now); ok {
				out.Name = v
				conflicts = append(conflicts, c)
			} else {
				out.Name = v
			}
			if v, ok, c := mergeScalar(inB, b.Color, l.Color, r.Color, 0, 0, "tag", id, "color", localDev, remoteDev, now); ok {
				out.Color = v
				conflicts = append(conflicts, c)
			} else {
				out.Color = v
			}
			mergedM[id] = out
		}
	}

	// Deduplicate tags with identical names created independently on two devices.
	remap := make(map[string]string)
	byName := make(map[string]string)
	for _, id := range SortedMapKeys(mergedM) {
		t := mergedM[id]
		if primaryID, exists := byName[t.Name]; exists {
			remap[id] = primaryID
			delete(mergedM, id)
		} else {
			byName[t.Name] = id
		}
	}

	out := make([]SyncTag, 0, len(mergedM))
	for _, id := range SortedMapKeys(mergedM) {
		out = append(out, mergedM[id])
	}
	return out, remap, conflicts
}

func mergeSmartFilters(baseList, localList, remoteList []SyncSmartFilter, localDev, remoteDev string, now int64) ([]SyncSmartFilter, []SyncConflict) {
	baseM := sliceToMap(baseList, func(f SyncSmartFilter) string { return f.ID })
	localM := sliceToMap(localList, func(f SyncSmartFilter) string { return f.ID })
	remoteM := sliceToMap(remoteList, func(f SyncSmartFilter) string { return f.ID })

	var conflicts []SyncConflict
	mergedM := make(map[string]SyncSmartFilter)
	for _, id := range unionKeys(baseM, localM, remoteM) {
		b, inB := baseM[id]
		l, inL := localM[id]
		r, inR := remoteM[id]
		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(b, l), equalJSON(b, r), "smart_filter", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			mergedM[id] = l
		case keepRemote:
			mergedM[id] = r
		case keepMerge:
			out := l
			if v, ok, c := mergeScalar(inB, b.ParentID, l.ParentID, r.ParentID, 0, 0, "smart_filter", id, "parent_id", localDev, remoteDev, now); ok {
				out.ParentID = v
				conflicts = append(conflicts, c)
			} else {
				out.ParentID = v
			}
			if v, ok, c := mergeScalar(inB, b.Name, l.Name, r.Name, 0, 0, "smart_filter", id, "name", localDev, remoteDev, now); ok {
				out.Name = v
				conflicts = append(conflicts, c)
			} else {
				out.Name = v
			}
			if v, ok, c := mergeScalar(inB, b.Query, l.Query, r.Query, 0, 0, "smart_filter", id, "query", localDev, remoteDev, now); ok {
				out.Query = v
				conflicts = append(conflicts, c)
			} else {
				out.Query = v
			}
			mergedM[id] = out
		}
	}

	// Guard against dangling or cyclic smart_filter parent_id hierarchies (M-I-12).
	for _, id := range SortedMapKeys(mergedM) {
		f := mergedM[id]
		if f.ParentID == "" {
			continue
		}
		if _, parentExists := mergedM[f.ParentID]; !parentExists {
			f.ParentID = ""
			mergedM[id] = f
			continue
		}
		if hasSmartFilterCycle(id, mergedM) {
			discarded := f.ParentID
			f.ParentID = ""
			mergedM[id] = f
			conflicts = append(conflicts, SyncConflict{
				Entity:        "smart_filter",
				EntityID:      id,
				Field:         "parent_id_cycle",
				Kept:          `""`,
				Discarded:     mustCanonical(discarded),
				DiscardedFrom: remoteDev,
				CreatedAt:     now,
			})
		}
	}

	out := make([]SyncSmartFilter, 0, len(mergedM))
	for _, id := range SortedMapKeys(mergedM) {
		out = append(out, mergedM[id])
	}
	return out, conflicts
}

func hasSmartFilterCycle(startID string, filters map[string]SyncSmartFilter) bool {
	visited := map[string]bool{startID: true}
	cur := filters[startID].ParentID
	for cur != "" {
		if visited[cur] {
			return true
		}
		visited[cur] = true
		parent, ok := filters[cur]
		if !ok {
			return false
		}
		cur = parent.ParentID
	}
	return false
}

func mergeExtractionSchemas(baseList, localList, remoteList []SyncExtractionSchema, localDev, remoteDev string, now int64) ([]SyncExtractionSchema, []SyncConflict) {
	baseM := sliceToMap(baseList, func(s SyncExtractionSchema) string { return s.ID })
	localM := sliceToMap(localList, func(s SyncExtractionSchema) string { return s.ID })
	remoteM := sliceToMap(remoteList, func(s SyncExtractionSchema) string { return s.ID })

	var conflicts []SyncConflict
	mergedM := make(map[string]SyncExtractionSchema)
	for _, id := range unionKeys(baseM, localM, remoteM) {
		b, inB := baseM[id]
		l, inL := localM[id]
		r, inR := remoteM[id]
		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(b, l), equalJSON(b, r), "extraction_schema", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			mergedM[id] = l
		case keepRemote:
			mergedM[id] = r
		case keepMerge:
			out := l
			if v, ok, c := mergeScalar(inB, b.Version, l.Version, r.Version, int64(l.Version), int64(r.Version), "extraction_schema", id, "version", localDev, remoteDev, now); ok {
				out.Version = v
				conflicts = append(conflicts, c)
			} else {
				out.Version = v
			}
			if v, ok, c := mergeScalar(inB, b.Name, l.Name, r.Name, int64(l.Version), int64(r.Version), "extraction_schema", id, "name", localDev, remoteDev, now); ok {
				out.Name = v
				conflicts = append(conflicts, c)
			} else {
				out.Name = v
			}
			if v, ok, c := mergeScalar(inB, b.JSONSchema, l.JSONSchema, r.JSONSchema, int64(l.Version), int64(r.Version), "extraction_schema", id, "json_schema", localDev, remoteDev, now); ok {
				out.JSONSchema = v
				conflicts = append(conflicts, c)
			} else {
				out.JSONSchema = v
			}
			if v, ok, c := mergeScalar(inB, b.Instructions, l.Instructions, r.Instructions, int64(l.Version), int64(r.Version), "extraction_schema", id, "instructions", localDev, remoteDev, now); ok {
				out.Instructions = v
				conflicts = append(conflicts, c)
			} else {
				out.Instructions = v
			}
			if v, ok, c := mergeScalar(inB, b.Builtin, l.Builtin, r.Builtin, int64(l.Version), int64(r.Version), "extraction_schema", id, "builtin", localDev, remoteDev, now); ok {
				out.Builtin = v
				conflicts = append(conflicts, c)
			} else {
				out.Builtin = v
			}
			mergedM[id] = out
		}
	}

	out := make([]SyncExtractionSchema, 0, len(mergedM))
	for _, id := range SortedMapKeys(mergedM) {
		out = append(out, mergedM[id])
	}
	return out, conflicts
}

func mergePaperBundle(
	paperID string,
	baseB, localB, remoteB *SyncPaperBundle,
	tagRemap map[string]string,
	localDev, remoteDev string,
	now int64,
) (*SyncPaperBundle, []AttachmentCopyInstruction, []SyncConflict, error) {
	inB := baseB != nil
	inL := localB != nil
	inR := remoteB != nil

	var conflicts []SyncConflict
	var copies []AttachmentCopyInstruction

	survive, delConflicts := resolveExistence(
		inB, inL, inR,
		inB && inL && bundlesEqual(baseB, localB),
		inB && inR && bundlesEqual(baseB, remoteB),
		"paper", paperID, localDev, remoteDev, now,
	)
	conflicts = append(conflicts, delConflicts...)

	switch survive {
	case keepNone:
		return nil, nil, conflicts, nil
	case keepLocal:
		out := clonePaperBundle(localB)
		remapPaperTags(&out.Paper, tagRemap)
		for _, att := range out.Paper.Attachments {
			if att.LinkMode == "managed" && att.Path != "" {
				copies = append(copies, AttachmentCopyInstruction{
					PaperID:      paperID,
					AttachmentID: att.ID,
					SourceSide:   "local",
					SourcePath:   att.Path,
					TargetPath:   att.Path,
				})
			}
		}
		return &out, copies, conflicts, nil
	case keepRemote:
		out := clonePaperBundle(remoteB)
		remapPaperTags(&out.Paper, tagRemap)
		for _, att := range out.Paper.Attachments {
			if att.LinkMode == "managed" && att.Path != "" {
				copies = append(copies, AttachmentCopyInstruction{
					PaperID:      paperID,
					AttachmentID: att.ID,
					SourceSide:   "remote",
					SourcePath:   att.Path,
					TargetPath:   att.Path,
				})
			}
		}
		return &out, copies, conflicts, nil
	}

	// Both local and remote have the paper bundle: 3-way merge.
	var basePaper SyncPaper
	var baseAnns map[string]SyncAnnotation
	var baseEdits map[string]map[string]SyncExtractionEdit
	var baseNotes map[string]SyncNote
	if baseB != nil {
		basePaper = baseB.Paper
		baseAnns = baseB.Annotations
		baseEdits = baseB.ExtractionEdits
		baseNotes = baseB.Notes
	} else {
		baseAnns = map[string]SyncAnnotation{}
		baseEdits = map[string]map[string]SyncExtractionEdit{}
		baseNotes = map[string]SyncNote{}
	}

	localBundleModified := !inB || !bundleNonDeleteEqual(baseB, localB)
	remoteBundleModified := !inB || !bundleNonDeleteEqual(baseB, remoteB)
	mergedPaper, attCopies, pConflicts := mergePaperFields(inB, basePaper, localB.Paper, remoteB.Paper, localBundleModified, remoteBundleModified, tagRemap, localDev, remoteDev, now)
	conflicts = append(conflicts, pConflicts...)
	copies = append(copies, attCopies...)

	mergedAnns, aConflicts := mergeAnnotations(baseAnns, localB.Annotations, remoteB.Annotations, localDev, remoteDev, now)
	conflicts = append(conflicts, aConflicts...)

	mergedEdits, eConflicts := mergeExtractionEdits(paperID, baseEdits, localB.ExtractionEdits, remoteB.ExtractionEdits, localDev, remoteDev, now)
	conflicts = append(conflicts, eConflicts...)

	mergedNotes, nConflicts, err := mergeNotes(paperID, baseNotes, localB.Notes, remoteB.Notes, localDev, remoteDev, now)
	if err != nil {
		return nil, nil, nil, err
	}
	conflicts = append(conflicts, nConflicts...)

	return &SyncPaperBundle{
		Paper:           mergedPaper,
		Annotations:     mergedAnns,
		ExtractionEdits: mergedEdits,
		Notes:           mergedNotes,
	}, copies, conflicts, nil
}

func mergePaperFields(
	inB bool,
	b, l, r SyncPaper,
	localBundleModified, remoteBundleModified bool,
	tagRemap map[string]string,
	localDev, remoteDev string,
	now int64,
) (SyncPaper, []AttachmentCopyInstruction, []SyncConflict) {
	var conflicts []SyncConflict
	out := l
	out.ID = l.ID
	if out.ID == "" {
		out.ID = r.ID
	}
	lTS, rTS := l.UpdatedAt, r.UpdatedAt

	// Delete vs Modify & Trash Restore rules (spec §19.6):
	// - If base was already soft-deleted and one side restored (deleted_at=nil)
	//   while the other side stayed at base.DeletedAt, keep restored cleanly.
	// - If one side newly soft-deleted while the other modified the paper or any
	//   child entity (annotations, notes, extraction_edits), modify wins, paper
	//   is restored, and a conflict is recorded.
	bDeleted := inB && b.DeletedAt != nil
	lDeleted := l.DeletedAt != nil
	rDeleted := r.DeletedAt != nil
	switch {
	case lDeleted && !rDeleted:
		if bDeleted {
			out.DeletedAt = nil
			if *l.DeletedAt != *b.DeletedAt {
				conflicts = append(conflicts, SyncConflict{
					Entity:        "paper",
					EntityID:      out.ID,
					Field:         "deleted_at",
					Kept:          "null",
					Discarded:     mustCanonical(*l.DeletedAt),
					DiscardedFrom: localDev,
					CreatedAt:     now,
				})
			}
		} else if remoteBundleModified {
			out.DeletedAt = nil
			conflicts = append(conflicts, SyncConflict{
				Entity:        "paper",
				EntityID:      out.ID,
				Field:         "deleted_at",
				Kept:          "null",
				Discarded:     mustCanonical(*l.DeletedAt),
				DiscardedFrom: localDev,
				CreatedAt:     now,
			})
		} else {
			out.DeletedAt = l.DeletedAt
		}
	case rDeleted && !lDeleted:
		if bDeleted {
			out.DeletedAt = nil
			if *r.DeletedAt != *b.DeletedAt {
				conflicts = append(conflicts, SyncConflict{
					Entity:        "paper",
					EntityID:      out.ID,
					Field:         "deleted_at",
					Kept:          "null",
					Discarded:     mustCanonical(*r.DeletedAt),
					DiscardedFrom: remoteDev,
					CreatedAt:     now,
				})
			}
		} else if localBundleModified {
			out.DeletedAt = nil
			conflicts = append(conflicts, SyncConflict{
				Entity:        "paper",
				EntityID:      out.ID,
				Field:         "deleted_at",
				Kept:          "null",
				Discarded:     mustCanonical(*r.DeletedAt),
				DiscardedFrom: remoteDev,
				CreatedAt:     now,
			})
		} else {
			out.DeletedAt = r.DeletedAt
		}
	case lDeleted && rDeleted:
		if *r.DeletedAt < *l.DeletedAt {
			out.DeletedAt = r.DeletedAt
		} else {
			out.DeletedAt = l.DeletedAt
		}
	default:
		out.DeletedAt = nil
	}

	if l.AddedAt == 0 || (r.AddedAt > 0 && r.AddedAt < l.AddedAt) {
		out.AddedAt = r.AddedAt
	} else {
		out.AddedAt = l.AddedAt
	}
	out.UpdatedAt = max(l.UpdatedAt, r.UpdatedAt)

	apply := func(field string, bv, lv, rv any, set func(any)) {
		kept, conflicted, c := mergeAnyScalar(inB, bv, lv, rv, lTS, rTS, "paper", out.ID, field, localDev, remoteDev, now)
		if conflicted {
			conflicts = append(conflicts, c)
		}
		set(kept)
	}

	apply("status", b.Status, l.Status, r.Status, func(v any) { out.Status = v.(string) })
	apply("type", b.Type, l.Type, r.Type, func(v any) { out.Type = v.(string) })
	apply("title", b.Title, l.Title, r.Title, func(v any) { out.Title = v.(string) })
	apply("abstract", b.Abstract, l.Abstract, r.Abstract, func(v any) { out.Abstract = v.(string) })
	apply("date", b.Date, l.Date, r.Date, func(v any) { out.Date = v.(string) })
	apply("venue", b.Venue, l.Venue, r.Venue, func(v any) { out.Venue = v.(string) })
	apply("venue_short", b.VenueShort, l.VenueShort, r.VenueShort, func(v any) { out.VenueShort = v.(string) })
	apply("volume", b.Volume, l.Volume, r.Volume, func(v any) { out.Volume = v.(string) })
	apply("issue", b.Issue, l.Issue, r.Issue, func(v any) { out.Issue = v.(string) })
	apply("pages", b.Pages, l.Pages, r.Pages, func(v any) { out.Pages = v.(string) })
	apply("publisher", b.Publisher, l.Publisher, r.Publisher, func(v any) { out.Publisher = v.(string) })
	apply("doi", b.DOI, l.DOI, r.DOI, func(v any) { out.DOI = v.(string) })
	apply("arxiv_id", b.ArXivID, l.ArXivID, r.ArXivID, func(v any) { out.ArXivID = v.(string) })
	apply("pmid", b.PMID, l.PMID, r.PMID, func(v any) { out.PMID = v.(string) })
	apply("url", b.URL, l.URL, r.URL, func(v any) { out.URL = v.(string) })
	apply("language", b.Language, l.Language, r.Language, func(v any) { out.Language = v.(string) })
	apply("citation_key", b.CitationKey, l.CitationKey, r.CitationKey, func(v any) { out.CitationKey = v.(string) })
	apply("rating", b.Rating, l.Rating, r.Rating, func(v any) { out.Rating = toInt(v) })
	apply("flagged", b.Flagged, l.Flagged, r.Flagged, func(v any) { out.Flagged = v.(bool) })
	apply("private", b.Private, l.Private, r.Private, func(v any) { out.Private = v.(bool) })
	apply("read_status", b.ReadStatus, l.ReadStatus, r.ReadStatus, func(v any) { out.ReadStatus = v.(string) })

	if v, ok, c := mergeScalar(inB, b.Year, l.Year, r.Year, lTS, rTS, "paper", out.ID, "year", localDev, remoteDev, now); ok {
		out.Year = v
		conflicts = append(conflicts, c)
	} else {
		out.Year = v
	}

	// Merge Extra per key.
	var extraConflicts []SyncConflict
	out.Extra, extraConflicts = mergeStringAnyMap(inB, b.Extra, l.Extra, r.Extra, lTS, rTS, out.ID, "extra.", localDev, remoteDev, now)
	conflicts = append(conflicts, extraConflicts...)

	// Merge FieldSources per key.
	var fsConflicts []SyncConflict
	out.FieldSources, fsConflicts = mergeStringStringMap(inB, b.FieldSources, l.FieldSources, r.FieldSources, lTS, rTS, out.ID, "field_sources.", localDev, remoteDev, now)
	conflicts = append(conflicts, fsConflicts...)

	// Merge Tags as a set (3-way set merge, remapping duplicate tag IDs).
	bTags := remapTagRefs(b.Tags, tagRemap)
	lTags := remapTagRefs(l.Tags, tagRemap)
	rTags := remapTagRefs(r.Tags, tagRemap)
	var tConflicts []SyncConflict
	out.Tags, tConflicts = mergePaperTags(bTags, lTags, rTags, lTS, rTS, out.ID, localDev, remoteDev, now)
	conflicts = append(conflicts, tConflicts...)

	// Merge Collections as a set (3-way set merge) + provenance origins.
	out.Collections = mergeStringSet(b.Collections, l.Collections, r.Collections)
	var coConflicts []SyncConflict
	out.CollectionOrigins, coConflicts = mergeStringStringMap(inB, b.CollectionOrigins, l.CollectionOrigins, r.CollectionOrigins, lTS, rTS, out.ID, "collection_origin:", localDev, remoteDev, now)
	conflicts = append(conflicts, coConflicts...)
	if len(out.CollectionOrigins) > 0 {
		colSet := toStringSet(out.Collections)
		for cid, orig := range out.CollectionOrigins {
			if !colSet[cid] || orig == "" || orig == "user" {
				delete(out.CollectionOrigins, cid)
			}
		}
		if len(out.CollectionOrigins) == 0 {
			out.CollectionOrigins = nil
		}
	}

	// Merge Creators as a set + order handling.
	var cConflicts []SyncConflict
	out.Creators, cConflicts = mergeCreators(b.Creators, l.Creators, r.Creators, lTS, rTS, out.ID, localDev, remoteDev, now)
	conflicts = append(conflicts, cConflicts...)

	// Merge Attachments + handle filename collisions & one-main invariant.
	var attCopies []AttachmentCopyInstruction
	var aConflicts []SyncConflict
	out.Attachments, attCopies, aConflicts = mergeAttachments(out.ID, b.Attachments, l.Attachments, r.Attachments, lTS, rTS, localDev, remoteDev, now)
	conflicts = append(conflicts, aConflicts...)

	return out, attCopies, conflicts
}

func mergePaperTags(bList, lList, rList []SyncTagRef, lTS, rTS int64, paperID, localDev, remoteDev string, now int64) ([]SyncTagRef, []SyncConflict) {
	bM := sliceToMap(bList, func(t SyncTagRef) string { return t.ID })
	lM := sliceToMap(lList, func(t SyncTagRef) string { return t.ID })
	rM := sliceToMap(rList, func(t SyncTagRef) string { return t.ID })

	var conflicts []SyncConflict
	out := []SyncTagRef{}
	for _, id := range unionKeys(bM, lM, rM) {
		bv, inB := bM[id]
		lv, inL := lM[id]
		rv, inR := rM[id]
		if !inSetThreeWay(inB, inL, inR) {
			continue
		}
		switch {
		case inL && inR:
			src, conflicted, c := mergeScalar(inB, bv.Source, lv.Source, rv.Source, lTS, rTS, "paper", paperID, "tag_source:"+id, localDev, remoteDev, now)
			if conflicted {
				conflicts = append(conflicts, c)
			}
			orig, origConflicted, oc := mergeScalar(inB, normalizeOrigin(bv.Origin), normalizeOrigin(lv.Origin), normalizeOrigin(rv.Origin), lTS, rTS, "paper", paperID, "tag_origin:"+id, localDev, remoteDev, now)
			if origConflicted {
				conflicts = append(conflicts, oc)
			}
			out = append(out, SyncTagRef{ID: id, Source: src, Origin: orig})
		case inL:
			out = append(out, lv)
		case inR:
			out = append(out, rv)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, conflicts
}

func mergeStringSet(bList, lList, rList []string) []string {
	bM := make(map[string]struct{}, len(bList))
	lM := make(map[string]struct{}, len(lList))
	rM := make(map[string]struct{}, len(rList))
	for _, s := range bList {
		bM[s] = struct{}{}
	}
	for _, s := range lList {
		lM[s] = struct{}{}
	}
	for _, s := range rList {
		rM[s] = struct{}{}
	}
	all := make(map[string]struct{})
	for s := range bM {
		all[s] = struct{}{}
	}
	for s := range lM {
		all[s] = struct{}{}
	}
	for s := range rM {
		all[s] = struct{}{}
	}
	out := []string{}
	for s := range all {
		_, inB := bM[s]
		_, inL := lM[s]
		_, inR := rM[s]
		if inSetThreeWay(inB, inL, inR) {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func mergeCreators(bList, lList, rList []SyncCreator, lTS, rTS int64, paperID, localDev, remoteDev string, now int64) ([]SyncCreator, []SyncConflict) {
	creatorKey := func(c SyncCreator) string {
		if c.ID != "" {
			return c.Role + ":" + c.ID
		}
		return fmt.Sprintf("%s:%s|%s|%s", c.Role, c.Family, c.Given, c.Literal)
	}
	bM := sliceToMap(bList, creatorKey)
	lM := sliceToMap(lList, creatorKey)
	rM := sliceToMap(rList, creatorKey)

	var conflicts []SyncConflict
	surviving := make(map[string]SyncCreator)
	for _, k := range unionKeys(bM, lM, rM) {
		bv, inB := bM[k]
		lv, inL := lM[k]
		rv, inR := rM[k]
		if !inSetThreeWay(inB, inL, inR) {
			continue
		}
		switch {
		case inL && inR:
			c := lv
			var ok bool
			var conf SyncConflict
			if c.Family, ok, conf = mergeScalar(inB, bv.Family, lv.Family, rv.Family, lTS, rTS, "paper", paperID, "creator.family:"+k, localDev, remoteDev, now); ok {
				conflicts = append(conflicts, conf)
			}
			if c.Given, ok, conf = mergeScalar(inB, bv.Given, lv.Given, rv.Given, lTS, rTS, "paper", paperID, "creator.given:"+k, localDev, remoteDev, now); ok {
				conflicts = append(conflicts, conf)
			}
			if c.Literal, ok, conf = mergeScalar(inB, bv.Literal, lv.Literal, rv.Literal, lTS, rTS, "paper", paperID, "creator.literal:"+k, localDev, remoteDev, now); ok {
				conflicts = append(conflicts, conf)
			}
			if c.ORCID, ok, conf = mergeScalar(inB, bv.ORCID, lv.ORCID, rv.ORCID, lTS, rTS, "paper", paperID, "creator.orcid:"+k, localDev, remoteDev, now); ok {
				conflicts = append(conflicts, conf)
			}
			surviving[k] = c
		case inL:
			surviving[k] = lv
		case inR:
			surviving[k] = rv
		}
	}

	// Merge ordering per role (spec §19.6: "作者顺序两边都改了时按单值字段处理").
	roles := []string{"author", "editor", "translator"}
	out := []SyncCreator{}
	for _, role := range roles {
		order, ordConflicts := mergeCreatorOrderForRole(role, bList, lList, rList, surviving, creatorKey, lTS, rTS, paperID, localDev, remoteDev, now)
		conflicts = append(conflicts, ordConflicts...)
		for _, k := range order {
			out = append(out, surviving[k])
		}
	}
	return out, conflicts
}

func mergeCreatorOrderForRole(
	role string,
	bList, lList, rList []SyncCreator,
	surviving map[string]SyncCreator,
	keyFn func(SyncCreator) string,
	lTS, rTS int64,
	paperID, localDev, remoteDev string,
	now int64,
) ([]string, []SyncConflict) {
	filterKeys := func(list []SyncCreator) []string {
		var ks []string
		for _, c := range list {
			if c.Role != role {
				continue
			}
			k := keyFn(c)
			if _, ok := surviving[k]; ok {
				ks = append(ks, k)
			}
		}
		return ks
	}
	bAll := filterKeys(bList)
	lAll := filterKeys(lList)
	rAll := filterKeys(rList)

	// Surviving common keys present in both local and remote (and base if base exists)
	// tell us whether relative ordering changed.
	commonSet := make(map[string]bool)
	lSet := toStringSet(lAll)
	rSet := toStringSet(rAll)
	for _, k := range bAll {
		if lSet[k] && rSet[k] {
			commonSet[k] = true
		}
	}
	if len(bAll) == 0 {
		for _, k := range lAll {
			if rSet[k] {
				commonSet[k] = true
			}
		}
	}

	bCommon := filterBySet(bAll, commonSet)
	lCommon := filterBySet(lAll, commonSet)
	rCommon := filterBySet(rAll, commonSet)

	lReordered := len(bCommon) > 1 && !stringSlicesEqual(bCommon, lCommon)
	rReordered := len(bCommon) > 1 && !stringSlicesEqual(bCommon, rCommon)
	if len(bAll) == 0 && len(lCommon) > 1 && !stringSlicesEqual(lCommon, rCommon) {
		lReordered = true
		rReordered = true
	}

	appendMissing := func(primary, secondary []string) []string {
		seen := toStringSet(primary)
		res := append([]string(nil), primary...)
		for _, k := range secondary {
			if !seen[k] {
				seen[k] = true
				res = append(res, k)
			}
		}
		return res
	}

	var conflicts []SyncConflict
	switch {
	case lReordered && rReordered && !stringSlicesEqual(lCommon, rCommon):
		localWins := lTS > rTS || (lTS == rTS && strings.Join(lAll, ",") >= strings.Join(rAll, ","))
		if localWins {
			conflicts = append(conflicts, SyncConflict{
				Entity:        "paper",
				EntityID:      paperID,
				Field:         "creators_order_" + role,
				Kept:          mustCanonical(lAll),
				Discarded:     mustCanonical(rAll),
				DiscardedFrom: remoteDev,
				CreatedAt:     now,
			})
			return appendMissing(lAll, rAll), conflicts
		}
		conflicts = append(conflicts, SyncConflict{
			Entity:        "paper",
			EntityID:      paperID,
			Field:         "creators_order_" + role,
			Kept:          mustCanonical(rAll),
			Discarded:     mustCanonical(lAll),
			DiscardedFrom: localDev,
			CreatedAt:     now,
		})
		return appendMissing(rAll, lAll), conflicts
	case rReordered:
		return appendMissing(rAll, lAll), nil
	default:
		return appendMissing(lAll, rAll), nil
	}
}
