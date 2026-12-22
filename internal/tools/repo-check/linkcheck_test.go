package main

import (
	"strings"
	"testing"
)

func TestCheckMarkdownLinks_ValidAndBroken(t *testing.T) {
	root := t.TempDir()
	writeTempFile(t, root, "README.md", []byte("# Home\n\nSee [Guide](docs/guide.md#first-step) and [Missing](docs/missing.md).\n\n```\n[ignored](does/not/exist.md)\n```\n"))
	writeTempFile(t, root, "docs/guide.md", []byte("# Guide\n\n## First step\n\nBack to [Home](../README.md#home) or [Bad Anchor](#nope).\n"))

	v := checkMarkdownLinks(root, []string{"README.md", "docs/guide.md"})
	joined := strings.Join(v, "\n")
	if len(v) != 2 {
		t.Fatalf("expected 2 link violations, got %d:\n%s", len(v), joined)
	}
	if !strings.Contains(joined, "docs/missing.md") {
		t.Errorf("expected broken link violation for docs/missing.md, got:\n%s", joined)
	}
	if !strings.Contains(joined, "#nope") {
		t.Errorf("expected broken anchor violation for #nope, got:\n%s", joined)
	}
}

func TestGithubHeadingSlug(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Exit codes", "exit-codes"},
		{"Schema mismatch on startup (`schemaMismatch`)", "schema-mismatch-on-startup-schemamismatch"},
		{"By Paper vs. By Passage", "by-paper-vs-by-passage"},
		{"1. Finish first-run setup", "1-finish-first-run-setup"},
		{"`config.toml` warnings", "configtoml-warnings"},
		{"`papers_id` & `chunk_fts`", "papers_id--chunk_fts"},
		{"中文标题 (v2)", "中文标题-v2"},
	}
	for _, tc := range cases {
		if got := githubHeadingSlug(tc.in); got != tc.want {
			t.Errorf("githubHeadingSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
