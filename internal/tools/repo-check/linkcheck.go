package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var (
	mdFenceRe       = regexp.MustCompile(`^\s*(?:` + "```" + `|~~~)`)
	mdHeadingRe     = regexp.MustCompile(`^\s{0,3}(#{1,6})\s+(.*?)\s*$`)
	htmlAnchorRe    = regexp.MustCompile(`<(?:a|h[1-6]|div|span)\b[^>]*\b(?:id|name)=["']([^"']+)["']`)
	mdLinkRe        = regexp.MustCompile(`!?\[(?:[^\[\]]|\[[^\]]*\])*\]\(([^()\s]+(?:\([^()]*\)[^()\s]*)*)(?:\s+"[^"]*")?\)`)
	htmlImgSrcRe    = regexp.MustCompile(`<(?:img|a)\b[^>]*\b(?:src|href)=["']([^"']+)["']`)
	inlineCodeRe    = regexp.MustCompile("`[^`]+`")
	inlineLinkRepRe = regexp.MustCompile(`\[([^\]]+)\]\([^)]+\)`)
	trailingHashRe  = regexp.MustCompile(`\s+#+\s*$`)
	lineAnchorRe    = regexp.MustCompile(`^L\d+(?:-L\d+)?$`)
)

type mdIndex struct {
	anchors map[string]bool
}

func checkMarkdownLinks(rootDir string, tracked []string) []string {
	var mdFiles []string
	trackedSet := make(map[string]bool, len(tracked))
	for _, rel := range tracked {
		rel = filepath.ToSlash(rel)
		trackedSet[rel] = true
		if strings.HasSuffix(strings.ToLower(rel), ".md") {
			mdFiles = append(mdFiles, rel)
		}
	}
	sort.Strings(mdFiles)

	indexes := make(map[string]mdIndex, len(mdFiles))
	contents := make(map[string]string, len(mdFiles))
	var violations []string

	for _, rel := range mdFiles {
		abs := filepath.Join(rootDir, filepath.FromSlash(rel))
		data, err := os.ReadFile(abs)
		if err != nil {
			violations = append(violations, fmt.Sprintf("%s: read markdown failed: %v", rel, err))
			continue
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		contents[rel] = text
		indexes[rel] = indexMarkdownAnchors(text)
	}

	for _, rel := range mdFiles {
		text, ok := contents[rel]
		if !ok {
			continue
		}
		for _, ref := range extractMarkdownRefs(text) {
			if msg := validateMarkdownRef(rootDir, rel, ref, indexes); msg != "" {
				violations = append(violations, msg)
			}
		}
	}

	sort.Strings(violations)
	return violations
}

type mdRef struct {
	line   int
	target string
}

func extractMarkdownRefs(text string) []mdRef {
	lines := strings.Split(text, "\n")
	var refs []mdRef
	inFence := false
	for i, line := range lines {
		if mdFenceRe.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		cleaned := inlineCodeRe.ReplaceAllStringFunc(line, func(m string) string {
			return strings.Repeat(" ", len(m))
		})
		for _, m := range mdLinkRe.FindAllStringSubmatch(cleaned, -1) {
			refs = append(refs, mdRef{line: i + 1, target: m[1]})
		}
		for _, m := range htmlImgSrcRe.FindAllStringSubmatch(cleaned, -1) {
			refs = append(refs, mdRef{line: i + 1, target: m[1]})
		}
	}
	return refs
}

func validateMarkdownRef(rootDir, srcRel string, ref mdRef, indexes map[string]mdIndex) string {
	raw := strings.TrimSpace(ref.target)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "<") && strings.HasSuffix(raw, ">") {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
	}
	lower := strings.ToLower(raw)
	for _, prefix := range []string{"http://", "https://", "mailto:", "tel:", "data:", "javascript:", "armari://", "//"} {
		if strings.HasPrefix(lower, prefix) {
			return ""
		}
	}

	pathPart := raw
	anchor := ""
	if idx := strings.IndexByte(raw, '#'); idx >= 0 {
		pathPart = raw[:idx]
		anchor = raw[idx+1:]
	}
	if qIdx := strings.IndexByte(pathPart, '?'); qIdx >= 0 {
		pathPart = pathPart[:qIdx]
	}

	// GitHub theme fragments on images (#gh-dark-mode-only / #gh-light-mode-only).
	isGHThemeAnchor := anchor == "gh-dark-mode-only" || anchor == "gh-light-mode-only"

	targetRel := srcRel
	if pathPart != "" {
		if strings.HasPrefix(pathPart, "/") {
			targetRel = filepath.ToSlash(strings.TrimPrefix(pathPart, "/"))
		} else {
			baseDir := filepath.ToSlash(filepath.Dir(srcRel))
			if baseDir == "." {
				targetRel = filepath.ToSlash(filepath.Clean(pathPart))
			} else {
				targetRel = filepath.ToSlash(filepath.Clean(baseDir + "/" + pathPart))
			}
		}
		if targetRel == ".." || strings.HasPrefix(targetRel, "../") {
			return fmt.Sprintf("%s:%d: link %q escapes repository root", srcRel, ref.line, raw)
		}
		abs := filepath.Join(rootDir, filepath.FromSlash(targetRel))
		if _, err := os.Stat(abs); err != nil {
			return fmt.Sprintf("%s:%d: broken link target %q (resolved to %s)", srcRel, ref.line, raw, targetRel)
		}
	}

	if anchor != "" && !isGHThemeAnchor && strings.HasSuffix(strings.ToLower(targetRel), ".md") {
		if lineAnchorRe.MatchString(anchor) {
			return ""
		}
		idx, ok := indexes[targetRel]
		if !ok {
			data, err := os.ReadFile(filepath.Join(rootDir, filepath.FromSlash(targetRel)))
			if err != nil {
				return fmt.Sprintf("%s:%d: read %s for anchor #%s: %v", srcRel, ref.line, targetRel, anchor, err)
			}
			idx = indexMarkdownAnchors(strings.ReplaceAll(string(data), "\r\n", "\n"))
			indexes[targetRel] = idx
		}
		if !idx.anchors[strings.ToLower(anchor)] {
			return fmt.Sprintf("%s:%d: broken anchor %q in %s", srcRel, ref.line, "#"+anchor, targetRel)
		}
	}
	return ""
}

