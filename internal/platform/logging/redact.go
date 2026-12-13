package logging

import (
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/signalridge/armari/internal/platform/device"
)

// RedactedPlaceholder replaces masked content or redacted secrets in log output.
const RedactedPlaceholder = "[REDACTED]"

type contentWrapper struct {
	val any
}

func (c contentWrapper) String() string {
	return RedactedPlaceholder
}

// Content marks a string attribute as sensitive user/paper content that is
// redacted whenever logging.include_content is false (M-A-25).
func Content(key, val string) slog.Attr {
	return slog.Any(key, contentWrapper{val: val})
}

// ContentAny marks an arbitrary attribute value as sensitive user/paper content
// that is redacted whenever logging.include_content is false (M-A-25).
func ContentAny(key string, val any) slog.Attr {
	return slog.Any(key, contentWrapper{val: val})
}

var (
	armariTokenRe    = buildArmariTokenRegexp(device.OpaqueTokenPrefixes)
	bearerOrBasicRe  = regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/=-]+`)
	cookieHeaderRe   = regexp.MustCompile(`(?i)\b((?:Set-)?Cookie\s*[:=]\s*)[^\r\n]+`)
	urlUserInfoRe    = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^\s/@]+@`)
	querySecretParam = regexp.MustCompile(`(?i)([?&](?:api_?key|access_token|refresh_token|id_token|client_secret|code_verifier|code|state|token|secret|password|auth)=)[^&\s#"']+`)
	knownAPIKeyRe    = regexp.MustCompile(`\b(?:sk-(?:ant-|proj-|svcacct-)?[A-Za-z0-9_-]{8,}|gh[oprsu]_[A-Za-z0-9]{10,}|github_pat_[A-Za-z0-9_]{10,}|hf_[A-Za-z0-9_-]{10,}|AIza[0-9A-Za-z_-]{16,}|xox[baprs]-[A-Za-z0-9-]+)\b`)

	urlQueryStringRe = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s?#"']+)\?[^\s"']+`)
	pathErrorRe      = regexp.MustCompile(`(?i)(\b(?:open|stat|lstat|read|write|remove|rename|mkdir|symlink|readlink|create|chmod|walk)\s+)(?:[A-Za-z]:[\\/]|\\\\|/)[^:\r\n]+?(:)`)
	winFSPathRe      = regexp.MustCompile(`(?:[A-Za-z]:\\|\\\\)[^\s"':;,)}\]]+`)
	unixFSPathRe     = regexp.MustCompile(`(^|[\s"'=(\[,:])(/(?:Users|home|var|tmp|private|Volumes|mnt|media|srv|opt|etc|root|Library|data|work)/[^\s"':;,)}\]]+|/(?:[^\s"'/]+/)*[^\s"'/:;,)}\]]+\.(?:pdf|bib|ris|csl|json|db|sqlite|log|txt|md))`)
)

func buildArmariTokenRegexp(prefixes []string) *regexp.Regexp {
	if len(prefixes) == 0 {
		return regexp.MustCompile(`a^`) // never matches
	}
	escaped := make([]string, 0, len(prefixes))
	for _, p := range prefixes {
		if p != "" {
			escaped = append(escaped, regexp.QuoteMeta(p))
		}
	}
	// Longest prefix first so overlapping prefixes match deterministically.
	sort.Slice(escaped, func(i, j int) bool {
		if len(escaped[i]) != len(escaped[j]) {
			return len(escaped[i]) > len(escaped[j])
		}
		return escaped[i] < escaped[j]
	})
	return regexp.MustCompile(`\b(?:` + strings.Join(escaped, "|") + `)[A-Za-z0-9_-]+\b`)
}

// RedactString permanently masks credentials, Armari opaque tokens, Bearer/Basic
// auth headers, cookies, API keys, OAuth query parameters, and URL userinfo
// inside s regardless of log level or include_content settings.
func RedactString(s string) string {
	if s == "" {
		return s
	}
	s = armariTokenRe.ReplaceAllString(s, RedactedPlaceholder)
	s = bearerOrBasicRe.ReplaceAllString(s, "${1} "+RedactedPlaceholder)
	s = cookieHeaderRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	s = urlUserInfoRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"@")
	s = querySecretParam.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	s = knownAPIKeyRe.ReplaceAllString(s, RedactedPlaceholder)
	return s
}

