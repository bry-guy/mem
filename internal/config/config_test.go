package config

import (
	"os"
	"path/filepath"
	"testing"
)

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

func TestOpenRouterKeyOnlyGoesToOpenRouter(t *testing.T) {
	t.Setenv("OPENROUTER_API_KEY", "or-key")
	t.Setenv("MEM_JUDGE_PROVIDER", "decisions")
	t.Setenv("MEM_JUDGE_API_KEY", "")
	t.Setenv("MEM_JUDGE_MODEL", "")

	t.Setenv("MEM_JUDGE_URL", "")
	cfg, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Judge.BaseURL != OpenRouterDecisionsBaseURL || cfg.Judge.APIKey != "or-key" {
		t.Fatalf("default decisions judge should use OpenRouter with its key: %+v", cfg.Judge)
	}

	t.Setenv("MEM_JUDGE_URL", "http://127.0.0.1:8082/v1/systemone")
	cfg, err = Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Judge.APIKey != "" {
		t.Fatalf("OpenRouter key sent to a self-hosted judge: %+v", cfg.Judge)
	}
}

func TestJudgeThresholdsGlobalAndPerQuestion(t *testing.T) {
	home := t.TempDir()
	raw := `{"judge":{"threshold":0.70,"thresholds":{"flags_risk":0.82,"needs_input":0.55}}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Judge.ThresholdFor("commits_decision"); got != 0.70 {
		t.Fatalf("expected global threshold 0.70, got %v", got)
	}
	if got := cfg.Judge.ThresholdFor("flags_risk"); got != 0.82 {
		t.Fatalf("expected per-question threshold 0.82, got %v", got)
	}
	if got := cfg.Judge.ThresholdFor("needs_input"); got != 0.55 {
		t.Fatalf("expected per-question threshold 0.55, got %v", got)
	}
	if got := (JudgeConfig{}).ThresholdFor("commits_decision"); got != DefaultJudgeThreshold {
		t.Fatalf("expected default threshold %v, got %v", DefaultJudgeThreshold, got)
	}

	t.Setenv("MEM_JUDGE_SCHEMA", "1.0.0")
	cfg, err = Load(home)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Judge.Schema != "1.0.0" {
		t.Fatalf("expected MEM_JUDGE_SCHEMA=1.0.0, got %q", cfg.Judge.Schema)
	}
}

func TestSyncCredentials(t *testing.T) {
	t.Setenv("MEM_S3_ACCESS_KEY_ID", "")
	t.Setenv("MEM_S3_SECRET_ACCESS_KEY", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, "s3.json"), []byte(`{"access_key_id":"GK1","secret_access_key":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, secret, err := (SyncConfig{CredentialsFile: "~/s3.json"}).Credentials(); err != nil || id != "GK1" || secret != "s" {
		t.Fatalf("from file: %q %q %v", id, secret, err)
	}
	if _, _, err := (SyncConfig{}).Credentials(); err == nil {
		t.Fatal("no credentials was not an error")
	}
	t.Setenv("MEM_S3_ACCESS_KEY_ID", "GK2")
	t.Setenv("MEM_S3_SECRET_ACCESS_KEY", "s2")
	if id, _, _ := (SyncConfig{CredentialsFile: "~/s3.json"}).Credentials(); id != "GK2" {
		t.Fatalf("environment did not win: %q", id)
	}
}
