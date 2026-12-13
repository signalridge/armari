package sync

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/signalridge/armari/internal/domain/model"
)

func mergeAttachments(
	paperID string,
	bList, lList, rList []SyncAttachment,
	lTS, rTS int64,
	localDev, remoteDev string,
	now int64,
) ([]SyncAttachment, []AttachmentCopyInstruction, []SyncConflict) {
	bM := sliceToMap(bList, func(a SyncAttachment) string { return a.ID })
	lM := sliceToMap(lList, func(a SyncAttachment) string { return a.ID })
	rM := sliceToMap(rList, func(a SyncAttachment) string { return a.ID })

	var conflicts []SyncConflict
	type candidate struct {
		att           SyncAttachment
		sourceSide    string
		sourcePath    string
		priority      int
		forceConflict bool
		keptPath      string
	}
	var cands []candidate

	for _, id := range unionKeys(bM, lM, rM) {
		bv, inB := bM[id]
		lv, inL := lM[id]
		rv, inR := rM[id]
		survive, delConflicts := resolveExistence(
			inB, inL, inR,
			inB && inL && attachmentUnchangedForMerge(bv, lv),
			inB && inR && attachmentUnchangedForMerge(bv, rv),
			"attachment", id, localDev, remoteDev, now,
		)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepMerge:
			merged := lv
			side := "local"
			srcPath := lv.Path
			// If hashes differ on the same attachment ID:
			// - one-sided change relative to base -> take the changed side;
			// - both sides independently modified the same attachment ID to
			//   different SHAs -> keep both (loser becomes a deterministic
			//   -conflict-<sha8> attachment with role="other" + sync_conflict).
			if lv.SHA256 != rv.SHA256 {
				if inB && lv.SHA256 == bv.SHA256 {
					merged = rv
					side = "remote"
					srcPath = rv.Path
					cands = append(cands, candidate{att: merged, sourceSide: side, sourcePath: srcPath})
				} else if inB && rv.SHA256 == bv.SHA256 {
					merged = lv
					side = "local"
					srcPath = lv.Path
					cands = append(cands, candidate{att: merged, sourceSide: side, sourcePath: srcPath})
				} else {
					winner, loser := lv, rv
					winSide, loseSide := "local", "remote"
					if rTS > lTS || (rTS == lTS && rv.SHA256 > lv.SHA256) {
						winner, loser = rv, lv
						winSide, loseSide = "remote", "local"
					}
					cands = append(cands, candidate{
						att:        winner,
						sourceSide: winSide,
						sourcePath: winner.Path,
						priority:   0,
					})
					loserID := deterministicConflictAttachmentID(paperID, id, loser.SHA256)
					_, alreadyL := lM[loserID]
					_, alreadyR := rM[loserID]
					if !alreadyL && !alreadyR {
						loserCopy := loser
						loserCopy.ID = loserID
						loserCopy.Role = "other"
						cands = append(cands, candidate{
							att:           loserCopy,
							sourceSide:    loseSide,
							sourcePath:    loser.Path,
							priority:      1,
							forceConflict: true,
							keptPath:      winner.Path,
						})
					}
				}
			} else {
				var ok bool
				var c SyncConflict
				if merged.Role, ok, c = mergeScalar(inB, bv.Role, lv.Role, rv.Role, lTS, rTS, "attachment", id, "role", localDev, remoteDev, now); ok {
					conflicts = append(conflicts, c)
				}
				cands = append(cands, candidate{att: merged, sourceSide: side, sourcePath: srcPath})
			}
		case keepLocal:
			cands = append(cands, candidate{att: lv, sourceSide: "local", sourcePath: lv.Path})
		case keepRemote:
			cands = append(cands, candidate{att: rv, sourceSide: "remote", sourcePath: rv.Path})
		}
	}

	// Deterministic order by (priority, AddedAt, ID) so winners and earlier
	// arrivals keep original name & main role while conflict losers are suffixed.
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].priority != cands[j].priority {
			return cands[i].priority < cands[j].priority
		}
		if cands[i].att.AddedAt != cands[j].att.AddedAt {
			return cands[i].att.AddedAt < cands[j].att.AddedAt
		}
		return cands[i].att.ID < cands[j].att.ID
	})

	// Rule: two surviving managed attachments must never share the same path
	// (whether SHAs differ or match, SQLite enforces UNIQUE(attachments.path)).
	// Keep both, suffix loser/later one, and record a "suspected_duplicate" conflict.
	// Also enforce SQLite UNIQUE INDEX attachments_one_main (at most one role="main" per paper).
	usedNames := make(map[string]bool)
	usedPaths := make(map[string]bool)
	seenMain := false
	var copies []AttachmentCopyInstruction
	out := make([]SyncAttachment, 0, len(cands))

	for i := range cands {
		att := &cands[i].att
		if att.Role == "main" {
			if seenMain {
				att.Role = "other"
			} else {
				seenMain = true
			}
		}

		if att.LinkMode == "managed" && att.Path != "" {
			normPath := filepath.ToSlash(strings.TrimSpace(att.Path))
			baseName := path.Base(normPath)
			if usedNames[baseName] || usedPaths[normPath] || cands[i].forceConflict {
				oldPath := att.Path
				if cands[i].keptPath != "" {
					oldPath = cands[i].keptPath
				}
				ext := path.Ext(baseName)
				stem := strings.TrimSuffix(baseName, ext)
				shortSHA := att.SHA256
				if len(shortSHA) > 8 {
					shortSHA = shortSHA[:8]
				}
				if shortSHA == "" {
					shortSHA = att.ID
					if len(shortSHA) > 8 {
						shortSHA = shortSHA[:8]
					}
				}
				newBase := fmt.Sprintf("%s-conflict-%s%s", stem, shortSHA, ext)
				for idx := 2; ; idx++ {
					candPath := path.Join(PaperRelDir(paperID), newBase)
					if !usedNames[newBase] && !usedPaths[candPath] {
						break
					}
					newBase = fmt.Sprintf("%s-conflict-%s-%d%s", stem, shortSHA, idx, ext)
				}
				att.Path = path.Join(PaperRelDir(paperID), newBase)
				usedNames[newBase] = true
				usedPaths[att.Path] = true

				discardedFrom := localDev
				if cands[i].sourceSide == "remote" {
					discardedFrom = remoteDev
				}
				conflicts = append(conflicts, SyncConflict{
					Entity:        "attachment",
					EntityID:      att.ID,
					Field:         "suspected_duplicate",
					Kept:          mustCanonical(oldPath),
					Discarded:     mustCanonical(att.Path),
					DiscardedFrom: discardedFrom,
					CreatedAt:     now,
				})
			} else {
				usedNames[baseName] = true
				usedPaths[normPath] = true
			}

			copies = append(copies, AttachmentCopyInstruction{
				PaperID:      paperID,
				AttachmentID: att.ID,
				SourceSide:   cands[i].sourceSide,
				SourcePath:   cands[i].sourcePath,
				TargetPath:   att.Path,
			})
		}

		out = append(out, *att)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, copies, conflicts
}

