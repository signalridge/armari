package sync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/retryafter"
)

func parseRetryAfterHeader(raw string, now time.Time) time.Duration {
	return retryafter.Parse(raw, now)
}

// Visibility represents a remote repository's public/private status.
type Visibility int

const (
	// VisibilityUnknown means visibility could not be verified (self-hosted service, network/API error, etc.).
	VisibilityUnknown Visibility = iota
	// VisibilityPrivate means the repository is private or internal.
	VisibilityPrivate
	// VisibilityPublic means the repository is publicly accessible.
	VisibilityPublic
)

// String returns a human-readable visibility label.
func (v Visibility) String() string {
	switch v {
	case VisibilityPrivate:
		return "private"
	case VisibilityPublic:
		return "public"
	default:
		return "unknown"
	}
}

// VisibilityChecker inspects a git remote URL to determine whether it is public or private.
type VisibilityChecker interface {
	Check(ctx context.Context, remoteURL, token string) (Visibility, error)
}

// HTTPVisibilityChecker checks repository visibility against GitHub and Hugging Face
// REST APIs (spec.md §19.4). Base URLs default to official endpoints and can be
// overridden in tests with httptest servers.
type HTTPVisibilityChecker struct {
	Client          *http.Client
	GitHubAPIBase   string
	HuggingFaceBase string
}

func defaultVisibilityChecker() *HTTPVisibilityChecker {
	return &HTTPVisibilityChecker{
		Client:          &http.Client{Timeout: 10 * time.Second},
		GitHubAPIBase:   "https://api.github.com",
		HuggingFaceBase: "https://huggingface.co",
	}
}

// Check queries GitHub or Hugging Face visibility APIs when remoteURL targets
// one of those hosts. Unknown hosts or API/parse failures return VisibilityUnknown.
func (c *HTTPVisibilityChecker) Check(ctx context.Context, remoteURL, token string) (Visibility, error) {
	if IsLocalFileURL(remoteURL) {
		return VisibilityUnknown, nil
	}
	u, err := ParseURLSafe(remoteURL)
	if err != nil {
		return VisibilityUnknown, nil
	}
	host := strings.ToLower(u.Hostname())
	switch host {
	case "github.com", "www.github.com":
		return c.checkGitHub(ctx, u.Path, token)
	case "huggingface.co", "www.huggingface.co", "hf.co":
		return c.checkHuggingFace(ctx, u.Path, token)
	default:
		return VisibilityUnknown, nil
	}
}

func (c *HTTPVisibilityChecker) checkGitHub(ctx context.Context, urlPath, token string) (Visibility, error) {
	trimmed := strings.Trim(urlPath, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return VisibilityUnknown, nil
	}
	owner, repo := parts[0], parts[1]
	base := strings.TrimRight(c.GitHubAPIBase, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", base, url.PathEscape(owner), url.PathEscape(repo))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return VisibilityUnknown, nil
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "armari")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return VisibilityUnknown, fmt.Errorf("github visibility API request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return VisibilityUnknown, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    "github visibility API rate limited",
		}
	}
	if resp.StatusCode != http.StatusOK {
		return VisibilityUnknown, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return VisibilityUnknown, nil
	}
	var payload struct {
		Private    *bool  `json:"private"`
		Visibility string `json:"visibility"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return VisibilityUnknown, nil
	}
	// Official GitHub REST API GET /repos/{owner}/{repo}:
	// "private": bool, "visibility": "public" | "private" | "internal".
	if payload.Visibility != "" {
		switch strings.ToLower(payload.Visibility) {
		case "public":
			return VisibilityPublic, nil
		case "private", "internal":
			return VisibilityPrivate, nil
		}
	}
	if payload.Private != nil {
		if *payload.Private {
			return VisibilityPrivate, nil
		}
		return VisibilityPublic, nil
	}
	return VisibilityUnknown, nil
}

func (c *HTTPVisibilityChecker) checkHuggingFace(ctx context.Context, urlPath, token string) (Visibility, error) {
	trimmed := strings.Trim(urlPath, "/")
	trimmed = strings.TrimSuffix(trimmed, ".git")
	parts := strings.Split(trimmed, "/")

	var apiPath string
	switch {
	case len(parts) >= 3 && parts[0] == "datasets":
		apiPath = fmt.Sprintf("/api/datasets/%s/%s", url.PathEscape(parts[1]), url.PathEscape(parts[2]))
	case len(parts) >= 3 && parts[0] == "spaces":
		apiPath = fmt.Sprintf("/api/spaces/%s/%s", url.PathEscape(parts[1]), url.PathEscape(parts[2]))
	case len(parts) >= 2:
		apiPath = fmt.Sprintf("/api/models/%s/%s", url.PathEscape(parts[0]), url.PathEscape(parts[1]))
	default:
		return VisibilityUnknown, nil
	}

	base := strings.TrimRight(c.HuggingFaceBase, "/")
	if base == "" {
		base = "https://huggingface.co"
	}
	endpoint := base + apiPath

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return VisibilityUnknown, nil
	}
	req.Header.Set("User-Agent", "armari")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := c.httpClient()
	resp, err := client.Do(req)
	if err != nil {
		return VisibilityUnknown, fmt.Errorf("huggingface visibility API request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return VisibilityUnknown, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			RetryAfter: parseRetryAfterHeader(resp.Header.Get("Retry-After"), time.Now()),
			Message:    "huggingface visibility API rate limited",
		}
	}
	if resp.StatusCode != http.StatusOK {
		return VisibilityUnknown, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return VisibilityUnknown, nil
	}
	var payload struct {
		Private *bool `json:"private"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || payload.Private == nil {
		return VisibilityUnknown, nil
	}
	if *payload.Private {
		return VisibilityPrivate, nil
	}
	return VisibilityPublic, nil
}

func (c *HTTPVisibilityChecker) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 10 * time.Second}
}
