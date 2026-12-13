package library

import "testing"

func TestCleanQuotedTextDropsPDFGlyphControlCodes(t *testing.T) {
	in := "stack of \x13 N \x1b\x10 = 6 \x10 identical\tlayers\nnext \u0085line \u007f"
	want := "stack of  N  = 6  identical\tlayers\nnext line "
	if got := cleanQuotedText(in); got != want {
		t.Fatalf("cleanQuotedText() = %q, want %q", got, want)
	}
	if got := cleanQuotedText("Café 数学 ⭠"); got != "Café 数学 ⭠" {
		t.Fatalf("cleanQuotedText altered printable text: %q", got)
	}
}
