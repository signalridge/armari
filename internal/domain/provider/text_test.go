package provider

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/model"
)

func TestCleanTextAndStripMarkupAndClean(t *testing.T) {
	if got := CleanText(""); got != "" {
		t.Fatalf("CleanText empty = %q", got)
	}
	if got := CleanText("  Hello &amp;   World\n\t "); got != "Hello & World" {
		t.Fatalf("CleanText = %q", got)
	}
	if got := StripMarkupAndClean(""); got != "" {
		t.Fatalf("StripMarkupAndClean empty = %q", got)
	}
	if got := StripMarkupAndClean("<jats:p>Alpha &lt;i&gt;beta&lt;/i&gt;  <b>gamma</b></jats:p>"); got != "Alpha <i>beta</i> gamma" {
		t.Fatalf("StripMarkupAndClean = %q", got)
	}
}

func TestCleanORCID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"  https://orcid.org/0000-0002-1825-0097 ", "0000-0002-1825-0097"},
		{"http://orcid.org/0000-0002-1825-0097", "0000-0002-1825-0097"},
		{"0000-0002-1825-0097", "0000-0002-1825-0097"},
	}
	for _, tc := range cases {
		if got := CleanORCID(tc.in); got != tc.want {
			t.Errorf("CleanORCID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSplitAuthorNameAndRaw(t *testing.T) {
	raw := SplitAuthorNameRaw("  VAN DER MAATEN, Laurens ", "https://orcid.org/0000-0001-2345-6789")
	wantRaw := model.Creator{
		Family: "VAN DER MAATEN",
		Given:  "Laurens",
		ORCID:  "0000-0001-2345-6789",
		Role:   "author",
	}
	if raw != wantRaw {
		t.Fatalf("SplitAuthorNameRaw = %+v, want %+v", raw, wantRaw)
	}

	if got := SplitAuthorNameRaw("", ""); got != (model.Creator{Role: "author"}) {
		t.Fatalf("SplitAuthorNameRaw empty = %+v", got)
	}
	if got := SplitAuthorNameRaw("OpenAI", ""); got != (model.Creator{Literal: "OpenAI", Role: "author"}) {
		t.Fatalf("SplitAuthorNameRaw single = %+v", got)
	}

	norm := SplitAuthorName("SANH, Victor", "http://orcid.org/0000-0001-0000-0001")
	wantNorm := model.Creator{
		Family: "Sanh",
		Given:  "Victor",
		ORCID:  "0000-0001-0000-0001",
		Role:   "author",
	}
	if norm != wantNorm {
		t.Fatalf("SplitAuthorName = %+v, want %+v", norm, wantNorm)
	}
}

func TestParseISODatePrefix(t *testing.T) {
	cases := []struct {
		in       string
		wantDate string
		wantYear int
		wantOK   bool
	}{
		{"2024-03-15T12:00:00Z", "2024-03-15", 2024, true},
		{"2024-03", "2024-03", 2024, true},
		{" 2024 ", "2024", 2024, true},
		{"1850-01-02", "1850-01-02", 1850, true},
		{"1799-12-31", "", 0, false},
		{"2101-01-01", "", 0, false},
		{"202", "", 0, false},
		{"abcd-01-01", "", 0, false},
	}
	for _, tc := range cases {
		d, y, ok := ParseISODatePrefix(tc.in)
		if d != tc.wantDate || y != tc.wantYear || ok != tc.wantOK {
			t.Errorf("ParseISODatePrefix(%q) = (%q, %d, %v), want (%q, %d, %v)",
				tc.in, d, y, ok, tc.wantDate, tc.wantYear, tc.wantOK)
		}
	}
}

func TestIsPublicationField(t *testing.T) {
	pubFields := []string{"type", "venue", "venue_short", "year", "date", "volume", "issue", "pages", "publisher", "doi"}
	for _, f := range pubFields {
		if !IsPublicationField(f) {
			t.Errorf("IsPublicationField(%q) = false, want true", f)
		}
	}
	for _, f := range []string{"title", "abstract", "creators", "url", ""} {
		if IsPublicationField(f) {
			t.Errorf("IsPublicationField(%q) = true, want false", f)
		}
	}
}
