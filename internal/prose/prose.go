package prose

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	reFencedCode = regexp.MustCompile("(?s)```.*?```")
	reIndented   = regexp.MustCompile(`(?m)^(?: {4}|\t).*$`)
	reDiffLine   = regexp.MustCompile(`(?m)^(?:diff --git|@@ |--- |\+\+\+ ).*$`)
	reMultiSpace = regexp.MustCompile(`\s+`)
	rePaste      = regexp.MustCompile(`(?s)<pasted_content[^>]*>(.*?)</pasted_content>`)
	rePasteTag   = regexp.MustCompile(`</?pasted_content[^>]*>`)
)

// ChunkBytes is the most prose one embedding covers; a longer turn gets several vectors.
const ChunkBytes = 4000

// Strip removes fenced code blocks, indented code/stdout blocks, and diff headers,
// returning normalized prose suitable for prose-only embeddings (Checkpoint v4).
func Strip(raw string) string {
	s := rePasteTag.ReplaceAllString(raw, " ")
	s = reFencedCode.ReplaceAllString(s, " ")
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

// Segment is a run of a turn's text that its author either typed or pasted in.
type Segment struct {
	Text   string
	Pasted bool
}

// Segments splits raw at the <pasted_content> tags Claude Code wraps around pasted text.
func Segments(raw string) []Segment {
	var out []Segment
	last := 0
	for _, m := range rePaste.FindAllStringSubmatchIndex(raw, -1) {
		if m[0] > last {
			out = append(out, Segment{Text: raw[last:m[0]]})
		}
		out = append(out, Segment{Text: raw[m[2]:m[3]], Pasted: true})
		last = m[1]
	}
	if last < len(raw) {
		out = append(out, Segment{Text: raw[last:]})
	}
	return out
}

// Chunks returns the prose of raw as embedding inputs: typed and pasted segments never share a chunk, and none is
// longer than ChunkBytes. A turn with no paste and less than ChunkBytes of prose gives one chunk equal to Strip(raw).
func Chunks(raw string) []string {
	var out []string
	for _, seg := range Segments(raw) {
		s := Strip(seg.Text)
		for len(s) > ChunkBytes {
			cut := strings.LastIndexByte(s[:ChunkBytes], ' ')
			if cut <= 0 {
				cut = ChunkBytes
				for cut > 0 && !utf8.RuneStart(s[cut]) {
					cut--
				}
			}
			out = append(out, strings.TrimSpace(s[:cut]))
			s = strings.TrimSpace(s[cut:])
		}
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// HeadTail shortens s to about maxLen bytes by keeping its start and its end, which is where a turn's request or
// conclusion usually sits.
func HeadTail(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	half := maxLen / 2
	return strings.ToValidUTF8(s[:half], "") + " … " + strings.ToValidUTF8(s[len(s)-half:], "")
}
