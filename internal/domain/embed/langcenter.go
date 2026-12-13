package embed

import (
	"unicode"
)

// Static multilingual embeddings (the fast profile) cluster text by language:
// Japanese and Chinese text sits close to other Japanese and Chinese text, so a
// Japanese query about an English paper is out-ranked by unrelated Japanese
// papers. The fix is to move CJK text towards the Latin cluster by subtracting
// a fixed per-language offset (mean vector of that language minus mean vector of
// Latin text) before the final L2 normalisation. Latin text is never touched.
//
// The offsets are model-specific constants (see langcenter_potion.go), so only
// profiles that ship them are centered; every other profile is unchanged.

const (
	// langCenterAlpha scales the offset. 1.0 removes the full mean difference;
	// 0.75 was tuned on a dev half of the bilingual eval queries
	// because accuracy collapses beyond 1.0.
	langCenterAlpha = 0.75
	// langCenterDocMinRatio is the share of CJK letters a document input needs
	// before it counts as CJK text. Queries are short, so any CJK letter counts.
	langCenterDocMinRatio = 0.3
	// langCenterVersionTag is appended to the model version so that stored
	// vectors from before centering are re-embedded under a new model ID.
	langCenterVersionTag = "+lc2"
)

// LangClass reports the CJK language class of text: "ja" when it contains kana,
// "zh" when it is otherwise dominated by Han, "ko" for Hangul, and "" for
// everything else (Latin and other scripts). With query == false the CJK letters
// must make up at least langCenterDocMinRatio of all letters; with query == true
// a single CJK letter is enough.
func LangClass(text string, query bool) string {
	var kana, han, hangul, letters int
	for _, r := range text {
		if !unicode.IsLetter(r) {
			continue
		}
		letters++
		if r < 0x1100 { // below the first Hangul block: skip the script tables
			continue
		}
		switch {
		case unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r):
			kana++
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.Is(unicode.Hangul, r):
			hangul++
		}
	}
	cjk := kana + han + hangul
	if cjk == 0 {
		return ""
	}
	if !query && float64(cjk) < langCenterDocMinRatio*float64(letters) {
		return ""
	}
	switch {
	case kana > 0:
		return "ja"
	case han >= hangul:
		return "zh"
	}
	return "ko"
}

// langOffsets maps a language class to its offset vector.
type langOffsets map[string][]float32

// centerLang returns vec (L2-normalised) moved towards the Latin cluster for the
// class of text, re-normalised. It returns vec unchanged when offsets is nil, the
// text is not CJK, no offset exists for its class, or the dimensions differ.
func centerLang(vec []float32, text string, query bool, offsets langOffsets) ([]float32, error) {
	if offsets == nil {
		return vec, nil
	}
	off := offsets[LangClass(text, query)]
	if len(off) != len(vec) {
		return vec, nil
	}
	out := make([]float32, len(vec))
	for i, x := range vec {
		out[i] = x - langCenterAlpha*off[i]
	}
	return NormalizeL2(out)
}
