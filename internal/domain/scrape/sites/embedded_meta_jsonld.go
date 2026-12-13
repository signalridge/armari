package sites

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
)

// applyZoteroJSONLDBlock parses Schema.org JSON-LD blocks including @graph, nested isPartOf,
// author/editor objects, identifiers, pagination, and open license metadata.
func applyZoteroJSONLDBlock(block string, patch *Patch) (openAccess bool, criterion, itemType string, isGuess, matched bool) {
	var raw any
	if json.Unmarshal([]byte(block), &raw) != nil {
		return false, "", "", false, false
	}
	var objs []map[string]any
	switch v := raw.(type) {
	case map[string]any:
		objs = append(objs, v)
		if g, ok := v["@graph"].([]any); ok {
			for _, item := range g {
				if m, ok := item.(map[string]any); ok {
					objs = append(objs, m)
				}
			}
		}
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				objs = append(objs, m)
			}
		}
	}

	for _, obj := range objs {
		jType, jGuess, ok := classifyJSONLDType(obj["@type"])
		if !ok {
			continue
		}
		matched = true
		if itemType == "" {
			itemType = jType
			isGuess = jGuess
		}

		if patch.Title == "" {
			if h, ok := obj["headline"].(string); ok && h != "" {
				patch.Title = cleanText(h)
			} else if n, ok := obj["name"].(string); ok && n != "" {
				patch.Title = cleanText(n)
			}
		}
		if patch.Abstract == "" {
			if a, ok := obj["abstract"].(string); ok && a != "" {
				patch.Abstract = cleanText(a)
			} else if d, ok := obj["description"].(string); ok && d != "" {
				patch.Abstract = cleanText(d)
			}
		}
		if patch.Date == "" {
			if d, ok := obj["datePublished"].(string); ok && d != "" {
				patch.Date, patch.Year = normalizeZoteroDate(d)
			}
		}
		extractJSONLDPartOf(obj["isPartOf"], patch)

		if patch.Publisher == "" {
			if pub, ok := obj["publisher"].(map[string]any); ok {
				if n, ok := pub["name"].(string); ok && n != "" {
					patch.Publisher = cleanText(n)
				}
			} else if pubStr, ok := obj["publisher"].(string); ok && pubStr != "" {
				patch.Publisher = cleanText(pubStr)
			}
		}
		if patch.Pages == "" {
			if pg, ok := obj["pagination"].(string); ok && pg != "" {
				patch.Pages = cleanText(pg)
			} else {
				sp := anyToString(obj["pageStart"])
				ep := anyToString(obj["pageEnd"])
				if sp != "" && ep != "" {
					patch.Pages = sp + "-" + ep
				} else if sp != "" {
					patch.Pages = sp
				}
			}
		}
		if patch.Language == "" {
			if l, ok := obj["inLanguage"].(string); ok && l != "" {
				patch.Language = cleanText(l)
			}
		}
		if patch.URL == "" {
			if u, ok := obj["url"].(string); ok && u != "" {
				patch.URL = strings.TrimSpace(u)
			}
		}
		if patch.DOI == "" {
			for _, candidate := range extractJSONLDIdentifiers(obj) {
				if norm, ok := cleanZoteroDOI(candidate); ok {
					patch.DOI = norm
					break
				}
			}
		}
		if isbn := anyToString(obj["isbn"]); isbn != "" {
			if c := cleanISBN(isbn); c != "" && patch.Extra["isbn"] == nil {
				patch.Extra["isbn"] = c
			}
		}
		if issn := anyToString(obj["issn"]); issn != "" {
			if c := cleanISSN(issn); c != "" && patch.Extra["issn"] == nil {
				patch.Extra["issn"] = c
			}
		}
		if len(patch.Creators) == 0 {
			patch.Creators = append(patch.Creators, extractJSONLDCreators(obj["author"], "author")...)
			patch.Creators = append(patch.Creators, extractJSONLDCreators(obj["editor"], "editor")...)
		}

		if free, _ := obj["isAccessibleForFree"].(bool); free {
			if lic, _ := obj["license"].(string); isOpenLicenseURL(lic) {
				openAccess = true
				criterion = "site.jsonld_open_license"
				if enc, ok := obj["encoding"].(map[string]any); ok {
					if cu, ok := enc["contentUrl"].(string); ok && strings.HasPrefix(strings.ToLower(cu), "https://") {
						setPatchOA(patch, cu, "site", criterion)
					}
				}
			}
		}
	}
	return openAccess, criterion, itemType, isGuess, matched
}

