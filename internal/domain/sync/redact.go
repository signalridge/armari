package sync

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var forbiddenSecretQueryKeys = map[string]bool{
	"token":                true,
	"access_token":         true,
	"private_token":        true,
	"refresh_token":        true,
	"oauth_token":          true,
	"id_token":             true,
	"auth_token":           true,
	"password":             true,
	"passwd":               true,
	"pwd":                  true,
	"pass":                 true,
	"secret":               true,
	"client_secret":        true,
	"api_secret":           true,
	"api_key":              true,
	"apikey":               true,
	"api-key":              true,
	"key":                  true,
	"auth":                 true,
	"authorization":        true,
	"bearer":               true,
	"credential":           true,
	"credentials":          true,
	"sig":                  true,
	"signature":            true,
	"session":              true,
	"jwt":                  true,
	"x-amz-security-token": true,
	"x-amz-signature":      true,
	"x-amz-credential":     true,
}

// secretKeyPattern matches the denylisted exact keys plus any key containing
// token, key, secret, passw(ord), credential or signature.
const secretKeyPattern = `token|access_token|private_token|refresh_token|oauth_token|id_token|auth_token|password|passwd|pwd|pass|secret|client_secret|api_secret|api_key|apikey|api-key|key|auth|authorization|bearer|credential|credentials|sig|signature|session|jwt|x-amz-security-token|x-amz-signature|x-amz-credential|[A-Za-z0-9_.-]*(?:token|key|secret|passw|credential|signature)[A-Za-z0-9_.-]*`

func isSecretQueryKey(k string) bool {
	k = strings.ToLower(k)
	if forbiddenSecretQueryKeys[k] {
		return true
	}
	for _, sub := range []string{"token", "key", "secret", "passw", "credential", "signature"} {
		if strings.Contains(k, sub) {
			return true
		}
	}
	return false
}

var (
	rawSecretQueryRe = regexp.MustCompile(
		`(?i)([?&;](?:` + secretKeyPattern + `)=)([^&#;\s"'<>]+)`,
	)
	singleURLSecretQueryRe = regexp.MustCompile(
		`(?i)([?&;](?:` + secretKeyPattern + `)=)([^&#;]+)`,
	)
	goURLInvalidPortRe   = regexp.MustCompile(`invalid port ":[^"]*"`)
	goURLInvalidEscapeRe = regexp.MustCompile(`invalid URL escape "[^"]*"`)
)

// RedactURLCredentials strips any embedded URL userinfo (scheme://user:pass@
// or scheme-less //user:pass@, splitting authority at the LAST '@' or '%40'
// before '/', '?', '#') and token-like query parameter values from s so
// credentials never appear in errors, logs, job rows, or responses.
func RedactURLCredentials(s string) string {
	if s == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(s))

	i := 0
	for i < len(s) {
		start, prefixLen := findNextURLStart(s, i)
		if start < 0 {
			out.WriteString(s[i:])
			break
		}
		out.WriteString(s[i:start])
		end := findURLTokenEnd(s, start+prefixLen)
		out.WriteString(redactSingleURL(s[start:end], false))
		i = end
	}

	res := out.String()
	res = redactSchemelessUserinfoTokens(res)
	res = authorizationHeaderRe.ReplaceAllString(res, "${1}[REDACTED]")
	res = redactSecretQueryParams(res, false)
	res = goURLInvalidPortRe.ReplaceAllString(res, `invalid port ":[REDACTED]"`)
	res = goURLInvalidEscapeRe.ReplaceAllString(res, `invalid URL escape "[REDACTED]"`)
	return res
}

var (
	schemelessTokenSplitRe = regexp.MustCompile(`[^\s"'<>]+`)
	schemelessPrefixRe     = regexp.MustCompile(`^(?i:(?:https?|git|ssh|ftp|file):/?)`)
	authorizationHeaderRe  = regexp.MustCompile(
		`(?i)((?:proxy-)?authorization:?\s*)(?:(?:basic|bearer|token|digest|negotiate)\s+)?[^\s"'<>]+`,
	)
)

const schemelessTrimLeft = "([{=,;"
const schemelessTrimRight = ",;.)]}:"

