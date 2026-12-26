package memsync

import (
	"regexp"

	"github.com/bry-guy/mem/internal/store"
)

const redacted = "[redacted]"

// secretPatterns match credentials by their well-known shape. Group 1, when present, is kept in front of the marker.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`),
	regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})`),
	regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{30,}`),
	regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\bops_[A-Za-z0-9_-]{40,}`),
	regexp.MustCompile(`\btskey-[A-Za-z0-9-]{10,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`),
	regexp.MustCompile(`([a-z][a-z0-9+.-]*://[^\s:/@]+:)[^\s:/@$<{]{6,}(?:@)`),
	regexp.MustCompile(`(?i)((?:password|passwd|secret|token|api[_-]?key|access[_-]?key)["']?\s*[=:]\s*["']?)[A-Za-z0-9+/_-]{24,}={0,2}`),
	regexp.MustCompile(`(?i)(authorization:\s*(?:bearer|basic)\s+)[A-Za-z0-9+/._=-]{16,}`),
}

// Redact replaces credentials in s and reports how many it found.
func Redact(s string) (string, int) {
	n := 0
	for _, re := range secretPatterns {
		s = re.ReplaceAllStringFunc(s, func(m string) string {
			n++
			if sub := re.FindStringSubmatch(m); len(sub) > 1 {
				return sub[1] + redacted
			}
			return redacted
		})
	}
	return s, n
}

func redactTurn(t *store.Turn) int {
	var n, c int
	t.Text, n = Redact(t.Text)
	t.ProseText, _ = Redact(t.ProseText)
	for i := range t.Tools {
		t.Tools[i].Summary, c = Redact(t.Tools[i].Summary)
		n += c
	}
	return n
}