func sanitizeString(s string, includeContent bool) string {
	s = RedactString(s)
	if includeContent || s == "" {
		return s
	}
	s = urlQueryStringRe.ReplaceAllString(s, "${1}?"+RedactedPlaceholder)
	s = pathErrorRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder+"${2}")
	s = winFSPathRe.ReplaceAllString(s, RedactedPlaceholder)
	s = unixFSPathRe.ReplaceAllString(s, "${1}"+RedactedPlaceholder)
	return s
}

var exactSecretKeys = map[string]bool{
	"secret":             true,
	"token":              true,
	"pat":                true,
	"api_key":            true,
	"apikey":             true,
	"password":           true,
	"passwd":             true,
	"passphrase":         true,
	"authorization":      true,
	"auth":               true,
	"auth_header":        true,
	"auth_code":          true,
	"authorization_code": true,
	"oauth_code":         true,
	"code_verifier":      true,
	"bearer":             true,
	"cookie":             true,
	"set_cookie":         true,
	"set-cookie":         true,
	"x_api_key":          true,
	"x-api-key":          true,
	"credential":         true,
	"credentials":        true,
	"private_key":        true,
	"client_secret":      true,
	"access_token":       true,
	"refresh_token":      true,
	"id_token":           true,
	"session_token":      true,
}

var secretKeySuffixes = []string{
	"_secret",
	"_token",
	"_pat",
	"_api_key",
	"_apikey",
	"_password",
	"_passwd",
	"_passphrase",
	"_cookie",
	"_credential",
	"_private_key",
	"_verifier",
}

var exactContentKeys = map[string]bool{
	"query":           true,
	"queries":         true,
	"search_query":    true,
	"title":           true,
	"titles":          true,
	"paper_title":     true,
	"body":            true,
	"content":         true,
	"text":            true,
	"chunk":           true,
	"chunk_text":      true,
	"abstract":        true,
	"abstracts":       true,
	"quote":           true,
	"note":            true,
	"notes":           true,
	"annotation":      true,
	"annotations":     true,
	"comment":         true,
	"comments":        true,
	"snippet":         true,
	"snippets":        true,
	"fulltext":        true,
	"full_text":       true,
	"first_page_text": true,
	"prompt":          true,
	"user_prompt":     true,
	"response":        true,
	"path":            true,
	"paths":           true,
	"file_path":       true,
	"filepath":        true,
	"filename":        true,
	"filenames":       true,
	"file_name":       true,
	"local_path":      true,
	"attachment_path": true,
}

func isSecretKey(key string) bool {
	norm := normalizeAttrKey(key)
	if norm == "" {
		return false
	}
	if exactSecretKeys[norm] {
		return true
	}
	for _, suf := range secretKeySuffixes {
		if strings.HasSuffix(norm, suf) {
			return true
		}
	}
	return false
}

func isContentKey(key string) bool {
	norm := normalizeAttrKey(key)
	return exactContentKeys[norm]
}

func normalizeAttrKey(key string) string {
	norm := strings.ToLower(strings.TrimSpace(key))
	if idx := strings.LastIndexByte(norm, '.'); idx >= 0 {
		norm = norm[idx+1:]
	}
	return strings.ReplaceAll(norm, "-", "_")
}

