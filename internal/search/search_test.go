package search

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func encodeVector(v []float32) string {
	b := make([]byte, 4*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(x))
	}
	return base64.StdEncoding.EncodeToString(b)
}

// fake is OpenAI's embeddings endpoint and Qdrant's query endpoint in one server.
type fake struct {
	mu          sync.Mutex
	openaiCalls []map[string]any
	qdrantCalls []map[string]any
	headers     []http.Header
	openaiFail  []int // statuses to answer with first, in order
	quota       bool
	qdrantCode  int
	points      []map[string]any
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	json.Unmarshal(body, &req)
	f.headers = append(f.headers, r.Header.Clone())
	switch {
	case r.URL.Path == "/v1/embeddings":
		if f.quota {
			w.WriteHeader(429)
			io.WriteString(w, `{"error":{"code":"insufficient_quota"}}`)
			return
		}
		if len(f.openaiFail) > 0 {
			code := f.openaiFail[0]
			f.openaiFail = f.openaiFail[1:]
			w.WriteHeader(code)
			io.WriteString(w, `{"error":{"message":"slow down"}}`)
			return
		}
		f.openaiCalls = append(f.openaiCalls, req)
		v := make([]float32, int(req["dimensions"].(float64)))
		v[0] = 1
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"index": 0, "embedding": encodeVector(v)}}})
	case strings.HasSuffix(r.URL.Path, "/points/query"):
		f.qdrantCalls = append(f.qdrantCalls, req)
		if f.qdrantCode != 0 {
			w.WriteHeader(f.qdrantCode)
			io.WriteString(w, `{"status":{"error":"Not found: Collection doesn't exist"}}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": f.points}, "status": "ok"})
	default:
		http.NotFound(w, r)
	}
}

func newClient(t *testing.T, f *fake) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := New(Config{OpenAIKey: "sk-test", OpenAIBase: srv.URL + "/v1", QdrantURL: srv.URL, QdrantKey: "qd-test"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDecodeVector(t *testing.T) {
	want := []float32{0.5, -1.25, 3e-7}
	got, err := decodeVector(encodeVector(want), 3)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := decodeVector(encodeVector(want), 4); err == nil {
		t.Fatal("wrong size accepted")
	}
}

func TestFilter(t *testing.T) {
	js := func(f Filter) string { b, _ := json.Marshal(qdrantFilter(f)); return string(b) }
	if qdrantFilter(Filter{}) != nil {
		t.Fatal("empty filter should be nil")
	}
	cases := map[string]Filter{
		`{"must":[{"key":"podcast","match":{"value":"all_in"}}]}`:                                                                                          {Podcasts: []string{"all_in"}},
		`{"must":[{"key":"podcast","match":{"any":["all_in","the_daily"]}}]}`:                                                                              {Podcasts: []string{"all_in", "the_daily"}},
		`{"must":[{"key":"published_at","range":{"gte":"2024-01-01T00:00:00Z"}}]}`:                                                                         {From: "2024-01-01T00:00:00Z"},
		`{"must":[{"key":"published_at","range":{"lte":"2024-12-31T23:59:59Z"}}]}`:                                                                         {To: "2024-12-31T23:59:59Z"},
		`{"must":[{"key":"speakers","match":{"value":"David Friedberg"}}]}`:                                                                                {Speaker: "David Friedberg"},
		`{"must":[{"key":"podcast","match":{"value":"a"}},{"key":"published_at","range":{"gte":"x","lte":"y"}},{"key":"speakers","match":{"value":"s"}}]}`: {Podcasts: []string{"a"}, From: "x", To: "y", Speaker: "s"},
	}
	for want, f := range cases {
		if got := js(f); got != want {
			t.Errorf("%+v:\n got %s\nwant %s", f, got, want)
		}
	}
}

func TestSearch(t *testing.T) {
	f := &fake{points: []map[string]any{
		{"id": "a", "score": 0.81, "payload": map[string]any{"show": "All_In", "podcast": "all_in", "stable_key": "k1",
			"episode": 12, "title": "T", "published_at": "2024-03-01T00:00:00Z", "start": 61.5, "end": 150.25,
			"speakers": []string{"David Friedberg"}, "text": "David Friedberg: fusion"}},
	}}
	c := newClient(t, f)
	hits, timing, err := c.Search(context.Background(), Models["large"], "  fusion   energy ", Filter{Podcasts: []string{"all_in"}}, 7)
	if err != nil {
		t.Fatal(err)
	}
	want := Hit{Score: 0.81, Podcast: "all_in", Show: "All_In", EpisodeKey: "k1", Episode: 12, Title: "T",
		PublishedAt: "2024-03-01T00:00:00Z", Start: 61.5, End: 150.25, Speakers: []string{"David Friedberg"}, Text: "David Friedberg: fusion"}
	if len(hits) != 1 || !reflect.DeepEqual(hits[0], want) {
		t.Fatalf("hits %+v", hits)
	}
	if timing.Cached {
		t.Error("first search can't be cached")
	}
	oa := f.openaiCalls[0]
	if oa["model"] != "text-embedding-3-large" || oa["dimensions"] != 1536.0 || oa["encoding_format"] != "base64" || fmt.Sprint(oa["input"]) != "[fusion energy]" {
		t.Errorf("openai request %v", oa)
	}
	if f.headers[0].Get("Authorization") != "Bearer sk-test" {
		t.Error("no OpenAI key sent")
	}
	q := f.qdrantCalls[0]
	if len(q["query"].([]any)) != 1536 || q["limit"] != 7.0 || q["with_payload"] != true {
		t.Errorf("qdrant request %v", q)
	}
	if q["params"].(map[string]any)["quantization"].(map[string]any)["rescore"] != true {
		t.Error("rescoring off")
	}
	if b, _ := json.Marshal(q["filter"]); string(b) != `{"must":[{"key":"podcast","match":{"value":"all_in"}}]}` {
		t.Errorf("filter %s", b)
	}
	if f.headers[1].Get("api-key") != "qd-test" {
		t.Error("no Qdrant key sent")
	}

	// the same text again (spacing aside) skips OpenAI; another model doesn't share the cache
	_, timing, err = c.Search(context.Background(), Models["large"], "fusion energy", Filter{}, 7)
	if err != nil || !timing.Cached || len(f.openaiCalls) != 1 {
		t.Fatalf("cache: cached=%v calls=%d err=%v", timing.Cached, len(f.openaiCalls), err)
	}
	if _, ok := f.qdrantCalls[1]["filter"]; ok {
		t.Error("an empty filter should not be sent")
	}
	c.Search(context.Background(), Models["small"], "fusion energy", Filter{}, 7)
	if len(f.openaiCalls) != 2 || f.openaiCalls[1]["model"] != "text-embedding-3-small" {
		t.Error("small should embed with its own model")
	}
}

func TestErrors(t *testing.T) {
	f := &fake{qdrantCode: 404}
	c := newClient(t, f)
	if _, _, err := c.Search(context.Background(), Models["small"], "x", Filter{}, 5); !errors.Is(err, ErrIndexMissing) {
		t.Fatalf("missing collection: %v", err)
	}

	f = &fake{openaiFail: []int{429}}
	c = newClient(t, f)
	if _, _, err := c.Search(context.Background(), Models["small"], "x", Filter{}, 5); err != nil {
		t.Fatalf("one rate limit should be retried: %v", err)
	}
	f = &fake{openaiFail: []int{503, 503}}
	c = newClient(t, f)
	_, _, err := c.Search(context.Background(), Models["small"], "x", Filter{}, 5)
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.Service != "openai" || ue.Status != 503 {
		t.Fatalf("two failures: %v", err)
	}
	f = &fake{quota: true, openaiFail: nil}
	c = newClient(t, f)
	_, _, err = c.Search(context.Background(), Models["small"], "x", Filter{}, 5)
	if !errors.As(err, &ue) || ue.Status != 429 || !strings.Contains(ue.Detail, "insufficient_quota") {
		t.Fatalf("quota: %v", err)
	}

	if _, err := New(Config{QdrantURL: "http://x"}); err == nil {
		t.Error("no OpenAI key accepted")
	}
	if _, err := New(Config{OpenAIKey: "k"}); err == nil {
		t.Error("no Qdrant URL accepted")
	}
	for _, u := range []string{"172.31.4.156:6333", "localhost:6333", "ftp://x"} {
		if _, err := New(Config{OpenAIKey: "k", QdrantURL: u}); err == nil {
			t.Errorf("bad URL %q accepted", u)
		}
	}
}

func TestCacheEvicts(t *testing.T) {
	c := newVectorCache(2)
	c.put("a", []float32{1})
	c.put("b", []float32{2})
	c.get("a")
	c.put("c", []float32{3})
	if _, ok := c.get("b"); ok {
		t.Error("least recently used entry kept")
	}
	if _, ok := c.get("a"); !ok {
		t.Error("recently used entry dropped")
	}
}
