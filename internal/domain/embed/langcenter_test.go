package embed

import (
	"math"
	"strings"
	"testing"
)

func TestLangClass(t *testing.T) {
	cases := []struct {
		text  string
		query bool
		want  string
	}{
		{"attention is all you need", true, ""},
		{"FlashAttention-2 の系列長並列化", true, "ja"},
		{"注意力机制的稀疏化", true, "zh"},
		{"트랜스포머 모델", true, "ko"},
		{"RoPE 旋转位置编码", true, "zh"},
		// Documents need a CJK majority; a Latin paper with a short CJK phrase stays Latin.
		{"An English abstract mentioning 東京 once in a long sentence of Latin words", false, ""},
		{"湯川秀樹先生のはじめての胸像は何故高知に建てられたか", false, "ja"},
		{"融智学视域下对外汉语教学新模式", false, "zh"},
		{"", true, ""},
	}
	for _, c := range cases {
		if got := LangClass(c.text, c.query); got != c.want {
			t.Errorf("LangClass(%q, %v) = %q, want %q", c.text, c.query, got, c.want)
		}
	}
}

func TestCenterLang(t *testing.T) {
	vec := []float32{1, 0, 0, 0}
	offsets := langOffsets{"ja": {1, 1, 0, 0}}

	same, err := centerLang(vec, "plain latin text", true, offsets)
	if err != nil || &same[0] != &vec[0] {
		t.Fatalf("latin text must be returned unchanged: %v %v", same, err)
	}
	same, err = centerLang(vec, "日本語のテキスト", true, nil)
	if err != nil || &same[0] != &vec[0] {
		t.Fatalf("nil offsets must be a no-op: %v %v", same, err)
	}
	same, err = centerLang(vec, "한국어 텍스트", true, offsets)
	if err != nil || &same[0] != &vec[0] {
		t.Fatalf("class without offset must be a no-op: %v %v", same, err)
	}

	got, err := centerLang(vec, "日本語のテキスト", true, offsets)
	if err != nil {
		t.Fatal(err)
	}
	// (1,0,0,0) - 0.75*(1,1,0,0) = (0.25,-0.75,0,0), re-normalised.
	n := math.Hypot(0.25, 0.75)
	want := []float64{0.25 / n, -0.75 / n, 0, 0}
	for i := range want {
		if math.Abs(float64(got[i])-want[i]) > 1e-6 {
			t.Fatalf("component %d = %v, want %v (got %v)", i, got[i], want[i], got)
		}
	}
}

func TestPotionLangOffsetsShipped(t *testing.T) {
	off := langOffsetsFor("minishlab/potion-multilingual-128M", 256)
	for _, cl := range []string{"ja", "zh"} {
		if len(off[cl]) != 256 {
			t.Fatalf("offset %s has %d dims, want 256", cl, len(off[cl]))
		}
	}
	if langOffsetsFor("minishlab/potion-multilingual-128M", 128) != nil {
		t.Fatal("truncated dimension must not be centered")
	}
	if langOffsetsFor("intfloat/multilingual-e5-small", 384) != nil {
		t.Fatal("other profiles must not be centered")
	}
}

func BenchmarkLangClassLatinChunk(b *testing.B) {
	text := strings.Repeat("Efficient attention kernels reduce memory traffic by tiling the softmax computation. ", 25)
	b.SetBytes(int64(len(text)))
	for b.Loop() {
		_ = LangClass(text, false)
	}
}

func BenchmarkCenterLangJapaneseQuery(b *testing.B) {
	vec := make([]float32, 256)
	vec[0] = 1
	offsets := langOffsetsFor("minishlab/potion-multilingual-128M", 256)
	for b.Loop() {
		_, _ = centerLang(vec, "FlashAttention-2 の系列長並列化", true, offsets)
	}
}
