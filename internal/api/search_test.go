package api

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"casttrace.io/api/internal/search"
)

// fakeSearch stands in for OpenAI (/v1/embeddings) and Qdrant (/collections/.../points/query).
type fakeSearch struct {
	mu         sync.Mutex
	queries    []map[string]any // Qdrant request bodies
	paths      []string
	points     []map[string]any
	qdrantCode int
}

func (f *fakeSearch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var req map[string]any
	b, _ := io.ReadAll(r.Body)
	json.Unmarshal(b, &req)
	if r.URL.Path == "/v1/embeddings" {
		raw := make([]byte, 4*int(req["dimensions"].(float64)))
		json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"embedding": base64.StdEncoding.EncodeToString(raw)}}})
		return
	}
	f.paths = append(f.paths, r.URL.Path)
	f.queries = append(f.queries, req)
	if f.qdrantCode != 0 {
		w.WriteHeader(f.qdrantCode)
		return
	}
	limit := int(req["limit"].(float64))
	pts := f.points
	if len(pts) > limit {
		pts = pts[:limit]
	}
	json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": pts}})
}

func point(score float64, podcast, key string, number int, title string, start float64, speakers ...string) map[string]any {
	return map[string]any{"id": key, "score": score, "payload": map[string]any{
		"show": "Demo_Show", "podcast": podcast, "stable_key": key, "episode": number, "title": title,
		"published_at": "2020-01-01T00:00:00Z", "start": start, "end": start + 90, "speakers": speakers,
		"text": "Host: something said around " + title}}
}

func setupSearch(t *testing.T, f *fakeSearch) *env {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := search.New(search.Config{OpenAIKey: "sk", OpenAIBase: srv.URL + "/v1", QdrantURL: srv.URL, QdrantKey: "qk"})
	if err != nil {
		t.Fatal(err)
	}
	return setup(t, func(s *Server) { s.Search = c })
}

type searchPage struct {
	Query   string
	Model   string
	Group   string
	Filters struct {
		Podcasts []string
		From, To string
		Speaker  string
	}
	Results []struct {
		Score   float64
		Podcast podcastRef
		Episode struct {
			ID          string
			Number      int64
			Title       string
			PublishedAt string `json:"published_at"`
			AudioURL    string `json:"audio_url"`
		}
		Start, End float64
		Speakers   []string
		Text       string
	}
	TimingMS struct{ Embed, Search, Total int64 } `json:"timing_ms"`
}

func TestSearchResults(t *testing.T) {
	f := &fakeSearch{points: []map[string]any{
		point(0.9, "demo_show", "demo-key-1", 99, "old title in the index", 61, "Host", "Guest"),
		point(0.8, "demo_show", "not-ingested-yet", 7, "only in the index", 10),
		point(0.7, "demo_show", "demo-key-1", 99, "old title in the index", 300),
	}}
	e := setupSearch(t, f)
	var p searchPage
	e.json("/v1/search?q=+fusion++energy+&model=large&podcast=demo_show&from=2026-11-01&to=2026-11-30T12:00:00-05:00&speaker=Host&limit=5", 200, &p)
	if p.Query != "fusion  energy" || p.Model != "large" || p.Group != "chunk" {
		t.Errorf("echo: %+v", p)
	}
	if p.Filters.From != "2026-11-01T00:00:00Z" || p.Filters.To != "2026-11-30T17:00:00Z" || p.Filters.Speaker != "Host" ||
		len(p.Filters.Podcasts) != 1 {
		t.Errorf("filters: %+v", p.Filters)
	}
	if len(p.Results) != 3 {
		t.Fatalf("results: %+v", p.Results)
	}
	r0 := p.Results[0]
	// episode details come from the database, not the copy in the index
	if r0.Episode.ID != "demo-key-1" || r0.Episode.Number != 1 || r0.Episode.Title != "Newest episode" ||
		r0.Episode.AudioURL != "https://example.com/1.mp3" || r0.Episode.PublishedAt != "2026-11-20T10:00:00Z" {
		t.Errorf("enriched episode: %+v", r0.Episode)
	}
	if r0.Podcast.Slug != "demo_show" || r0.Podcast.Title != "Demo Show" || r0.Score != 0.9 || r0.Start != 61 ||
		strings.Join(r0.Speakers, ",") != "Host,Guest" || !strings.HasPrefix(r0.Text, "Host: ") {
		t.Errorf("result: %+v", r0)
	}
	// an episode the database doesn't have yet falls back to the index's copy
	if r1 := p.Results[1]; r1.Episode.ID != "not-ingested-yet" || r1.Episode.Number != 7 || r1.Episode.Title != "only in the index" ||
		r1.Podcast.Title != "Demo Show" || len(r1.Speakers) != 0 {
		t.Errorf("fallback: %+v", r1)
	}
	if f.paths[0] != "/collections/casttrace_large/points/query" {
		t.Errorf("collection: %s", f.paths[0])
	}
	flt, _ := json.Marshal(f.queries[0]["filter"])
	want := `{"must":[{"key":"podcast","match":{"value":"demo_show"}},{"key":"published_at","range":{"gte":"2026-11-01T00:00:00Z","lte":"2026-11-30T17:00:00Z"}},{"key":"speakers","match":{"value":"Host"}}]}`
	if string(flt) != want {
		t.Errorf("filter\n got %s\nwant %s", flt, want)
	}

	// one result per episode: asks Qdrant for more, keeps each episode's best chunk
	e.json("/v1/search?q=fusion&group=episode&limit=2", 200, &p)
	if p.Group != "episode" || len(p.Results) != 2 || p.Results[0].Start != 61 || p.Results[1].Episode.ID != "not-ingested-yet" {
		t.Errorf("grouped: %+v", p.Results)
	}
	if f.queries[1]["limit"] != 10.0 {
		t.Errorf("grouped fetch limit %v", f.queries[1]["limit"])
	}
	if _, ok := f.queries[1]["filter"]; ok || f.paths[1] != "/collections/casttrace_small/points/query" {
		t.Error("default: small, no filter")
	}

	// several podcasts: podcast=a,b and podcast=a&podcast=b
	e.json("/v1/search?q=x&podcast=demo_show,lex_style", 200, &p)
	if flt, _ := json.Marshal(f.queries[2]["filter"]); string(flt) != `{"must":[{"key":"podcast","match":{"any":["demo_show","lex_style"]}}]}` {
		t.Errorf("two podcasts: %s", flt)
	}
}