func sanitizeAttr(a slog.Attr, includeContent bool) slog.Attr {
	if a.Key == "" && a.Value.Kind() == slog.KindAny && a.Value.Any() == nil {
		return a
	}

	if a.Value.Kind() == slog.KindGroup {
		if isSecretKey(a.Key) {
			return slog.String(a.Key, RedactedPlaceholder)
		}
		if !includeContent && isContentKey(a.Key) {
			return slog.String(a.Key, RedactedPlaceholder)
		}
		rawGroup := a.Value.Group()
		cleaned := make([]slog.Attr, 0, len(rawGroup))
		for _, sub := range rawGroup {
			cleaned = append(cleaned, sanitizeAttr(sub, includeContent))
		}
		return slog.GroupAttrs(a.Key, cleaned...)
	}

	if a.Value.Kind() == slog.KindLogValuer {
		if lv := a.Value.Any(); lv != nil && isNilReflectValue(reflect.ValueOf(lv)) {
			return slog.Any(a.Key, nil)
		}
		a.Value = a.Value.Resolve()
	}

	// Never redact numeric counts/durations (e.g. max_tokens, token_count) by key name.
	isNumericOrBool := a.Value.Kind() == slog.KindInt64 ||
		a.Value.Kind() == slog.KindUint64 ||
		a.Value.Kind() == slog.KindFloat64 ||
		a.Value.Kind() == slog.KindBool ||
		a.Value.Kind() == slog.KindDuration

	if !isNumericOrBool && isSecretKey(a.Key) {
		return slog.String(a.Key, RedactedPlaceholder)
	}

	if a.Value.Kind() == slog.KindAny {
		if cw, ok := a.Value.Any().(contentWrapper); ok {
			if !includeContent {
				return slog.String(a.Key, RedactedPlaceholder)
			}
			return sanitizeAttr(slog.Any(a.Key, cw.val), true)
		}
	}

	if !includeContent && isContentKey(a.Key) {
		return slog.String(a.Key, RedactedPlaceholder)
	}

	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, sanitizeString(a.Value.String(), includeContent))
	case slog.KindAny:
		return slog.Any(a.Key, sanitizeAnyValue(a.Value.Any(), includeContent, 0))
	}
	return a
}

const maxAnyDepth = 8

func isNilReflectValue(rv reflect.Value) bool {
	if !rv.IsValid() {
		return true
	}
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan:
		return rv.IsNil()
	default:
		return false
	}
}

func sanitizeAnyValue(val any, includeContent bool, depth int) (res any) {
	defer func() {
		if r := recover(); r != nil {
			res = RedactedPlaceholder
		}
	}()
	if val == nil {
		return nil
	}
	if depth > maxAnyDepth {
		return RedactedPlaceholder
	}
	rv := reflect.ValueOf(val)
	if isNilReflectValue(rv) {
		return nil
	}
	switch v := val.(type) {
	case string:
		return sanitizeString(v, includeContent)
	case error:
		return sanitizeString(v.Error(), includeContent)
	case time.Time, time.Duration:
		return v
	case fmt.Stringer:
		return sanitizeString(v.String(), includeContent)
	}

	switch rv.Kind() {
	case reflect.Pointer:
		if rv.IsNil() {
			return nil
		}
		return sanitizeAnyValue(rv.Elem().Interface(), includeContent, depth+1)
	case reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return sanitizeAnyValue(rv.Elem().Interface(), includeContent, depth+1)
	case reflect.Map:
		if rv.IsNil() {
			return nil
		}
		out := make(map[string]any, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			k := fmt.Sprint(iter.Key().Interface())
			elem := iter.Value()
			if !elem.IsValid() {
				out[k] = nil
				continue
			}
			ek := elem.Kind()
			isPrimitiveNumBool := ek >= reflect.Bool && ek <= reflect.Float64
			if !isPrimitiveNumBool && isSecretKey(k) {
				out[k] = RedactedPlaceholder
				continue
			}
			if !includeContent && isContentKey(k) {
				out[k] = RedactedPlaceholder
				continue
			}
			out[k] = sanitizeAnyValue(elem.Interface(), includeContent, depth+1)
		}
		return out
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil
		}
		n := rv.Len()
		out := make([]any, n)
		for i := 0; i < n; i++ {
			out[i] = sanitizeAnyValue(rv.Index(i).Interface(), includeContent, depth+1)
		}
		return out
	case reflect.Struct:
		rt := rv.Type()
		out := make(map[string]any, rt.NumField())
		for i := 0; i < rt.NumField(); i++ {
			sf := rt.Field(i)
			if !sf.IsExported() {
				continue
			}
			name := sf.Name
			if tag := sf.Tag.Get("json"); tag != "" {
				if head, _, _ := strings.Cut(tag, ","); head == "-" {
					continue
				} else if head != "" {
					name = head
				}
			}
			fv := rv.Field(i)
			fk := fv.Kind()
			isPrimitiveNumBool := fk >= reflect.Bool && fk <= reflect.Float64
			if !isPrimitiveNumBool && isSecretKey(name) {
				out[name] = RedactedPlaceholder
				continue
			}
			if !includeContent && isContentKey(name) {
				out[name] = RedactedPlaceholder
				continue
			}
			out[name] = sanitizeAnyValue(fv.Interface(), includeContent, depth+1)
		}
		return out
	default:
		return val
	}
}
