package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds runtime settings loaded from config.json and environment variables.
type Config struct {
	HomeDir   string         `json:"home_dir,omitempty"`
	PiDir     string         `json:"pi_dir,omitempty"`
	ClaudeDir string         `json:"claude_dir,omitempty"`
	Judge     JudgeConfig    `json:"judge"`
	Embedder  EmbedderConfig `json:"embedder"`
	Radar     RadarConfig    `json:"radar"`
	Sync      SyncConfig     `json:"sync,omitzero"`
	// PrivateRepos can be searched and read only from inside the same repo, and are never uploaded to
	// Sync.DefaultBucket.
	PrivateRepos []string `json:"private_repos,omitempty"`
}

const (
	GeminiOpenAIBaseURL        = "https://generativelanguage.googleapis.com/v1beta/openai"
	GeminiDecisionsBaseURL     = "https://generativelanguage.googleapis.com/v1beta/decisions"
	OpenRouterDecisionsBaseURL = "https://openrouter.ai/api/alpha/decisions"
	DefaultJudgeThreshold      = 0.65
)

type JudgeConfig struct {
	Provider   string             `json:"provider"` // "openai" (llama.cpp/ollama/vLLM/OpenAI), "gemini", "jev", "heuristic"
	BaseURL    string             `json:"base_url"` // default: http://127.0.0.1:8080/v1 (llama-server)
	Model      string             `json:"model"`    // e.g. "gemini-2.5-flash" or "qwen3-4b"
	APIKey     string             `json:"api_key,omitempty"`
	Schema     string             `json:"schema,omitempty"`     // optional judgment schema pin (e.g. "2.0.0", "1.0.0", or exact schema_hash); empty = auto (prefer active, fallback latest)
	Threshold  float64            `json:"threshold,omitempty"`  // global read-time cutoff (default 0.65)
	Thresholds map[string]float64 `json:"thresholds,omitempty"` // optional per-question overrides
	TeacherURL string             `json:"teacher_url,omitempty"`
	TeacherMod string             `json:"teacher_model,omitempty"`
	TeacherKey string             `json:"teacher_api_key,omitempty"`
	// OpenRouterProvider is sent verbatim as the request's "provider" object, OpenRouter's provider routing
	// (https://openrouter.ai/docs/features/provider-routing), e.g. {"zdr": true, "data_collection": "deny"}.
	OpenRouterProvider json.RawMessage `json:"openrouter_provider,omitempty"`
}

// ThresholdFor returns the configured read-time probability threshold for a given judgment question ID:
// per-question override > global judge.threshold > DefaultJudgeThreshold (0.65).
func (c JudgeConfig) ThresholdFor(questionID string) float64 {
	if c.Thresholds != nil {
		if v, ok := c.Thresholds[questionID]; ok && v > 0 && v <= 1 {
			return v
		}
	}
	if c.Threshold > 0 && c.Threshold <= 1 {
		return c.Threshold
	}
	return DefaultJudgeThreshold
}

type EmbedderConfig struct {
	Provider string `json:"provider"` // "openai" (llama-server/ollama/OpenAI), "gemini", "local-hash"
	BaseURL  string `json:"base_url"` // default: http://127.0.0.1:8081/v1
	Model    string `json:"model"`    // e.g. "gemini-embedding-001", "gemini-embedding-2", "nomic-embed-text"
	APIKey   string `json:"api_key,omitempty"`
	// MaxInputBytes cuts each text to this many bytes before embedding, so a turn longer than the server's
	// context can't fail a whole run. A token is at least one byte, so 16000 fits a 16384-token context.
	MaxInputBytes int `json:"max_input_bytes,omitempty"`
}

type RadarConfig struct {
	Enabled   bool    `json:"enabled"`
	Threshold float64 `json:"threshold"`
	Limit     int     `json:"limit"`
	// EmbedTimeoutMS bounds the query embedding, which may be a remote call; past it radar uses word search alone.
	EmbedTimeoutMS int `json:"embed_timeout_ms,omitempty"`
	// MaxVecDistance optionally overrides the auto-calibrated L2 distance cutoff for vector matches (0 = auto).
	MaxVecDistance float64 `json:"max_vec_distance,omitempty"`
}

