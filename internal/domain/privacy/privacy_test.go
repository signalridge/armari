package privacy

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse(%q): %v", raw, err)
	}
	return u
}

func TestPolicyModesAndPrivatePapers(t *testing.T) {
	extURL := mustURL(t, "https://api.crossref.org/works/10.1000/xyz")
	localURL := mustURL(t, "http://127.0.0.1:8070/api/processFulltextDocument")
	remoteParseURL := mustURL(t, "https://grobid.example.org/api/processFulltextDocument")

	tests := []struct {
		name     string
		policy   Policy
		meta     RequestMeta
		url      *url.URL
		wantErr  error
		wantDeny bool
	}{
		{
			name:     "zero value policy fails closed",
			policy:   Policy{},
			meta:     RequestMeta{Kind: KindScrapeIdentifier},
			url:      extURL,
			wantErr:  ErrInvalidMode,
			wantDeny: true,
		},
		{
			name:     "unknown mode fails closed",
			policy:   Policy{Mode: "bogus"},
			meta:     RequestMeta{Kind: KindScrapeIdentifier},
			url:      extURL,
			wantErr:  ErrInvalidMode,
			wantDeny: true,
		},
		{
			name:     "offline blocks identifier scrape",
			policy:   DefaultPolicy(ModeOffline),
			meta:     RequestMeta{Kind: KindScrapeIdentifier},
			url:      extURL,
			wantErr:  ErrOffline,
			wantDeny: true,
		},
		{
			name:     "offline blocks title scrape",
			policy:   DefaultPolicy(ModeOffline),
			meta:     RequestMeta{Kind: KindScrapeTitle},
			url:      extURL,
			wantErr:  ErrOffline,
			wantDeny: true,
		},
		{
			name:     "offline blocks fetch pdf",
			policy:   DefaultPolicy(ModeOffline),
			meta:     RequestMeta{Kind: KindFetchPDF},
			url:      extURL,
			wantErr:  ErrOffline,
			wantDeny: true,
		},
		{
			name:     "offline allows loopback parse",
			policy:   DefaultPolicy(ModeOffline),
			meta:     RequestMeta{Kind: KindParse},
			url:      localURL,
			wantDeny: false,
		},
		{
			name: "offline blocks non-loopback parse even if confirmed",
			policy: func() Policy {
				p := DefaultPolicy(ModeOffline)
				_ = p.ConfirmNonLoopback(KindParse, remoteParseURL.String())
				return p
			}(),
			meta:     RequestMeta{Kind: KindParse},
			url:      remoteParseURL,
			wantErr:  ErrOffline,
			wantDeny: true,
		},
		{
			name:     "identifiers_only allows identifier scrape",
			policy:   DefaultPolicy(ModeIdentifiersOnly),
			meta:     RequestMeta{Kind: KindScrapeIdentifier},
			url:      extURL,
			wantDeny: false,
		},
		{
			name:     "identifiers_only allows fetch pdf",
			policy:   DefaultPolicy(ModeIdentifiersOnly),
			meta:     RequestMeta{Kind: KindFetchPDF},
			url:      extURL,
			wantDeny: false,
		},
		{
			name:     "identifiers_only blocks title scrape",
			policy:   DefaultPolicy(ModeIdentifiersOnly),
			meta:     RequestMeta{Kind: KindScrapeTitle},
			url:      extURL,
			wantErr:  ErrTitleQueryNotAllowed,
			wantDeny: true,
		},
		{
			name:     "identifiers_and_title allows title scrape",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindScrapeTitle},
			url:      extURL,
			wantDeny: false,
		},
		{
			name:     "private paper blocked for identifier scrape",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindScrapeIdentifier, PaperID: "p1", Private: true},
			url:      extURL,
			wantErr:  ErrPrivatePaper,
			wantDeny: true,
		},
		{
			name:     "private paper blocked for title scrape",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindScrapeTitle, PaperID: "p1", Private: true},
			url:      extURL,
			wantErr:  ErrPrivatePaper,
			wantDeny: true,
		},
		{
			name:     "private paper blocked for fetch pdf",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindFetchPDF, PaperID: "p1", Private: true},
			url:      extURL,
			wantErr:  ErrPrivatePaper,
			wantDeny: true,
		},
		{
			name:     "private paper allowed for loopback embed",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindEmbed, PaperID: "p1", Private: true},
			url:      mustURL(t, "http://localhost:11434/api/embed"),
			wantDeny: false,
		},
		{
			name: "private paper blocked for confirmed non-loopback llm",
			policy: func() Policy {
				p := DefaultPolicy(ModeIdentifiersAndTitle)
				_ = p.ConfirmNonLoopback(KindLLM, "https://api.example.com/v1")
				return p
			}(),
			meta:     RequestMeta{Kind: KindLLM, PaperID: "p1", Private: true},
			url:      mustURL(t, "https://api.example.com/v1/chat/completions"),
			wantErr:  ErrPrivatePaper,
			wantDeny: true,
		},
		{
			name:     "unconfirmed non-loopback embed is blocked",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindEmbed},
			url:      mustURL(t, "https://embed.example.com/v1/embeddings"),
			wantErr:  ErrNonLoopbackUnconfirmed,
			wantDeny: true,
		},
		{
			name: "confirmed non-loopback embed is allowed only for confirmed origin and kind",
			policy: func() Policy {
				p := DefaultPolicy(ModeIdentifiersAndTitle)
				_ = p.ConfirmNonLoopback(KindEmbed, "https://embed.example.com")
				return p
			}(),
			meta:     RequestMeta{Kind: KindEmbed},
			url:      mustURL(t, "https://embed.example.com/v1/embeddings"),
			wantDeny: false,
		},
		{
			name: "confirmed non-loopback for embed does not allow llm",
			policy: func() Policy {
				p := DefaultPolicy(ModeIdentifiersAndTitle)
				_ = p.ConfirmNonLoopback(KindEmbed, "https://embed.example.com")
				return p
			}(),
			meta:     RequestMeta{Kind: KindLLM},
			url:      mustURL(t, "https://embed.example.com/v1/chat"),
			wantErr:  ErrNonLoopbackUnconfirmed,
			wantDeny: true,
		},
		{
			name: "disabled kind is blocked even when mode allows",
			policy: Policy{
				Mode:          ModeIdentifiersAndTitle,
				DisabledKinds: map[RequestKind]bool{KindScrapeIdentifier: true},
			},
			meta:     RequestMeta{Kind: KindScrapeIdentifier},
			url:      extURL,
			wantErr:  ErrFeatureDisabled,
			wantDeny: true,
		},
		{
			name:     "unsupported scheme blocked",
			policy:   DefaultPolicy(ModeIdentifiersAndTitle),
			meta:     RequestMeta{Kind: KindFetchPDF},
			url:      mustURL(t, "file:///etc/passwd"),
			wantErr:  ErrInvalidURL,
			wantDeny: true,
		},
		{
			name:     "model download blocked in offline mode",
			policy:   DefaultPolicy(ModeOffline),
			meta:     RequestMeta{Kind: KindModelDownload, Source: "huggingface"},
			url:      mustURL(t, "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/main/config.json"),
			wantErr:  ErrOffline,
			wantDeny: true,
		},
		{
			name:     "model download blocked when private paper triggers it",
			policy:   DefaultPolicy(ModeIdentifiersOnly),
			meta:     RequestMeta{Kind: KindModelDownload, Private: true, Source: "huggingface"},
			url:      mustURL(t, "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/main/config.json"),
			wantErr:  ErrPrivatePaper,
			wantDeny: true,
		},
		{
			name:     "model download allowed in identifiers_only mode when not disabled",
			policy:   DefaultPolicy(ModeIdentifiersOnly),
			meta:     RequestMeta{Kind: KindModelDownload, Source: "huggingface"},
			url:      mustURL(t, "https://huggingface.co/minishlab/potion-multilingual-128M/resolve/main/config.json"),
			wantDeny: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.policy.Check(tc.meta, tc.url)
			if tc.wantDeny {
				if err == nil {
					t.Fatalf("expected denial (%v), got nil", tc.wantErr)
				}
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("errors.Is(err, ErrDenied) = false for %v", err)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("errors.Is(err, %v) = false for %v", tc.wantErr, err)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRoundTripperZeroHitsWhenDenied(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	mgr := NewManager(DefaultPolicy(ModeOffline))
	client := WrapClient(&http.Client{}, mgr)

	// 1. Offline mode: zero HTTP requests reach the server (even on 127.0.0.1).
	ctx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindScrapeIdentifier, Source: "crossref"})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/works/10.1000/abc", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(req); !errors.Is(err, ErrOffline) || !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrOffline/ErrDenied, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d hits in offline mode, want 0", hits.Load())
	}

	// 2. Missing RequestMeta: fails closed.
	mgr.SetPolicy(DefaultPolicy(ModeIdentifiersAndTitle))
	reqNoMeta, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Do(reqNoMeta); !errors.Is(err, ErrMissingRequestMeta) || !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrMissingRequestMeta, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d hits without RequestMeta, want 0", hits.Load())
	}

	// 3. IdentifiersOnly blocks KindScrapeTitle.
	mgr.SetPolicy(DefaultPolicy(ModeIdentifiersOnly))
	titleCtx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindScrapeTitle, Source: "dblp"})
	reqTitle, _ := http.NewRequestWithContext(titleCtx, http.MethodGet, srv.URL+"/search", nil)
	if _, err := client.Do(reqTitle); !errors.Is(err, ErrTitleQueryNotAllowed) {
		t.Fatalf("expected ErrTitleQueryNotAllowed, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d hits for blocked title query, want 0", hits.Load())
	}

	// 4. Private paper in IdentifiersAndTitle blocks external scrape.
	mgr.SetPolicy(DefaultPolicy(ModeIdentifiersAndTitle))
	privCtx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindScrapeIdentifier, PaperID: "p1", Private: true})
	reqPriv, _ := http.NewRequestWithContext(privCtx, http.MethodGet, srv.URL+"/works", nil)
	if _, err := client.Do(reqPriv); !errors.Is(err, ErrPrivatePaper) {
		t.Fatalf("expected ErrPrivatePaper, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("server received %d hits for private paper, want 0", hits.Load())
	}

	// 5. Allowed request goes through.
	okCtx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindScrapeIdentifier, PaperID: "p2", Private: false})
	reqOK, _ := http.NewRequestWithContext(okCtx, http.MethodGet, srv.URL+"/works", nil)
	resp, err := client.Do(reqOK)
	if err != nil {
		t.Fatalf("expected allowed request to succeed, got %v", err)
	}
	resp.Body.Close()
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestRoundTripperChecksRedirectHops(t *testing.T) {
	// Redirect from loopback (allowed for KindParse) to non-loopback (unconfirmed).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://unconfirmed.example.org/parse", http.StatusFound)
	}))
	defer srv.Close()

	mgr := NewManager(DefaultPolicy(ModeIdentifiersAndTitle))
	client := WrapClient(&http.Client{}, mgr)

	ctx := WithRequestMeta(context.Background(), RequestMeta{Kind: KindParse})
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/parse", nil)
	if _, err := client.Do(req); !errors.Is(err, ErrNonLoopbackUnconfirmed) {
		t.Fatalf("expected redirect to unconfirmed host to fail with ErrNonLoopbackUnconfirmed, got %v", err)
	}
}

