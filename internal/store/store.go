// Package store holds every SQL query of the CastTrace API.
//
// Queries stick to what every database/sql PostgreSQL driver handles the same way: parameters are
// strings/integers/floats (JSON is sent as text and cast in SQL), timestamps come back as ISO-8601
// text and JSON columns as text.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// ErrNotFound is returned when a podcast, episode or transcript does not exist.
var ErrNotFound = errors.New("not found")

// SourcePipeline is the transcript source written by CastTrace's own audio pipeline.
const SourcePipeline = "audio_pipeline"

const isoUTC = `'YYYY-MM-DD"T"HH24:MI:SS"Z"'`

// sourceRank orders an episode's transcripts best first: CastTrace's own (named speakers), then the
// publisher's, then any other source.
const sourceRank = `(CASE t.source WHEN '` + SourcePipeline + `' THEN 0 WHEN 'official' THEN 1 ELSE 2 END), t.source`

func ts(col string) string { return "to_char(" + col + " AT TIME ZONE 'UTC', " + isoUTC + ")" }

// Store wraps a database handle.
type Store struct{ DB *sql.DB }

// --- writes (used by ingest) ---------------------------------------------------------------------

// Podcast is a show as written by ingest.
type Podcast struct {
	Slug, Folder, Title, FeedURL string
}

// UpsertPodcast inserts or updates a podcast by its PodcastData folder and returns its id. A show
// whose crawler id (slug) changes keeps its row, episodes and transcripts under the new slug.
func (s Store) UpsertPodcast(ctx context.Context, q Querier, p Podcast) (int64, error) {
	var id int64
	err := q.QueryRowContext(ctx, `
		INSERT INTO podcasts (slug, folder, title, feed_url) VALUES ($1, $2, $3, NULLIF($4, ''))
		ON CONFLICT (folder) DO UPDATE SET slug = EXCLUDED.slug, title = EXCLUDED.title,
			feed_url = EXCLUDED.feed_url, updated_at = now()
		WHERE (podcasts.slug, podcasts.title, podcasts.feed_url) IS DISTINCT FROM (EXCLUDED.slug, EXCLUDED.title, EXCLUDED.feed_url)
		RETURNING id`, p.Slug, p.Folder, p.Title, p.FeedURL).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) { // unchanged: no row returned by DO UPDATE ... WHERE
		err = q.QueryRowContext(ctx, `SELECT id FROM podcasts WHERE folder = $1`, p.Folder).Scan(&id)
	}
	return id, err
}

// Episode is an episode as written by ingest.
type Episode struct {
	StableKey   string
	Number      int64
	GUID        string
	Title       string
	PublishedAt string // RFC 3339, or "" when unknown
	EpisodeURL  string
	AudioURL    string
}

// UpsertEpisode inserts or updates an episode by (podcast, stable key) and returns its id and
// whether anything changed.
func (s Store) UpsertEpisode(ctx context.Context, q Querier, podcastID int64, e Episode) (int64, bool, error) {
	var id int64
	err := q.QueryRowContext(ctx, `
		INSERT INTO episodes (podcast_id, stable_key, number, guid, title, published_at, episode_url, audio_url)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, NULLIF($6, '')::timestamptz, NULLIF($7, ''), NULLIF($8, ''))
		ON CONFLICT (podcast_id, stable_key) DO UPDATE SET number = EXCLUDED.number, guid = EXCLUDED.guid,
			title = EXCLUDED.title, published_at = EXCLUDED.published_at, episode_url = EXCLUDED.episode_url,
			audio_url = EXCLUDED.audio_url, updated_at = now()
		WHERE (episodes.number, episodes.guid, episodes.title, episodes.published_at, episodes.episode_url, episodes.audio_url)
		   IS DISTINCT FROM (EXCLUDED.number, EXCLUDED.guid, EXCLUDED.title, EXCLUDED.published_at, EXCLUDED.episode_url, EXCLUDED.audio_url)
		RETURNING id`, podcastID, e.StableKey, e.Number, e.GUID, e.Title, e.PublishedAt, e.EpisodeURL, e.AudioURL).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = q.QueryRowContext(ctx, `SELECT id FROM episodes WHERE podcast_id = $1 AND stable_key = $2`, podcastID, e.StableKey).Scan(&id)
		return id, false, err
	}
	return id, err == nil, err
}

