package sites

import "strings"

func detectAntiBotChallenge(docTitle, bodyText string, scripts []scriptTag, rawHTML string, hasPasswordInput bool) string {
	lowerRaw := strings.ToLower(rawHTML)
	lowerTitle := strings.ToLower(docTitle)
	lowerBody := strings.ToLower(bodyText)

	rawMarkers := []struct {
		needle string
		reason string
	}{
		{"cf-challenge-running", "Cloudflare verification challenge"},
		{"cf_chl_opt", "Cloudflare verification challenge"},
		{"challenges.cloudflare.com/turnstile", "Cloudflare Turnstile challenge"},
		{"anubis_challenge", "Anubis anti-bot challenge"},
		{"anubis_version", "Anubis anti-bot challenge"},
		{"cookies-required", "cookie/bot verification wall"},
	}
	for _, m := range rawMarkers {
		if strings.Contains(lowerRaw, m.needle) {
			return "site returned " + m.reason
		}
	}
	for _, sc := range scripts {
		idLow := strings.ToLower(sc.id)
		if strings.Contains(idLow, "anubis") {
			return "site returned Anubis anti-bot challenge"
		}
	}

	textMarkers := []struct {
		needle string
		reason string
	}{
		{"just a moment...", "Cloudflare verification challenge"},
		{"verifying your browser", "browser verification challenge"},
		{"verify you are human", "human verification challenge"},
		{"making sure you're not a bot", "Anubis anti-bot challenge"},
		{"enable cookies", "cookie verification challenge"},
		{"access denied", "site denied automated access"},
	}
	for _, m := range textMarkers {
		if strings.Contains(lowerTitle, m.needle) || strings.Contains(lowerBody, m.needle) {
			return "site returned " + m.reason
		}
	}
	if hasPasswordInput && (strings.Contains(lowerTitle, "sign in") || strings.Contains(lowerTitle, "log in") || strings.Contains(lowerTitle, "login") ||
		strings.Contains(lowerBody, "sign in") || strings.Contains(lowerBody, "log in")) {
		return "site requires sign-in"
	}
	return ""
}
