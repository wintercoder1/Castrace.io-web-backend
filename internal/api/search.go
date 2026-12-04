package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"casttrace.io/api/internal/search"
	"casttrace.io/api/internal/store"
)

const (
	searchDefaultLimit = 10
	searchMaxLimit     = 50
	searchMaxQuery     = 500 // characters
	searchMaxPodcasts  = 25
	searchTimeout      = 20 * time.Second
)

type searchEpisode struct {
	ID          string `json:"id"`
	Number      int64  `json:"number"`
	Title       string `json:"title"`
	PublishedAt string `json:"published_at,omitempty"`
	EpisodeURL  string `json:"episode_url,omitempty"`
	AudioURL    string `json:"audio_url,omitempty"`
}

type searchResult struct {
	Score    float64       `json:"score"`
	Podcast  podcastRef    `json:"podcast"`
	Episode  searchEpisode `json:"episode"`
	Start    float64       `json:"start"`
	End      float64       `json:"end"`
	Speakers []string      `json:"speakers"`
	Text     string        `json:"text"`
}

type searchFilters struct {
	Podcasts []string `json:"podcasts"`
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Speaker  string   `json:"speaker,omitempty"`
}

type searchTiming struct {
	Embed  int64 `json:"embed"`
	Search int64 `json:"search"`
	Total  int64 `json:"total"`
	Cached bool  `json:"cached"`
}

type searchBody struct {
	Query    string         `json:"query"`
	Model    string         `json:"model"`
	Group    string         `json:"group"`
	Filters  searchFilters  `json:"filters"`
	Results  []searchResult `json:"results"`
	TimingMS searchTiming   `json:"timing_ms"`
}

// parseDay reads YYYY-MM-DD (the whole day, in UTC) or an RFC 3339 time, as RFC 3339 UTC.
func parseDay(v string, endOfDay bool) (string, error) {
	if v == "" {
		return "", nil
	}
	if t, err := time.Parse("2006-01-02", v); err == nil {
		if endOfDay {
			t = t.Add(24*time.Hour - time.Second)
		}
		return t.UTC().Format(time.RFC3339), nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return "", err
	}
	return t.UTC().Format(time.RFC3339), nil
}