// episodeBatch keeps one INSERT under PostgreSQL's 65535-parameter limit.
const episodeBatch = 500

// UpsertEpisodes writes many episodes with a few multi-row statements (one round trip per 500
// episodes, which matters when ingesting into a remote database) and returns how many were new or
// changed. Stable keys must be unique within eps.
func (s Store) UpsertEpisodes(ctx context.Context, q Querier, podcastID int64, eps []Episode) (int, error) {
	changed := 0
	for start := 0; start < len(eps); start += episodeBatch {
		batch := eps[start:min(start+episodeBatch, len(eps))]
		var b strings.Builder
		b.WriteString(`INSERT INTO episodes (podcast_id, stable_key, number, guid, title, published_at, episode_url, audio_url) VALUES `)
		args := make([]any, 0, 1+len(batch)*7)
		args = append(args, podcastID)
		for i, e := range batch {
			if i > 0 {
				b.WriteString(", ")
			}
			n := len(args)
			fmt.Fprintf(&b, "($1::bigint, $%d::text, $%d::int, NULLIF($%d::text, ''), $%d::text, NULLIF($%d::text, '')::timestamptz, NULLIF($%d::text, ''), NULLIF($%d::text, ''))",
				n+1, n+2, n+3, n+4, n+5, n+6, n+7)
			args = append(args, e.StableKey, e.Number, e.GUID, e.Title, e.PublishedAt, e.EpisodeURL, e.AudioURL)
		}
		b.WriteString(` ON CONFLICT (podcast_id, stable_key) DO UPDATE SET number = EXCLUDED.number, guid = EXCLUDED.guid,
			title = EXCLUDED.title, published_at = EXCLUDED.published_at, episode_url = EXCLUDED.episode_url,
			audio_url = EXCLUDED.audio_url, updated_at = now()
		WHERE (episodes.number, episodes.guid, episodes.title, episodes.published_at, episodes.episode_url, episodes.audio_url)
		   IS DISTINCT FROM (EXCLUDED.number, EXCLUDED.guid, EXCLUDED.title, EXCLUDED.published_at, EXCLUDED.episode_url, EXCLUDED.audio_url)`)
		res, err := q.ExecContext(ctx, b.String(), args...)
		if err != nil {
			return changed, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return changed, err
		}
		changed += int(n)
	}
	return changed, nil
}

// EpisodeIDs maps a podcast's stable keys to episode row ids.
func (s Store) EpisodeIDs(ctx context.Context, q Querier, podcastID int64) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT stable_key, id FROM episodes WHERE podcast_id = $1`, podcastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var k string
		var id int64
		if err := rows.Scan(&k, &id); err != nil {
			return nil, err
		}
		out[k] = id
	}
	return out, rows.Err()
}

// TranscriptKey identifies a stored transcript.
type TranscriptKey struct {
	EpisodeID int64
	Source    string
}

// TranscriptHashes returns the content hash of every stored transcript of a podcast, so ingest can
// skip sending transcripts that have not changed.
func (s Store) TranscriptHashes(ctx context.Context, q Querier, podcastID int64) (map[TranscriptKey]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT t.episode_id, t.source, t.content_hash FROM transcripts t
		JOIN episodes e ON e.id = t.episode_id WHERE e.podcast_id = $1`, podcastID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[TranscriptKey]string{}
	for rows.Next() {
		var k TranscriptKey
		var h string
		if err := rows.Scan(&k.EpisodeID, &k.Source, &h); err != nil {
			return nil, err
		}
		out[k] = h
	}
	return out, rows.Err()
}

