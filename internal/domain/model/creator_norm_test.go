package model

import "testing"

func TestNormalizeCreator(t *testing.T) {
	au := func(family, given string) Creator { return Creator{Family: family, Given: given, Role: "author"} }
	lit := func(l string) Creator { return Creator{Literal: l, Role: "author"} }
	cases := []struct {
		in, want Creator
	}{
		{au("SANH", "Victor"), au("Sanh", "Victor")},
		{au("VAN DER MAATEN", "Laurens"), au("van der Maaten", "Laurens")},
		{au("SMITH-JONES", "ANNA"), au("Smith-Jones", "Anna")},
		{au("O'BRIEN", "P."), au("O'Brien", "P.")},
		{au("SMITH", "JR"), au("Smith", "JR")},
		{au("Face", "Hugging"), lit("Hugging Face")},
		{au("AI", "Meta"), lit("Meta AI")},
		{au("AI", "Mistral"), lit("Mistral AI")},
		{au("AI", "Stability"), lit("Stability AI")},
		{au("Ai", "Weiwei"), au("Ai", "Weiwei")},
		{au("LI", "Wei"), au("Li", "Wei")},
		{au("WU", "Jun"), au("Wu", "Jun")},
		{au("XU", "Bo"), au("Xu", "Bo")},
		{au("MA", "Yo-Yo"), au("Ma", "Yo-Yo")},
		{au("Devlin", "Jacob"), au("Devlin", "Jacob")},
		{au("McDonald", "Ryan"), au("McDonald", "Ryan")},
		{au("MacDONALD", "Ryan"), au("MacDONALD", "Ryan")},
	}
	for _, tc := range cases {
		if got := NormalizeCreator(tc.in); got != tc.want {
			t.Errorf("NormalizeCreator(%+v) = %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestFamilyStartKeepsParticlesInFamily(t *testing.T) {
	f := []string{"Laurens", "van", "der", "Maaten"}
	if got := FamilyStart(f); got != 1 {
		t.Fatalf("FamilyStart = %d, want 1", got)
	}
	if got := FamilyStart([]string{"Jacob", "Devlin"}); got != 1 {
		t.Fatalf("FamilyStart = %d, want 1", got)
	}
	if got := FamilyStart([]string{"van", "Gogh"}); got != 1 {
		t.Fatalf("FamilyStart = %d, want 1", got)
	}
}