// SyncConfig turns on `mem sync`. Sync is off unless host, endpoint and at least one bucket are set.
type SyncConfig struct {
	Host     string `json:"host,omitempty"`     // this machine's name, the prefix it writes under (e.g. "mac")
	Endpoint string `json:"endpoint,omitempty"` // S3-compatible server URL
	Region   string `json:"region,omitempty"`
	// DefaultBucket gets every session whose repo is not in Repos, so an unlisted repo is never shared by accident.
	// When it is empty those sessions stay on this machine.
	DefaultBucket string            `json:"default_bucket,omitempty"`
	Repos         map[string]string `json:"repos,omitempty"` // repo name -> bucket; "" keeps the repo on this machine
	Pull          []string          `json:"pull,omitempty"`  // extra buckets to read only

	// CredentialsFile holds {"access_key_id": ..., "secret_access_key": ...}, so hooks work without a login shell's
	// environment. MEM_S3_ACCESS_KEY_ID and MEM_S3_SECRET_ACCESS_KEY win when both are set.
	CredentialsFile string `json:"credentials_file,omitempty"`
}

// Credentials returns the S3 access key and secret.
func (c SyncConfig) Credentials() (id, secret string, err error) {
	id, secret = os.Getenv("MEM_S3_ACCESS_KEY_ID"), os.Getenv("MEM_S3_SECRET_ACCESS_KEY")
	if id != "" && secret != "" {
		return id, secret, nil
	}
	if c.CredentialsFile == "" {
		return "", "", errors.New("sync has no credentials: set sync.credentials_file or MEM_S3_ACCESS_KEY_ID and MEM_S3_SECRET_ACCESS_KEY")
	}
	path := c.CredentialsFile
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", "", err
		}
		path = filepath.Join(home, rest)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("sync credentials: %w", err)
	}
	var f struct {
		ID     string `json:"access_key_id"`
		Secret string `json:"secret_access_key"`
	}
	if err := json.Unmarshal(b, &f); err != nil || f.ID == "" || f.Secret == "" {
		return "", "", fmt.Errorf("sync credentials: %s must hold access_key_id and secret_access_key", path)
	}
	return f.ID, f.Secret, nil
}

func (c SyncConfig) Enabled() bool {
	return c.Host != "" && c.Endpoint != "" && (c.DefaultBucket != "" || len(c.Repos) > 0 || len(c.Pull) > 0)
}

func DefaultHome() string {
	if v := os.Getenv("MEM_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".mem"
	}
	return filepath.Join(home, ".local", "share", "mem")
}

func Load(homeOverride string) (*Config, error) {
	home := homeOverride
	if home == "" {
		home = DefaultHome()
	}
	userHome, _ := os.UserHomeDir()

	cfg := &Config{
		HomeDir:   home,
		PiDir:     filepath.Join(userHome, ".pi", "agent", "sessions"),
		ClaudeDir: filepath.Join(userHome, ".claude", "projects"),
		Judge: JudgeConfig{
			Provider: "openai",
			BaseURL:  "http://127.0.0.1:8080/v1",
			Model:    "local-judge",
		},
		Embedder: EmbedderConfig{
			Provider:      "openai",
			BaseURL:       "http://127.0.0.1:8081/v1",
			Model:         "nomic-embed-text",
			MaxInputBytes: 16000,
		},
		Radar: RadarConfig{
			Enabled:   true,
			Threshold: 0.025,
			Limit:     5,

			EmbedTimeoutMS: 700,
		},
		Sync: SyncConfig{Region: "garage"},
	}

	cfgPath := filepath.Join(home, "config.json")
	if data, err := os.ReadFile(cfgPath); err == nil {
		if err := json.Unmarshal(data, cfg); err != nil {
			return nil, err
		}
		cfg.HomeDir = home
	}
	for _, r := range cfg.PrivateRepos {
		if _, listed := cfg.Sync.Repos[r]; !listed {
			if cfg.Sync.Repos == nil {
				cfg.Sync.Repos = map[string]string{}
			}
			cfg.Sync.Repos[r] = ""
		}
	}

	applyEnv(cfg)
	return cfg, nil
}

