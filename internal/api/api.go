// Package api is the CastTrace HTTP API.
//
//	GET /healthz                                               the process is up (load balancer check; no key)
//	GET /readyz                                                the database answers too (no key)
//	GET /robots.txt                                            asks crawlers to stay out (no key)
//	GET /v1/podcasts[?all=true]                                podcasts with transcripts (all: every podcast)
//	GET /v1/podcasts/{podcast}                                 one podcast
//	GET /v1/podcasts/{podcast}/episodes[?limit&offset&order&all]
//	GET /v1/podcasts/{podcast}/episodes/{episode}              {episode}: id (stable) or number
//	GET /v1/podcasts/{podcast}/episodes/{episode}/transcript[?format=json|text|vtt&source=]
//	GET /v1/search?q=[&model=small|large&podcast=&from=&to=&speaker=&limit=&group=chunk|episode]
package api

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"casttrace.io/api/internal/search"
	"casttrace.io/api/internal/store"
)

// Server serves the API from a store.
type Server struct {
	Store              store.Store
	APIKeys            []string // accepted keys; empty with AllowAnonymous serves without keys
	AllowAnonymous     bool
	CORSOrigins        []string // allowed browser origins ("*" for any); empty: no CORS headers
	Log                *slog.Logger
	QueryTimeout       time.Duration
	Search             *search.Client // nil: /v1/search answers 503 search_unavailable
	SearchDefaultModel string         // model when the request names none ("small" if empty)
}

const (
	defaultLimit = 50
	maxLimit     = 500
)

// Handler returns the full HTTP handler with middleware.
func (s *Server) Handler() http.Handler {
	if s.Log == nil {
		s.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if s.QueryTimeout == 0 {
		s.QueryTimeout = 15 * time.Second
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /robots.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, "User-agent: *\nDisallow: /\n")
	})
	mux.HandleFunc("GET /v1/podcasts", s.podcasts)
	mux.HandleFunc("GET /v1/podcasts/{podcast}", s.podcast)
	mux.HandleFunc("GET /v1/podcasts/{podcast}/episodes", s.episodes)
	mux.HandleFunc("GET /v1/podcasts/{podcast}/episodes/{episode}", s.episode)
	mux.HandleFunc("GET /v1/podcasts/{podcast}/episodes/{episode}/transcript", s.transcript)
	mux.HandleFunc("GET /v1/search", s.search)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD, OPTIONS")
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the API is read-only: use GET")
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "no such endpoint; see /v1/podcasts and /v1/search")
	})
	return s.recoverer(s.logger(s.cors(s.auth(gzipper(mux)))))
}

// --- handlers -----------------------------------------------------------------------------------

// ready is the deep check: the load balancer uses /healthz instead, so a database outage does not
// make ECS replace healthy tasks over and over.
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.Store.DB.PingContext(ctx); err != nil {
		s.Log.Error("readyz: database unreachable", "err", err)
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "database unreachable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) podcasts(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.QueryTimeout)
	defer cancel()
	ps, err := s.Store.ListPodcasts(ctx, r.URL.Query().Get("all") == "true")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Podcasts []store.PodcastInfo `json:"podcasts"`
	}{ps})
}

func (s *Server) findPodcast(w http.ResponseWriter, r *http.Request, ctx context.Context) (store.PodcastInfo, bool) {
	p, err := s.Store.GetPodcast(ctx, r.PathValue("podcast"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "podcast_not_found", "no podcast "+strconv.Quote(r.PathValue("podcast"))+"; see /v1/podcasts")
		return p, false
	}
	if err != nil {
		s.fail(w, r, err)
		return p, false
	}
	return p, true
}

func (s *Server) podcast(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.QueryTimeout)
	defer cancel()
	if p, ok := s.findPodcast(w, r, ctx); ok {
		writeJSON(w, http.StatusOK, struct {
			Podcast store.PodcastInfo `json:"podcast"`
		}{p})
	}
}

type podcastRef struct {
	Slug  string `json:"slug"`
	Title string `json:"title"`
}

