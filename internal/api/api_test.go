package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"casttrace.io/api/internal/ingest"
	"casttrace.io/api/internal/store"
	"casttrace.io/api/internal/testdb"
)

type env struct {
	t *testing.T
	h http.Handler
	s store.Store
}

func setup(t *testing.T, configure func(*Server)) *env {
	t.Helper()
	d := testdb.New(t)
	if _, err := ingest.Run(context.Background(), d, ingest.Options{DataRoot: "../../testdata/PodcastData"}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Store: store.Store{DB: d}, APIKeys: []string{"key-one", " key-two "}}
	if configure != nil {
		configure(srv)
	}
	return &env{t, srv.Handler(), srv.Store}
}

func (e *env) do(method, path string, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(method, path, nil)
	r.Header.Set("Authorization", "Bearer key-one")
	for i := 0; i+1 < len(headers); i += 2 {
		if headers[i+1] == "" {
			r.Header.Del(headers[i])
		} else {
			r.Header.Set(headers[i], headers[i+1])
		}
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *env) json(path string, status int, into any) {
	e.t.Helper()
	w := e.do("GET", path)
	if w.Code != status {
		e.t.Fatalf("GET %s: %d, want %d: %s", path, w.Code, status, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		e.t.Errorf("GET %s: content type %q", path, ct)
	}
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		e.t.Fatalf("GET %s: %v: %s", path, err, w.Body)
	}
}

func errCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Error.Message == "" {
		t.Fatalf("not an error body (%v): %s", err, w.Body)
	}
	return body.Error.Code
}

