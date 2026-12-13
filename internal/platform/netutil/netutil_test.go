package netutil

import (
	"net/url"
	"testing"
)

func TestIsLoopbackHost(t *testing.T) {
	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST", true},
		{"LocalHost.", true},
		{"  localhost  ", true},
		{"sub.localhost", true},
		{"a.b.LOCALHOST.", true},
		{"127.0.0.1", true},
		{"127.42.0.9", true},
		{" 127.0.0.1 ", true},
		{"::1", true},
		{"[::1]", true},
		{" [::1] ", true},
		{"[::ffff:127.0.0.1]", true},
		{"::ffff:127.0.0.1", true},
		{"::1%lo0", true},
		{"[::1%lo0]", true},
		{"", false},
		{"   ", false},
		{".", false},
		{".localhost", false},
		{"localhost..", false},
		{"[localhost]", false},
		{"[::1", false},
		{"::1]", false},
		{"[]", false},
		{"notlocalhost", false},
		{"localhost.example.com", false},
		{"127.0.0.1:8080", false},
		{"0.0.0.0", false},
		{"::", false},
		{"192.168.1.1", false},
		{"10.0.0.1", false},
		{"example.com", false},
	}

	for _, tc := range cases {
		if got := IsLoopbackHost(tc.host); got != tc.want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestNormalizeApprovalOrigin(t *testing.T) {
	valid := []struct {
		raw  string
		want string
	}{
		{"http://localhost", "http://localhost:80"},
		{"HTTP://LOCALHOST./api/v1", "http://localhost:80"},
		{"https://API.OpenAI.com/v1/embeddings", "https://api.openai.com:443"},
		{"https://api.openai.com:443/v1", "https://api.openai.com:443"},
		{"https://api.openai.com:8443/v1?x=1#frag", "https://api.openai.com:8443"},
		{"http://[::1]:11434/api", "http://[::1]:11434"},
		{"https://[::1]/api", "https://[::1]:443"},
		{"http://127.0.0.1:8070", "http://127.0.0.1:8070"},
	}
	for _, tc := range valid {
		u, err := url.Parse(tc.raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", tc.raw, err)
		}
		got, err := NormalizeApprovalOrigin(u)
		if err != nil {
			t.Errorf("NormalizeApprovalOrigin(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeApprovalOrigin(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if _, err := NormalizeApprovalOrigin(nil); err == nil {
		t.Error("NormalizeApprovalOrigin(nil) = nil error, want error")
	}

	invalid := []string{
		"ftp://example.com",
		"javascript:alert(1)",
		"https://",
		"http:///path",
		"https://user:pass@api.openai.com",
		"https://token@api.openai.com/v1",
		"https://@api.openai.com",
	}
	for _, raw := range invalid {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		if got, err := NormalizeApprovalOrigin(u); err == nil {
			t.Errorf("NormalizeApprovalOrigin(%q) = %q, want error", raw, got)
		}
	}
}

func TestSameOrigin(t *testing.T) {
	mustParse := func(raw string) *url.URL {
		t.Helper()
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", raw, err)
		}
		return u
	}

	cases := []struct {
		a, b string
		want bool
	}{
		{"https://api.example.com/a", "HTTPS://API.EXAMPLE.COM.:443/b?q=1", true},
		{"http://localhost:80/a", "http://localhost/b", true},
		{"http://[::1]:8080/a", "http://[::1]:8080/b", true},
		{"http://example.com", "https://example.com", false},
		{"https://example.com:443", "https://example.com:8443", false},
		{"https://a.example.com", "https://b.example.com", false},
		{"https://user:pass@example.com", "https://example.com", false},
		{"https://user:pass@example.com", "https://user:pass@example.com", false},
	}
	for _, tc := range cases {
		if got := SameOrigin(mustParse(tc.a), mustParse(tc.b)); got != tc.want {
			t.Errorf("SameOrigin(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if SameOrigin(nil, mustParse("https://example.com")) || SameOrigin(mustParse("https://example.com"), nil) {
		t.Error("SameOrigin with nil URL should be false")
	}
}

func TestDefaultPortAndFormatHostPort(t *testing.T) {
	if got := DefaultPort("HTTP"); got != "80" {
		t.Errorf("DefaultPort(HTTP) = %q, want 80", got)
	}
	if got := DefaultPort("https"); got != "443" {
		t.Errorf("DefaultPort(https) = %q, want 443", got)
	}
	if got := DefaultPort("ws"); got != "" {
		t.Errorf("DefaultPort(ws) = %q, want empty", got)
	}
	if got := FormatHostPort("::1", "8080"); got != "[::1]:8080" {
		t.Errorf("FormatHostPort(::1, 8080) = %q, want [::1]:8080", got)
	}
	if got := FormatHostPort("::1", ""); got != "[::1]" {
		t.Errorf("FormatHostPort(::1, '') = %q, want [::1]", got)
	}
	if got := FormatHostPort("example.com", "443"); got != "example.com:443" {
		t.Errorf("FormatHostPort(example.com, 443) = %q, want example.com:443", got)
	}
}