func (s *Server) episodes(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.QueryTimeout)
	defer cancel()
	q := r.URL.Query()
	limit, err := intParam(q.Get("limit"), defaultLimit, 1, maxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_limit", fmt.Sprintf("limit must be 1-%d", maxLimit))
		return
	}
	offset, err := intParam(q.Get("offset"), 0, 0, 1<<30)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_offset", "offset must be 0 or more")
		return
	}
	order := q.Get("order")
	if order != "" && order != "newest" && order != "oldest" {
		writeError(w, http.StatusBadRequest, "bad_order", "order must be newest or oldest")
		return
	}
	p, ok := s.findPodcast(w, r, ctx)
	if !ok {
		return
	}
	eps, total, err := s.Store.ListEpisodes(ctx, store.EpisodeQuery{PodcastID: p.ID, All: q.Get("all") == "true",
		OldestFirst: order == "oldest", Limit: limit, Offset: offset})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var next *int
	if int64(offset+limit) < total {
		n := offset + limit
		next = &n
	}
	writeJSON(w, http.StatusOK, struct {
		Podcast    podcastRef          `json:"podcast"`
		Total      int64               `json:"total"`
		Limit      int                 `json:"limit"`
		Offset     int                 `json:"offset"`
		NextOffset *int                `json:"next_offset"`
		Episodes   []store.EpisodeInfo `json:"episodes"`
	}{podcastRef{p.Slug, p.Title}, total, limit, offset, next, eps})
}

func (s *Server) findEpisode(w http.ResponseWriter, r *http.Request, ctx context.Context) (store.PodcastInfo, store.EpisodeInfo, bool) {
	var e store.EpisodeInfo
	p, ok := s.findPodcast(w, r, ctx)
	if !ok {
		return p, e, false
	}
	e, err := s.Store.GetEpisode(ctx, p.ID, r.PathValue("episode"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "episode_not_found", "no episode "+strconv.Quote(r.PathValue("episode"))+" in "+p.Slug)
		return p, e, false
	}
	if err != nil {
		s.fail(w, r, err)
		return p, e, false
	}
	return p, e, true
}

func (s *Server) episode(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.QueryTimeout)
	defer cancel()
	if p, e, ok := s.findEpisode(w, r, ctx); ok {
		writeJSON(w, http.StatusOK, episodeBody{podcastRef{p.Slug, p.Title}, e})
	}
}

type episodeBody struct {
	Podcast podcastRef        `json:"podcast"`
	Episode store.EpisodeInfo `json:"episode"`
}

type transcriptBody struct {
	Source          string          `json:"source"`
	SegmentCount    int64           `json:"segment_count"`
	WordCount       int64           `json:"word_count"`
	DurationSeconds float64         `json:"duration_seconds"`
	UpdatedAt       string          `json:"updated_at"`
	Speakers        json.RawMessage `json:"speakers"`
	Segments        json.RawMessage `json:"segments"`
	Provenance      json.RawMessage `json:"provenance,omitempty"`
}

func (s *Server) transcript(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.QueryTimeout)
	defer cancel()
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "text" && format != "vtt" {
		writeError(w, http.StatusBadRequest, "bad_format", "format must be json, text or vtt")
		return
	}
	p, e, ok := s.findEpisode(w, r, ctx)
	if !ok {
		return
	}
	source := r.URL.Query().Get("source")
	t, err := s.Store.GetTranscript(ctx, e.ID, source)
	if errors.Is(err, store.ErrNotFound) {
		msg := "this episode has no transcript yet"
		if source != "" {
			msg = "this episode has no transcript from " + strconv.Quote(source)
		}
		writeError(w, http.StatusNotFound, "transcript_not_found", msg)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	etag := `"` + t.ContentHash[:min(32, len(t.ContentHash))] + "-" + format + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=300")
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	switch format {
	case "text", "vtt":
		var segs []segment
		if err := json.Unmarshal(t.Segments, &segs); err != nil {
			s.fail(w, r, err)
			return
		}
		w.Header().Set("Content-Type", map[string]string{"text": "text/plain; charset=utf-8", "vtt": "text/vtt; charset=utf-8"}[format])
		w.WriteHeader(http.StatusOK)
		if format == "text" {
			writeText(w, segs)
		} else {
			writeVTT(w, segs)
		}
	default:
		writeJSON(w, http.StatusOK, struct {
			episodeBody
			Transcript transcriptBody `json:"transcript"`
		}{episodeBody{podcastRef{p.Slug, p.Title}, e}, transcriptBody{t.Source, t.SegmentCount, t.WordCount,
			t.DurationSeconds, t.UpdatedAt, t.Speakers, t.Segments, t.Provenance}})
	}
}

type segment struct {
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Speaker *string `json:"speaker"`
	Text    string  `json:"text"`
}

func clock(sec float64, millis bool) string {
	ms := int64(sec*1000 + 0.5)
	h, m, s := ms/3600000, ms/60000%60, ms/1000%60
	if millis {
		return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms%1000)
	}
	return fmt.Sprintf("%02d:%02d:%02d", h, m, s)
}

