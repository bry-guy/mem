package prose

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStripAndHash(t *testing.T) {
	raw := "We decided to use SQLite WAL.\n```go\nfunc main() { fmt.Println(\"ignore\") }\n```\n    indented stdout noise\nKeep vec_cache persistent."
	got := Strip(raw)
	want := "We decided to use SQLite WAL. Keep vec_cache persistent."
	if got != want {
		t.Fatalf("Strip() = %q, want %q", got, want)
	}
	if Hash(got) == "" || Hash(got) != Hash("  "+want+"  ") {
		t.Fatalf("Hash not deterministic")
	}
	if Hash("") != "" {
		t.Fatalf("empty prose must return empty hash")
	}
}

func TestChunksSeparatePastesAndCapLength(t *testing.T) {
	short := "Keep vec_cache persistent."
	if got := Chunks(short); len(got) != 1 || got[0] != Strip(short) {
		t.Fatalf("short turn must be one chunk equal to Strip: %q", got)
	}

	paste := strings.Repeat("word ", 2000) // 9,999 bytes of prose
	raw := `<pasted_content id="a">` + paste + "</pasted_content>\nwhy does this fail?"
	segs := Segments(raw)
	if len(segs) != 2 || !segs[0].Pasted || segs[1].Pasted {
		t.Fatalf("Segments = %+v", segs)
	}
	got := Chunks(raw)
	if len(got) != 4 || got[3] != "why does this fail?" {
		t.Fatalf("expected 3 paste chunks then the typed question, got %d: last %q", len(got), got[len(got)-1])
	}
	for _, c := range got {
		if c == "" || len(c) > ChunkBytes {
			t.Fatalf("chunk of %d bytes", len(c))
		}
	}
	if strings.Contains(Strip(raw), "pasted_content") {
		t.Fatalf("Strip kept the paste tag")
	}

	if got := HeadTail("abcdef", 4); got != "ab … ef" {
		t.Fatalf("HeadTail = %q", got)
	}
	if got := HeadTail("ééééé", 5); !utf8.ValidString(got) {
		t.Fatalf("HeadTail split a rune: %q", got)
	}
}
