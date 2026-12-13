package extract

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ExportJSON formats the overlaid ExtractionView (data, evidence, verification
// statuses, and edit annotations) as indented JSON (spec.md §10.5).
func ExportJSON(view *ExtractionView) ([]byte, error) {
	if view == nil {
		return nil, fmt.Errorf("extract: nil view")
	}
	return json.MarshalIndent(view, "", "  ")
}

// ExportMarkdown renders the overlaid ExtractionView into Markdown including
// every item's verification check status and annotations (spec.md §10.5).
func ExportMarkdown(view *ExtractionView) string {
	if view == nil || !view.Extracted {
		return "尚未抽取\n"
	}

	var b strings.Builder
	title := view.SchemaName
	if title == "" {
		title = view.SchemaID
	}
	fmt.Fprintf(&b, "# %s (v%d)\n\n", title, view.SchemaVersion)

	evMap := indexEvidenceByPath(view.Evidence)
	annMap := indexAnnotationsByPath(view.ItemAnnotations)

	if view.Card != nil {
		writeMarkdownPaperCard(&b, view.Card, evMap, annMap)
		return b.String()
	}

	if len(view.Data) > 0 {
		var pretty any
		if json.Unmarshal(view.Data, &pretty) == nil {
			if formatted, err := json.MarshalIndent(pretty, "", "  "); err == nil {
				b.WriteString("```json\n")
				b.Write(formatted)
				b.WriteString("\n```\n\n")
			}
		}
	}
	if len(view.Evidence) > 0 {
		b.WriteString("## Evidence\n\n")
		for _, ev := range view.Evidence {
			fmt.Fprintf(&b, "- `%s` [%s]: %s\n", ev.Path, ev.Check, ev.Quote)
		}
	}
	return b.String()
}

func writeMarkdownPaperCard(b *strings.Builder, card *PaperCard, evMap map[string]Evidence, annMap map[string]ItemAnnotation) {
	if card.TLDR != "" {
		fmt.Fprintf(b, "- **TL;DR**: %s%s\n", card.TLDR, formatStatusSuffix("tldr", evMap, annMap))
	}
	if card.PaperType != "" {
		fmt.Fprintf(b, "- **Paper Type**: %s%s\n", card.PaperType, formatStatusSuffix("paper_type", evMap, annMap))
	}
	if card.ResearchProblem != "" {
		fmt.Fprintf(b, "- **Research Problem**: %s%s\n", card.ResearchProblem, formatStatusSuffix("research_problem", evMap, annMap))
	}
	if card.CodeURL != "" {
		fmt.Fprintf(b, "- **Code**: %s%s\n", card.CodeURL, formatStatusSuffix("code_url", evMap, annMap))
	}
	if len(card.Keywords) > 0 {
		fmt.Fprintf(b, "- **Keywords**: %s\n", strings.Join(card.Keywords, ", "))
	}
	b.WriteByte('\n')

	if len(card.Contributions) > 0 {
		b.WriteString("## Contributions\n\n")
		for _, item := range card.Contributions {
			p := FormatKeyPath("contributions", item.K, "")
			fmt.Fprintf(b, "- %s%s\n", item.Text, formatStatusSuffix(p, evMap, annMap))
		}
		b.WriteByte('\n')
	}

	if len(card.Methods) > 0 {
		b.WriteString("## Methods\n\n")
		for _, item := range card.Methods {
			p := FormatKeyPath("methods", item.K, "")
			if item.Description != "" {
				fmt.Fprintf(b, "- **%s**: %s%s\n", item.Name, item.Description, formatStatusSuffix(p, evMap, annMap))
			} else {
				fmt.Fprintf(b, "- **%s**%s\n", item.Name, formatStatusSuffix(p, evMap, annMap))
			}
		}
		b.WriteByte('\n')
	}

	if len(card.Datasets) > 0 {
		b.WriteString("## Datasets\n\n")
		for _, item := range card.Datasets {
			p := FormatKeyPath("datasets", item.K, "")
			role := item.Role
			if role == "" {
				role = "-"
			}
			fmt.Fprintf(b, "- **%s** (%s)%s\n", item.Name, role, formatStatusSuffix(p, evMap, annMap))
		}
		b.WriteByte('\n')
	}

	if len(card.Results) > 0 {
		b.WriteString("## Results\n\n")
		b.WriteString("| Task | Dataset | Metric | System | Value | Proposed | Check |\n")
		b.WriteString("|---|---|---|---|---|---|---|\n")
		for _, r := range card.Results {
			p := FormatKeyPath("results", r.K, "")
			val := r.Value
			if r.Unit != "" && !strings.HasSuffix(val, r.Unit) {
				val = val + " " + r.Unit
			}
			check := checkStatusForPath(p, evMap)
			if ann, ok := annMap[p]; ok {
				var tags []string
				if ann.Edited {
					tags = append(tags, "edited")
				}
				if ann.FromPreviousVersion {
					tags = append(tags, "from_previous_version")
				}
				if ann.SchemaVersionMismatch {
					tags = append(tags, fmt.Sprintf("schema_v%d", ann.EditSchemaVersion))
				}
				if len(tags) > 0 {
					check = fmt.Sprintf("%s (%s)", check, strings.Join(tags, ", "))
				}
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %t | %s |\n",
				escapeMDCell(r.Task),
				escapeMDCell(r.Dataset),
				escapeMDCell(r.Metric),
				escapeMDCell(r.System),
				escapeMDCell(val),
				r.IsProposed,
				escapeMDCell(check),
			)
		}
		b.WriteByte('\n')
	}

	if len(card.Limitations) > 0 {
		b.WriteString("## Limitations\n\n")
		for _, item := range card.Limitations {
			p := FormatKeyPath("limitations", item.K, "")
			fmt.Fprintf(b, "- %s%s\n", item.Text, formatStatusSuffix(p, evMap, annMap))
		}
		b.WriteByte('\n')
	}

	if len(card.FutureWork) > 0 {
		b.WriteString("## Future Work\n\n")
		for _, item := range card.FutureWork {
			p := FormatKeyPath("future_work", item.K, "")
			fmt.Fprintf(b, "- %s%s\n", item.Text, formatStatusSuffix(p, evMap, annMap))
		}
		b.WriteByte('\n')
	}
}

func indexEvidenceByPath(list []Evidence) map[string]Evidence {
	out := make(map[string]Evidence, len(list))
	for _, ev := range list {
		if existing, ok := out[ev.Path]; !ok || checkRank(ev.Check) > checkRank(existing.Check) {
			out[ev.Path] = ev
		}
		if pp, err := ParsePath(ev.Path); err == nil && pp.HasKey && pp.SubField != "" {
			base := FormatKeyPath(pp.Field, pp.Key, "")
			if existing, ok := out[base]; !ok || checkRank(ev.Check) > checkRank(existing.Check) {
				out[base] = ev
			}
		}
	}
	return out
}

func indexAnnotationsByPath(list []ItemAnnotation) map[string]ItemAnnotation {
	out := make(map[string]ItemAnnotation, len(list))
	for _, a := range list {
		out[a.Path] = a
	}
	return out
}

func checkStatusForPath(path string, evMap map[string]Evidence) string {
	if ev, ok := evMap[path]; ok && ev.Check != "" {
		return ev.Check
	}
	return CheckNoQuote
}

func formatStatusSuffix(path string, evMap map[string]Evidence, annMap map[string]ItemAnnotation) string {
	var parts []string
	if ev, ok := evMap[path]; ok && ev.Check != "" {
		parts = append(parts, ev.Check)
	}
	if ann, ok := annMap[path]; ok {
		if ann.Edited {
			parts = append(parts, "edited")
		}
		if ann.FromPreviousVersion {
			parts = append(parts, "from_previous_version")
		}
		if ann.SchemaVersionMismatch {
			parts = append(parts, fmt.Sprintf("schema_v%d", ann.EditSchemaVersion))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " [" + strings.Join(parts, ", ") + "]"
}

func escapeMDCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func checkRank(check string) int {
	switch check {
	case CheckConfirmed:
		return 4
	case CheckValueInQuote:
		return 3
	case CheckQuoteFound:
		return 2
	case CheckNoQuote:
		return 1
	default:
		return 0
	}
}