func TestAuth(t *testing.T) {
	e := setup(t, nil)
	for _, path := range []string{"/healthz", "/readyz"} {
		if w := e.do("GET", path, "Authorization", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"ok"`) {
			t.Errorf("%s %d %s", path, w.Code, w.Body)
		}
	}
	if w := e.do("GET", "/robots.txt", "Authorization", ""); w.Code != 200 || w.Body.String() != "User-agent: *\nDisallow: /\n" {
		t.Errorf("robots %d %q", w.Code, w.Body)
	}
	for _, h := range [][]string{
		{"Authorization", ""},
		{"Authorization", "Bearer wrong"},
		{"Authorization", "Bearer key-one-and-more"},
		{"Authorization", "Basic a2V5LW9uZQ=="},
	} {
		w := e.do("GET", "/v1/podcasts", h...)
		if w.Code != 401 || errCode(t, w) != "unauthorized" || w.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("%v: %d %s", h, w.Code, w.Body)
		}
	}
	for _, h := range [][]string{
		{"Authorization", "Bearer key-two"},
		{"Authorization", "bearer   key-one"},
		{"Authorization", "", "X-API-Key", "key-two"},
	} {
		if w := e.do("GET", "/v1/podcasts", h...); w.Code != 200 {
			t.Errorf("%v: %d %s", h, w.Code, w.Body)
		}
	}

	anon := setup(t, func(s *Server) { s.APIKeys, s.AllowAnonymous = nil, true })
	if w := anon.do("GET", "/v1/podcasts", "Authorization", ""); w.Code != 200 {
		t.Errorf("anonymous: %d", w.Code)
	}
	locked := setup(t, func(s *Server) { s.APIKeys = nil }) // no keys and anonymous not allowed: nobody gets in
	if w := locked.do("GET", "/v1/podcasts", "Authorization", ""); w.Code != 401 {
		t.Errorf("no keys configured: %d", w.Code)
	}
}

func TestReadyWhenDatabaseIsDown(t *testing.T) {
	e := setup(t, nil)
	e.s.DB.Close()
	if w := e.do("GET", "/readyz"); w.Code != 503 {
		t.Errorf("readyz with a closed database: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "/healthz"); w.Code != 200 {
		t.Errorf("healthz must not depend on the database: %d", w.Code)
	}
	if w := e.do("GET", "/v1/podcasts"); w.Code != 500 || errCode(t, w) != "internal" {
		t.Errorf("query with a closed database: %d %s", w.Code, w.Body)
	}
}

func TestPodcasts(t *testing.T) {
	e := setup(t, nil)
	if _, err := e.s.UpsertPodcast(context.Background(), e.s.DB, store.Podcast{Slug: "empty", Folder: "Empty", Title: "An Empty Show"}); err != nil {
		t.Fatal(err)
	}
	var list struct{ Podcasts []store.PodcastInfo }
	e.json("/v1/podcasts", 200, &list)
	if len(list.Podcasts) != 2 || list.Podcasts[0].Slug != "demo_show" || list.Podcasts[1].Slug != "lex_style" {
		t.Fatalf("%+v", list)
	}
	demo := list.Podcasts[0]
	if demo.Title != "Demo Show" || demo.Episodes != 3 || demo.TranscribedEpisodes != 2 || demo.LatestTranscribedAt != "2026-11-20T10:00:00Z" {
		t.Errorf("%+v", demo)
	}
	e.json("/v1/podcasts?all=true", 200, &list)
	if len(list.Podcasts) != 3 || list.Podcasts[0].Slug != "empty" || list.Podcasts[0].Episodes != 0 {
		t.Errorf("all: %+v", list)
	}
	var one struct{ Podcast store.PodcastInfo }
	e.json("/v1/podcasts/lex_style", 200, &one)
	if one.Podcast.Title != "Lex Style" || one.Podcast.Episodes != 3 || one.Podcast.TranscribedEpisodes != 2 {
		t.Errorf("%+v", one)
	}
	if w := e.do("GET", "/v1/podcasts/nope"); w.Code != 404 || errCode(t, w) != "podcast_not_found" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

type page struct {
	Podcast    struct{ Slug, Title string }
	Total      int
	Limit      int
	Offset     int
	NextOffset *int `json:"next_offset"`
	Episodes   []struct {
		ID                string
		Number            int
		Title             string
		PublishedAt       string   `json:"published_at"`
		TranscriptSource  string   `json:"transcript_source"`
		TranscriptSources []string `json:"transcript_sources"`
		Speakers          []string
		WordCount         int `json:"word_count"`
	}
}

func (p page) numbers() []int {
	var out []int
	for _, e := range p.Episodes {
		out = append(out, e.Number)
	}
	return out
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestEpisodes(t *testing.T) {
	e := setup(t, nil)
	var p page
	e.json("/v1/podcasts/demo_show/episodes", 200, &p)
	if p.Podcast.Slug != "demo_show" || p.Total != 2 || p.Limit != 50 || p.NextOffset != nil || jsonOf(p.numbers()) != "[1,2]" {
		t.Fatalf("%+v", p)
	}
	first := p.Episodes[0]
	if first.ID != "demo-key-1" || first.TranscriptSource != "audio_pipeline" || jsonOf(first.TranscriptSources) != `["audio_pipeline","official"]` ||
		jsonOf(first.Speakers) != `["Alice Host","Bob Guest"]` || first.WordCount != 13 || first.PublishedAt != "2026-11-20T10:00:00Z" {
		t.Errorf("%+v", first)
	}
	p = page{}
	e.json("/v1/podcasts/demo_show/episodes?all=true&order=oldest", 200, &p)
	if p.Total != 3 || jsonOf(p.numbers()) != "[3,2,1]" || p.Episodes[0].TranscriptSources == nil || len(p.Episodes[0].TranscriptSources) != 0 {
		t.Errorf("all oldest: %+v", p)
	}
	p = page{}
	e.json("/v1/podcasts/demo_show/episodes?all=true&limit=2", 200, &p)
	if jsonOf(p.numbers()) != "[1,2]" || p.NextOffset == nil || *p.NextOffset != 2 {
		t.Errorf("page 1: %+v", p)
	}
	p = page{}
	e.json("/v1/podcasts/demo_show/episodes?all=true&limit=2&offset=2", 200, &p)
	if jsonOf(p.numbers()) != "[3]" || p.NextOffset != nil {
		t.Errorf("page 2: %+v", p)
	}
	for q, code := range map[string]string{"limit=0": "bad_limit", "limit=501": "bad_limit", "limit=x": "bad_limit",
		"offset=-1": "bad_offset", "order=random": "bad_order"} {
		if w := e.do("GET", "/v1/podcasts/demo_show/episodes?"+q); w.Code != 400 || errCode(t, w) != code {
			t.Errorf("%s: %d %s", q, w.Code, w.Body)
		}
	}

	var one struct {
		Podcast struct{ Slug string }
		Episode struct {
			ID     string
			Number int
			Title  string
		}
	}
	for _, ref := range []string{"2", "demo-key-2"} {
		e.json("/v1/podcasts/demo_show/episodes/"+ref, 200, &one)
		if one.Podcast.Slug != "demo_show" || one.Episode.ID != "demo-key-2" || one.Episode.Number != 2 || one.Episode.Title != "Middle episode" {
			t.Errorf("%s: %+v", ref, one)
		}
	}
	for _, ref := range []string{"42", "99999999999999", "-1", "no-such-key"} {
		if w := e.do("GET", "/v1/podcasts/demo_show/episodes/"+ref); w.Code != 404 || errCode(t, w) != "episode_not_found" {
			t.Errorf("%s: %d %s", ref, w.Code, w.Body)
		}
	}
}

func TestTranscript(t *testing.T) {
	e := setup(t, nil)
	base := "/v1/podcasts/demo_show/episodes/1/transcript"
	w := e.do("GET", base)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{
		`{"podcast":{"slug":"demo_show","title":"Demo Show"},"episode":{"id":"demo-key-1","number":1,`,
		`"transcript":{"source":"audio_pipeline","segment_count":3,"word_count":13,"duration_seconds":3725,"updated_at":"20`,
		`"speakers":[{"label":"SPEAKER_00","name":"Alice Host","seconds":61.3,"named_by":"voice_match","score":0.91},`,
		`"segments":[{"start":0,"end":4.5,"speaker":"Alice Host","speaker_label":"SPEAKER_00","text":"Welcome to the show."},`,
		`{"start":4.5,"end":9.25,"speaker":"Bob Guest","speaker_label":"SPEAKER_02","text":"Thanks <for> having me & all."}`,
		`"provenance":{"tool":"casttrace_audio_pipeline","method":"D"}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s\nin %s", want, body)
		}
	}

	var off struct {
		Transcript struct {
			Source   string
			Segments []struct{ Speaker string }
		}
	}
	e.json(base+"?source=official", 200, &off)
	if off.Transcript.Source != "official" || len(off.Transcript.Segments) != 2 || off.Transcript.Segments[1].Speaker != "BOB" {
		t.Errorf("official: %+v", off)
	}
	for path, code := range map[string]string{
		base + "?source=nope":                          "transcript_not_found",
		"/v1/podcasts/demo_show/episodes/3/transcript": "transcript_not_found",
		"/v1/podcasts/demo_show/episodes/9/transcript": "episode_not_found",
		"/v1/podcasts/nope/episodes/1/transcript":      "podcast_not_found",
	} {
		if w := e.do("GET", path); w.Code != 404 || errCode(t, w) != code {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if w := e.do("GET", base+"?format=pdf"); w.Code != 400 || errCode(t, w) != "bad_format" {
		t.Errorf("pdf: %d", w.Code)
	}

	w = e.do("GET", base+"?format=text")
	want := "Alice Host [00:00:00]: Welcome to the show.\n\nBob Guest [00:00:04]: Thanks <for> having me & all.\n\n[00:00:09] Unknown voice here.\n\n"
	if w.Code != 200 || w.Body.String() != want || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Errorf("text %d %q", w.Code, w.Body)
	}
	w = e.do("GET", base+"?format=vtt")
	want = "WEBVTT\n\n1\n00:00:00.000 --> 00:00:04.500\n<v Alice Host>Welcome to the show.\n\n" +
		"2\n00:00:04.500 --> 00:00:09.250\n<v Bob Guest>Thanks &lt;for&gt; having me &amp; all.\n\n" +
		"3\n00:00:09.250 --> 01:02:05.000\nUnknown voice here.\n\n"
	if w.Code != 200 || w.Body.String() != want || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/vtt") {
		t.Errorf("vtt %d %q", w.Code, w.Body)
	}
}

func TestCachingCompressionCORS(t *testing.T) {
	e := setup(t, func(s *Server) { s.CORSOrigins = []string{"https://app.example"} })
	path := "/v1/podcasts/demo_show/episodes/1/transcript"
	w := e.do("GET", path)
	etag := w.Header().Get("ETag")
	if etag == "" || w.Header().Get("Cache-Control") == "" {
		t.Fatalf("no caching headers: %v", w.Header())
	}
	if w := e.do("GET", path, "If-None-Match", etag); w.Code != 304 || w.Body.Len() != 0 {
		t.Errorf("conditional: %d %q", w.Code, w.Body)
	}
	if w := e.do("GET", path+"?format=text", "If-None-Match", etag); w.Code != 200 {
		t.Errorf("each format has its own ETag: %d", w.Code)
	}

	plain := e.do("GET", path).Body.Bytes()
	w = e.do("GET", path, "Accept-Encoding", "gzip, br")
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("not compressed: %v", w.Header())
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	if !bytes.Equal(unzipped, plain) {
		t.Error("gzip body differs")
	}
	if w := e.do("GET", path, "Accept-Encoding", "gzip", "If-None-Match", etag); w.Code != 304 || w.Header().Get("Content-Encoding") != "" {
		t.Errorf("304 must not be gzipped: %v", w.Header())
	}

	w = e.do("OPTIONS", path, "Authorization", "", "Origin", "https://app.example", "Access-Control-Request-Method", "GET")
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "https://app.example" ||
		!strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight %d %v", w.Code, w.Header())
	}
	if w := e.do("GET", "/v1/podcasts", "Origin", "https://evil.example"); w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("unlisted origin allowed: %v", w.Header())
	}

	if w := e.do("POST", "/v1/podcasts"); w.Code != 405 || errCode(t, w) != "method_not_allowed" {
		t.Errorf("POST: %d %s", w.Code, w.Body)
	}
	if w := e.do("GET", "/v2/whatever"); w.Code != 404 || errCode(t, w) != "not_found" {
		t.Errorf("unknown path: %d", w.Code)
	}
}
