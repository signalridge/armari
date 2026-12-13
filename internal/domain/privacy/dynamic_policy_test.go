package privacy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
)

type stubPolicySource struct {
	rev      atomic.Int64
	loadCnt  atomic.Int32
	revErr   atomic.Value // error
	loadErr  atomic.Value // error
	policies map[int64]Policy
}

func (s *stubPolicySource) Revision(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if v := s.revErr.Load(); v != nil {
		if e, ok := v.(error); ok && e != nil {
			return 0, e
		}
	}
	return s.rev.Load(), nil
}

func (s *stubPolicySource) Load(ctx context.Context) (PolicySnapshot, error) {
	if err := ctx.Err(); err != nil {
		return PolicySnapshot{}, err
	}
	s.loadCnt.Add(1)
	if v := s.loadErr.Load(); v != nil {
		if e, ok := v.(error); ok && e != nil {
			return PolicySnapshot{}, e
		}
	}
	r := s.rev.Load()
	return PolicySnapshot{
		Policy:   s.policies[r].Clone(),
		Revision: r,
	}, nil
}

type noopRoundTripper struct {
	calls atomic.Int32
}

func (n *noopRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	n.calls.Add(1)
	return &http.Response{StatusCode: http.StatusOK}, nil
}

func TestW1DynamicManagerRevisionReloadAndFailClosed(t *testing.T) {
	online := DefaultPolicy(ModeIdentifiersAndTitle)
	_ = online.ConfirmNonLoopback(KindEmbed, "https://embed.example.org:8443")
	offline := DefaultPolicy(ModeOffline)

	src := &stubPolicySource{
		policies: map[int64]Policy{
			1: online,
			2: offline,
		},
	}
	src.rev.Store(1)

	mgr := NewDynamicManager(online, 1, src)
	base := &noopRoundTripper{}
	client := WrapClient(&http.Client{Transport: base}, mgr)

	targetURL, _ := url.Parse("https://embed.example.org:8443/v1/embeddings")
	makeReq := func(ctx context.Context) *http.Request {
		req, _ := http.NewRequestWithContext(WithRequestMeta(ctx, RequestMeta{Kind: KindEmbed}), http.MethodPost, targetURL.String(), nil)
		return req
	}

	// Rev 1: allowed without triggering Load since initial rev already matches.
	if _, err := client.Do(makeReq(context.Background())); err != nil {
		t.Fatalf("rev 1 request failed: %v", err)
	}
	if got := base.calls.Load(); got != 1 {
		t.Fatalf("base calls = %d, want 1", got)
	}
	if got := src.loadCnt.Load(); got != 0 {
		t.Fatalf("load count on matching rev = %d, want 0", got)
	}

	// Canceled caller context fails closed for that caller without poisoning valid callers.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.Do(makeReq(canceledCtx)); !errors.Is(err, ErrDenied) {
		t.Fatalf("canceled ctx request err = %v, want ErrDenied", err)
	}
	if _, err := client.Do(makeReq(context.Background())); err != nil {
		t.Fatalf("subsequent valid ctx request failed after canceled caller: %v", err)
	}

	// Bump revision to offline: reloads once and immediately blocks.
	src.rev.Store(2)
	base.calls.Store(0)
	if _, err := client.Do(makeReq(context.Background())); !errors.Is(err, ErrOffline) {
		t.Fatalf("rev 2 offline request err = %v, want ErrOffline", err)
	}
	if got := base.calls.Load(); got != 0 {
		t.Fatalf("base calls after offline revocation = %d, want 0", got)
	}
	if got := src.loadCnt.Load(); got != 1 {
		t.Fatalf("load count after bump = %d, want 1", got)
	}

	// Source read failure must fail closed even if last loaded policy was online.
	src.rev.Store(1)
	if _, err := client.Do(makeReq(context.Background())); err != nil {
		t.Fatalf("rev 1 restore failed: %v", err)
	}
	src.revErr.Store(errors.New("db unavailable"))
	base.calls.Store(0)
	if _, err := client.Do(makeReq(context.Background())); !errors.Is(err, ErrDenied) {
		t.Fatalf("source revision error should fail closed with ErrDenied, got %v", err)
	}
	if got := base.calls.Load(); got != 0 {
		t.Fatalf("base calls on source error = %d, want 0", got)
	}
	if got := mgr.Policy().Mode; got != ModeOffline {
		t.Fatalf("mgr.Policy().Mode on source error = %q, want %q", got, ModeOffline)
	}
}