// IngestedFiles returns path -> tag for a podcast's files that ingest loaded with this format.
func (s Store) IngestedFiles(ctx context.Context, q Querier, podcastID int64, format int) (map[string]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT path, tag FROM ingested_files WHERE podcast_id = $1 AND format = $2`, podcastID, format)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, t string
		if err := rows.Scan(&p, &t); err != nil {
			return nil, err
		}
		out[p] = t
	}
	return out, rows.Err()
}

// RecordIngestedFiles remembers files as loaded (path -> tag), a few hundred per statement.
func (s Store) RecordIngestedFiles(ctx context.Context, q Querier, podcastID int64, files map[string]string, format int) error {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for start := 0; start < len(paths); start += episodeBatch {
		batch := paths[start:min(start+episodeBatch, len(paths))]
		var b strings.Builder
		b.WriteString(`INSERT INTO ingested_files (podcast_id, path, tag, format) VALUES `)
		args := []any{podcastID, format}
		for i, p := range batch {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "($1::bigint, $%d::text, $%d::text, $2::int)", len(args)+1, len(args)+2)
			args = append(args, p, files[p])
		}
		b.WriteString(` ON CONFLICT (podcast_id, path) DO UPDATE SET tag = EXCLUDED.tag, format = EXCLUDED.format, updated_at = now()`)
		if _, err := q.ExecContext(ctx, b.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// Transcript is a transcript as written by ingest; the JSON fields are already encoded.
type Transcript struct {
	Source          string
	Speakers        json.RawMessage
	SpeakerNames    json.RawMessage
	Segments        json.RawMessage
	SegmentCount    int
	WordCount       int
	DurationSeconds float64
	Provenance      json.RawMessage // may be nil
	ContentHash     string
}

// UpsertTranscript stores a transcript unless an identical one (same content hash) is already there.
// It reports whether the row was inserted or changed.
func (s Store) UpsertTranscript(ctx context.Context, q Querier, episodeID int64, t Transcript) (bool, error) {
	prov := sql.NullString{String: string(t.Provenance), Valid: len(t.Provenance) > 0}
	res, err := q.ExecContext(ctx, `
		INSERT INTO transcripts (episode_id, source, speakers, speaker_names, segments, segment_count, word_count,
		                         duration_seconds, provenance, content_hash)
		VALUES ($1, $2, $3::text::json, $4::text::json, $5::text::json, $6, $7, $8, $9::text::json, $10)
		ON CONFLICT (episode_id, source) DO UPDATE SET speakers = EXCLUDED.speakers, speaker_names = EXCLUDED.speaker_names,
			segments = EXCLUDED.segments, segment_count = EXCLUDED.segment_count, word_count = EXCLUDED.word_count,
			duration_seconds = EXCLUDED.duration_seconds, provenance = EXCLUDED.provenance,
			content_hash = EXCLUDED.content_hash, updated_at = now()
		WHERE transcripts.content_hash <> EXCLUDED.content_hash`,
		episodeID, t.Source, string(t.Speakers), string(t.SpeakerNames), string(t.Segments), int64(t.SegmentCount),
		int64(t.WordCount), t.DurationSeconds, prov, t.ContentHash)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Querier is satisfied by *sql.DB, *sql.Tx and *sql.Conn.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// --- reads (used by the API) ---------------------------------------------------------------------

// PodcastInfo is a podcast as returned by the API.
type PodcastInfo struct {
	ID                  int64  `json:"-"`
	Slug                string `json:"slug"`
	Title               string `json:"title"`
	Episodes            int64  `json:"episodes"`
	TranscribedEpisodes int64  `json:"transcribed_episodes"`
	LatestTranscribedAt string `json:"latest_transcribed_episode_at,omitempty"`
}

// podcastQuery selects podcasts with their counts; filter (if any) restricts both the podcasts and
// the episodes that are counted. One grouped pass over episodes keeps it cheap (and below
// PostgreSQL's JIT threshold, whose compile time would otherwise dominate).
func podcastQuery(filter string) string {
	inner, outer := "", ""
	if filter != "" {
		inner = " WHERE e.podcast_id = (SELECT id FROM podcasts WHERE " + filter + ")"
		outer = " WHERE p." + filter
	}
	return `SELECT p.id, p.slug, p.title, coalesce(s.episodes, 0), coalesce(s.transcribed, 0),
		to_char(s.latest AT TIME ZONE 'UTC', ` + isoUTC + `)
	FROM podcasts p LEFT JOIN (
		SELECT e.podcast_id, count(*) AS episodes, count(t.episode_id) AS transcribed,
		       max(e.published_at) FILTER (WHERE t.episode_id IS NOT NULL) AS latest
		FROM episodes e LEFT JOIN (SELECT DISTINCT episode_id FROM transcripts) t ON t.episode_id = e.id` + inner + `
		GROUP BY e.podcast_id) s ON s.podcast_id = p.id` + outer
}

func scanPodcast(sc interface{ Scan(...any) error }) (PodcastInfo, error) {
	var p PodcastInfo
	var latest sql.NullString
	err := sc.Scan(&p.ID, &p.Slug, &p.Title, &p.Episodes, &p.TranscribedEpisodes, &latest)
	p.LatestTranscribedAt = latest.String
	return p, err
}

// ListPodcasts returns podcasts by title; only those with transcripts unless all is set.
func (s Store) ListPodcasts(ctx context.Context, all bool) ([]PodcastInfo, error) {
	q := podcastQuery("")
	if !all {
		q += ` WHERE s.transcribed > 0`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY lower(p.title), p.slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PodcastInfo{}
	for rows.Next() {
		p, err := scanPodcast(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPodcast finds a podcast by slug.
func (s Store) GetPodcast(ctx context.Context, slug string) (PodcastInfo, error) {
	p, err := scanPodcast(s.DB.QueryRowContext(ctx, podcastQuery("slug = $1"), slug))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

// EpisodeInfo is an episode as returned by the API.
type EpisodeInfo struct {
	ID                int64           `json:"-"`
	Key               string          `json:"id"`
	Number            int64           `json:"number"`
	Title             string          `json:"title"`
	PublishedAt       string          `json:"published_at,omitempty"`
	EpisodeURL        string          `json:"episode_url,omitempty"`
	AudioURL          string          `json:"audio_url,omitempty"`
	TranscriptSource  string          `json:"transcript_source,omitempty"`
	TranscriptSources []string        `json:"transcript_sources"`
	Speakers          json.RawMessage `json:"speakers,omitempty"`
	SegmentCount      int64           `json:"segment_count,omitempty"`
	WordCount         int64           `json:"word_count,omitempty"`
	DurationSeconds   float64         `json:"duration_seconds,omitempty"`
}

// The preferred transcript of an episode: CastTrace's own (named speakers) first, then others by name.
const bestTranscript = `LEFT JOIN LATERAL (
	SELECT t.source, t.speaker_names::text AS speaker_names, t.segment_count, t.word_count, t.duration_seconds
	FROM transcripts t WHERE t.episode_id = e.id
	ORDER BY ` + sourceRank + ` LIMIT 1) bt ON true`

const episodeCols = `e.id, e.stable_key, e.number, e.title, ` + "%s" + `, e.episode_url, e.audio_url,
	bt.source, bt.speaker_names, bt.segment_count, bt.word_count, bt.duration_seconds,
	(SELECT string_agg(t.source, ',' ORDER BY ` + sourceRank + `) FROM transcripts t WHERE t.episode_id = e.id)`

func episodeSelect() string {
	return "SELECT " + replaceOnce(episodeCols, "%s", ts("e.published_at")) + " FROM episodes e " + bestTranscript
}

func replaceOnce(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

func scanEpisode(sc interface{ Scan(...any) error }) (EpisodeInfo, error) {
	var e EpisodeInfo
	var pub, eurl, aurl, src, names, sources sql.NullString
	var segs, words sql.NullInt64
	var dur sql.NullFloat64
	err := sc.Scan(&e.ID, &e.Key, &e.Number, &e.Title, &pub, &eurl, &aurl, &src, &names, &segs, &words, &dur, &sources)
	e.PublishedAt, e.EpisodeURL, e.AudioURL, e.TranscriptSource = pub.String, eurl.String, aurl.String, src.String
	if names.Valid {
		e.Speakers = json.RawMessage(names.String)
	}
	e.SegmentCount, e.WordCount, e.DurationSeconds = segs.Int64, words.Int64, dur.Float64
	e.TranscriptSources = []string{}
	if sources.String != "" {
		e.TranscriptSources = splitComma(sources.String)
	}
	return e, err
}

func splitComma(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == ',' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return out
}

// EpisodeQuery selects a page of a podcast's episodes.
type EpisodeQuery struct {
	PodcastID   int64
	All         bool // include episodes without a transcript
	OldestFirst bool
	Limit       int
	Offset      int
}

// ListEpisodes returns one page of episodes (newest first by default) and the total count.
func (s Store) ListEpisodes(ctx context.Context, q EpisodeQuery) ([]EpisodeInfo, int64, error) {
	where := ` WHERE e.podcast_id = $1`
	if !q.All {
		where += ` AND EXISTS (SELECT 1 FROM transcripts t WHERE t.episode_id = e.id)`
	}
	var total int64
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM episodes e`+where, q.PodcastID).Scan(&total); err != nil {
		return nil, 0, err
	}
	order := ` ORDER BY e.published_at DESC NULLS LAST, e.number DESC`
	if q.OldestFirst {
		order = ` ORDER BY e.published_at ASC NULLS FIRST, e.number ASC`
	}
	rows, err := s.DB.QueryContext(ctx, episodeSelect()+where+order+` LIMIT $2 OFFSET $3`,
		q.PodcastID, int64(q.Limit), int64(q.Offset))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []EpisodeInfo{}
	for rows.Next() {
		e, err := scanEpisode(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// GetEpisode finds an episode by its stable id, or by its number when ref is all digits.
func (s Store) GetEpisode(ctx context.Context, podcastID int64, ref string) (EpisodeInfo, error) {
	q := episodeSelect() + ` WHERE e.podcast_id = $1 AND e.stable_key = $2`
	args := []any{podcastID, ref}
	if n, err := strconv.ParseInt(ref, 10, 32); err == nil && n >= 0 { // numbers are int4 in the table
		q = episodeSelect() + ` WHERE e.podcast_id = $1 AND (e.number = $2 OR e.stable_key = $3) ORDER BY (e.stable_key = $3) DESC LIMIT 1`
		args = []any{podcastID, n, ref}
	}
	e, err := scanEpisode(s.DB.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	}
	return e, err
}

// TranscriptDoc is a stored transcript with its JSON parts left encoded.
type TranscriptDoc struct {
	Source          string
	Speakers        json.RawMessage
	Segments        json.RawMessage
	Provenance      json.RawMessage
	SegmentCount    int64
	WordCount       int64
	DurationSeconds float64
	ContentHash     string
	UpdatedAt       string
}

// GetTranscript returns an episode's transcript from source, or its preferred one when source is "".
func (s Store) GetTranscript(ctx context.Context, episodeID int64, source string) (TranscriptDoc, error) {
	var d TranscriptDoc
	var prov sql.NullString
	var dur sql.NullFloat64
	var speakers, segments string
	err := s.DB.QueryRowContext(ctx, `
		SELECT t.source, t.speakers::text, t.segments::text, t.provenance::text, t.segment_count, t.word_count,
		       t.duration_seconds, t.content_hash, `+ts("t.updated_at")+`
		FROM transcripts t WHERE t.episode_id = $1 AND ($2 = '' OR t.source = $2)
		ORDER BY `+sourceRank+` LIMIT 1`, episodeID, source).
		Scan(&d.Source, &speakers, &segments, &prov, &d.SegmentCount, &d.WordCount, &dur, &d.ContentHash, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	d.Speakers, d.Segments, d.DurationSeconds = json.RawMessage(speakers), json.RawMessage(segments), dur.Float64
	if prov.Valid {
		d.Provenance = json.RawMessage(prov.String)
	}
	return d, err
}

// --- reads for search ----------------------------------------------------------------------------

// EpisodeRef names an episode the way the search index does: podcast slug and stable key.
type EpisodeRef struct{ Podcast, Key string }

// EpisodeBrief is the part of an episode a search result shows.
type EpisodeBrief struct {
	PodcastSlug, PodcastTitle string
	Key                       string
	Number                    int64
	Title, PublishedAt        string
	EpisodeURL, AudioURL      string
}

// valuesList writes "($1::text, $2::text), ..." for pairs and returns the arguments.
func valuesList(b *strings.Builder, pairs [][2]string) []any {
	args := make([]any, 0, 2*len(pairs))
	for i, p := range pairs {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(b, "($%d::text, $%d::text)", len(args)+1, len(args)+2)
		args = append(args, p[0], p[1])
	}
	return args
}

// EpisodesByRef returns the current details of the given episodes in one query; episodes that are
// not in the database (not ingested yet, or removed) are missing from the map.
func (s Store) EpisodesByRef(ctx context.Context, refs []EpisodeRef) (map[EpisodeRef]EpisodeBrief, error) {
	out := map[EpisodeRef]EpisodeBrief{}
	seen := map[EpisodeRef]bool{}
	var pairs [][2]string
	for _, r := range refs {
		if !seen[r] && r.Podcast != "" && r.Key != "" {
			seen[r] = true
			pairs = append(pairs, [2]string{r.Podcast, r.Key})
		}
	}
	if len(pairs) == 0 {
		return out, nil
	}
	var b strings.Builder
	b.WriteString(`SELECT p.slug, p.title, e.stable_key, e.number, e.title, ` + ts("e.published_at") + `, e.episode_url, e.audio_url
		FROM (VALUES `)
	args := valuesList(&b, pairs)
	b.WriteString(`) v(slug, key) JOIN podcasts p ON p.slug = v.slug JOIN episodes e ON e.podcast_id = p.id AND e.stable_key = v.key`)
	rows, err := s.DB.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e EpisodeBrief
		var pub, eurl, aurl sql.NullString
		if err := rows.Scan(&e.PodcastSlug, &e.PodcastTitle, &e.Key, &e.Number, &e.Title, &pub, &eurl, &aurl); err != nil {
			return nil, err
		}
		e.PublishedAt, e.EpisodeURL, e.AudioURL = pub.String, eurl.String, aurl.String
		out[EpisodeRef{e.PodcastSlug, e.Key}] = e
	}
	return out, rows.Err()
}

// PodcastTitles returns slug -> title for the given slugs that exist.
func (s Store) PodcastTitles(ctx context.Context, slugs []string) (map[string]string, error) {
	out := map[string]string{}
	var pairs [][2]string
	for _, sl := range slugs {
		pairs = append(pairs, [2]string{sl, ""})
	}
	if len(pairs) == 0 {
		return out, nil
	}
	var b strings.Builder
	b.WriteString(`SELECT p.slug, p.title FROM (VALUES `)
	args := valuesList(&b, pairs)
	b.WriteString(`) v(slug, unused) JOIN podcasts p ON p.slug = v.slug`)
	rows, err := s.DB.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug, title string
		if err := rows.Scan(&slug, &title); err != nil {
			return nil, err
		}
		out[slug] = title
	}
	return out, rows.Err()
}