func TestManagerConcurrency(t *testing.T) {
	mgr := NewManager(DefaultPolicy(ModeOffline))
	var wg sync.WaitGroup
	u := mustURL(t, "https://api.crossref.org/works")
	meta := RequestMeta{Kind: KindScrapeIdentifier}

	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				if id%2 == 0 {
					if j%2 == 0 {
						mgr.SetPolicy(DefaultPolicy(ModeIdentifiersOnly))
					} else {
						mgr.SetPolicy(DefaultPolicy(ModeOffline))
					}
				} else {
					_ = mgr.Check(meta, u)
					_ = mgr.Policy()
				}
			}
		}(i)
	}
	wg.Wait()
}

// no_upstream blocks the same requests as offline, but its denial names the mode and still matches
// ErrOffline; a plain offline denial never claims to be no_upstream.
func TestNoUpstreamDenialNamesTheModeAndStillMatchesOffline(t *testing.T) {
	target, _ := url.Parse("https://api.crossref.org/works/10.1000/x")
	meta := RequestMeta{Kind: KindScrapeIdentifier, Source: "crossref"}

	off := DefaultPolicy(ModeOffline)
	err := NewManager(off).Check(meta, target)
	if !errors.Is(err, ErrOffline) || errors.Is(err, ErrNoUpstream) || !strings.Contains(err.Error(), "network mode is offline") {
		t.Fatalf("offline denial = %v", err)
	}

	nu := DefaultPolicy(ModeOffline)
	nu.NoUpstream = true
	err = NewManager(nu).Check(meta, target)
	if !errors.Is(err, ErrNoUpstream) || !errors.Is(err, ErrOffline) || !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "network mode is no_upstream") {
		t.Fatalf("no_upstream denial = %v", err)
	}
	if !nu.Clone().NoUpstream {
		t.Fatal("Clone dropped NoUpstream")
	}
}

func TestIsPrivateOrLocalIPHandlesZonedIPv6AndReservedIPv4Ranges(t *testing.T) {
	privateOrLocal := []string{
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"100.127.255.254",
		"0.0.0.0",
		"0.1.2.3",
		"198.18.0.1",
		"198.19.255.254",
		"240.0.0.1",
		"255.255.255.255",
		"::1",
		"::1%lo0",
		"fe80::1%en0",
		"[fe80::1%en0]",
		"fc00::1",
		"::ffff:100.64.0.1",
		"::ffff:127.0.0.1",
	}
	for _, host := range privateOrLocal {
		if !IsPrivateOrLocalIP(host) {
			t.Errorf("IsPrivateOrLocalIP(%q) = false, want true", host)
		}
	}

	publicOrNonIP := []string{
		"",
		"example.com",
		"1.1.1.1",
		"8.8.8.8",
		"100.63.255.255",
		"100.128.0.1",
		"198.17.255.255",
		"198.20.0.1",
		"2606:4700:4700::1111",
	}
	for _, host := range publicOrNonIP {
		if IsPrivateOrLocalIP(host) {
			t.Errorf("IsPrivateOrLocalIP(%q) = true, want false", host)
		}
	}
}
