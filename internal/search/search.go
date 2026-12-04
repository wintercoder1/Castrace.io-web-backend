// Package search runs semantic search over transcripts: it turns the query into a vector with
// OpenAI's embeddings API and asks Qdrant for the nearest transcript chunks.
//
// The vectors are made by LocalDevScripts/casttrace_embed.py. Each model has its own Qdrant
// collection, reached through an alias named after the model (casttrace_small, casttrace_large), so a
// rebuild can be swapped in behind the alias without the API noticing. The query must be embedded
// with the same model and number of dimensions as the transcripts, which Models pins down.
package search

import (
	"bytes"
	"container/list"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Model is one searchable embedding model.
type Model struct {
	Name       string // the API's model parameter
	OpenAI     string // OpenAI model id
	Dims       int
	Collection string // Qdrant collection alias
}

// Models are the models clients can pick from; they must match casttrace_embed.py's MODELS.
var Models = map[string]Model{
	"small": {Name: "small", OpenAI: "text-embedding-3-small", Dims: 1536, Collection: "casttrace_small"},
	"large": {Name: "large", OpenAI: "text-embedding-3-large", Dims: 1536, Collection: "casttrace_large"},
}

// ModelNames lists the model parameter values, sorted.
func ModelNames() []string { return []string{"large", "small"} }

// Filter narrows a search. Zero values mean no restriction.
type Filter struct {
	Podcasts []string // podcast slugs (any of them)
	From, To string   // RFC 3339 UTC, inclusive; episodes without a date never match a date filter
	Speaker  string   // a speaker name exactly as stored (chunks where this person speaks)
}

// Hit is one transcript chunk, best first. Episode details here are the copy stored with the vector
// (as of the last embedding run); the API replaces them with the database's current ones.
type Hit struct {
	Score       float64
	Podcast     string // slug
	Show        string // PodcastData folder
	EpisodeKey  string // stable_key: the episode's permanent id
	Episode     int64  // number when embedded
	Title       string
	PublishedAt string
	Start, End  float64
	Speakers    []string
	Text        string
}

// Timing reports where a search spent its time.
type Timing struct {
	Embed, Search time.Duration
	Cached        bool // the query vector came from the cache (no OpenAI call)
}

// Errors the API maps to responses.
var (
	ErrIndexMissing = errors.New("search index not loaded")
	ErrBadRequest   = errors.New("bad search request")
)

// UpstreamError is a failure of OpenAI or Qdrant.
type UpstreamError struct {
	Service string // "openai" or "qdrant"
	Status  int    // HTTP status, 0 for network errors
	Detail  string
}

func (e *UpstreamError) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("%s: %s", e.Service, e.Detail)
	}
	return fmt.Sprintf("%s: HTTP %d: %s", e.Service, e.Status, e.Detail)
}

// Client searches. Create it with New.
type Client struct {
	openAIKey, openAIBase string
	qdrantURL, qdrantKey  string
	http                  *http.Client
	cache                 *vectorCache
}

// Config configures a Client.
type Config struct {
	OpenAIKey  string
	OpenAIBase string // default https://api.openai.com/v1 (tests point it elsewhere)
	QdrantURL  string // e.g. http://172.31.4.156:6333 (private address of the Qdrant instance)
	QdrantKey  string
	CacheSize  int // query vectors kept in memory (default 2000; repeated searches skip OpenAI)
	HTTP       *http.Client
}

