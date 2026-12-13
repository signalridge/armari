package search

import (
	"reflect"
	"testing"
)

func TestExtractCiteKeys(t *testing.T) {
	cases := []struct {
		name     string
		draft    string
		explicit []string
		want     []string
	}{
		{"latex optional args", `\citep[see][p. 5]{b, a}`, nil, []string{"a", "b"}},
		{"latex single optional", `\cite[p. 42]{k}`, nil, []string{"k"}},
		{"pandoc bracket list", `See [@a; @b].`, nil, []string{"a", "b"}},
		{"cjk punctuation", `参见 [@zhang2024cjk]。`, nil, []string{"zhang2024cjk"}},
		{"email is not a cite", `mail alice@example.com or @real2025.`, nil, []string{"real2025"}},
		{"url handle and escaped at", `https://x.org/@user and \@x`, nil, []string{}},
		{"explicit merged and deduped", `\cite{a}`, []string{" a ", "z"}, []string{"a", "z"}},
		{"latex key not repeated as pandoc", `\cite{a@b}`, nil, []string{"a@b"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ExtractCiteKeys(c.draft, c.explicit); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("ExtractCiteKeys(%q) = %v, want %v", c.draft, got, c.want)
			}
		})
	}
}