func mergeAnnotations(bM, lM, rM map[string]SyncAnnotation, localDev, remoteDev string, now int64) (map[string]SyncAnnotation, []SyncConflict) {
	var conflicts []SyncConflict
	out := make(map[string]SyncAnnotation)
	for _, id := range unionKeys(bM, lM, rM) {
		bv, inB := bM[id]
		lv, inL := lM[id]
		rv, inR := rM[id]
		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(bv, lv), equalJSON(bv, rv), "annotation", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			out[id] = lv
		case keepRemote:
			out[id] = rv
		case keepMerge:
			m := lv
			lTS, rTS := lv.UpdatedAt, rv.UpdatedAt
			m.UpdatedAt = max(lTS, rTS)
			var ok bool
			var c SyncConflict
			if m.AttachmentID, ok, c = mergeScalar(inB, bv.AttachmentID, lv.AttachmentID, rv.AttachmentID, lTS, rTS, "annotation", id, "attachment_id", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.Type, ok, c = mergeScalar(inB, bv.Type, lv.Type, rv.Type, lTS, rTS, "annotation", id, "type", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.Text, ok, c = mergeScalar(inB, bv.Text, lv.Text, rv.Text, lTS, rTS, "annotation", id, "text", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.Comment, ok, c = mergeScalar(inB, bv.Comment, lv.Comment, rv.Comment, lTS, rTS, "annotation", id, "comment", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.Color, ok, c = mergeScalar(inB, bv.Color, lv.Color, rv.Color, lTS, rTS, "annotation", id, "color", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.PageIndex, ok, c = mergeScalar(inB, bv.PageIndex, lv.PageIndex, rv.PageIndex, lTS, rTS, "annotation", id, "page_index", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.PageLabel, ok, c = mergeScalar(inB, bv.PageLabel, lv.PageLabel, rv.PageLabel, lTS, rTS, "annotation", id, "page_label", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.Rects, ok, c = mergeScalar(inB, bv.Rects, lv.Rects, rv.Rects, lTS, rTS, "annotation", id, "rects", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if m.SortIndex, ok, c = mergeScalar(inB, bv.SortIndex, lv.SortIndex, rv.SortIndex, lTS, rTS, "annotation", id, "sort_index", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			out[id] = m
		}
	}
	return out, conflicts
}

func mergeExtractionEdits(
	paperID string,
	bM, lM, rM map[string]map[string]SyncExtractionEdit,
	localDev, remoteDev string,
	now int64,
) (map[string]map[string]SyncExtractionEdit, []SyncConflict) {
	flatten := func(m map[string]map[string]SyncExtractionEdit) map[string]SyncExtractionEdit {
		flat := make(map[string]SyncExtractionEdit)
		for schemaID, paths := range m {
			for p, ed := range paths {
				flat[schemaID+"\x00"+p] = ed
			}
		}
		return flat
	}
	bF := flatten(bM)
	lF := flatten(lM)
	rF := flatten(rM)

	var conflicts []SyncConflict
	out := make(map[string]map[string]SyncExtractionEdit)
	for _, k := range unionKeys(bF, lF, rF) {
		schemaID, fieldPath, _ := strings.Cut(k, "\x00")
		entityID := paperID + ":" + schemaID + ":" + fieldPath
		bv, inB := bF[k]
		lv, inL := lF[k]
		rv, inR := rF[k]

		survive, delConflicts := resolveExistence(inB, inL, inR, equalJSON(bv, lv), equalJSON(bv, rv), "extraction_edit", entityID, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		var chosen SyncExtractionEdit
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			chosen = lv
		case keepRemote:
			chosen = rv
		case keepMerge:
			chosen = lv
			lTS, rTS := lv.UpdatedAt, rv.UpdatedAt
			chosen.UpdatedAt = max(lTS, rTS)
			var ok bool
			var c SyncConflict
			if chosen.Op, ok, c = mergeScalar(inB, bv.Op, lv.Op, rv.Op, lTS, rTS, "extraction_edit", entityID, "op", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if chosen.Value, ok, c = mergeAnyScalar(inB, bv.Value, lv.Value, rv.Value, lTS, rTS, "extraction_edit", entityID, "value", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if chosen.SchemaVersion, ok, c = mergeScalar(inB, bv.SchemaVersion, lv.SchemaVersion, rv.SchemaVersion, lTS, rTS, "extraction_edit", entityID, "schema_version", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
			if chosen.Locator, ok, c = mergeScalar(inB, bv.Locator, lv.Locator, rv.Locator, lTS, rTS, "extraction_edit", entityID, "locator", localDev, remoteDev, now); ok {
				conflicts = append(conflicts, c)
			}
		}
		if out[schemaID] == nil {
			out[schemaID] = make(map[string]SyncExtractionEdit)
		}
		out[schemaID][fieldPath] = chosen
	}
	return out, conflicts
}

func mergeNotes(paperID string, bM, lM, rM map[string]SyncNote, localDev, remoteDev string, now int64) (map[string]SyncNote, []SyncConflict, error) {
	var conflicts []SyncConflict
	out := make(map[string]SyncNote)

	for _, id := range unionKeys(bM, lM, rM) {
		bv, inB := bM[id]
		lv, inL := lM[id]
		rv, inR := rM[id]

		survive, delConflicts := resolveExistence(inB, inL, inR, bv.BodyMD == lv.BodyMD, bv.BodyMD == rv.BodyMD, "note", id, localDev, remoteDev, now)
		conflicts = append(conflicts, delConflicts...)
		switch survive {
		case keepNone:
			continue
		case keepLocal:
			out[id] = lv
		case keepRemote:
			out[id] = rv
		case keepMerge:
			if lv.BodyMD == rv.BodyMD {
				kept := lv
				kept.UpdatedAt = max(lv.UpdatedAt, rv.UpdatedAt)
				if kept.Origin == "" && rv.Origin != "" {
					kept.Origin = rv.Origin
				}
				out[id] = kept
				continue
			}
			if inB && lv.BodyMD == bv.BodyMD {
				out[id] = rv
				continue
			}
			if inB && rv.BodyMD == bv.BodyMD {
				out[id] = lv
				continue
			}

			// Both sides modified the same note: keep later, save earlier as "冲突副本" (spec §19.6).
			localWins := lv.UpdatedAt > rv.UpdatedAt || (lv.UpdatedAt == rv.UpdatedAt && lv.BodyMD >= rv.BodyMD)
			kept, loser, loserDev := rv, lv, localDev
			if localWins {
				kept, loser, loserDev = lv, rv, remoteDev
			}
			out[id] = kept

			copyID := deterministicConflictNoteID(paperID, id, loser.BodyMD, loserDev)
			conflictBody := fmt.Sprintf("# 冲突副本（%s）\n\n%s", loserDev, loser.BodyMD)
			if existing, ok := rM[copyID]; ok {
				out[copyID] = existing
			} else if existing, ok := lM[copyID]; ok {
				out[copyID] = existing
			} else {
				out[copyID] = SyncNote{
					ID:        copyID,
					PaperID:   paperID,
					BodyMD:    conflictBody,
					Origin:    loser.Origin,
					CreatedAt: loser.CreatedAt,
					UpdatedAt: max(kept.UpdatedAt, loser.UpdatedAt),
				}
			}
			conflicts = append(conflicts, SyncConflict{
				Entity:        "note",
				EntityID:      id,
				Field:         "body_md",
				Kept:          mustCanonical(kept.BodyMD),
				Discarded:     mustCanonical(loser.BodyMD),
				DiscardedFrom: loserDev,
				CreatedAt:     now,
			})
		}
	}
	return out, conflicts, nil
}

type existenceOutcome int

const (
	keepNone existenceOutcome = iota
	keepLocal
	keepRemote
	keepMerge
)

func resolveExistence(inB, inL, inR, localUnchanged, remoteUnchanged bool, entity, entityID, localDev, remoteDev string, now int64) (existenceOutcome, []SyncConflict) {
	switch {
	case inL && inR:
		return keepMerge, nil
	case inL && !inR:
		if !inB {
			return keepLocal, nil
		}
		if localUnchanged {
			return keepNone, nil
		}
		return keepLocal, []SyncConflict{{
			Entity:        entity,
			EntityID:      entityID,
			Field:         "deleted",
			Kept:          `"modified"`,
			Discarded:     `"deleted"`,
			DiscardedFrom: remoteDev,
			CreatedAt:     now,
		}}
	case !inL && inR:
		if !inB {
			return keepRemote, nil
		}
		if remoteUnchanged {
			return keepNone, nil
		}
		return keepRemote, []SyncConflict{{
			Entity:        entity,
			EntityID:      entityID,
			Field:         "deleted",
			Kept:          `"modified"`,
			Discarded:     `"deleted"`,
			DiscardedFrom: localDev,
			CreatedAt:     now,
		}}
	default:
		return keepNone, nil
	}
}

func mergeScalar[T any](
	inBase bool,
	baseVal, localVal, remoteVal T,
	localTS, remoteTS int64,
	entity, entityID, field, localDev, remoteDev string,
	now int64,
) (T, bool, SyncConflict) {
	kept, conflicted, c := mergeAnyScalar(inBase, baseVal, localVal, remoteVal, localTS, remoteTS, entity, entityID, field, localDev, remoteDev, now)
	return kept.(T), conflicted, c
}

func mergeAnyScalar(
	inBase bool,
	baseVal, localVal, remoteVal any,
	localTS, remoteTS int64,
	entity, entityID, field, localDev, remoteDev string,
	now int64,
) (any, bool, SyncConflict) {
	lCanon := mustCanonical(localVal)
	rCanon := mustCanonical(remoteVal)
	if lCanon == rCanon {
		return localVal, false, SyncConflict{}
	}
	if inBase {
		bCanon := mustCanonical(baseVal)
		if lCanon == bCanon {
			return remoteVal, false, SyncConflict{}
		}
		if rCanon == bCanon {
			return localVal, false, SyncConflict{}
		}
	}

	localWins := localTS > remoteTS || (localTS == remoteTS && lCanon >= rCanon)
	if localWins {
		return localVal, true, SyncConflict{
			Entity:        entity,
			EntityID:      entityID,
			Field:         field,
			Kept:          lCanon,
			Discarded:     rCanon,
			DiscardedFrom: remoteDev,
			CreatedAt:     now,
		}
	}
	return remoteVal, true, SyncConflict{
		Entity:        entity,
		EntityID:      entityID,
		Field:         field,
		Kept:          rCanon,
		Discarded:     lCanon,
		DiscardedFrom: localDev,
		CreatedAt:     now,
	}
}

func mergeStringAnyMap(
	inB bool,
	bM, lM, rM map[string]any,
	lTS, rTS int64,
	paperID, prefix, localDev, remoteDev string,
	now int64,
) (map[string]any, []SyncConflict) {
	var conflicts []SyncConflict
	out := make(map[string]any)
	for _, k := range unionKeys(bM, lM, rM) {
		bv, inBV := bM[k]
		lv, inLV := lM[k]
		rv, inRV := rM[k]
		switch {
		case inLV && inRV:
			v, conflicted, c := mergeAnyScalar(inB && inBV, bv, lv, rv, lTS, rTS, "paper", paperID, prefix+k, localDev, remoteDev, now)
			if conflicted {
				conflicts = append(conflicts, c)
			}
			out[k] = v
		case inLV && !inRV:
			if !inB || !inBV {
				out[k] = lv
			} else if mustCanonical(bv) != mustCanonical(lv) {
				out[k] = lv
				conflicts = append(conflicts, SyncConflict{
					Entity:        "paper",
					EntityID:      paperID,
					Field:         prefix + k,
					Kept:          mustCanonical(lv),
					Discarded:     "null",
					DiscardedFrom: remoteDev,
					CreatedAt:     now,
				})
			}
		case !inLV && inRV:
			if !inB || !inBV {
				out[k] = rv
			} else if mustCanonical(bv) != mustCanonical(rv) {
				out[k] = rv
				conflicts = append(conflicts, SyncConflict{
					Entity:        "paper",
					EntityID:      paperID,
					Field:         prefix + k,
					Kept:          mustCanonical(rv),
					Discarded:     "null",
					DiscardedFrom: localDev,
					CreatedAt:     now,
				})
			}
		}
	}
	if len(out) == 0 {
		return nil, conflicts
	}
	return out, conflicts
}

func mergeStringStringMap(
	inB bool,
	bM, lM, rM map[string]string,
	lTS, rTS int64,
	paperID, prefix, localDev, remoteDev string,
	now int64,
) (map[string]string, []SyncConflict) {
	toAny := func(m map[string]string) map[string]any {
		if len(m) == 0 {
			return nil
		}
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	merged, conflicts := mergeStringAnyMap(inB, toAny(bM), toAny(lM), toAny(rM), lTS, rTS, paperID, prefix, localDev, remoteDev, now)
	if len(merged) == 0 {
		return nil, conflicts
	}
	out := make(map[string]string, len(merged))
	for k, v := range merged {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out, conflicts
}

func renderMergedFiles(res *MergeResult, localTree TreeReader) error {
	snap := res.Snapshot
	writeJSON := func(rel string, v any) error {
		b, err := MarshalDeterministicJSON(v)
		if err != nil {
			return err
		}
		res.MergedFiles[rel] = b
		return nil
	}

	res.MergedFiles[".gitattributes"] = []byte(gitAttributesContent)
	res.MergedFiles[".gitignore"] = []byte(gitIgnoreContent)
	if err := writeJSON("armari.json", snap.Meta); err != nil {
		return err
	}
	if err := writeJSON("collections.json", nonNilSlice(snap.Collections)); err != nil {
		return err
	}
	if err := writeJSON("tags.json", nonNilSlice(snap.Tags)); err != nil {
		return err
	}
	if err := writeJSON("smart-filters.json", nonNilSlice(snap.SmartFilters)); err != nil {
		return err
	}
	if err := writeJSON("extraction-schemas.json", nonNilSlice(snap.ExtractionSchemas)); err != nil {
		return err
	}

	keepAttachments := make(map[string]struct{})
	for _, ac := range res.AttachmentCopies {
		keepAttachments[ac.TargetPath] = struct{}{}
	}

	for _, pid := range SortedMapKeys(snap.Papers) {
		b := snap.Papers[pid]
		pDir := PaperRelDir(pid)
		normalizePaperSlices(&b.Paper)
		if err := writeJSON(path.Join(pDir, "paper.json"), b.Paper); err != nil {
			return err
		}
		if len(b.Annotations) > 0 {
			if err := writeJSON(path.Join(pDir, "annotations.json"), b.Annotations); err != nil {
				return err
			}
		}
		if len(b.ExtractionEdits) > 0 {
			if err := writeJSON(path.Join(pDir, "extraction-edits.json"), b.ExtractionEdits); err != nil {
				return err
			}
		}
		for _, nid := range SortedMapKeys(b.Notes) {
			note := b.Notes[nid]
			res.MergedFiles[path.Join(pDir, "notes", nid+".md")] = FormatNoteFile(note)
		}
	}

	if localTree != nil {
		localFiles, err := localTree.ListFiles()
		if err != nil {
			return err
		}
		for _, lf := range localFiles {
			if _, ok := res.MergedFiles[lf]; ok {
				continue
			}
			if _, ok := keepAttachments[lf]; ok {
				continue
			}
			res.DeletedFiles = append(res.DeletedFiles, lf)
		}
		sort.Strings(res.DeletedFiles)
	}
	return nil
}

func deduplicateCitationKeys(
	merged map[string]*SyncPaperBundle,
	local map[string]*SyncPaperBundle,
	remote map[string]*SyncPaperBundle,
	localDevice, remoteDevice string,
	now int64,
) []SyncConflict {
	byKey := make(map[string][]*SyncPaperBundle)
	usedKeys := make(map[string]bool)
	for _, pid := range SortedMapKeys(merged) {
		b := merged[pid]
		if b == nil || b.Paper.DeletedAt != nil {
			continue
		}
		ck := strings.TrimSpace(b.Paper.CitationKey)
		if ck == "" {
			continue
		}
		usedKeys[ck] = true
		byKey[ck] = append(byKey[ck], b)
	}

	var conflicts []SyncConflict
	for _, ck := range SortedMapKeys(byKey) {
		group := byKey[ck]
		if len(group) <= 1 {
			continue
		}
		// Deterministic winner: earliest added_at, then lexicographically smallest ID.
		sort.Slice(group, func(i, j int) bool {
			if group[i].Paper.AddedAt != group[j].Paper.AddedAt {
				return group[i].Paper.AddedAt < group[j].Paper.AddedAt
			}
			return group[i].Paper.ID < group[j].Paper.ID
		})
		for _, loser := range group[1:] {
			newKey := allocateUniqueCitationKey(ck, usedKeys)
			usedKeys[newKey] = true

			discardedFrom := remoteDevice
			if lb, ok := local[loser.Paper.ID]; ok && lb != nil && strings.TrimSpace(lb.Paper.CitationKey) == ck {
				if rb, rok := remote[loser.Paper.ID]; !rok || rb == nil || strings.TrimSpace(rb.Paper.CitationKey) != ck {
					discardedFrom = localDevice
				}
			}

			loser.Paper.CitationKey = newKey
			if loser.Paper.UpdatedAt < now {
				loser.Paper.UpdatedAt = now
			} else {
				loser.Paper.UpdatedAt++
			}
			conflicts = append(conflicts, SyncConflict{
				Entity:        "paper",
				EntityID:      loser.Paper.ID,
				Field:         "citation_key",
				Kept:          mustCanonical(newKey),
				Discarded:     mustCanonical(ck),
				DiscardedFrom: discardedFrom,
				CreatedAt:     now,
			})
		}
	}
	return conflicts
}

func deterministicConflictNoteID(paperID, origNoteID, loserBodyMD, loserDev string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("armari:conflict-note:v1\x00"))
	_, _ = h.Write([]byte(paperID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(origNoteID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(loserDev))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(loserBodyMD))
	sum := h.Sum(nil)
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // UUID version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return uuid.UUID(b).String()
}

func deterministicConflictAttachmentID(paperID, origAttID, loserSHA string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("armari:conflict-attachment:v1\x00"))
	_, _ = h.Write([]byte(paperID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(origAttID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(loserSHA))))
	sum := h.Sum(nil)
	var b [16]byte
	copy(b[:], sum[:16])
	b[6] = (b[6] & 0x0f) | 0x50 // UUID version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return uuid.UUID(b).String()
}

func allocateUniqueCitationKey(baseKey string, used map[string]bool) string {
	for ch := 'b'; ch <= 'z'; ch++ {
		cand := baseKey + string(ch)
		if !used[cand] {
			return cand
		}
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d", baseKey, n)
		if !used[cand] {
			return cand
		}
	}
}

func normalizePaperSlices(p *SyncPaper) {
	if p.Creators == nil {
		p.Creators = []SyncCreator{}
	}
	if p.Tags == nil {
		p.Tags = []SyncTagRef{}
	}
	if p.Collections == nil {
		p.Collections = []string{}
	}
	if p.Attachments == nil {
		p.Attachments = []SyncAttachment{}
	}
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func attachmentUnchangedForMerge(base, cur SyncAttachment) bool {
	basePath := filepath.ToSlash(strings.TrimSpace(base.Path))
	curPath := filepath.ToSlash(strings.TrimSpace(cur.Path))
	if base.LinkMode == model.LinkLinked && basePath != "" {
		basePath = filepath.Base(basePath)
	}
	if cur.LinkMode == model.LinkLinked && curPath != "" {
		curPath = filepath.Base(curPath)
	}
	return strings.EqualFold(strings.TrimSpace(base.SHA256), strings.TrimSpace(cur.SHA256)) &&
		base.Size == cur.Size &&
		base.Role == cur.Role &&
		base.LinkMode == cur.LinkMode &&
		base.ContentType == cur.ContentType &&
		basePath == curPath
}

func inSetThreeWay(inBase, inLocal, inRemote bool) bool {
	if inLocal && inRemote {
		return true
	}
	if inLocal && !inRemote {
		return !inBase
	}
	if !inLocal && inRemote {
		return !inBase
	}
	return false
}

func normalizeOrigin(origin string) string {
	if origin == "user" {
		return ""
	}
	return origin
}

func normalizePaperForCompare(p SyncPaper) SyncPaper {
	if len(p.Attachments) > 0 {
		atts := make([]SyncAttachment, len(p.Attachments))
		copy(atts, p.Attachments)
		for i := range atts {
			if atts[i].LinkMode == "linked" && atts[i].Path != "" {
				// Linked paths are device-local in SQLite and exported as basenames;
				// compare by basename so origin devices are not overwritten on pull.
				atts[i].Path = filepath.Base(atts[i].Path)
			}
		}
		p.Attachments = atts
	}
	if len(p.Tags) > 0 {
		tags := make([]SyncTagRef, len(p.Tags))
		copy(tags, p.Tags)
		for i := range tags {
			tags[i].Origin = normalizeOrigin(tags[i].Origin)
		}
		p.Tags = tags
	}
	if len(p.CollectionOrigins) > 0 {
		co := make(map[string]string, len(p.CollectionOrigins))
		for k, v := range p.CollectionOrigins {
			if nv := normalizeOrigin(v); nv != "" {
				co[k] = nv
			}
		}
		if len(co) == 0 {
			p.CollectionOrigins = nil
		} else {
			p.CollectionOrigins = co
		}
	}
	return p
}

func normalizeNotesForCompare(notes map[string]SyncNote) map[string]SyncNote {
	if len(notes) == 0 {
		return notes
	}
	out := make(map[string]SyncNote, len(notes))
	for k, n := range notes {
		n.Origin = normalizeOrigin(n.Origin)
		out[k] = n
	}
	return out
}

func bundlesEqual(a, b *SyncPaperBundle) bool {
	if a == nil || b == nil {
		return a == b
	}
	ca := *a
	cb := *b
	ca.Paper = normalizePaperForCompare(ca.Paper)
	cb.Paper = normalizePaperForCompare(cb.Paper)
	ca.Notes = normalizeNotesForCompare(ca.Notes)
	cb.Notes = normalizeNotesForCompare(cb.Notes)
	return equalJSON(&ca, &cb)
}

func paperNonDeleteEqual(a, b SyncPaper) bool {
	a = normalizePaperForCompare(a)
	b = normalizePaperForCompare(b)
	a.DeletedAt = nil
	b.DeletedAt = nil
	a.UpdatedAt = 0
	b.UpdatedAt = 0
	return equalJSON(a, b)
}

func bundleNonDeleteEqual(a, b *SyncPaperBundle) bool {
	if a == nil || b == nil {
		return a == b
	}
	if !paperNonDeleteEqual(a.Paper, b.Paper) {
		return false
	}
	if !equalJSON(a.Annotations, b.Annotations) {
		return false
	}
	if !equalJSON(a.ExtractionEdits, b.ExtractionEdits) {
		return false
	}
	return equalJSON(normalizeNotesForCompare(a.Notes), normalizeNotesForCompare(b.Notes))
}

func equalJSON(a, b any) bool {
	return mustCanonical(a) == mustCanonical(b)
}

func mustCanonical(v any) string {
	s, err := canonicalJSONString(v)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return s
}

func clonePaperBundle(src *SyncPaperBundle) SyncPaperBundle {
	raw, _ := json.Marshal(src)
	var dst SyncPaperBundle
	_ = decodeJSONUseNumber(raw, &dst)
	if dst.Annotations == nil {
		dst.Annotations = make(map[string]SyncAnnotation)
	}
	if dst.ExtractionEdits == nil {
		dst.ExtractionEdits = make(map[string]map[string]SyncExtractionEdit)
	}
	if dst.Notes == nil {
		dst.Notes = make(map[string]SyncNote)
	}
	return dst
}

func remapTagRefs(refs []SyncTagRef, remap map[string]string) []SyncTagRef {
	if len(remap) == 0 || len(refs) == 0 {
		return refs
	}
	seen := make(map[string]SyncTagRef, len(refs))
	for _, r := range refs {
		id := r.ID
		if target, ok := remap[id]; ok {
			id = target
		}
		if _, exists := seen[id]; !exists {
			seen[id] = SyncTagRef{ID: id, Source: r.Source, Origin: normalizeOrigin(r.Origin)}
		}
	}
	out := make([]SyncTagRef, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func remapPaperTags(p *SyncPaper, remap map[string]string) {
	p.Tags = remapTagRefs(p.Tags, remap)
}

func sliceToMap[T any](items []T, keyFn func(T) string) map[string]T {
	m := make(map[string]T, len(items))
	for _, item := range items {
		m[keyFn(item)] = item
	}
	return m
}

// SortedMapKeys returns the keys of m in ascending order.
func SortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func unionKeys[V any](maps ...map[string]V) []string {
	seen := make(map[string]struct{})
	for _, m := range maps {
		for k := range m {
			seen[k] = struct{}{}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func toStringSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, s := range items {
		m[s] = true
	}
	return m
}

func filterBySet(items []string, keep map[string]bool) []string {
	var out []string
	for _, s := range items {
		if keep[s] {
			out = append(out, s)
		}
	}
	return out
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}