func TestSearchErrors(t *testing.T) {
	e := setup(t, nil)
	if w := e.do("GET", "/v1/search?q=x"); w.Code != 503 || errCode(t, w) != "search_unavailable" {
		t.Errorf("unconfigured: %d %s", w.Code, w.Body)
	}

	f := &fakeSearch{}
	e = setupSearch(t, f)
	for path, want := range map[string]string{
		"/v1/search":      "missing_query",
		"/v1/search?q=++": "missing_query",
		"/v1/search?q=" + strings.Repeat("a", 501):     "query_too_long",
		"/v1/search?q=x&model=medium":                  "bad_model",
		"/v1/search?q=x&limit=0":                       "bad_limit",
		"/v1/search?q=x&limit=51":                      "bad_limit",
		"/v1/search?q=x&group=show":                    "bad_group",
		"/v1/search?q=x&from=yesterday":                "bad_date",
		"/v1/search?q=x&from=2025-02-01&to=2025-01-01": "bad_date_range",
	} {
		if w := e.do("GET", path); w.Code != 400 || errCode(t, w) != want {
			t.Errorf("%s: %d %s, want 400 %s", path, w.Code, w.Body, want)
		}
	}
	if w := e.do("GET", "/v1/search?q=x&podcast=demo_show,nope"); w.Code != 404 || errCode(t, w) != "podcast_not_found" {
		t.Errorf("unknown podcast: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "/v1/search?q=x", "Authorization", ""); w.Code != 401 {
		t.Errorf("no key: %d", w.Code)
	}
	if len(f.queries) != 0 {
		t.Error("bad requests reached Qdrant")
	}
	f.qdrantCode = 404
	if w := e.do("GET", "/v1/search?q=x"); w.Code != 503 || errCode(t, w) != "search_index_missing" {
		t.Errorf("index missing: %d %s", w.Code, w.Body)
	}
	f.qdrantCode = 500
	if w := e.do("GET", "/v1/search?q=x"); w.Code != 502 || errCode(t, w) != "search_failed" ||
		strings.Contains(w.Body.String(), "qdrant") {
		t.Errorf("upstream failure: %d %s", w.Code, w.Body)
	}
}

func TestSearchTextIsNotLogged(t *testing.T) {
	r := httptest.NewRequest("GET", "/v1/search?q=my+private+question&model=small", nil)
	if got := redactSearch(r); strings.Contains(got, "private") || !strings.Contains(got, "q=%3C19+chars%3E") || !strings.Contains(got, "model=small") {
		t.Errorf("redacted: %s", got)
	}
	r = httptest.NewRequest("GET", "/v1/podcasts/x/episodes?limit=5", nil)
	if redactSearch(r) != "limit=5" {
		t.Error("other paths keep their query")
	}
}