func indexMarkdownAnchors(text string) mdIndex {
	anchors := make(map[string]bool)
	slugCounts := make(map[string]int)
	inFence := false
	for _, line := range strings.Split(text, "\n") {
		if mdFenceRe.MatchString(line) {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		for _, m := range htmlAnchorRe.FindAllStringSubmatch(line, -1) {
			anchors[strings.ToLower(m[1])] = true
		}
		if m := mdHeadingRe.FindStringSubmatch(line); m != nil {
			heading := trailingHashRe.ReplaceAllString(m[2], "")
			slug := githubHeadingSlug(heading)
			if slug == "" {
				continue
			}
			count := slugCounts[slug]
			slugCounts[slug] = count + 1
			if count > 0 {
				anchors[fmt.Sprintf("%s-%d", slug, count)] = true
			} else {
				anchors[slug] = true
			}
		}
	}
	return mdIndex{anchors: anchors}
}

// githubHeadingSlug matches GitHub's heading anchor generation: lowercase,
// strip inline markdown syntax, convert spaces to '-', keep letters/digits/'-'/'_'.
func githubHeadingSlug(heading string) string {
	s := inlineLinkRepRe.ReplaceAllString(heading, "$1")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.ReplaceAll(s, "*", "")
	s = strings.ToLower(strings.TrimSpace(s))

	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-':
			b.WriteRune(r)
		case unicode.IsSpace(r):
			b.WriteByte('-')
		}
	}
	return b.String()
}
