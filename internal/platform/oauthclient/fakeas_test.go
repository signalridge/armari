package oauthclient

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
)

// fakeAS is an in-process authorization server and protected resource built
// from the recorded alphaXiv metadata (testdata/alphaxiv_*.json).
type fakeAS struct {
	t   *testing.T
	srv *httptest.Server

	mu sync.Mutex
	// knobs
	deny          bool   // authorize answers access_denied
	badState      bool   // authorize returns a different state
	issOverride   string // authorize returns this iss ("" = correct, "-" = omit)
	rotate        bool   // refresh rotates the refresh token
	invalidGrant  bool   // refresh answers invalid_grant
	invalidClient bool   // refresh answers invalid_client
	revokeStatus  int
	prmServers    []string // override authorization_servers
	noS256        bool
	tokenSecret   string // echoed in token error descriptions (must never surface)

	// observations
	registrations []map[string]any
	codes         map[string]issuedCode
	tokenCalls    int
	refreshCalls  int
	revoked       []string // token_type_hint values
	nextRefresh   int
}

type issuedCode struct {
	challenge, redirect, client string
}

func newFakeAS(t *testing.T) *fakeAS {
	t.Helper()
	f := &fakeAS{t: t, codes: map[string]issuedCode{}, revokeStatus: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp/v1", f.prm)
	mux.HandleFunc("/.well-known/oauth-authorization-server/auth", f.asMeta)
	mux.HandleFunc("/auth/oauth2/register", f.register)
	mux.HandleFunc("/auth/oauth2/authorize", f.authorize)
	mux.HandleFunc("/auth/oauth2/token", f.token)
	mux.HandleFunc("/auth/oauth2/revoke", f.revoke)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeAS) resourceURL() string { return f.srv.URL + "/mcp/v1" }

func (f *fakeAS) fixture(name string) map[string]any {
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		f.t.Fatal(err)
	}
	s := strings.ReplaceAll(string(raw), "https://api.alphaxiv.org", f.srv.URL)
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeAS) prm(w http.ResponseWriter, _ *http.Request) {
	m := f.fixture("alphaxiv_prm.json")
	f.mu.Lock()
	if f.prmServers != nil {
		m["authorization_servers"] = f.prmServers
	}
	f.mu.Unlock()
	writeJSON(w, 200, m)
}

func (f *fakeAS) asMeta(w http.ResponseWriter, _ *http.Request) {
	m := f.fixture("alphaxiv_as_meta.json")
	f.mu.Lock()
	if f.noS256 {
		m["code_challenge_methods_supported"] = []string{"plain"}
	}
	f.mu.Unlock()
	writeJSON(w, 200, m)
}

func (f *fakeAS) register(w http.ResponseWriter, r *http.Request) {
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "bad", 400)
		return
	}
	f.mu.Lock()
	f.registrations = append(f.registrations, m)
	id := "client-" + string(rune('0'+len(f.registrations)))
	f.mu.Unlock()
	m["client_id"] = id
	writeJSON(w, 201, m)
}

func (f *fakeAS) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f.mu.Lock()
	defer f.mu.Unlock()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "bad authorize request", 400)
		return
	}
	redirect := q.Get("redirect_uri")
	registered := false
	for _, reg := range f.registrations {
		for _, u := range reg["redirect_uris"].([]any) {
			if u == redirect {
				registered = true
			}
		}
	}
	if !registered {
		http.Error(w, "redirect_uri not registered", 400)
		return
	}
	if q.Get("resource") != f.resourceURL() {
		http.Error(w, "bad resource", 400)
		return
	}
	out := url.Values{}
	state := q.Get("state")
	if f.badState {
		state = "attacker-state"
	}
	out.Set("state", state)
	switch f.issOverride {
	case "":
		out.Set("iss", f.srv.URL+"/auth")
	case "-":
	default:
		out.Set("iss", f.issOverride)
	}
	if f.deny {
		out.Set("error", "access_denied")
	} else {
		code := "code-" + q.Get("state")[:8]
		f.codes[code] = issuedCode{q.Get("code_challenge"), redirect, q.Get("client_id")}
		out.Set("code", code)
	}
	http.Redirect(w, r, redirect+"?"+out.Encode(), http.StatusFound)
}

func (f *fakeAS) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		f.tokenCalls++
		ic, ok := f.codes[r.Form.Get("code")]
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != ic.challenge ||
			r.Form.Get("redirect_uri") != ic.redirect || r.Form.Get("client_id") != ic.client ||
			r.Form.Get("resource") != f.resourceURL() {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "bad code " + f.tokenSecret})
			return
		}
		delete(f.codes, r.Form.Get("code"))
		f.nextRefresh++
		writeJSON(w, 200, map[string]any{
			"access_token": "access-1", "refresh_token": "refresh-1", "token_type": "Bearer",
			"expires_in": 3600, "scope": "email profile offline_access",
		})
	case "refresh_token":
		f.refreshCalls++
		if f.invalidClient {
			writeJSON(w, 401, map[string]any{"error": "invalid_client"})
			return
		}
		if f.invalidGrant {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "gone " + f.tokenSecret})
			return
		}
		resp := map[string]any{"access_token": "access-r" + string(rune('0'+f.refreshCalls)), "token_type": "Bearer", "expires_in": 3600}
		if f.rotate {
			resp["refresh_token"] = "refresh-r" + string(rune('0'+f.refreshCalls))
		}
		writeJSON(w, 200, resp)
	default:
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
	}
}

func (f *fakeAS) revoke(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	f.revoked = append(f.revoked, r.Form.Get("token_type_hint"))
	status := f.revokeStatus
	f.mu.Unlock()
	w.WriteHeader(status)
}

// browse plays the user's browser: it follows the authorization URL, which
// redirects to the loopback callback.
func browse(t *testing.T, authURL string) *http.Response {
	t.Helper()
	resp, err := http.Get(authURL)
	if err != nil {
		t.Fatalf("browser: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}
