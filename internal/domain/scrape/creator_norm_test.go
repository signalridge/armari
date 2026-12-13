package scrape

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
	"github.com/signalridge/armari/internal/domain/provider"
)

func TestSplitAuthorNameNormalizes(t *testing.T) {
	cases := []struct {
		raw  string
		want model.Creator
	}{
		{"SANH, Victor", model.Creator{Family: "Sanh", Given: "Victor", Role: "author"}},
		{"VAN DER MAATEN, Laurens", model.Creator{Family: "van der Maaten", Given: "Laurens", Role: "author"}},
		{"Laurens van der Maaten", model.Creator{Family: "van der Maaten", Given: "Laurens", Role: "author"}},
		{"Face, Hugging", model.Creator{Literal: "Hugging Face", Role: "author"}},
		{"Hugging Face", model.Creator{Literal: "Hugging Face", Role: "author"}},
		{"Meta AI", model.Creator{Literal: "Meta AI", Role: "author"}},
		{"Mistral AI", model.Creator{Literal: "Mistral AI", Role: "author"}},
		{"Stability AI", model.Creator{Literal: "Stability AI", Role: "author"}},
		{"LI, Wei", model.Creator{Family: "Li", Given: "Wei", Role: "author"}},
		{"WU, Jun", model.Creator{Family: "Wu", Given: "Jun", Role: "author"}},
		{"XU, Bo", model.Creator{Family: "Xu", Given: "Bo", Role: "author"}},
		{"Devlin, Jacob", model.Creator{Family: "Devlin", Given: "Jacob", Role: "author"}},
	}
	for _, tc := range cases {
		if got := provider.SplitAuthorName(tc.raw, ""); got != tc.want {
			t.Errorf("SplitAuthorName(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}
	if idx := model.FamilyStart([]string{"Laurens", "van", "der", "Maaten"}); idx != 1 {
		t.Errorf("model.FamilyStart particle split = %d, want 1", idx)
	}
}