func writeText(w io.Writer, segs []segment) {
	for _, s := range segs {
		if s.Speaker != nil {
			fmt.Fprintf(w, "%s [%s]: %s\n\n", *s.Speaker, clock(s.Start, false), s.Text)
		} else {
			fmt.Fprintf(w, "[%s] %s\n\n", clock(s.Start, false), s.Text)
		}
	}
}

var vttEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func writeVTT(w io.Writer, segs []segment) {
	io.WriteString(w, "WEBVTT\n\n")
	for i, s := range segs {
		end := s.End
		if end <= s.Start {
			end = s.Start + 0.001
		}
		fmt.Fprintf(w, "%d\n%s --> %s\n", i+1, clock(s.Start, true), clock(end, true))
		if s.Speaker != nil {
			fmt.Fprintf(w, "<v %s>", vttEscaper.Replace(*s.Speaker))
		}
		fmt.Fprintf(w, "%s\n\n", vttEscaper.Replace(s.Text))
	}
}

// --- helpers ------------------------------------------------------------------------------------

func intParam(v string, def, lo, hi int) (int, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, errors.New("out of range")
	}
	return n, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		s.Log.Warn("query timed out", "path", r.URL.Path)
		writeError(w, http.StatusGatewayTimeout, "timeout", "the database took too long; try again")
		return
	}
	s.Log.Error("request failed", "path", r.URL.Path, "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}

// --- middleware ---------------------------------------------------------------------------------

// open paths need no API key.
var open = map[string]bool{"/healthz": true, "/readyz": true, "/robots.txt": true}

func (s *Server) auth(next http.Handler) http.Handler {
	digests := make([][32]byte, 0, len(s.APIKeys))
	for _, k := range s.APIKeys {
		if k = strings.TrimSpace(k); k != "" {
			digests = append(digests, sha256.Sum256([]byte(k)))
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open[r.URL.Path] || r.Method == http.MethodOptions || (len(digests) == 0 && s.AllowAnonymous) {
			next.ServeHTTP(w, r)
			return
		}
		key := r.Header.Get("X-API-Key")
		if a := r.Header.Get("Authorization"); key == "" && len(a) > 7 && strings.EqualFold(a[:7], "bearer ") {
			key = strings.TrimSpace(a[7:])
		}
		got := sha256.Sum256([]byte(key))
		ok := 0
		for _, d := range digests {
			ok |= subtle.ConstantTimeCompare(got[:], d[:])
		}
		if key == "" || ok != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="casttrace"`)
			writeError(w, http.StatusUnauthorized, "unauthorized", "send an API key as 'Authorization: Bearer <key>' or 'X-API-Key: <key>'")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) cors(next http.Handler) http.Handler {
	allowed := map[string]bool{}
	for _, o := range s.CORSOrigins {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && (allowed["*"] || allowed[origin]) {
			h := w.Header()
			if allowed["*"] {
				h.Set("Access-Control-Allow-Origin", "*")
			} else {
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
			}
			h.Set("Access-Control-Allow-Methods", "GET, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, X-API-Key, If-None-Match")
			h.Set("Access-Control-Expose-Headers", "ETag")
			h.Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

func (s *Server) logger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if (r.URL.Path == "/healthz" || r.URL.Path == "/readyz") && sw.status == http.StatusOK {
			return // load balancer health checks would drown the log
		}
		s.Log.Info("request", "method", r.Method, "path", r.URL.Path, "query", redactSearch(r), "status", sw.status,
			"bytes", sw.bytes, "ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) recoverer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.Log.Error("panic", "path", r.URL.Path, "panic", fmt.Sprint(v))
				writeError(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// gzipWriter compresses the body once a status that has a body is written.
type gzipWriter struct {
	http.ResponseWriter
	gz      *gzip.Writer
	decided bool
}

func (g *gzipWriter) WriteHeader(code int) {
	if !g.decided {
		g.decided = true
		if code != http.StatusNoContent && code != http.StatusNotModified && code >= 200 {
			h := g.Header()
			h.Del("Content-Length")
			h.Set("Content-Encoding", "gzip")
			h.Add("Vary", "Accept-Encoding")
			g.gz = gzip.NewWriter(g.ResponseWriter)
		}
	}
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	if !g.decided {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		return g.gz.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

func gzipper(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzipWriter{ResponseWriter: w}
		next.ServeHTTP(g, r)
		if g.gz != nil {
			g.gz.Close()
		}
	})
}
