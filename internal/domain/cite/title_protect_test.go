package cite

import "testing"

// TestProtectTitleCaseConvention pins the Better BibTeX-style rule: braces
// protect acronyms, mixed-case names and (in sentence-case titles) proper
// nouns only. A Title Case title is never braced wholesale, because title-case
// styles keep its capitals and braces would only add noise.
func TestProtectTitleCaseConvention(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Deep Residual Learning for Image Recognition", "Deep Residual Learning for Image Recognition"},
		{"GPT-4 Technical Report", "{GPT}-4 Technical Report"},
		{"Attention Is All You Need", "Attention Is All You Need"},
		{"BERT-based models for NLP", "{BERT}-based models for {NLP}"},
		{"A Bayesian approach to Markov chains", "A {Bayesian} approach to {Markov} chains"},
		{"Training with PyTorch and ImageNet", "Training with {PyTorch} and {ImageNet}"},
	}
	for _, c := range cases {
		if got := protectTitleCase(c.in); got != c.want {
			t.Errorf("protectTitleCase(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
