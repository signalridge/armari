package search

import (
	"reflect"
	"testing"
)

func TestMatchAnyQuery(t *testing.T) {
	cases := []struct {
		in    string
		want  string
		terms []string
		ok    bool
	}{
		{"BERT photosynthesis", "BERT OR photosynthesis", []string{"BERT", "photosynthesis"}, true},
		{"  attention   is  all you need ", "attention OR is OR all OR you OR need", []string{"attention", "is", "all", "you", "need"}, true},
		{"注意力 机制", "注意力 OR 机制", []string{"注意力", "机制"}, true},
		{"BERT", "", nil, false},                 // one word: nothing to relax
		{`"deep learning" BERT`, "", nil, false}, // exact phrase
		{"BERT OR GPT", "", nil, false},          // explicit boolean
		{"BERT -GPT", "", nil, false},            // negation
		{"year:2020 BERT GPT", "", nil, false},   // field filter
		{"tag:nlp", "", nil, false},              // filter only
		{"", "", nil, false},
	}
	for _, c := range cases {
		got, terms, ok := MatchAnyQuery(c.in)
		if ok != c.ok || got != c.want || !reflect.DeepEqual(terms, c.terms) {
			t.Errorf("MatchAnyQuery(%q) = %q, %v, %v; want %q, %v, %v", c.in, got, terms, ok, c.want, c.terms, c.ok)
		}
	}
}