// New returns a Client, or an error naming the missing setting.
func New(c Config) (*Client, error) {
	if c.OpenAIKey == "" {
		return nil, errors.New("search needs an OpenAI API key")
	}
	if c.QdrantURL == "" {
		return nil, errors.New("search needs the Qdrant URL")
	}
	if u, err := url.Parse(c.QdrantURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("bad Qdrant URL %q: want http://host:6333", c.QdrantURL)
	}
	if c.OpenAIBase == "" {
		c.OpenAIBase = "https://api.openai.com/v1"
	}
	if c.CacheSize == 0 {
		c.CacheSize = 2000
	}
	if c.HTTP == nil {
		c.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{openAIKey: c.OpenAIKey, openAIBase: strings.TrimRight(c.OpenAIBase, "/"),
		qdrantURL: strings.TrimRight(c.QdrantURL, "/"), qdrantKey: c.QdrantKey, http: c.HTTP,
		cache: newVectorCache(c.CacheSize)}, nil
}

// Search returns up to limit chunks nearest to query.
func (c *Client) Search(ctx context.Context, m Model, query string, f Filter, limit int) ([]Hit, Timing, error) {
	var t Timing
	start := time.Now()
	vec, cached, err := c.embed(ctx, m, query)
	t.Embed, t.Cached = time.Since(start), cached
	if err != nil {
		return nil, t, err
	}
	start = time.Now()
	hits, err := c.query(ctx, m, vec, f, limit)
	t.Search = time.Since(start)
	return hits, t, err
}

// --- OpenAI ---------------------------------------------------------------------------------------

func normalizeQuery(q string) string { return strings.Join(strings.Fields(q), " ") }

func (c *Client) embed(ctx context.Context, m Model, query string) ([]float32, bool, error) {
	key := m.OpenAI + "/" + fmt.Sprint(m.Dims) + "\x00" + normalizeQuery(query)
	if v, ok := c.cache.get(key); ok {
		return v, true, nil
	}
	body, _ := json.Marshal(map[string]any{"model": m.OpenAI, "input": []string{normalizeQuery(query)},
		"dimensions": m.Dims, "encoding_format": "base64"})
	var res struct {
		Data []struct {
			Embedding string `json:"embedding"`
		} `json:"data"`
	}
	err := c.post(ctx, "openai", c.openAIBase+"/embeddings", body,
		map[string]string{"Authorization": "Bearer " + c.openAIKey}, &res, 1)
	if err != nil {
		return nil, false, err
	}
	if len(res.Data) != 1 {
		return nil, false, &UpstreamError{Service: "openai", Detail: fmt.Sprintf("%d embeddings for 1 input", len(res.Data))}
	}
	vec, err := decodeVector(res.Data[0].Embedding, m.Dims)
	if err != nil {
		return nil, false, &UpstreamError{Service: "openai", Detail: err.Error()}
	}
	c.cache.put(key, vec)
	return vec, false, nil
}

// decodeVector reads OpenAI's base64 encoding: little-endian float32s.
func decodeVector(b64 string, dims int) ([]float32, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	if len(raw) != dims*4 {
		return nil, fmt.Errorf("embedding has %d dimensions, expected %d", len(raw)/4, dims)
	}
	v := make([]float32, dims)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return v, nil
}

// --- Qdrant ---------------------------------------------------------------------------------------

type cond map[string]any

// qdrantFilter builds Qdrant's filter JSON (nil when f restricts nothing).
func qdrantFilter(f Filter) map[string]any {
	var must []cond
	switch len(f.Podcasts) {
	case 0:
	case 1:
		must = append(must, cond{"key": "podcast", "match": cond{"value": f.Podcasts[0]}})
	default:
		must = append(must, cond{"key": "podcast", "match": cond{"any": f.Podcasts}})
	}
	if f.From != "" || f.To != "" {
		r := cond{}
		if f.From != "" {
			r["gte"] = f.From
		}
		if f.To != "" {
			r["lte"] = f.To
		}
		must = append(must, cond{"key": "published_at", "range": r})
	}
	if f.Speaker != "" {
		must = append(must, cond{"key": "speakers", "match": cond{"value": f.Speaker}})
	}
	if len(must) == 0 {
		return nil
	}
	return map[string]any{"must": must}
}

type payload struct {
	Show        string   `json:"show"`
	Podcast     string   `json:"podcast"`
	StableKey   string   `json:"stable_key"`
	Episode     int64    `json:"episode"`
	Title       string   `json:"title"`
	PublishedAt string   `json:"published_at"`
	Start       float64  `json:"start"`
	End         float64  `json:"end"`
	Speakers    []string `json:"speakers"`
	Text        string   `json:"text"`
}

func (c *Client) query(ctx context.Context, m Model, vec []float32, f Filter, limit int) ([]Hit, error) {
	req := map[string]any{"query": vec, "limit": limit, "with_payload": true,
		// The collection keeps 8-bit vectors in RAM: re-score the best candidates with the full ones.
		"params": map[string]any{"quantization": map[string]any{"rescore": true, "oversampling": 2.0}}}
	if flt := qdrantFilter(f); flt != nil {
		req["filter"] = flt
	}
	body, _ := json.Marshal(req)
	var res struct {
		Result struct {
			Points []struct {
				Score   float64 `json:"score"`
				Payload payload `json:"payload"`
			} `json:"points"`
		} `json:"result"`
	}
	h := map[string]string{}
	if c.qdrantKey != "" {
		h["api-key"] = c.qdrantKey
	}
	err := c.post(ctx, "qdrant", c.qdrantURL+"/collections/"+url.PathEscape(m.Collection)+"/points/query", body, h, &res, 0)
	var ue *UpstreamError
	if errors.As(err, &ue) && ue.Status == http.StatusNotFound {
		return nil, fmt.Errorf("%w: no Qdrant collection behind %s (run casttrace_embed.py load)", ErrIndexMissing, m.Collection)
	}
	if errors.As(err, &ue) && ue.Status == http.StatusBadRequest {
		return nil, fmt.Errorf("%w: %s", ErrBadRequest, ue.Detail)
	}
	if err != nil {
		return nil, err
	}
	hits := make([]Hit, 0, len(res.Result.Points))
	for _, p := range res.Result.Points {
		pl := p.Payload
		hits = append(hits, Hit{Score: p.Score, Podcast: pl.Podcast, Show: pl.Show, EpisodeKey: pl.StableKey,
			Episode: pl.Episode, Title: pl.Title, PublishedAt: pl.PublishedAt, Start: pl.Start, End: pl.End,
			Speakers: pl.Speakers, Text: pl.Text})
	}
	return hits, nil
}

// --- HTTP -----------------------------------------------------------------------------------------

// post sends JSON and decodes the JSON answer, retrying rate limits and server errors `retries` times.
func (c *Client) post(ctx context.Context, service, u string, body []byte, headers map[string]string, into any, retries int) error {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &UpstreamError{Service: service, Detail: err.Error()}
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return &UpstreamError{Service: service, Detail: err.Error()}
		}
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(data, into); err != nil {
				return &UpstreamError{Service: service, Detail: "bad JSON: " + err.Error()}
			}
			return nil
		}
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if retry && attempt < retries && !bytes.Contains(data, []byte("insufficient_quota")) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(300*(attempt+1)) * time.Millisecond):
			}
			continue
		}
		detail := strings.TrimSpace(string(data))
		if len(detail) > 300 {
			detail = detail[:300]
		}
		return &UpstreamError{Service: service, Status: resp.StatusCode, Detail: detail}
	}
}

// --- cache ----------------------------------------------------------------------------------------

// vectorCache is a small LRU of query vectors: the same search twice costs one OpenAI call.
type vectorCache struct {
	mu    sync.Mutex
	max   int
	order *list.List // front = most recent; values are *cacheEntry
	items map[string]*list.Element
}

type cacheEntry struct {
	key string
	vec []float32
}

func newVectorCache(max int) *vectorCache {
	return &vectorCache{max: max, order: list.New(), items: map[string]*list.Element{}}
}

func (c *vectorCache) get(key string) ([]float32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.MoveToFront(el)
		return el.Value.(*cacheEntry).vec, true
	}
	return nil, false
}

func (c *vectorCache) put(key string, vec []float32) {
	if c.max < 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value.(*cacheEntry).vec = vec
		c.order.MoveToFront(el)
		return
	}
	c.items[key] = c.order.PushFront(&cacheEntry{key, vec})
	for c.order.Len() > c.max {
		old := c.order.Back()
		c.order.Remove(old)
		delete(c.items, old.Value.(*cacheEntry).key)
	}
}