func classifyJSONLDType(v any) (paperType string, isGuess, ok bool) {
	check := func(s string) (string, bool, bool) {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "scholarlyarticle", "medicalscholarlyarticle":
			return "article", false, true
		case "article", "newsarticle", "analysisnewsarticle", "reportagenewsarticle":
			return "article", true, true
		case "techreport", "report":
			return "report", false, true
		case "book":
			return "book", false, true
		case "chapter":
			return "chapter", false, true
		case "blogposting", "socialmediaposting":
			return "other", false, true
		default:
			return "", false, false
		}
	}
	switch t := v.(type) {
	case string:
		return check(t)
	case []any:
		for _, item := range t {
			if s, isStr := item.(string); isStr {
				if pt, g, matched := check(s); matched {
					return pt, g, true
				}
			}
		}
	}
	return "", false, false
}

func extractJSONLDPartOf(partRaw any, patch *Patch) {
	part, ok := partRaw.(map[string]any)
	if !ok {
		return
	}
	if patch.Venue == "" {
		if n, ok := part["name"].(string); ok && n != "" {
			patch.Venue = cleanText(n)
		}
	}
	if patch.Volume == "" {
		if vol := anyToString(part["volumeNumber"]); vol != "" {
			patch.Volume = vol
		}
	}
	if patch.Issue == "" {
		if iss := anyToString(part["issueNumber"]); iss != "" {
			patch.Issue = iss
		}
	}
	if issn := anyToString(part["issn"]); issn != "" {
		if c := cleanISSN(issn); c != "" && patch.Extra["issn"] == nil {
			patch.Extra["issn"] = c
		}
	}
	if nested, ok := part["isPartOf"]; ok {
		extractJSONLDPartOf(nested, patch)
	}
}

func extractJSONLDCreators(raw any, role string) []model.Creator {
	var items []any
	switch v := raw.(type) {
	case []any:
		items = v
	case map[string]any, string:
		items = []any{v}
	default:
		return nil
	}
	var out []model.Creator
	for _, item := range items {
		switch a := item.(type) {
		case string:
			if cleanText(a) != "" {
				out = append(out, cleanZoteroAuthor(a, role, strings.Contains(a, ",")))
			}
		case map[string]any:
			fam := cleanText(anyToString(a["familyName"]))
			giv := cleanText(anyToString(a["givenName"]))
			if fam != "" || giv != "" {
				out = append(out, model.Creator{Family: fam, Given: giv, Role: role})
				continue
			}
			if n := cleanText(anyToString(a["name"])); n != "" {
				out = append(out, cleanZoteroAuthor(n, role, strings.Contains(n, ",")))
			}
		}
	}
	return out
}

func extractJSONLDIdentifiers(obj map[string]any) []string {
	var cands []string
	add := func(v any) {
		switch x := v.(type) {
		case string:
			if strings.TrimSpace(x) != "" {
				cands = append(cands, x)
			}
		case map[string]any:
			if val := anyToString(x["value"]); val != "" {
				cands = append(cands, val)
			}
		case []any:
			for _, elem := range x {
				if s, ok := elem.(string); ok {
					cands = append(cands, s)
				} else if m, ok := elem.(map[string]any); ok {
					if val := anyToString(m["value"]); val != "" {
						cands = append(cands, val)
					}
				}
			}
		}
	}
	add(obj["identifier"])
	add(obj["sameAs"])
	if id, ok := obj["@id"].(string); ok {
		cands = append(cands, id)
	}
	return cands
}

func anyToString(v any) string {
	switch x := v.(type) {
	case string:
		return cleanText(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	default:
		return ""
	}
}
