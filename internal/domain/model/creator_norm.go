package model

import (
	"regexp"
	"strings"
	"unicode"
)

// orgNameRe matches whole-word markers of institutional authors. A name that
// matches is stored as a single literal creator instead of being split into
// given and family parts (spec.md section 5, creators.literal). "Hugging Face"
// is the one named entity: its metadata arrives inverted ("Face, Hugging") and
// no generic word identifies it.
var orgNameRe = regexp.MustCompile(`(?i)\b(collaboration|consortium|team|group|laborator(y|ies)|labs?|institute|university|foundation|corporation|inc|ltd|llc|gmbh|research|association|society|committee|hugging\s+face)\b`)

// orgAISuffixRe matches a trailing upper-case "AI" ("Meta AI", "Mistral AI").
// It is case sensitive so that the real surname "Ai" ("Weiwei Ai") is kept.
var orgAISuffixRe = regexp.MustCompile(`\bAI$`)

var surnameParticleSet = map[string]bool{
	"van": true, "von": true, "de": true, "del": true, "della": true,
	"der": true, "den": true, "di": true, "da": true, "das": true,
	"do": true, "dos": true, "du": true, "la": true, "las": true,
	"le": true, "el": true, "bin": true, "al": true, "ter": true,
}

// FamilyStart returns the index in fields where the family name starts when a
// name is written "Given ... Family": the last word plus any directly
// preceding lower-case surname particles ("van", "der", "de", ...), which
// belong to the family name by CSL convention.
func FamilyStart(fields []string) int {
	i := len(fields) - 1
	for i > 1 && surnameParticleSet[fields[i-1]] {
		i--
	}
	return i
}

// NormalizeCreator repairs shouting ALL-CAPS family names ("SANH" -> "Sanh",
// "VAN DER MAATEN" -> "van der Maaten") and turns organisation-like names
// ("Face, Hugging") into a single literal creator ("Hugging Face"). Mixed-case
// input is left untouched.
func NormalizeCreator(c Creator) Creator {
	if c.Literal == "" {
		natural := strings.TrimSpace(c.Given + " " + c.Family)
		if natural != "" && c.Given != "" && (orgNameRe.MatchString(natural) || orgAISuffixRe.MatchString(natural)) {
			c.Literal = natural
			c.Family, c.Given = "", ""
			return c
		}
	} else if orgNameRe.MatchString(c.Literal) {
		return c
	}
	if isShoutingName(c.Family) {
		c.Family = titleCaseFamily(c.Family)
		if isShoutingName(c.Given) {
			c.Given = titleCaseWords(c.Given)
		}
	}
	return c
}

// isShoutingName reports whether s has at least two letters and no lowercase
// letters (CJK and other caseless scripts never match).
func isShoutingName(s string) bool {
	letters := 0
	for _, r := range s {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsUpper(r) {
			letters++
		}
	}
	return letters >= 2
}

// titleCaseFamily title-cases an all-caps family name keeping lowercase
// surname particles ("van", "de", ...) when a name word follows.
func titleCaseFamily(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		lw := strings.ToLower(w)
		if i < len(words)-1 && surnameParticleSet[lw] {
			words[i] = lw
			continue
		}
		words[i] = titleCaseWord(lw)
	}
	return strings.Join(words, " ")
}

func titleCaseWords(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		if len([]rune(strings.TrimRight(w, "."))) <= 1 || strings.Contains(w, ".") {
			continue // initials stay as written
		}
		if nameSuffixes[strings.ToLower(strings.TrimRight(w, "."))] {
			continue // "JR", "III": a suffix, not a name
		}
		words[i] = titleCaseWord(strings.ToLower(w))
	}
	return strings.Join(words, " ")
}

var nameSuffixes = map[string]bool{"jr": true, "sr": true, "ii": true, "iii": true, "iv": true}

// titleCaseWord upper-cases the first letter after each hyphen or apostrophe.
func titleCaseWord(lw string) string {
	runes := []rune(lw)
	up := true
	for i, r := range runes {
		if up && unicode.IsLetter(r) {
			runes[i] = unicode.ToUpper(r)
			up = false
		}
		if r == '-' || r == '\'' || r == '’' {
			up = true
		}
	}
	return string(runes)
}
