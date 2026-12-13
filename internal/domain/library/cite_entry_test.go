package library

import (
	"reflect"
	"testing"

	"github.com/signalridge/armari/internal/domain/cite"
	"github.com/signalridge/armari/internal/domain/model"
)

func TestPaperToCiteEntry(t *testing.T) {
	year := 2025
	p := model.Paper{
		ID:    "p-1",
		Type:  "",
		Title: "Default Type Paper",
		Year:  &year,
		Creators: []model.Creator{
			{Family: "Ada", Given: "Lovelace", Role: "author"},
		},
		Tags: []model.Tag{
			{Name: "ml"},
			{Name: ""},
			{Name: "systems"},
		},
	}

	got := PaperToCiteEntry(p)
	if got.Type != cite.TypeArticle {
		t.Fatalf("empty type mapped to %q, want %q", got.Type, cite.TypeArticle)
	}
	if got.Year != 2025 {
		t.Fatalf("Year = %d, want 2025", got.Year)
	}
	wantKeywords := []string{"ml", "systems"}
	if !reflect.DeepEqual(got.Keywords, wantKeywords) {
		t.Fatalf("Keywords = %v, want %v", got.Keywords, wantKeywords)
	}

	for _, key := range []string{"bib_type", "subtype"} {
		wp := model.Paper{
			ID:    "p-web",
			Type:  "other",
			Title: "Web Note",
			Extra: map[string]any{key: "WebPage"},
		}
		gotWeb := PaperToCiteEntry(wp)
		if gotWeb.Type != cite.TypeWebpage {
			t.Fatalf("other+%s=WebPage mapped to %q, want %q", key, gotWeb.Type, cite.TypeWebpage)
		}
	}
}
