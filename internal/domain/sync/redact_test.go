package sync

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strings"
	"testing"
)

func TestRedactURLCredentials_AdversarialTable(t *testing.T) {
	const secret = "S3CR3T_CRED_999"

	type advCase struct {
		name      string
		input     string
		isRawURL  bool
		kind      string
		expectErr bool
	}

	cases := []advCase{
		// Standard embedded userinfo
		{name: "https_user_pass", input: "https://alice:" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "http_user_pass", input: "http://alice:" + secret + "@dav.example.com/armari", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "git_ssh_scheme", input: "git+ssh://alice:" + secret + "@git.example.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "token_only_userinfo", input: "https://" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},

		// Passwords containing '@' (must split authority at LAST '@')
		{name: "pw_with_at", input: "https://alice:p@" + secret + "@dav.example.com/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "pw_with_multi_at", input: "https://alice:a@b@" + secret + "@dav.example.com:8443/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "wrapped_pw_with_at", input: `outer wrap: Get "https://alice:p@` + secret + `@dav.example.com/dav": connection refused`, isRawURL: false},

		// Passwords containing ':'
		{name: "pw_with_colons", input: "https://alice:a:b:" + secret + "@dav.example.com/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "pw_with_colon_badport", input: "https://alice:foo:" + secret + "@dav.example.com:badport/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},

		// Percent-encoded delimiters & escapes (%40, %3A, %2f, %zz)
		{name: "pct_encoded_at_delimiter", input: "https://alice:" + secret + "%40github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "pct_encoded_multi_at", input: "https://alice:p%40" + secret + "%40github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "pct_encoded_at_in_pw", input: "https://alice:pw%40" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "pct_encoded_colon_in_pw", input: "https://alice:pw%3A" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "invalid_escape_in_pw", input: "https://alice:" + secret + "%zz@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "invalid_escape_with_pct40", input: "https://alice:" + secret + "%zz%40github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "truncated_escape_in_pw", input: "https://alice:" + secret + "%2@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},

		// Reviewer repros: raw '#', '?', '/' inside password before '@'
		{name: "raw_hash_in_pw_before_at", input: "https://alice:" + secret + "#part2@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "raw_qmark_in_pw_before_at", input: "https://alice:" + secret + "?part2@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "raw_slash_in_pw_before_at", input: "https://alice:" + secret + "/part2@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "numeric_pw_hash_before_at", input: "https://alice:1234#" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "numeric_pw_qmark_before_at", input: "https://alice:1234?" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "numeric_pw_slash_before_at", input: "https://alice:1234/" + secret + "@github.com/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "hash_in_username_before_colon", input: "http://#:0" + secret + "@github.com/repo", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "slash_in_username_before_colon", input: "https://u/1:" + secret + "@github.com/repo", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "at_then_hash_then_colon_then_at", input: "http://@#:0" + secret + "@0/0", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "unicode_turkish_dotted_i_with_pct40", input: "https://İalice:" + secret + "%40github.com/repo", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "query_val_containing_colon_at", input: "https://dav.example.com/0?access_token=:@" + secret, isRawURL: true, kind: KindWebDAV, expectErr: true},

		// Bad ports & non-port secret after colon
		{name: "bad_port_with_cred", input: "https://alice:" + secret + "@github.com:badport/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "overflow_port_with_cred", input: "https://alice:" + secret + "@github.com:999999/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "colon_secret_no_at", input: "https://alice:" + secret + "/alice/repo.git", isRawURL: true, kind: KindGit, expectErr: true},

		// Control characters
		{name: "ctrl_del_in_path_with_cred", input: "https://alice:" + secret + "@github.com/\x7frepo", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "ctrl_nul_in_pw", input: "https://alice:" + secret + "\x00@github.com/repo", isRawURL: true, kind: KindGit, expectErr: true},
		{name: "ctrl_crlf_in_pw", input: "https://alice:" + secret + "\r\n@github.com/repo", isRawURL: true, kind: KindGit, expectErr: true},

		// IPv6 hosts
		{name: "ipv6_with_cred", input: "https://alice:" + secret + "@[::1]:8443/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "ipv6_pw_with_at", input: "https://alice:p@" + secret + "@[2001:db8::1]:8443/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "ipv6_unclosed_bracket_cred", input: "https://alice:" + secret + "@[::1:badport/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "ipv6_pct40_cred", input: "https://alice:" + secret + "%40[::1]:8443/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},

		// Scheme-less //user:pw@host
		{name: "schemeless_user_pw", input: "//alice:" + secret + "@dav.example.com/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "schemeless_pw_with_at", input: "//alice:p@" + secret + "@dav.example.com/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "schemeless_ipv6", input: "//alice:" + secret + "@[::1]:8443/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "schemeless_pct40", input: "//alice:" + secret + "%40dav.example.com/dav", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "schemeless_in_error_text", input: `Get "//alice:` + secret + `@dav.example.com/dav": unsupported protocol scheme ""`, isRawURL: false},

		// Secret query params (raw, uppercase, percent-encoded, redirect)
		{name: "query_token", input: "https://evil.example.com/steal?token=" + secret, isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "query_access_token_upper", input: "https://dav.example.com/armari?foo=1&ACCESS_TOKEN=" + secret + "&bar=2", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "query_api_key_frag", input: "https://dav.example.com/armari?api_key=" + secret + "#frag", isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "query_aws_token", input: "https://dav.example.com/armari?x-amz-security-token=" + secret, isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "query_pct_encoded", input: "https://dav.example.com/armari%3Ftoken%3D" + secret, isRawURL: false},
		{name: "userinfo_and_query_both", input: "https://alice:" + secret + "@dav.example.com/armari?token=" + secret, isRawURL: true, kind: KindWebDAV, expectErr: true},
		{name: "wrapped_redirect_query", input: `list webdav locks: PROPFIND locks: Propfind "https://evil.example.com/steal?token=` + secret + `": privacy: denied`, isRawURL: false},
	}

	if len(cases) < 25 {
		t.Fatalf("expected >= 25 adversarial cases, got %d", len(cases))
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			redacted := RedactURLCredentials(tc.input)
			if strings.Contains(redacted, secret) {
				t.Fatalf("RedactURLCredentials leaked secret: %q", redacted)
			}

			// Wrapped *url.Error + slog check
			rawURLErr := &url.Error{
				Op:  "Propfind",
				URL: tc.input,
				Err: fmt.Errorf("transport failed for %s: %w", tc.input, ErrInvalidInput),
			}
			wrapped := fmt.Errorf("list webdav locks: %w", rawURLErr)
			sanitized := SanitizeError(wrapped)
			if strings.Contains(sanitized.Error(), secret) {
				t.Fatalf("SanitizeError leaked secret in Error(): %q", sanitized.Error())
			}
			if !errors.Is(sanitized, ErrInvalidInput) {
				t.Fatalf("SanitizeError broke errors.Is(ErrInvalidInput)")
			}
			// Walk entire unwrap chain and ensure zero secret survives in any node.
			for cur := sanitized; cur != nil; cur = errors.Unwrap(cur) {
				if strings.Contains(cur.Error(), secret) {
					t.Fatalf("SanitizeError leaked secret in unwrapped node: %q", cur.Error())
				}
			}

			var logBuf bytes.Buffer
			logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
			logger.Error("sync failed", "err", sanitized)
			if strings.Contains(logBuf.String(), secret) {
				t.Fatalf("slog output leaked secret: %s", logBuf.String())
			}

			if tc.isRawURL {
				if _, err := ParseURLSafe(tc.input); err != nil && strings.Contains(err.Error(), secret) {
					t.Fatalf("ParseURLSafe leaked secret: %v", err)
				}
				_, err := ValidateRemoteURLForKind(tc.kind, tc.input)
				if tc.expectErr && err == nil {
					t.Fatalf("ValidateRemoteURLForKind(%q, %q) unexpectedly succeeded", tc.kind, tc.input)
				}
				if err != nil {
					if !errors.Is(err, ErrInvalidInput) {
						t.Fatalf("expected ErrInvalidInput, got %v", err)
					}
					if strings.Contains(err.Error(), secret) {
						t.Fatalf("ValidateRemoteURLForKind leaked secret: %v", err)
					}
				}
			}
		})
	}
}

func TestRedactURLCredentials_PreservesSafeURLs(t *testing.T) {
	safe := []string{
		"https://github.com/alice/armari-library.git",
		"https://huggingface.co/datasets/alice/armari-library",
		"https://[::1]:8443/dav/armari",
		"https://cloud.example.com:8443/remote.php/dav/files/alice@example.com/armari",
		"file:///tmp/armari-bare-repo.git",
		"plain error message without any URL",
	}
	for _, s := range safe {
		if got := RedactURLCredentials(s); got != s {
			t.Fatalf("safe string modified:\n got: %q\nwant: %q", got, s)
		}
	}
}

func FuzzRedactURLCredentials(f *testing.F) {
	seeds := []struct {
		scheme, user, pass, host, path, qkey, qval string
	}{
		{"https://", "alice", "p@ss:word%40%3A", "github.com", "/alice/repo.git", "token", "tok123456"},
		{"https://", "alice", "sec#frag", "github.com", "/repo", "access_token", "abc98765"},
		{"https://", "alice", "sec?qry", "github.com:badport", "/repo", "api_key", "key54321"},
		{"https://", "alice", "sec/slash", "[::1]:8443", "/dav", "password", "pwd11111"},
		{"//", "alice", "p@ss%zz", "dav.example.com", "/dav", "secret", "sec22222"},
		{"http://", "user", "ctrl\x7f\x00pw", "[2001:db8::1]:8080", "/a", "x-amz-security-token", "aws33333"},
	}
	for _, s := range seeds {
		f.Add(s.scheme, s.user, s.pass, s.host, s.path, s.qkey, s.qval)
	}

	const marker = "FUZZ_SECRET_MARKER_X9Y8Z7"

	f.Fuzz(func(t *testing.T, scheme, user, pass, host, path, qkey, qval string) {
		// Normalize prefix to one of the URL forms under test.
		prefix := "https://"
		switch len(scheme) % 4 {
		case 1:
			prefix = "http://"
		case 2:
			prefix = "git+ssh://"
		case 3:
			prefix = "//"
		}
		if host == "" {
			host = "example.com"
		}
		if strings.Contains(host, marker) {
			return
		}
		// Keep host free of '@'/'/'/'?'/'#' so marker is strictly in userinfo/query.
		cleanHost := strings.NewReplacer("@", "", "/", "", "?", "", "#", "", "%", "").Replace(host)
		if cleanHost == "" {
			cleanHost = "example.com"
		}
		cleanPath := strings.NewReplacer(marker, "").Replace(path)
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = "/" + cleanPath
		}

		// 1. Userinfo injection with arbitrary fuzz bytes around the secret marker.
		rawUserinfoURL := prefix + user + ":" + pass + marker + "@" + cleanHost + cleanPath
		if _, err := ParseURLSafe(rawUserinfoURL); err != nil && strings.Contains(err.Error(), marker) {
			t.Fatalf("ParseURLSafe leaked userinfo secret for %q: %v", rawUserinfoURL, err)
		}
		for _, kind := range []string{KindGit, KindWebDAV} {
			if _, err := ValidateRemoteURLForKind(kind, rawUserinfoURL); err != nil && strings.Contains(err.Error(), marker) {
				t.Fatalf("ValidateRemoteURLForKind(%s) leaked secret for %q: %v", kind, rawUserinfoURL, err)
			}
		}
		if s := redactSingleURL(rawUserinfoURL, true); strings.Contains(s, marker) {
			t.Fatalf("redactSingleURL leaked userinfo secret for %q -> %q", rawUserinfoURL, s)
		}
		ue := &url.Error{Op: "Get", URL: rawUserinfoURL, Err: errors.New("boom")}
		if se := SanitizeError(ue); strings.Contains(se.Error(), marker) {
			t.Fatalf("SanitizeError(*url.Error) leaked userinfo secret: %q", se.Error())
		}

		// 2. Percent-encoded %40 delimiter injection.
		rawPct40URL := prefix + user + ":" + pass + marker + "%40" + cleanHost + cleanPath
		if _, err := ParseURLSafe(rawPct40URL); err != nil && strings.Contains(err.Error(), marker) {
			t.Fatalf("ParseURLSafe leaked %%40 secret for %q: %v", rawPct40URL, err)
		}
		if s := redactSingleURL(rawPct40URL, true); strings.Contains(s, marker) {
			t.Fatalf("redactSingleURL leaked %%40 secret for %q -> %q", rawPct40URL, s)
		}

		// 3. Secret query parameter injection.
		secretKeys := []string{"token", "access_token", "password", "api_key", "secret", "x-amz-security-token"}
		key := secretKeys[len(qkey)%len(secretKeys)]
		cleanVal := strings.NewReplacer("&", "", "#", "", ";", "").Replace(qval)
		rawQueryURL := prefix + cleanHost + cleanPath + "?" + key + "=" + cleanVal + marker
		if s := redactSingleURL(rawQueryURL, true); strings.Contains(s, marker) {
			t.Fatalf("redactSingleURL leaked query secret for %q -> %q", rawQueryURL, s)
		}
		ueQ := &url.Error{Op: "Propfind", URL: rawQueryURL, Err: errors.New("denied")}
		if se := SanitizeError(ueQ); strings.Contains(se.Error(), marker) {
			t.Fatalf("SanitizeError(*url.Error) leaked query secret: %q", se.Error())
		}
	})
}

func TestValidateRemoteURL_StaticMessagesNeverEchoInput(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	inputs := []string{
		strings.ToLower(secret) + ":x-oauth-basic@github.com/alice/r.git",
		secret + ":x-oauth-basic@github.com/alice/r.git",
		secret + "@github.com/alice/r.git",
		"https://dav.example.com/r;token=" + secret,
		"https://dav.example.com/r;api_key=" + secret,
		"https://dav.example.com/r?" + secret + "=1",
	}
	for _, in := range inputs {
		for _, kind := range []string{KindGit, KindWebDAV, ""} {
			_, err := ValidateRemoteURLForKind(kind, in)
			if err == nil {
				t.Fatalf("ValidateRemoteURLForKind(%q, %q) unexpectedly succeeded", kind, in)
			}
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("want ErrInvalidInput, got %v", err)
			}
			if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(secret)) {
				t.Fatalf("leaked secret for %q: %v", in, err)
			}
		}
	}
	if _, err := ValidateRemoteURLForKind(KindWebDAV, "https://dav.example.com/r;v=1"); err != nil {
		t.Fatalf("benign matrix param rejected: %v", err)
	}
}

func TestSanitizeError_StripsWholeQueryAndFragmentOfURLError(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	for _, u := range []string{
		"https://evil.example/steal?api_token=" + secret,
		"https://evil.example/steal?hf_token=" + secret + "&x=1#frag",
		"https://evil.example/steal#access_token=" + secret,
		"https://evil.example/steal?X-Goog-Signature=" + secret,
	} {
		err := SanitizeError(&url.Error{Op: "Get", URL: u, Err: errors.New("redirect refused")})
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("leaked %q: %v", u, err)
		}
		if !strings.Contains(err.Error(), "https://evil.example/steal") {
			t.Fatalf("path lost: %v", err)
		}
	}
}

func TestSanitizeError_WrapperUsesSanitizedChildAndKeepsTypedErrors(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	leaf := &url.Error{Op: "Get", URL: "https://alice:p " + secret + "@h/x", Err: errors.New("boom")}
	wrapped := fmt.Errorf("PROPFIND: %w", leaf)
	got := SanitizeError(wrapped)
	if strings.Contains(got.Error(), secret) {
		t.Fatalf("wrapper leaked: %v", got)
	}
	var ue *url.Error
	if !errors.As(got, &ue) {
		t.Fatalf("errors.As(*url.Error) lost")
	}
	if strings.Contains(ue.Error(), secret) {
		t.Fatalf("extracted url.Error leaked: %v", ue)
	}

	// Typed leaf whose message needs redaction keeps errors.Is / errors.As.
	typed := &HTTPStatusError{StatusCode: 401, Message: "https://u:" + secret + "@h/x denied"}
	joined := errors.Join(ErrInvalidInput, typed)
	sj := SanitizeError(joined)
	if strings.Contains(sj.Error(), secret) || !errors.Is(sj, ErrInvalidInput) {
		t.Fatalf("join sanitize failed: %v", sj)
	}
	var he *HTTPStatusError
	if !errors.As(sj, &he) || he.StatusCode != 401 || strings.Contains(he.Error(), secret) {
		t.Fatalf("HTTPStatusError As failed or leaked: %v", he)
	}
	leafErr := fmt.Errorf("%w: see https://u:%s@h/x", ErrInvalidInput, secret)
	sl := SanitizeError(leafErr)
	if !errors.Is(sl, ErrInvalidInput) || strings.Contains(sl.Error(), secret) {
		t.Fatalf("leaf sanitize failed: %v", sl)
	}
}

func TestRedactURLCredentials_SchemelessAndOddForms(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	for _, in := range []string{
		"fatal: unable to access alice:" + secret + "@github.com:alice/r.git",
		"fatal: unable to access https:/alice:" + secret + "@github.com/r.git",
		"fatal: unable to access https:alice:" + secret + "@github.com/r.git",
		"fatal: unable to access " + secret + "@github.com/alice/r.git: denied",
		"fatal: remote " + secret + ":x-oauth-basic@gitlab.com/a/b.git",
	} {
		got := RedactURLCredentials(in)
		if strings.Contains(got, secret) {
			t.Fatalf("leaked in %q -> %q", in, got)
		}
	}
	for _, safe := range []string{"contact alice@example.com for help", "see /files/alice@example.com/x"} {
		if got := RedactURLCredentials(safe); got != safe {
			t.Fatalf("safe text altered: %q", got)
		}
	}
}

func TestSanitizeError_LeafWrapperHasNoAsEscapeHatch(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	leaf := &net.DNSError{Err: "no such host", Name: "https://alice:" + secret + "@h.example/x"}
	got := SanitizeError(fmt.Errorf("PROPFIND: %w", leaf), secret)
	if strings.Contains(got.Error(), secret) {
		t.Fatalf("message leaked: %v", got)
	}
	var dns *net.DNSError
	if errors.As(got, &dns) && strings.Contains(dns.Error(), secret) {
		t.Fatalf("errors.As(*net.DNSError) recovered the secret: %v", dns)
	}
	var ne net.Error
	if errors.As(got, &ne) && strings.Contains(ne.Error(), secret) {
		t.Fatalf("errors.As(net.Error) recovered the secret: %v", ne)
	}
	// Literal-only secret (unknown to the URL redactor) must not be recoverable either.
	got = SanitizeError(&net.DNSError{Err: "bad " + secret, Name: "h"}, secret)
	if errors.As(got, &ne) {
		t.Fatalf("errors.As(net.Error) reached the original leaf: %v", ne)
	}
}

func TestRedactURLCredentials_FreeTextGapsAndFalsePositives(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	leaks := []string{
		"fatal: x-access-token:" + secret + "@github.com failed",
		"fatal: alice:" + secret + "@h.example, retry",
		"fatal: alice:" + secret + "@h.example.",
		"fatal: alice:" + secret + "@h.example",
		"fatal: (alice:" + secret + "@h.example)",
		"fatal: alice:p@" + secret + "@h/x",
		"fatal: AKIA:abc/" + secret + "+x@h/x",
		"fatal: alice:" + secret + "@例え.jp/p",
		"fatal: alice:" + secret + "@my_host/p",
		"fatal: " + secret + "@my_host/p",
		"fatal: alice%3A" + secret + "%40h/x",
		"fatal: alice%3a" + secret + "%40h.example",
		"GET /info?hf_token=" + secret + " 401",
		"GET /info?x_api_key=" + secret + "&a=1",
		"GET /info?client_secret_value=" + secret,
		"Authorization: Bearer " + secret,
		"authorization: token " + secret,
		"> Authorization: Basic " + secret,
		"Proxy-Authorization: Basic " + secret,
	}
	for _, in := range leaks {
		if got := RedactURLCredentials(in); strings.Contains(got, secret) {
			t.Errorf("leaked: %q -> %q", in, got)
		}
	}
	safe := []string{
		"git@github.com: Permission denied (publickey).",
		"contact alice@example.com: failed",
		"email@x.com:",
		"user@host:22 refused",
		"at 10:30@home",
		"at 10:30@home/office",
		"contact alice@example.com for help",
		"see <alice@example.com>, bob@example.org",
		"golang.org/x/net@v0.1.0 failed",
		"/files/alice@example.com/x",
		"mailto:alice@example.com",
	}
	for _, in := range safe {
		if got := RedactURLCredentials(in); got != in {
			t.Errorf("benign text altered: %q -> %q", in, got)
		}
	}
}

func TestValidateRemoteURL_CredentialAndSSHHints(t *testing.T) {
	const secret = "S3CR3T-TOKEN-XYZ"
	creds := "must not embed credentials"
	ssh := "SSH URLs are not supported"
	cases := []struct{ in, want string }{
		{secret + ":x-oauth-basic@github.com/a/b.git", creds},
		{secret + "@github.com/a/b.git", creds},
		{strings.ToLower(secret), creds},
		{secret + ":x", creds},
		{"git@github.com:alice/r.git", ssh},
		{"ssh://github.com/alice/r.git", ssh},
		{"git+ssh://github.com/alice/r.git", ssh},
	}
	for _, c := range cases {
		for _, kind := range []string{KindGit, KindWebDAV} {
			_, err := ValidateRemoteURLForKind(kind, c.in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%q kind=%s: got %v, want %q", c.in, kind, err, c.want)
				continue
			}
			if strings.Contains(strings.ToLower(err.Error()), strings.ToLower(secret)) {
				t.Errorf("echoed input: %v", err)
			}
		}
	}
}
