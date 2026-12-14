package prose

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	reFencedCode = regexp.MustCompile("(?s)```.*?```")
	reIndented   = regexp.MustCompile(`(?m)^(?: {4}|\t).*$`)
	reDiffLine   = regexp.MustCompile(`(?m)^(?:diff --git|@@ |--- |\+\+\+ ).*$`)
	reMultiSpace = regexp.MustCompile(`\s+`)
)

// Strip removes fenced code blocks, indented code/stdout blocks, and diff headers,
// returning normalized prose suitable for prose-only embeddings (Checkpoint v4).
func Strip(raw string) string {
	s := reFencedCode.ReplaceAllString(raw, " ")
	s = reDiffLine.ReplaceAllString(s, " ")
	s = reIndented.ReplaceAllString(s, " ")
	s = strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
	return s
}

// Hash returns the SHA-256 hex digest of normalized prose, or "" if prose is empty.
func Hash(prose string) string {
	p := strings.TrimSpace(prose)
	if p == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(p))
	return hex.EncodeToString(sum[:])
}

// EstimateTokens provides a fast, deterministic token estimate (~4 chars/token).
func EstimateTokens(text string) int {
	n := len(strings.TrimSpace(text))
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}
