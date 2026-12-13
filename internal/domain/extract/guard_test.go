package extract

import "testing"

func TestGuardCodeURL(t *testing.T) {
	chunks := []ChunkInput{
		{Text: "Our code is at https://GitHub.com/Foo/bar-net.git and\nwww.example.org/proj/ ."},
		{Text: "See also https://github.com/other/repo-extra/tree/main and github.com/split/\nrepo.\nCode: https://github.com/next/line-repo\n1.1 Previous work"},
		{Text: "Models: https://github.com/deep\nseek-ai/DeepSeek-V3 and cs.stanford.edu/\u223cuser/proj plus github.com/my\u2011org/my\u2010repo ."},
	}
	cases := []struct {
		name, in, want, reason string
	}{
		{"valid in text", "https://github.com/Foo/bar-net", "https://github.com/Foo/bar-net", ""},
		{"trailing slash and .git", "https://github.com/foo/bar-net.git/", "https://github.com/foo/bar-net.git/", ""},
		{"www and slash normalised", "http://example.org/proj", "http://example.org/proj", ""},
		{"subpath in text", "https://github.com/other/repo-extra", "https://github.com/other/repo-extra", ""},
		{"line-broken in text", "https://github.com/split/repo", "https://github.com/split/repo", ""},
		{"followed by next line", "https://github.com/next/line-repo", "https://github.com/next/line-repo", ""},
		{"not in text", "https://github.com/invented/repo", "", DropNotInPaper},
		{"prefix of longer path", "https://github.com/foo/bar", "", DropNotInPaper},
		{"windows path", `C:\Users\me\paper_card2`, "", DropNotURL},
		{"paper title", "A Study of Things", "", DropNotURL},
		{"no scheme", "github.com/foo/bar-net", "https://github.com/foo/bar-net", ""},
		{"no scheme not in text", "github.com/invented/repo", "", DropNotInPaper},
		{"not a host", "foo/bar-net", "", DropNotURL},
		{"mid-word break", "https://github.com/deepseek-ai/DeepSeek-V3", "https://github.com/deepseek-ai/DeepSeek-V3", ""},
		{"tilde glyph", "https://cs.stanford.edu/~user/proj", "https://cs.stanford.edu/~user/proj", ""},
		{"hyphen glyph", "https://github.com/my-org/my-repo", "https://github.com/my-org/my-repo", ""},
		{"ftp", "ftp://github.com/foo/bar-net", "", DropNotURL},
		{"empty", "  ", "", ""},
	}
	for _, tc := range cases {
		got, reason := GuardCodeURL(tc.in, chunks)
		if got != tc.want || reason != tc.reason {
			t.Errorf("%s: GuardCodeURL(%q) = (%q, %q), want (%q, %q)", tc.name, tc.in, got, reason, tc.want, tc.reason)
		}
	}
}

func TestApplyOutputGuards(t *testing.T) {
	chunks := []ChunkInput{{Text: "code: https://github.com/a/b"}}
	data := map[string]any{"code_url": "https://github.com/x/y", "tldr": "t"}
	ev := []RawEvidence{{Path: "code_url", Quote: "q"}, {Path: "tldr", Quote: "t"}}
	ev, drops := ApplyOutputGuards(data, ev, chunks)
	if _, ok := data["code_url"]; ok || len(drops) != 1 || drops[0].Reason != DropNotInPaper {
		t.Fatalf("code_url not dropped: data=%v drops=%v", data, drops)
	}
	if len(ev) != 1 || ev[0].Path != "tldr" {
		t.Fatalf("evidence = %v, want only tldr", ev)
	}
	data = map[string]any{"code_url": "https://github.com/a/b"}
	_, drops = ApplyOutputGuards(data, nil, chunks)
	if len(drops) != 0 || data["code_url"] != "https://github.com/a/b" {
		t.Fatalf("valid url changed: %v %v", data, drops)
	}
}
