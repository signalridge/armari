package cite

import "testing"

func TestValidateKeyTemplate(t *testing.T) {
	for _, ok := range []string{DefaultKeyTemplate, "{first_author}-{year}", "{author}_{year}{first_word}", "plain"} {
		if err := ValidateKeyTemplate(ok); err != nil {
			t.Errorf("ValidateKeyTemplate(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"{bogus}{year}", "{author}{", "{Author}"} {
		if err := ValidateKeyTemplate(bad); err == nil {
			t.Errorf("ValidateKeyTemplate(%q) = nil, want error", bad)
		}
	}
}

func TestGenerateKeyKeepsTemplateSeparators(t *testing.T) {
	e := Entry{
		Title:    "BERT: Pre-training of Deep Bidirectional Transformers",
		Year:     2018,
		Creators: []Creator{{Family: "Devlin", Given: "Jacob", Role: RoleAuthor}},
	}
	for tmpl, want := range map[string]string{
		"{author}_{year}":         "devlin_2018",
		"{author}-{year}:{title}": "devlin-2018:bert",
		"{author}{year}{title}":   "devlin2018bert",
		"{author} {year}/x":       "devlin2018x",
		"_{author}_":              "devlin",
	} {
		if got := GenerateKeyWithTemplate(e, tmpl); got != want {
			t.Errorf("GenerateKeyWithTemplate(%q) = %q, want %q", tmpl, got, want)
		}
	}
}
