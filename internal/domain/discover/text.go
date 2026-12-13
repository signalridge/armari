package discover

import (
	"strings"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func matchesYearFilter(year *int, q Query) bool {
	if q.YearFrom == nil && q.YearTo == nil {
		return true
	}
	if year == nil || *year <= 0 {
		return false
	}
	if q.YearFrom != nil && *year < *q.YearFrom {
		return false
	}
	if q.YearTo != nil && *year > *q.YearTo {
		return false
	}
	return true
}

func matchesAuthorFilter(creators []model.Creator, authorQuery string) bool {
	aq := strings.ToLower(provider.CleanText(authorQuery))
	if aq == "" {
		return true
	}
	tokens := strings.Fields(aq)
	for _, c := range creators {
		full := strings.ToLower(strings.TrimSpace(c.Given + " " + c.Family + " " + c.Literal))
		if full == "" {
			continue
		}
		allMatch := true
		for _, tok := range tokens {
			if !strings.Contains(full, tok) {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true
		}
	}
	return false
}

func validHTTPSPDF(raw string) string {
	u := strings.TrimSpace(raw)
	if strings.HasPrefix(u, "https://") {
		return u
	}
	return ""
}
