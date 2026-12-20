package search

import (
	"strings"
	"testing"
	"unicode"
)

func TestCJKTermGlossaryIsWellFormed(t *testing.T) {
	forms := 0
	seen := map[string]string{}
	for i, line := range strings.Split(cjkTermsTSV, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != 3 {
			t.Fatalf("line %d: want 3 tab-separated columns, got %d: %q", i+1, len(cols), line)
		}
		for _, e := range strings.Split(cols[2], "|") {
			if e == "" || e != strings.TrimSpace(e) {
				t.Errorf("line %d: bad english form %q", i+1, e)
			}
			for _, r := range e {
				if r > unicode.MaxASCII || r == '"' {
					t.Errorf("line %d: english form %q must be plain ASCII without quotes", i+1, e)
					break
				}
			}
		}
		for _, col := range cols[:2] {
			if col == "-" {
				continue
			}
			for _, form := range strings.Split(col, "|") {
				key := cjkTermKey(form)
				if key == "" {
					t.Errorf("line %d: %q is not a bare CJK term", i+1, form)
					continue
				}
				forms++
				if prev, dup := seen[key]; dup && prev != cols[2] {
					t.Errorf("line %d: %q maps to both %q and %q", i+1, form, prev, cols[2])
				}
				seen[key] = cols[2]
			}
		}
	}
	if forms == 0 || forms > maxCJKTermForms {
		t.Fatalf("glossary has %d surface forms, want 1..%d", forms, maxCJKTermForms)
	}
}

func TestExpandCJKTerm(t *testing.T) {
	cases := []struct {
		raw, want string
		ok        bool
	}{
		{"強化学習", `強化学習 OR "reinforcement learning"`, true},
		{"  强化学习 ", `强化学习 OR "reinforcement learning"`, true},
		{"拡散モデル", `拡散モデル OR "diffusion model" OR "diffusion models"`, true},
		{"ﾛﾎﾞｯﾄ", `ロボット OR "robot" OR "robots" OR "robotics"`, true}, // half-width kana, NFKC
		{"強化学習 エージェント", `(強化学習 OR "reinforcement learning") (エージェント OR "agent" OR "agents")`, true},
		{"拡散モデル 動画生成", "", false}, // unknown modifier: mixed queries are left alone
		{"强化学习  智能体", `(强化学习 OR "reinforcement learning") (智能体 OR "agent" OR "agents")`, true},
		{"语音编解码器 AND 残差量化", `(语音编解码器 OR "speech codec" OR "neural audio codec") AND (残差量化 OR "residual quantization" OR "residual vector quantization")`, true},
		{"AND 残差量化", "", false},
		{"残差量化 AND", "", false},
		{"E5 多言語", "", false},
		{"動画生成 手法", "", false},                // no glossary term
		{"強化学習 OR 拡散モデル", "", false},          // operators
		{"強化学習 -エージェント", "", false},           // negation
		{"強化学習 title:ロボット", "", false},        // field filter
		{`強化学習 "エージェント"`, "", false},          // quoted phrase
		{"(強化学習 エージェント)", "", false},          // grouping
		{`"強化学習"`, "", false},                 // quoted phrase
		{"title:強化学習", "", false},             // field filter
		{"-強化学習", "", false},                  // negation
		{"reinforcement learning", "", false}, // no CJK
		{"未知の用語", "", false},                  // not in the glossary
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := expandCJKQuery(c.raw)
		if ok != c.ok || got != c.want {
			t.Errorf("expandCJKQuery(%q) = %q, %v; want %q, %v", c.raw, got, ok, c.want, c.ok)
		}
	}
}

// Expanded queries must still parse: the rewrite is the only thing between the
// user's text and the query grammar.
func TestExpandedCJKQueriesParse(t *testing.T) {
	for key := range cjkTerms() {
		expanded, ok := expandCJKQuery(key)
		if !ok {
			t.Fatalf("glossary key %q does not expand", key)
		}
		pq, err := parseAndSplitQuery(key, "")
		if err != nil {
			t.Fatalf("parse %q (%q): %v", key, expanded, err)
		}
		if pq.MatchExpr == "" && !pq.UseFTSSQL {
			t.Fatalf("%q produced no keyword expression", key)
		}
		if !strings.HasPrefix(pq.SemanticText, key+" ") {
			t.Fatalf("%q: semantic text %q should start with the term followed by its English form", key, pq.SemanticText)
		}
	}
}

// All-glossary multi-term queries get an OR group per term on the keyword leg; the
// semantic text carries the English words. Mixed queries are not rewritten.
func TestExpandedMultiTermQueryParses(t *testing.T) {
	pq, err := parseAndSplitQuery("強化学習 エージェント", "")
	if err != nil {
		t.Fatal(err)
	}
	if pq.MatchExpr == "" && !pq.UseFTSSQL {
		t.Fatal("no keyword expression")
	}
	for _, want := range []string{"強化学習", "reinforcement learning", "agent"} {
		if !strings.Contains(pq.SemanticText, want) {
			t.Errorf("semantic text %q lacks %q", pq.SemanticText, want)
		}
	}
	pq, err = parseAndSplitQuery("拡散モデル 動画生成", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(pq.SemanticText, "diffusion") {
		t.Errorf("mixed query %q must stay unchanged", pq.SemanticText)
	}
}
