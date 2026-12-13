package testkit

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func get(t *testing.T, c *http.Client, url string) (*http.Response, string, error) {
	t.Helper()
	resp, err := c.Get(url)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b), nil
}

func TestReplayerHitMissAndBodyFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "page.xml"), []byte("<ok/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	cas := filepath.Join(dir, "c.json")
	const doc = `{"interactions":[
	 {"method":"GET","url":"https://api.example.test/a?b=2&a=1&api_key=REDACTED","status":200,"body":"hello"},
	 {"method":"GET","url":"https://api.example.test/file","status":404,"body_file":"page.xml"}]}`
	if err := os.WriteFile(cas, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	rp := NewReplayer(t, cas)
	c := rp.Client()

	// Query order and the secret value do not matter.
	resp, body, err := get(t, c, "https://api.example.test/a?api_key=real-secret&a=1&b=2")
	if err != nil || resp.StatusCode != 200 || body != "hello" {
		t.Fatalf("hit = %v %v %q", err, resp, body)
	}
	resp, body, err = get(t, c, "https://api.example.test/file")
	if err != nil || resp.StatusCode != 404 || body != "<ok/>" {
		t.Fatalf("body_file hit = %v %v %q", err, resp, body)
	}
	if rp.Hits() != 2 {
		t.Fatalf("hits = %d, want 2", rp.Hits())
	}
	if _, _, err := get(t, c, "https://api.example.test/a?a=1"); err == nil || !strings.Contains(err.Error(), "no recorded interaction") {
		t.Fatalf("miss err = %v", err)
	}
}

func TestReplayerRecordRedactsSecrets(t *testing.T) {
	t.Setenv(RecordEnv, "1")
	t.Setenv("CI", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "sid=abc")
		w.Header().Set("X-Keep", "yes")
		_, _ = w.Write([]byte("contact bob@example.com token Bearer abcdefgh12345678 key sk-abcdefghijklmnop1234"))
	}))
	defer srv.Close()

	cas := filepath.Join(t.TempDir(), "sub", "c.json")
	rp := NewReplayer(t, cas, WithRedactor(func(it *Interaction) { it.Body = strings.ReplaceAll(it.Body, "contact", "CONTACT") }))
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/x?api_key=top-secret&q=1", nil)
	req.Header.Set("Authorization", "Bearer abcdefgh12345678")
	resp, err := rp.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	raw, err := os.ReadFile(cas)
	if err != nil {
		t.Fatal(err)
	}
	saved := string(raw)
	for _, leak := range []string{"top-secret", "bob@example.com", "abcdefgh12345678", "sk-abcdefghijklmnop1234", "sid=abc"} {
		if strings.Contains(saved, leak) {
			t.Errorf("cassette leaks %q:\n%s", leak, saved)
		}
	}
	for _, want := range []string{"X-Keep", "CONTACT", "redacted@example.invalid", "api_key=REDACTED"} {
		if !strings.Contains(saved, want) {
			t.Errorf("cassette missing %q:\n%s", want, saved)
		}
	}

	// Replaying the saved cassette (record off) serves the same request without the server.
	t.Setenv(RecordEnv, "")
	srv.Close()
	rp2 := NewReplayer(t, cas)
	_, body, err := get(t, rp2.Client(), srv.URL+"/x?q=1&api_key=other")
	if err != nil || !strings.Contains(body, "CONTACT redacted@example.invalid") {
		t.Fatalf("replay = %q, %v", body, err)
	}
}

func TestDefaultTransportBlocksNonLoopback(t *testing.T) {
	_, _, err := get(t, http.DefaultClient, "http://203.0.113.7/")
	if err == nil || !strings.Contains(err.Error(), "blocked in tests") {
		t.Fatalf("err = %v, want blocked dial", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if _, _, err := get(t, http.DefaultClient, srv.URL); err != nil {
		t.Fatalf("loopback must stay reachable: %v", err)
	}
}
