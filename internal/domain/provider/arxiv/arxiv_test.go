package arxiv

import "testing"

func TestParseFeedFiltersErrorsAndEmpty(t *testing.T) {
	xmlData := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <id>http://arxiv.org/api/errors#incorrect_id_format</id>
    <title>Error</title>
  </entry>
  <entry>
    <id></id>
    <title>   </title>
  </entry>
  <entry>
    <id>http://arxiv.org/abs/1706.03762v7</id>
    <title>Attention Is All You Need</title>
  </entry>
</feed>`)
	entries, err := ParseFeed(xmlData)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if len(entries) != 1 || entries[0].Title != "Attention Is All You Need" {
		t.Fatalf("ParseFeed = %+v", entries)
	}
}
