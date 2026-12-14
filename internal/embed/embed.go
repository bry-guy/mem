package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/bry-guy/mem/internal/config"
	"github.com/bry-guy/mem/internal/store"
)

// Embedder is the minimal pluggable interface for prose-only turn embeddings.
// Any OpenAI-compatible server (llama-server --embeddings, Ollama, vLLM, OpenAI) works out of the box.
type Embedder interface {
	ModelID() string
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

func NewFromConfig(cfg config.EmbedderConfig) Embedder {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "gemini":
		base := strings.TrimRight(cfg.BaseURL, "/")
		if base == "" || strings.Contains(base, "127.0.0.1:8081") {
			base = config.GeminiOpenAIBaseURL
		}
		model := cfg.Model
		if model == "" || model == "nomic-embed-text" {
			model = "gemini-embedding-001"
		}
		return &OpenAIEmbedder{
			BaseURL: base,
			Model:   model,
			APIKey:  cfg.APIKey,
			Client:  &http.Client{Timeout: 60 * time.Second},
		}
	case "local-hash", "hash", "test", "mock":
		return NewLocalHashEmbedder(cfg.Model, 64)
	default:
		return &OpenAIEmbedder{
			BaseURL: strings.TrimRight(cfg.BaseURL, "/"),
			Model:   cfg.Model,
			APIKey:  cfg.APIKey,
			Client:  &http.Client{Timeout: 60 * time.Second},
		}
	}
}

// OpenAIEmbedder calls POST <BaseURL>/embeddings (llama.cpp llama-server, Ollama, OpenAI).
type OpenAIEmbedder struct {
	BaseURL string
	Model   string
	APIKey  string
	Client  *http.Client
}

func (e *OpenAIEmbedder) ModelID() string {
	if e.Model == "" {
		return "openai-embed"
	}
	return e.Model
}

func (e *OpenAIEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	payload := map[string]any{
		"model": e.ModelID(),
		"input": texts,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	url := e.BaseURL + "/embeddings"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if e.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.APIKey)
	}
	client := e.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("embed request %s: %w", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("embed HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode embed response: %w", err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("embed count mismatch: got %d want %d", len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = normalize(d.Embedding)
		}
	}
	return out, nil
}

// LocalHashEmbedder is a deterministic offline feature-hashing embedder for unit tests and dry runs.
type LocalHashEmbedder struct {
	model string
	dims  int
}

func NewLocalHashEmbedder(model string, dims int) *LocalHashEmbedder {
	if model == "" {
		model = "local-hash-64"
	}
	if dims <= 0 {
		dims = 64
	}
	return &LocalHashEmbedder{model: model, dims: dims}
}

func (e *LocalHashEmbedder) ModelID() string { return e.model }

func (e *LocalHashEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec := make([]float32, e.dims)
		tokens := strings.Fields(strings.ToLower(text))
		for _, tok := range tokens {
			tok = strings.Trim(tok, ".,!?:;\"'()[]{}`")
			if len(tok) < 2 {
				continue
			}
			addFeature(vec, tok, 1.0)
			// Character trigrams give partial lexical/morphological overlap for offline testing.
			if len(tok) >= 4 {
				for j := 0; j+3 <= len(tok); j++ {
					addFeature(vec, "3g:"+tok[j:j+3], 0.35)
				}
			}
		}
		out[i] = normalize(vec)
	}
	return out, nil
}

func addFeature(vec []float32, feat string, weight float32) {
	h := fnv.New32a()
	_, _ = h.Write([]byte(feat))
	sum := h.Sum32()
	idx := int(sum % uint32(len(vec)))
	sign := float32(1.0)
	if (sum>>31)&1 == 1 {
		sign = -1.0
	}
	vec[idx] += sign * weight
}

func normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	inv := float32(1.0 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

type IndexOptions struct {
	SessionID string
	SinceISO  string
	BatchSize int
}

type IndexResult struct {
	ModelID    string `json:"model_id"`
	Dims       int    `json:"dims"`
	CacheHits  int    `json:"cache_hits"`
	Computed   int    `json:"computed"`
	Indexed    int    `json:"indexed"`
	Skipped    int    `json:"skipped"`
}

// IndexTurns embeds prose-only turns using vec_cache first, then hydrates sqlite-vec turns_vec.
func IndexTurns(ctx context.Context, st *store.Store, emb Embedder, opts IndexOptions) (*IndexResult, error) {
	if opts.BatchSize <= 0 {
		opts.BatchSize = 32
	}
	modelID := emb.ModelID()

	q := `SELECT rowid, prose_text, prose_hash FROM turns WHERE prose_hash != ''`
	var args []any
	if opts.SessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, opts.SessionID)
	}
	if opts.SinceISO != "" {
		q += ` AND ts >= ?`
		args = append(args, opts.SinceISO)
	}
	rows, err := st.DB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type rowItem struct {
		rowid int64
		prose string
		hash  string
	}
	var items []rowItem
	for rows.Next() {
		var it rowItem
		if err := rows.Scan(&it.rowid, &it.prose, &it.hash); err != nil {
			return nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	res := &IndexResult{ModelID: modelID}
	type missItem struct {
		hash  string
		prose string
	}
	missSeen := make(map[string]bool)
	var misses []missItem
	vecs := make(map[string][]float32)

	for _, it := range items {
		if _, ok := vecs[it.hash]; ok {
			res.CacheHits++
			continue
		}
		v, ok, err := st.GetVecCache(it.hash, modelID)
		if err != nil {
			return nil, err
		}
		if ok && len(v) > 0 {
			vecs[it.hash] = v
			res.Dims = len(v)
			res.CacheHits++
		} else if !missSeen[it.hash] {
			missSeen[it.hash] = true
			misses = append(misses, missItem{hash: it.hash, prose: it.prose})
		}
	}

	for i := 0; i < len(misses); i += opts.BatchSize {
		end := min(i+opts.BatchSize, len(misses))
		batch := misses[i:end]
		texts := make([]string, len(batch))
		for j, b := range batch {
			texts[j] = b.prose
		}
		embs, err := emb.Embed(ctx, texts)
		if err != nil {
			return nil, err
		}
		for j, v := range embs {
			if len(v) == 0 {
				continue
			}
			res.Dims = len(v)
			if err := st.PutVecCache(batch[j].hash, modelID, v); err != nil {
				return nil, err
			}
			vecs[batch[j].hash] = v
			res.Computed++
		}
	}

	if res.Dims == 0 {
		return res, nil
	}
	if err := st.EnsureVecTable(modelID, res.Dims); err != nil {
		return nil, err
	}
	for _, it := range items {
		v, ok := vecs[it.hash]
		if !ok || len(v) != res.Dims {
			res.Skipped++
			continue
		}
		if err := st.UpsertTurnVec(it.rowid, v); err != nil {
			return nil, err
		}
		res.Indexed++
	}
	return res, nil
}