// podcastParams collects podcast=a&podcast=b and podcast=a,b.
func podcastParams(q url.Values) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range q["podcast"] {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	if s.Search == nil {
		writeError(w, http.StatusServiceUnavailable, "search_unavailable", "search is not configured on this server")
		return
	}
	q := r.URL.Query()
	query := strings.TrimSpace(q.Get("q"))
	if query == "" {
		writeError(w, http.StatusBadRequest, "missing_query", "pass the search text as q")
		return
	}
	if utf8.RuneCountInString(query) > searchMaxQuery {
		writeError(w, http.StatusBadRequest, "query_too_long", fmt.Sprintf("q can be at most %d characters", searchMaxQuery))
		return
	}
	name := q.Get("model")
	if name == "" {
		name = s.SearchDefaultModel
	}
	if name == "" {
		name = "small"
	}
	model, ok := search.Models[name]
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_model", "model must be one of: "+strings.Join(search.ModelNames(), ", "))
		return
	}
	limit, err := intParam(q.Get("limit"), searchDefaultLimit, 1, searchMaxLimit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_limit", fmt.Sprintf("limit must be 1-%d", searchMaxLimit))
		return
	}
	group := q.Get("group")
	if group != "" && group != "chunk" && group != "episode" {
		writeError(w, http.StatusBadRequest, "bad_group", "group must be chunk or episode")
		return
	}
	if group == "" {
		group = "chunk"
	}
	from, err1 := parseDay(q.Get("from"), false)
	to, err2 := parseDay(q.Get("to"), true)
	if err1 != nil || err2 != nil {
		writeError(w, http.StatusBadRequest, "bad_date", "from and to must be YYYY-MM-DD or RFC 3339 times")
		return
	}
	if from != "" && to != "" && from > to {
		writeError(w, http.StatusBadRequest, "bad_date_range", "from is after to")
		return
	}
	speaker := strings.TrimSpace(q.Get("speaker"))
	podcasts := podcastParams(q)
	if len(podcasts) > searchMaxPodcasts {
		writeError(w, http.StatusBadRequest, "too_many_podcasts", fmt.Sprintf("at most %d podcasts", searchMaxPodcasts))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), searchTimeout)
	defer cancel()
	titles := map[string]string{}
	if len(podcasts) > 0 {
		if titles, err = s.Store.PodcastTitles(ctx, podcasts); err != nil {
			s.fail(w, r, err)
			return
		}
		for _, p := range podcasts {
			if _, ok := titles[p]; !ok {
				writeError(w, http.StatusNotFound, "podcast_not_found", "no podcast "+fmt.Sprintf("%q", p)+"; see /v1/podcasts")
				return
			}
		}
	}

	fetch := limit
	if group == "episode" {
		fetch = min(limit*5, 100) // several chunks per episode come back; keep the best of each
	}
	filter := search.Filter{Podcasts: podcasts, From: from, To: to, Speaker: speaker}
	hits, timing, err := s.Search.Search(ctx, model, query, filter, fetch)
	if err != nil {
		s.searchFailed(w, r, model, err)
		return
	}
	if group == "episode" {
		hits = bestPerEpisode(hits, limit)
	}

	refs := make([]store.EpisodeRef, 0, len(hits))
	for _, h := range hits {
		refs = append(refs, store.EpisodeRef{Podcast: h.Podcast, Key: h.EpisodeKey})
	}
	eps, err := s.Store.EpisodesByRef(ctx, refs)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var missing []string // podcasts of hits whose episode isn't in the database (not ingested yet)
	for _, h := range hits {
		if _, ok := eps[store.EpisodeRef{Podcast: h.Podcast, Key: h.EpisodeKey}]; !ok {
			if _, ok := titles[h.Podcast]; !ok {
				missing = append(missing, h.Podcast)
			}
		}
	}
	if len(missing) > 0 {
		more, err := s.Store.PodcastTitles(ctx, missing)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		for k, v := range more {
			titles[k] = v
		}
	}

	results := make([]searchResult, 0, len(hits))
	for _, h := range hits {
		res := searchResult{Score: math.Round(h.Score*10000) / 10000, Start: h.Start, End: h.End,
			Speakers: h.Speakers, Text: h.Text}
		if res.Speakers == nil {
			res.Speakers = []string{}
		}
		if e, ok := eps[store.EpisodeRef{Podcast: h.Podcast, Key: h.EpisodeKey}]; ok {
			res.Podcast = podcastRef{e.PodcastSlug, e.PodcastTitle}
			res.Episode = searchEpisode{e.Key, e.Number, e.Title, e.PublishedAt, e.EpisodeURL, e.AudioURL}
		} else { // the copy stored with the vector
			res.Podcast = podcastRef{h.Podcast, titles[h.Podcast]}
			res.Episode = searchEpisode{ID: h.EpisodeKey, Number: h.Episode, Title: h.Title, PublishedAt: h.PublishedAt}
		}
		results = append(results, res)
	}
	if podcasts == nil {
		podcasts = []string{}
	}
	w.Header().Set("Cache-Control", "private, max-age=60")
	writeJSON(w, http.StatusOK, searchBody{
		Query: query, Model: model.Name, Group: group,
		Filters: searchFilters{Podcasts: podcasts, From: from, To: to, Speaker: speaker},
		Results: results,
		TimingMS: searchTiming{Embed: timing.Embed.Milliseconds(), Search: timing.Search.Milliseconds(),
			Total: time.Since(began).Milliseconds(), Cached: timing.Cached},
	})
}

// bestPerEpisode keeps each episode's best chunk (hits arrive best first).
func bestPerEpisode(hits []search.Hit, limit int) []search.Hit {
	seen := map[[2]string]bool{}
	out := make([]search.Hit, 0, limit)
	for _, h := range hits {
		k := [2]string{h.Podcast, h.EpisodeKey}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, h)
		if len(out) == limit {
			break
		}
	}
	return out
}

// searchFailed maps OpenAI/Qdrant failures to responses without exposing their details.
func (s *Server) searchFailed(w http.ResponseWriter, r *http.Request, m search.Model, err error) {
	var ue *search.UpstreamError
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		s.Log.Warn("search timed out", "model", m.Name)
		writeError(w, http.StatusGatewayTimeout, "timeout", "search took too long; try again")
	case errors.Is(err, search.ErrIndexMissing):
		s.Log.Error("search index missing", "model", m.Name, "err", err)
		writeError(w, http.StatusServiceUnavailable, "search_index_missing", "the search index for model "+m.Name+" is not loaded yet")
	case errors.As(err, &ue) && ue.Status == http.StatusTooManyRequests:
		s.Log.Warn("search rate limited", "service", ue.Service, "err", err)
		w.Header().Set("Retry-After", "2")
		writeError(w, http.StatusServiceUnavailable, "search_busy", "search is busy; try again in a moment")
	default:
		s.Log.Error("search failed", "model", m.Name, "err", err)
		writeError(w, http.StatusBadGateway, "search_failed", "search failed; try again")
	}
}

// redactSearch hides the search text in logs (it can be personal); its length is kept.
func redactSearch(r *http.Request) string {
	if r.URL.Path != "/v1/search" {
		return r.URL.RawQuery
	}
	q := r.URL.Query()
	if v := q.Get("q"); v != "" {
		q.Set("q", fmt.Sprintf("<%d chars>", utf8.RuneCountInString(v)))
	}
	return q.Encode()
}
