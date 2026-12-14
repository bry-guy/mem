package prose

import "testing"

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
