package discover

import (
	"testing"

	"github.com/signalridge/armari/internal/domain/provider"
)

func TestSplitAuthorNameNormalizes(t *testing.T) {
	if c := provider.SplitAuthorName("SANH, Victor", ""); c.Family != "Sanh" || c.Given != "Victor" {
		t.Fatalf("got %+v", c)
	}
	if c := provider.SplitAuthorName("Meta AI", ""); c.Literal != "Meta AI" {
		t.Fatalf("got %+v", c)
	}
	if c := provider.SplitAuthorName("Laurens van der Maaten", ""); c.Family != "van der Maaten" {
		t.Fatalf("got %+v", c)
	}
}