// redactSchemelessUserinfoTokens redacts userinfo that appears without a "//"
// authority marker in free text (e.g. git stderr): "https:/u:pw@h",
// "user:pw@host", "user:pw@host:path", "TOKEN@host/path", userinfo containing
// '@', '/' or '+', and fully percent-encoded "u%3Apw%40host/x". Plain email addresses, "git@host:" prompts, "user@host:22" ports
// and "10:30@home" time-like text are deliberately left alone.
func redactSchemelessUserinfoTokens(s string) string {
	if !strings.Contains(s, "@") && lastIndexCaseInsensitive(s, "%40") < 0 {
		return s
	}
	return schemelessTokenSplitRe.ReplaceAllStringFunc(s, redactSchemelessToken)
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func redactSchemelessToken(tok string) string {
	if strings.Contains(tok, "://") {
		return tok
	}
	body := strings.TrimLeft(tok, schemelessTrimLeft)
	lead := tok[:len(tok)-len(body)]
	core := strings.TrimRight(body, schemelessTrimRight)
	trail := body[len(core):]
	if core == "" {
		return tok
	}

	// Fully percent-encoded userinfo: alice%3ATOKEN%40host/path.
	if !strings.Contains(core, "@") {
		if i := lastIndexCaseInsensitive(core, "%40"); i > 0 && i+3 < len(core) &&
			lastIndexCaseInsensitive(core[:i], "%3a") >= 0 {
			return lead + "[REDACTED]" + core[i:] + trail
		}
		return tok
	}

	at := strings.LastIndexByte(core, '@')
	user, rest := core[:at], core[at+1:]
	if rest == "" {
		return tok
	}
	prefix := schemelessPrefixRe.FindString(user)
	u := user[len(prefix):]
	if u == "" || strings.HasSuffix(u, "[REDACTED]") {
		return tok
	}
	hostEnd := strings.IndexAny(rest, "/:")
	host, tail := rest, ""
	if hostEnd >= 0 {
		host, tail = rest[:hostEnd], rest[hostEnd:]
	}
	if host == "" {
		return tok
	}

	if ci := strings.IndexByte(u, ':'); ci >= 0 {
		// user:password@host (with or without a path).
		pre := strings.ToLower(u[:ci])
		if allDigits(pre) || pre == "mailto" {
			return tok
		}
		return lead + prefix + "[REDACTED]@" + rest + trail
	}

	// TOKEN@host/path or TOKEN@host:path: needs a path (or an explicit scheme)
	// so bare emails survive; "git" is the conventional SSH user, not a secret.
	if strings.Contains(u, "/") {
		return tok
	}
	validTail := (strings.HasPrefix(tail, "/") && len(tail) > 1) ||
		(strings.HasPrefix(tail, ":") && len(tail) > 1 && !allDigits(strings.TrimRight(tail[1:], schemelessTrimRight)))
	if prefix == "" && (!validTail || u == "git") {
		return tok
	}
	return lead + prefix + "[REDACTED]@" + rest + trail
}

func isSchemeChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.'
}

func isValidSchemePrefix(s string) bool {
	if s == "" {
		return false
	}
	b0 := s[0]
	if !((b0 >= 'a' && b0 <= 'z') || (b0 >= 'A' && b0 <= 'Z')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !isSchemeChar(s[i]) {
			return false
		}
	}
	return true
}

func isSchemelessStartDelimiter(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '(', '[', '<', '=', ',', ';':
		return true
	default:
		return false
	}
}

// findNextURLStart locates the next scheme://... or scheme-less //... URL token
// starting at or after offset from. Returns (-1, 0) if none is found.
func findNextURLStart(s string, from int) (start, prefixLen int) {
	for i := from; i < len(s)-1; i++ {
		if s[i] == ':' && i+2 < len(s) && s[i+1] == '/' && s[i+2] == '/' {
			// Walk backwards over valid scheme characters.
			j := i
			for j > from && isSchemeChar(s[j-1]) {
				j--
			}
			if j < i && isValidSchemePrefix(s[j:i]) {
				return j, (i + 3) - j
			}
		}
		if s[i] == '/' && s[i+1] == '/' {
			// Skip if immediately preceded by ':' (handled as scheme://) or '/'.
			if i > 0 && (s[i-1] == ':' || s[i-1] == '/') {
				continue
			}
			// Must be at start of string or after a delimiter, and followed by
			// a non-slash authority character (not "///" or empty "//").
			if i > from && !isSchemelessStartDelimiter(s[i-1]) {
				continue
			}
			if i+2 >= len(s) || s[i+2] == '/' || isURLTokenBoundary(s[i+2]) {
				continue
			}
			return i, 2
		}
	}
	return -1, 0
}

func isURLTokenBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '"', '\'', '`', '<', '>':
		return true
	default:
		return false
	}
}

func findURLTokenEnd(s string, from int) int {
	i := from
	for i < len(s) && !isURLTokenBoundary(s[i]) {
		i++
	}
	return i
}

func isValidNumericPort(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(s)
	return err == nil && n >= 0 && n <= 65535
}

func asciiLowerByte(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func hasASCIIFoldPrefix(s string, offset int, lowerSub string) bool {
	if offset < 0 || offset+len(lowerSub) > len(s) {
		return false
	}
	for i := 0; i < len(lowerSub); i++ {
		if asciiLowerByte(s[offset+i]) != lowerSub[i] {
			return false
		}
	}
	return true
}

// lastIndexCaseInsensitive finds the last ASCII case-insensitive occurrence of
// ASCII pattern sub inside s, operating strictly on s's byte offsets so
// multi-byte Unicode characters whose strings.ToLower length differs can never
// skew indices or panic.
func lastIndexCaseInsensitive(s, sub string) int {
	if len(sub) == 0 || len(sub) > len(s) {
		return -1
	}
	lowerSub := strings.ToLower(sub)
	for i := len(s) - len(lowerSub); i >= 0; i-- {
		if hasASCIIFoldPrefix(s, i, lowerSub) {
			return i
		}
	}
	return -1
}

func looksLikeBareUsernameHost(host string) bool {
	h := strings.ToLower(host)
	return h != "" && h != "localhost" && !strings.Contains(h, ".")
}

func isValidHostWithPort(auth string) bool {
	if auth == "" {
		return false
	}
	if strings.HasPrefix(auth, "[") {
		closeIdx := strings.IndexByte(auth, ']')
		if closeIdx <= 1 {
			return false
		}
		rest := auth[closeIdx+1:]
		if rest == "" {
			return true
		}
		return strings.HasPrefix(rest, ":") && isValidNumericPort(rest[1:])
	}
	colon := strings.IndexByte(auth, ':')
	if colon < 0 {
		return false
	}
	host := auth[:colon]
	port := auth[colon+1:]
	return !looksLikeBareUsernameHost(host) && isValidNumericPort(port)
}

// redactSingleURL redacts embedded userinfo and token-like query params from a
// single URL string. When wholeInput is true (e.g. (*url.Error).URL), query
// values may span spaces/quotes up to '&', ';', or '#'.
func redactSingleURL(raw string, wholeInput bool, secrets ...string) string {
	if raw == "" {
		return ""
	}
	out := raw
	prefixEnd := -1
	if idx := strings.Index(raw, "://"); idx > 0 && isValidSchemePrefix(raw[:idx]) {
		prefixEnd = idx + 3
	} else if strings.HasPrefix(raw, "//") {
		prefixEnd = 2
	}
	if prefixEnd < 0 {
		if wholeInput {
			out = RedactURLCredentials(raw)
		} else {
			out = redactSecretQueryParams(raw, false)
		}
		return replaceLiteralSecrets(out, secrets...)
	}

	prefix := raw[:prefixEnd]
	body := raw[prefixEnd:]

	// Authority spans up to the first '/', '?', or '#'.
	authEnd := strings.IndexAny(body, "/?#")
	if authEnd < 0 {
		authEnd = len(body)
	}
	auth := body[:authEnd]
	// Redact token-like query params in tail FIRST so a secret query value
	// containing ":@" cannot trick userinfo stripping into swallowing the
	// query key and leaving the secret suffix behind.
	tail := redactSecretQueryParams(body[authEnd:], wholeInput)
	body = auth + tail

	lastAt := strings.LastIndexByte(auth, '@')
	lastPctAt := lastIndexCaseInsensitive(auth, "%40")
	authDelIdx, authDelLen, authDelMarker := -1, 0, ""
	if lastPctAt > lastAt {
		authDelIdx, authDelLen, authDelMarker = lastPctAt, 3, "%40"
	} else if lastAt >= 0 {
		authDelIdx, authDelLen, authDelMarker = lastAt, 1, "@"
	}

	bodyLastAt := strings.LastIndexByte(body, '@')
	bodyLastPctAt := lastIndexCaseInsensitive(body, "%40")
	bodyDelIdx, bodyDelLen, bodyDelMarker := -1, 0, ""
	if bodyLastPctAt > bodyLastAt {
		bodyDelIdx, bodyDelLen, bodyDelMarker = bodyLastPctAt, 3, "%40"
	} else if bodyLastAt >= 0 {
		bodyDelIdx, bodyDelLen, bodyDelMarker = bodyLastAt, 1, "@"
	}

	// If an '@' or '%40' appears AFTER the first '/', '?', or '#', check whether
	// it is an unsafe credential delimiter (e.g. passwords/usernames containing
	// '#', '?', '/', or '@' before '#': https://alice:sec#p2@host, http://@#:sec@host)
	// vs. a legitimate path email on a valid host (e.g. Nextcloud /files/alice@ex.com).
	if bodyDelIdx >= authEnd && strings.Contains(body[:bodyDelIdx], ":") {
		effectiveHost := auth
		if authDelIdx >= 0 {
			effectiveHost = auth[authDelIdx+authDelLen:]
		}
		tailBeforeDel := body[authEnd:bodyDelIdx]
		hostValid := effectiveHost != "" && (!strings.Contains(effectiveHost, ":") || isValidHostWithPort(effectiveHost))
		safePathAt := hostValid && len(tail) > 0 && tail[0] == '/' && !strings.Contains(tailBeforeDel, ":")
		if !safePathAt {
			out = prefix + "[REDACTED]" + bodyDelMarker + redactSecretQueryParams(body[bodyDelIdx+bodyDelLen:], wholeInput)
			return replaceLiteralSecrets(out, secrets...)
		}
	}

	if authDelIdx >= 0 {
		// Split authority at whichever of '@' or '%40' occurs LAST before '/', '?', '#'.
		// Handles passwords containing '@', ':', '%40', '%3A', invalid escapes,
		// control chars, bad ports, or IPv6 hosts.
		host := auth[authDelIdx+authDelLen:]
		out = prefix + "[REDACTED]" + authDelMarker + host + redactSecretQueryParams(tail, wholeInput)
		return replaceLiteralSecrets(out, secrets...)
	}

	// Non-numeric text after ':' in a non-IPv6 authority is not a valid port
	// (e.g. https://alice:secret/repo or truncated https://alice:secret).
	if !strings.HasPrefix(auth, "[") {
		if colon := strings.IndexByte(auth, ':'); colon >= 0 && !isValidNumericPort(auth[colon+1:]) {
			out = prefix + auth[:colon] + ":[REDACTED]" + redactSecretQueryParams(tail, wholeInput)
			return replaceLiteralSecrets(out, secrets...)
		}
	}
	out = prefix + auth + redactSecretQueryParams(tail, wholeInput)
	return replaceLiteralSecrets(out, secrets...)
}

func redactSecretQueryParams(s string, wholeInput bool) string {
	if s == "" {
		return ""
	}
	if wholeInput {
		s = singleURLSecretQueryRe.ReplaceAllString(s, "${1}[REDACTED]")
	} else {
		s = rawSecretQueryRe.ReplaceAllString(s, "${1}[REDACTED]")
	}
	return redactPercentEncodedSecretQueryParams(s, wholeInput)
}

// redactPercentEncodedSecretQueryParams scrubs percent-encoded secret query
// pairs such as %3Ftoken%3DSECRET or %26access_token%3DSECRET using pure ASCII
// byte folding directly on s's byte offsets (safe for arbitrary UTF-8/bytes).
func redactPercentEncodedSecretQueryParams(s string, wholeInput bool) string {
	if !strings.Contains(s, "%") || lastIndexCaseInsensitive(s, "%3d") < 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	i := 0
	for i < len(s) {
		// Look for encoded separator (%3f, %26, %3b) or raw separator (?, &, ;).
		sepLen := 0
		if s[i] == '?' || s[i] == '&' || s[i] == ';' {
			sepLen = 1
		} else if hasASCIIFoldPrefix(s, i, "%3f") || hasASCIIFoldPrefix(s, i, "%26") || hasASCIIFoldPrefix(s, i, "%3b") {
			sepLen = 3
		}
		if sepLen == 0 {
			out.WriteByte(s[i])
			i++
			continue
		}
		keyStart := i + sepLen
		// Find next "%3d" before any non-key byte.
		eqIdx := -1
		for j := keyStart; j < len(s); j++ {
			if hasASCIIFoldPrefix(s, j, "%3d") {
				eqIdx = j
				break
			}
			if !((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') ||
				(s[j] >= '0' && s[j] <= '9') || s[j] == '_' || s[j] == '-') {
				break
			}
		}
		if eqIdx <= keyStart || !isSecretQueryKey(s[keyStart:eqIdx]) {
			out.WriteString(s[i : i+sepLen])
			i += sepLen
			continue
		}
		valStart := eqIdx + 3
		valEnd := valStart
		for valEnd < len(s) {
			if s[valEnd] == '&' || s[valEnd] == '#' || s[valEnd] == ';' {
				break
			}
			if !wholeInput && isURLTokenBoundary(s[valEnd]) {
				break
			}
			if hasASCIIFoldPrefix(s, valEnd, "%26") || hasASCIIFoldPrefix(s, valEnd, "%23") || hasASCIIFoldPrefix(s, valEnd, "%3b") {
				break
			}
			valEnd++
		}
		out.WriteString(s[i:valStart])
		if valEnd > valStart {
			out.WriteString("[REDACTED]")
		}
		i = valEnd
	}
	return out.String()
}

// stripQueryAndFragment drops the whole query and fragment of a server-supplied
// URL (e.g. a redirect Location) so no token-like parameter outside the
// denylist can reach an error string.
func stripQueryAndFragment(u string) string {
	i := strings.IndexAny(u, "?#")
	if i < 0 {
		return u
	}
	suffix := ""
	if u[i] == '?' {
		suffix = "?[REDACTED]"
		if j := strings.IndexByte(u[i:], '#'); j >= 0 {
			suffix += "#[REDACTED]"
		}
	} else {
		suffix = "#[REDACTED]"
	}
	return u[:i] + suffix
}

func replaceLiteralSecrets(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" && strings.Contains(s, secret) {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}

func hasRawURLUserinfo(raw string) bool {
	prefixEnd := -1
	if idx := strings.Index(raw, "://"); idx > 0 && isValidSchemePrefix(raw[:idx]) {
		prefixEnd = idx + 3
	} else if strings.HasPrefix(raw, "//") {
		prefixEnd = 2
	}
	if prefixEnd < 0 {
		return false
	}
	body := raw[prefixEnd:]
	authEnd := strings.IndexAny(body, "/?#")
	if authEnd < 0 {
		authEnd = len(body)
	}
	auth := body[:authEnd]
	tail := body[authEnd:]

	if strings.Contains(auth, "@") || lastIndexCaseInsensitive(auth, "%40") >= 0 {
		return true
	}
	// Detect credentials where user or password contained raw '/', '?', or '#'
	// before '@' / '%40'.
	bodyLastAt := strings.LastIndexByte(body, '@')
	bodyLastPctAt := lastIndexCaseInsensitive(body, "%40")
	delIdx := bodyLastAt
	if bodyLastPctAt > delIdx {
		delIdx = bodyLastPctAt
	}
	if delIdx >= 0 && strings.Contains(body[:delIdx], ":") {
		tailBeforeDel := ""
		if delIdx > authEnd {
			tailBeforeDel = body[authEnd:delIdx]
		}
		safePathAt := isValidHostWithPort(auth) && len(tail) > 0 && tail[0] == '/' && !strings.Contains(tailBeforeDel, ":")
		if !safePathAt {
			return true
		}
	}
	return false
}

// classifyURLParseErr maps a net/url.Parse error to a fixed, static, input-free
// reason string so raw URL text or embedded credentials can never leak through
// url.Error or port/escape parse messages.
func classifyURLParseErr(err error) string {
	if err == nil {
		return ""
	}
	inner := err
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		inner = ue.Err
	}
	msg := strings.ToLower(inner.Error())
	switch {
	case strings.Contains(msg, "invalid control character"):
		return "invalid control character in URL"
	case strings.Contains(msg, "invalid port"):
		return "invalid port"
	case strings.Contains(msg, "invalid url escape"):
		return "invalid URL escape"
	case strings.Contains(msg, "missing protocol scheme"):
		return "missing protocol scheme"
	case strings.Contains(msg, "missing ']'"):
		return "invalid IPv6 host"
	case strings.Contains(msg, "first path segment"):
		return "invalid URL syntax"
	default:
		return "malformed URL"
	}
}

// ParseURLSafe parses raw without ever echoing the raw URL, embedded userinfo
// credentials, or input-slicing net/url error substrings in returned errors.
func ParseURLSafe(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: remote URL is required", ErrInvalidInput)
	}
	if hasRawURLUserinfo(trimmed) {
		return nil, fmt.Errorf("%w: remote URL must not embed credentials; store tokens via the secret store", ErrInvalidInput)
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid remote URL: %s", ErrInvalidInput, classifyURLParseErr(err))
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: remote URL must not embed credentials; store tokens via the secret store", ErrInvalidInput)
	}
	return u, nil
}

type sanitizedWrapError struct {
	msg   string
	cause error
}

func (e *sanitizedWrapError) Error() string { return e.msg }
func (e *sanitizedWrapError) Unwrap() error { return e.cause }

type sanitizedMultiError struct {
	msg    string
	causes []error
}

func (e *sanitizedMultiError) Error() string   { return e.msg }
func (e *sanitizedMultiError) Unwrap() []error { return e.causes }

// SanitizeError recursively replaces every *url.Error and redacts any embedded
// URL credentials, token-like query params, and explicit secrets across the
// entire error unwrap tree while preserving errors.Is matching for sentinels and wrapped
// causes. A typed leaf whose message needed redaction is replaced by an opaque
// wrapper that supports errors.Is only; errors.As cannot recover the original
// (unredacted) error from it. *url.Error and *HTTPStatusError are
// cloned structurally and stay matchable with errors.As.
func SanitizeError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}

	// Structurally replace *url.Error so no raw *url.Error survives anywhere in
	// the unwrap chain.
	if ue, ok := err.(*url.Error); ok {
		return &url.Error{
			Op:  ue.Op,
			URL: stripQueryAndFragment(redactSingleURL(ue.URL, true, secrets...)),
			Err: SanitizeError(ue.Err, secrets...),
		}
	}

	// Clone HTTPStatusError with redacted Message while preserving StatusCode / RetryAfter.
	if he, ok := err.(*HTTPStatusError); ok {
		redactedMsg := replaceLiteralSecrets(RedactURLCredentials(he.Message), secrets...)
		if redactedMsg == he.Message {
			return he
		}
		cloned := *he
		cloned.Message = redactedMsg
		return &cloned
	}

	orig := err.Error()

	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		rawCauses := multi.Unwrap()
		sanitizedCauses := make([]error, len(rawCauses))
		changed := false
		for i, c := range rawCauses {
			sanitizedCauses[i] = SanitizeError(c, secrets...)
			if sanitizedCauses[i] != c {
				changed = true
			}
		}
		msg := composeSanitizedMessage(orig, rawCauses, sanitizedCauses, secrets)
		if !changed && msg == orig {
			return err
		}
		return &sanitizedMultiError{msg: msg, causes: sanitizedCauses}
	}

	if inner := errors.Unwrap(err); inner != nil {
		sanitizedInner := SanitizeError(inner, secrets...)
		msg := composeSanitizedMessage(orig, []error{inner}, []error{sanitizedInner}, secrets)
		if sanitizedInner == inner && msg == orig {
			return err
		}
		return &sanitizedWrapError{msg: msg, cause: sanitizedInner}
	}

	redacted := replaceLiteralSecrets(RedactURLCredentials(orig), secrets...)
	if redacted == orig {
		return err
	}
	// The message changed: return a wrapper whose Error() is the redacted text
	// and whose Is still matches sentinels in the original. It deliberately has
	// no As/Unwrap so the unredacted original can never be recovered.
	return &sanitizedLeafError{msg: redacted, orig: err}
}

// composeSanitizedMessage builds a wrapper message from the already-sanitized
// child messages: each child's original text is replaced by its sanitized text
// and only the remaining wrapper text is redacted, exactly once, with the
// strong redactor. If a child text cannot be located the whole
// message is redacted instead.
func composeSanitizedMessage(orig string, raw, sanitized []error, secrets []string) string {
	rest := orig
	var out strings.Builder
	for i, c := range raw {
		ct := c.Error()
		idx := -1
		if ct != "" {
			idx = strings.Index(rest, ct)
		}
		if idx < 0 {
			return replaceLiteralSecrets(RedactURLCredentials(orig), secrets...)
		}
		out.WriteString(replaceLiteralSecrets(RedactURLCredentials(rest[:idx]), secrets...))
		out.WriteString(sanitized[i].Error())
		rest = rest[idx+len(ct):]
	}
	out.WriteString(replaceLiteralSecrets(RedactURLCredentials(rest), secrets...))
	return out.String()
}

type sanitizedLeafError struct {
	msg  string
	orig error
}

func (e *sanitizedLeafError) Error() string        { return e.msg }
func (e *sanitizedLeafError) Is(target error) bool { return errors.Is(e.orig, target) }
