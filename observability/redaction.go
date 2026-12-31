// Package observability provides secret redaction, allowlisted structured trace
// fields, bounded-cardinality metrics, and safe span helpers matching
// agent_harnesses' observability contract.
package observability

import (
	"encoding/base64"
	"regexp"
	"strings"
	"unicode"
)

const redactedValue = "[REDACTED]"

// sensitiveComponents mirrors agent_harnesses observability/redaction.py _SENSITIVE_COMPONENTS.
var sensitiveComponents = [][]string{
	{"authorization", "header"},
	{"proxy", "authorization"},
	{"authorization"},
	{"api", "key"},
	{"access", "token"},
	{"refresh", "token"},
	{"client", "secret"},
	{"private", "key"},
	{"secret"},
	{"token"},
	{"password"},
	{"credential"},
	{"cookie"},
}

var sensitiveValuePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)^\s*(?:bearer|basic)\s+\S+`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`\b(?:ghs_|ghp_|ghu_|ghr_|github_pat_)[A-Za-z0-9_]+\b`),
	regexp.MustCompile(`(?i)(?:^|[\s,{;])(?:authorization|x[_-]?agent[_-]?token|session[_-]?token|api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|secret|password|credential|cookie)\s*[=:]`),
}

var (
	inlineAuthHeaderRe = regexp.MustCompile(`(?im)(authorization\s*:\s*)(?:bearer|basic)\s+\S+`)
	inlineSchemeTokRe  = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._+/=-]{8,}`)
	inlineGitHubTokRe  = regexp.MustCompile(`\b(?:ghs_|ghp_|ghu_|ghr_|github_pat_)[A-Za-z0-9_]+\b`)
	inlineAWSTokRe     = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)
	inlineBasicURLRe   = regexp.MustCompile(`(https?://)([^/\s:@]+):([^/\s@]+)@`)
)

// Redact recursively walks maps, slices, and strings, replacing sensitive keys
// and secret-like values with "[REDACTED]".
func Redact(v any) any {
	switch val := v.(type) {
	case nil:
		return nil
	case string:
		return RedactString(val)
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, inner := range val {
			if IsSensitiveKey(k) {
				out[k] = redactedValue
			} else {
				out[k] = Redact(inner)
			}
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(val))
		for k, inner := range val {
			if IsSensitiveKey(k) {
				out[k] = redactedValue
			} else {
				out[k] = RedactString(inner)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, inner := range val {
			out[i] = Redact(inner)
		}
		return out
	case []string:
		out := make([]string, len(val))
		for i, inner := range val {
			out[i] = RedactString(inner)
		}
		return out
	default:
		return val
	}
}

// RedactString replaces strings matching sensitive value patterns with "[REDACTED]".
func RedactString(s string) string {
	for _, pat := range sensitiveValuePatterns {
		if pat.MatchString(s) {
			return redactedValue
		}
	}
	return s
}

// RedactOutput scrubs exact secret values, their Basic-auth base64 encodings
// ("x-access-token:<secret>" and bare "<secret>"), Authorization headers,
// URL userinfo, AWS access keys, and GitHub credential tokens (ghs_, ghp_,
// ghu_, ghr_, github_pat_) in-place while preserving surrounding diagnostic text.
func RedactOutput(text string, secrets ...string) string {
	if text == "" {
		return ""
	}
	out := text
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		out = strings.ReplaceAll(out, sec, redactedValue)
		basicB64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + sec))
		out = strings.ReplaceAll(out, basicB64, redactedValue)
		rawB64 := base64.StdEncoding.EncodeToString([]byte(sec))
		out = strings.ReplaceAll(out, rawB64, redactedValue)
	}
	out = inlineAuthHeaderRe.ReplaceAllString(out, "${1}"+redactedValue)
	out = inlineSchemeTokRe.ReplaceAllString(out, "${1} "+redactedValue)
	out = inlineGitHubTokRe.ReplaceAllString(out, redactedValue)
	out = inlineAWSTokRe.ReplaceAllString(out, redactedValue)
	out = inlineBasicURLRe.ReplaceAllString(out, "${1}"+redactedValue+"@")
	return out
}

// TruncateRedacted applies RedactOutput and caps the resulting string at maxBytes
// UTF-8-safely (e.g. 2048 bytes for git stderr in events).
func TruncateRedacted(text string, maxBytes int, secrets ...string) string {
	redacted := RedactOutput(text, secrets...)
	if maxBytes <= 0 || len(redacted) <= maxBytes {
		return redacted
	}
	const suffix = "...[truncated]"
	if maxBytes <= len(suffix) {
		return redacted[:maxBytes]
	}
	cut := maxBytes - len(suffix)
	for cut > 0 && (redacted[cut]&0xC0) == 0x80 {
		cut--
	}
	return redacted[:cut] + suffix
}

// IsSensitiveKey reports whether key matches any sensitive token tuple after
// splitting camelCase and non-alphanumeric delimiters.
func IsSensitiveKey(key string) bool {
	tokens := tokenizeKey(key)
	if len(tokens) == 0 {
		return false
	}
	for _, comp := range sensitiveComponents {
		if containsSubslice(tokens, comp) {
			return true
		}
	}
	return false
}

func tokenizeKey(key string) []string {
	var tokens []string
	var cur strings.Builder
	runes := []rune(key)
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	for i, r := range runes {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && cur.Len() > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur.WriteRune(r)
	}
	flush()
	return tokens
}

func containsSubslice(haystack, needle []string) bool {
	if len(needle) == 0 || len(needle) > len(haystack) {
		return false
	}
	for i := 0; i <= len(haystack)-len(needle); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}
