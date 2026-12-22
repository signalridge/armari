package subscription

import "testing"

func TestParseFeedRDFWithDublinCoreAndPrism(t *testing.T) {
	const rdf = `<?xml version="1.0" encoding="UTF-8"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/"
  xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:prism="http://prismstandard.org/namespaces/basic/2.0/">
<channel rdf:about="https://www.nature.com/nature.rss"><title>Nature</title></channel>
<item rdf:about="https://www.nature.com/articles/s41586-025-00001-1">
  <title>A result</title><link>https://www.nature.com/articles/s41586-025-00001-1</link>
  <dc:date>2025-06-03</dc:date><dc:identifier>doi:10.1038/s41586-025-00001-1</dc:identifier>
  <prism:doi>10.1038/s41586-025-00001-1</prism:doi>
</item></rdf:RDF>`
	got, err := ParseFeed([]byte(rdf), "https://www.nature.com/nature.rss")
	if err != nil || len(got) != 1 {
		t.Fatalf("ParseFeed = %+v, %v", got, err)
	}
	e := got[0]
	if e.DOI != "10.1038/s41586-025-00001-1" || e.Venue != "Nature" || e.Year == nil || *e.Year != 2025 {
		t.Fatalf("entry = %+v", e)
	}
}

func TestParseFeedLatin1SingleDigitDayAndLinkDOI(t *testing.T) {
	feed := "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?><rss><channel><title>J</title><item>" +
		"<title>Caf\xe9</title><link>https://onlinelibrary.wiley.com/doi/10.1002/anie.202500001?af=R</link>" +
		"<description>We extend 10.1000/abc and 10.1000/def.</description>" +
		"<pubDate>Tue, 3 Jun 2025 08:00:00 GMT</pubDate></item></channel></rss>"
	got, err := ParseFeed([]byte(feed), "https://example.org/rss")
	if err != nil || len(got) != 1 {
		t.Fatalf("ParseFeed = %+v, %v", got, err)
	}
	e := got[0]
	if e.Title != "Café" || e.DOI != "10.1002/anie.202500001" || e.PublishedAt == nil || *e.Year != 2025 {
		t.Fatalf("entry = %+v", e)
	}
}

func TestExtractIdentifiersFromProseNeedsOneDOI(t *testing.T) {
	if doi, _ := extractIdentifiers(nil, "10.1000/abc Title words follow the DOI"); doi != "10.1000/abc" {
		t.Fatalf("single DOI in prose = %q", doi)
	}
	if doi, _ := extractIdentifiers(nil, "Compares 10.1000/abc with 10.1000/def"); doi != "" {
		t.Fatalf("ambiguous prose gave DOI %q", doi)
	}
}