func applyEnv(cfg *Config) {
	if v := os.Getenv("MEM_PI_DIR"); v != "" {
		cfg.PiDir = v
	}
	if v := os.Getenv("MEM_CLAUDE_DIR"); v != "" {
		cfg.ClaudeDir = v
	}
	if v := os.Getenv("MEM_JUDGE_PROVIDER"); v != "" {
		cfg.Judge.Provider = v
	}
	if v := os.Getenv("MEM_JUDGE_URL"); v != "" {
		cfg.Judge.BaseURL = v
	}
	if v := os.Getenv("MEM_JUDGE_MODEL"); v != "" {
		cfg.Judge.Model = v
	}
	if v := os.Getenv("MEM_JUDGE_SCHEMA"); v != "" {
		cfg.Judge.Schema = v
	}
	if v := os.Getenv("MEM_JUDGE_THRESHOLD"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f <= 1 {
			cfg.Judge.Threshold = f
		}
	}
	toOpenRouter := cfg.Judge.BaseURL == "http://127.0.0.1:8080/v1" || strings.Contains(cfg.Judge.BaseURL, "openrouter.ai")
	if v := os.Getenv("MEM_JUDGE_API_KEY"); v != "" {
		cfg.Judge.APIKey = v
	} else {
		switch cfg.Judge.Provider {
		case "jev":
			if k := os.Getenv("OPENROUTER_API_KEY"); k != "" && toOpenRouter {
				cfg.Judge.APIKey = k
			} else if k := os.Getenv("JEV_API_KEY"); k != "" {
				cfg.Judge.APIKey = k
			}
		case "openrouter-decisions", "decisions", "systemone", "mammoth":
			if k := os.Getenv("OPENROUTER_API_KEY"); k != "" && toOpenRouter {
				cfg.Judge.APIKey = k
			}
		case "gemini", "gemini-decisions", "gemini-decision":
			if k := os.Getenv("GEMINI_API_KEY"); k != "" {
				cfg.Judge.APIKey = k
			}
		}
	}
	switch cfg.Judge.Provider {
	case "gemini":
		if os.Getenv("MEM_JUDGE_URL") == "" && cfg.Judge.BaseURL == "http://127.0.0.1:8080/v1" {
			cfg.Judge.BaseURL = GeminiOpenAIBaseURL
		}
		if os.Getenv("MEM_JUDGE_MODEL") == "" && cfg.Judge.Model == "local-judge" {
			cfg.Judge.Model = "gemini-3.5-flash-lite"
		}
	case "gemini-decisions", "gemini-decision":
		if os.Getenv("MEM_JUDGE_URL") == "" && cfg.Judge.BaseURL == "http://127.0.0.1:8080/v1" {
			cfg.Judge.BaseURL = GeminiDecisionsBaseURL
		}
		if os.Getenv("MEM_JUDGE_MODEL") == "" && cfg.Judge.Model == "local-judge" {
			cfg.Judge.Model = "gemini-decision-2"
		}
	case "openrouter-decisions", "decisions", "systemone", "mammoth":
		if os.Getenv("MEM_JUDGE_URL") == "" && cfg.Judge.BaseURL == "http://127.0.0.1:8080/v1" {
			cfg.Judge.BaseURL = OpenRouterDecisionsBaseURL
		}
		if os.Getenv("MEM_JUDGE_MODEL") == "" && cfg.Judge.Model == "local-judge" {
			cfg.Judge.Model = "baseten/mammoth-1"
		}
	case "jev":
		if os.Getenv("MEM_JUDGE_URL") == "" && cfg.Judge.BaseURL == "http://127.0.0.1:8080/v1" {
			cfg.Judge.BaseURL = OpenRouterDecisionsBaseURL
		}
		if os.Getenv("MEM_JUDGE_MODEL") == "" && cfg.Judge.Model == "local-judge" {
			cfg.Judge.Model = "typesafe/jev-1.14"
		}
	}
	if v := os.Getenv("MEM_TEACHER_URL"); v != "" {
		cfg.Judge.TeacherURL = v
	}
	if v := os.Getenv("MEM_TEACHER_MODEL"); v != "" {
		cfg.Judge.TeacherMod = v
	}
	if v := os.Getenv("MEM_TEACHER_API_KEY"); v != "" {
		cfg.Judge.TeacherKey = v
	}
	if os.Getenv("MEM_TEACHER_PROVIDER") == "gemini" || (cfg.Judge.TeacherURL == "" && cfg.Judge.Provider == "gemini" && os.Getenv("GEMINI_API_KEY") != "") {
		if cfg.Judge.TeacherURL == "" {
			cfg.Judge.TeacherURL = GeminiOpenAIBaseURL
		}
		if cfg.Judge.TeacherMod == "" {
			cfg.Judge.TeacherMod = "gemini-4-carbon"
		}
		if cfg.Judge.TeacherKey == "" {
			cfg.Judge.TeacherKey = os.Getenv("GEMINI_API_KEY")
		}
	}
	if v := os.Getenv("MEM_EMBED_PROVIDER"); v != "" {
		cfg.Embedder.Provider = v
	}
	if v := os.Getenv("MEM_EMBED_URL"); v != "" {
		cfg.Embedder.BaseURL = v
	}
	if v := os.Getenv("MEM_EMBED_MODEL"); v != "" {
		cfg.Embedder.Model = v
	}
	if v := os.Getenv("MEM_EMBED_API_KEY"); v != "" {
		cfg.Embedder.APIKey = v
	} else if cfg.Embedder.Provider == "gemini" && cfg.Embedder.APIKey == "" {
		if k := os.Getenv("GEMINI_API_KEY"); k != "" {
			cfg.Embedder.APIKey = k
		}
	}
	if cfg.Embedder.Provider == "gemini" {
		if os.Getenv("MEM_EMBED_URL") == "" && cfg.Embedder.BaseURL == "http://127.0.0.1:8081/v1" {
			cfg.Embedder.BaseURL = GeminiOpenAIBaseURL
		}
		if os.Getenv("MEM_EMBED_MODEL") == "" && cfg.Embedder.Model == "nomic-embed-text" {
			cfg.Embedder.Model = "gemini-embedding-001"
		}
	}
	if v := os.Getenv("MEM_RADAR"); v == "1" || v == "true" {
		cfg.Radar.Enabled = true
	} else if v == "0" || v == "false" {
		cfg.Radar.Enabled = false
	}
	if v := os.Getenv("MEM_RADAR_THRESHOLD"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			cfg.Radar.Threshold = f
		}
	}
	if v := os.Getenv("MEM_RADAR_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.Radar.Limit = n
		}
	}
}

func (c *Config) DBPath() string           { return filepath.Join(c.HomeDir, "mem.db") }
func (c *Config) JudgmentsLogPath() string { return filepath.Join(c.HomeDir, "judgments.jsonl") }
func (c *Config) ManifestsLogPath() string { return filepath.Join(c.HomeDir, "manifests.jsonl") }
func (c *Config) EvalDir() string          { return filepath.Join(c.HomeDir, "eval") }
func (c *Config) GoldenTurnsPath() string  { return filepath.Join(c.EvalDir(), "golden_turns.jsonl") }
func (c *Config) GoldenQueriesPath() string {
	return filepath.Join(c.EvalDir(), "golden_queries.jsonl")
}
func (c *Config) EvalRunsPath() string {
	return filepath.Join(c.EvalDir(), "eval_runs.jsonl")
}
