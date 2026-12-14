package config

import "testing"

func TestGeminiPresetFromEnv(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-gem-key")
	t.Setenv("MEM_JUDGE_PROVIDER", "gemini")
	t.Setenv("MEM_EMBED_PROVIDER", "gemini")
	t.Setenv("MEM_JUDGE_URL", "")
	t.Setenv("MEM_JUDGE_MODEL", "")
	t.Setenv("MEM_EMBED_URL", "")
	t.Setenv("MEM_EMBED_MODEL", "")

	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Judge.BaseURL != GeminiOpenAIBaseURL || cfg.Judge.Model != "gemini-3.5-flash-lite" || cfg.Judge.APIKey != "test-gem-key" {
		t.Fatalf("unexpected gemini judge config: %+v", cfg.Judge)
	}
	if cfg.Judge.TeacherMod != "gemini-4-carbon" || cfg.Judge.TeacherKey != "test-gem-key" {
		t.Fatalf("unexpected gemini teacher config: %+v", cfg.Judge)
	}
	if cfg.Embedder.BaseURL != GeminiOpenAIBaseURL || cfg.Embedder.Model != "gemini-embedding-001" || cfg.Embedder.APIKey != "test-gem-key" {
		t.Fatalf("unexpected gemini embed config: %+v", cfg.Embedder)
	}
}
