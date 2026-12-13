package ops

import "testing"

func TestValidateSubscriptionSourcesRejectsAlphaXiv(t *testing.T) {
	if err := validateSubscriptionSources([]string{"arxiv", "lacuna"}); err != nil {
		t.Fatalf("regular sources must pass: %v", err)
	}
	if err := validateSubscriptionSources([]string{"arxiv", "AlphaXiv"}); err == nil {
		t.Fatal("alphaXiv spends account quota on every search and must be refused for subscriptions")
	}
}
