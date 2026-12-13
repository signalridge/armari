package ops

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/retraction"
)

func TestRetractionViewLinksNoticeMatchingStatus(t *testing.T) {
	res := retraction.Result{
		DOI:    "10.1000/paper",
		Status: retraction.StatusRetracted,
		Notices: []retraction.Notice{
			{DOI: "10.1000/correction", Type: "correction", Status: "corrected"},
			{DOI: "10.1000/retraction", Type: "retraction", Status: retraction.StatusRetracted},
		},
		NoticeDOIs: []string{"10.1000/correction", "10.1000/retraction"},
	}
	v := retractionViewFromExtra(map[string]any{retraction.ExtraKeyRetraction: res}, "10.1000/paper")
	if v == nil {
		t.Fatal("expected a retraction view")
	}
	if want := "https://doi.org/10.1000/retraction"; v.NoticeURL != want {
		t.Fatalf("NoticeURL = %q, want %q", v.NoticeURL, want)
	}
	res.Notices = nil
	v = retractionViewFromExtra(map[string]any{retraction.ExtraKeyRetraction: res}, "10.1000/paper")
	if want := "https://doi.org/10.1000/correction"; v.NoticeURL != want {
		t.Fatalf("fallback NoticeURL = %q, want %q", v.NoticeURL, want)
	}
}
