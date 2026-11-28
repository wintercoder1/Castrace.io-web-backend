// Package ingest loads a CastTrace PodcastData folder into the database.
//
// For every show folder that has a catalog_all.json it upserts the podcast, every catalog episode,
// and every transcript found in:
//
//	<Show>/audio_pipeline/metadata/NNNN.json   CastTrace audio pipeline (named speakers)
//	<Show>/metadata/NNNN.json                  downloaded transcripts (when they contain segments)
//
// Re-running is safe: unchanged rows are left alone (transcripts are compared by content hash).
package ingest

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"casttrace.io/api/internal/store"
)

// Options controls a run.
type Options struct {
	DataRoot string   // the PodcastData folder
	Shows    []string // limit to these folders or slugs (empty: all)
	Log      io.Writer
}

// Stats counts what a run did.
type Stats struct {
	Podcasts, Episodes, EpisodesChanged     int
	Transcripts, TranscriptsChanged, Errors int
}

func (s Stats) String() string {
	return fmt.Sprintf("%d podcasts | %d episodes (%d new or changed) | %d transcripts (%d new or changed) | %d files skipped",
		s.Podcasts, s.Episodes, s.EpisodesChanged, s.Transcripts, s.TranscriptsChanged, s.Errors)
}

// Run ingests every show under opts.DataRoot.
func Run(ctx context.Context, db *sql.DB, opts Options) (Stats, error) {
	var total Stats
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	entries, err := os.ReadDir(opts.DataRoot)
	if err != nil {
		return total, err
	}
	want := map[string]bool{}
	for _, s := range opts.Shows {
		want[strings.ToLower(s)] = true
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		dir := filepath.Join(opts.DataRoot, e.Name())
		cat, err := readCatalog(dir)
		if err != nil {
			if !os.IsNotExist(err) {
				fmt.Fprintf(opts.Log, "%s: skipped (%v)\n", e.Name(), err)
				total.Errors++
			}
			continue
		}
		slug := cat.slug(e.Name())
		if len(want) > 0 && !want[strings.ToLower(e.Name())] && !want[slug] {
			continue
		}
		st, err := show(ctx, db, dir, e.Name(), cat, opts.Log)
		if err != nil {
			return total, fmt.Errorf("%s: %w", e.Name(), err)
		}
		fmt.Fprintf(opts.Log, "%s: %s\n", e.Name(), st)
		total.Podcasts += st.Podcasts
		total.Episodes += st.Episodes
		total.EpisodesChanged += st.EpisodesChanged
		total.Transcripts += st.Transcripts
		total.TranscriptsChanged += st.TranscriptsChanged
		total.Errors += st.Errors
	}
	return total, nil
}

// --- catalog ------------------------------------------------------------------------------------

type catalog struct {
	PodcastID string                  `json:"podcast_id"`
	Title     string                  `json:"title"`
	Source    any                     `json:"source"`
	Episodes  map[string]catalogEntry `json:"episodes"`
}

type catalogEntry struct {
	Episode     flexInt `json:"episode"`
	Title       string  `json:"title"`
	GUID        string  `json:"guid"`
	PublishedAt string  `json:"published_at"`
	Published   string  `json:"published"`
	EpisodeURL  string  `json:"episode_url"`
	AudioURL    string  `json:"audio_url"`
	StableKey   string  `json:"stable_key"`
}

// flexInt accepts 12 and "12".
type flexInt int64

func (f *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" || s == "None" {
		return nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil // non-numeric episode ids are ignored, not fatal
	}
	*f = flexInt(n)
	return nil
}

func readCatalog(dir string) (*catalog, error) {
	b, err := os.ReadFile(filepath.Join(dir, "catalog_all.json"))
	if err != nil {
		return nil, err
	}
	var c catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("catalog_all.json: %w", err)
	}
	return &c, nil
}

func (c *catalog) slug(folder string) string {
	if c.PodcastID != "" {
		return c.PodcastID
	}
	return strings.ToLower(folder)
}

func (c *catalog) title(folder string) string {
	if c.Title != "" {
		return c.Title
	}
	return strings.ReplaceAll(folder, "_", " ")
}

func (c *catalog) feedURL() string {
	if s, ok := c.Source.(string); ok && strings.HasPrefix(s, "http") {
		return s
	}
	if m, ok := c.Source.(map[string]any); ok {
		for _, k := range []string{"feed_url", "url", "source_url"} {
			if s, ok := m[k].(string); ok && strings.HasPrefix(s, "http") {
				return s
			}
		}
	}
	return ""
}

// stableKey is the episode's permanent id: the crawler's stable_key, else derived from the GUID
// (or URL), so it survives renumbering.
func stableKey(key, guid, url string, number int64) string {
	if key != "" {
		return key
	}
	for _, s := range []string{guid, url} {
		if s != "" {
			h := sha1.Sum([]byte(s))
			return hex.EncodeToString(h[:10])
		}
	}
	return "n" + strconv.FormatInt(number, 10)
}

// isoTime turns the feed's date formats into RFC 3339 UTC ("" when unknown).
func isoTime(s string) string {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, time.RFC1123Z, time.RFC1123,
		"Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST", "2006-01-02T15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format(time.RFC3339)
		}
	}
	return ""
}

// --- transcripts --------------------------------------------------------------------------------

type metaFile struct {
	Episode     flexInt                    `json:"episode"`
	Title       string                     `json:"title"`
	GUID        string                     `json:"guid"`
	PublishedAt string                     `json:"published_at"`
	EpisodeURL  string                     `json:"episode_url"`
	AudioURL    string                     `json:"audio_url"`
	Source      string                     `json:"source"`
	Speakers    map[string]pipelineSpeaker `json:"speakers"`
	Provenance  json.RawMessage            `json:"provenance"`
	Segments    []rawSegment               `json:"segments"`
}

type pipelineSpeaker struct {
	Name    *string  `json:"name"`
	Source  string   `json:"source"`
	Seconds float64  `json:"seconds"`
	Score   *float64 `json:"score"`
}

type rawSegment struct {
	Text    string   `json:"text"`
	Speaker *string  `json:"speaker"`
	Label   *string  `json:"source_speaker_label"`
	Start   *float64 `json:"start"`
	End     *float64 `json:"end"`
	StartS  *float64 `json:"start_seconds"`
	EndS    *float64 `json:"end_seconds"`
}

// Segment is one line of a transcript as served by the API.
type Segment struct {
	Start        float64 `json:"start"`
	End          float64 `json:"end"`
	Speaker      *string `json:"speaker"`
	SpeakerLabel *string `json:"speaker_label"`
	Text         string  `json:"text"`
}

// Speaker describes one voice in a transcript.
type Speaker struct {
	Label   *string  `json:"label"`
	Name    *string  `json:"name"`
	Seconds float64  `json:"seconds"`
	NamedBy *string  `json:"named_by"`
	Score   *float64 `json:"score,omitempty"`
}

func round3(f float64) float64 { return math.Round(f*1000) / 1000 }

// placeholder matches diarization labels and "unknown" markers that some published transcripts put
// where a speaker's name belongs.
var placeholder = regexp.MustCompile(`(?i)^(speaker[ _-]?\d+|unknown( speaker)?|unidentified( speaker)?)$`)

type voice struct{ label, name string }

func first(ps ...*float64) float64 {
	for _, p := range ps {
		if p != nil {
			return *p
		}
	}
	return 0
}

// buildTranscript turns a metadata file into the stored form; ok is false when it has no segments.
func buildTranscript(m *metaFile, pipeline bool) (store.Transcript, bool, error) {
	var t store.Transcript
	if len(m.Segments) == 0 {
		return t, false, nil
	}
	segs := make([]Segment, 0, len(m.Segments))
	words, dur := 0, 0.0
	talk := map[voice]float64{}
	for _, s := range m.Segments {
		start, end := round3(first(s.Start, s.StartS)), round3(first(s.End, s.EndS))
		seg := Segment{Start: start, End: end, Speaker: s.Speaker, SpeakerLabel: s.Label, Text: strings.TrimSpace(s.Text)}
		if seg.Speaker != nil && strings.TrimSpace(*seg.Speaker) == "" {
			seg.Speaker = nil
		}
		if !pipeline && seg.Speaker != nil && placeholder.MatchString(*seg.Speaker) {
			// "SPEAKER_03" or "Unknown" is a label, not a name: keep the API's rule that speaker is a
			// real name or null.
			seg.SpeakerLabel, seg.Speaker = seg.Speaker, nil
		}
		segs = append(segs, seg)
		words += len(strings.Fields(seg.Text))
		dur = math.Max(dur, end)
		if !pipeline && (seg.Speaker != nil || seg.SpeakerLabel != nil) {
			talk[voice{str(seg.SpeakerLabel), str(seg.Speaker)}] += math.Max(0, end-start)
		}
	}
	var speakers []Speaker
	if pipeline {
		for label, sp := range m.Speakers {
			label := label
			s := Speaker{Label: &label, Name: sp.Name, Seconds: math.Round(sp.Seconds*10) / 10}
			if sp.Name != nil && *sp.Name != "" {
				by := sp.Source
				s.NamedBy, s.Score = &by, sp.Score
			} else {
				s.Name = nil
			}
			speakers = append(speakers, s)
		}
	} else {
		for v, secs := range talk {
			s := Speaker{Seconds: math.Round(secs*10) / 10}
			if v.label != "" {
				label := v.label
				s.Label = &label
			}
			if v.name != "" {
				name, by := v.name, "transcript"
				s.Name, s.NamedBy = &name, &by
			}
			speakers = append(speakers, s)
		}
	}
	sort.Slice(speakers, func(i, j int) bool {
		if speakers[i].Seconds != speakers[j].Seconds {
			return speakers[i].Seconds > speakers[j].Seconds
		}
		return str(speakers[i].Label)+str(speakers[i].Name) < str(speakers[j].Label)+str(speakers[j].Name)
	})
	names := []string{}
	seen := map[string]bool{}
	for _, s := range speakers {
		if s.Name != nil && !seen[*s.Name] {
			seen[*s.Name] = true
			names = append(names, *s.Name)
		}
	}
	if speakers == nil {
		speakers = []Speaker{}
	}
	var err error
	if t.Segments, err = marshal(segs); err != nil {
		return t, false, err
	}
	if t.Speakers, err = marshal(speakers); err != nil {
		return t, false, err
	}
	if t.SpeakerNames, err = marshal(names); err != nil {
		return t, false, err
	}
	t.Source = store.SourcePipeline
	if !pipeline {
		t.Source = m.Source
		if t.Source == "" {
			t.Source = "official"
		}
		prov, _ := json.Marshal(map[string]string{"source": t.Source, "episode_url": m.EpisodeURL})
		t.Provenance = prov
	} else if len(m.Provenance) > 0 && string(m.Provenance) != "null" {
		var c bytes.Buffer
		if err := json.Compact(&c, m.Provenance); err != nil {
			return t, false, err
		}
		t.Provenance = c.Bytes()
	}
	t.SegmentCount, t.WordCount, t.DurationSeconds = len(segs), words, round3(dur)
	h := sha256.New()
	h.Write([]byte(t.Source))
	h.Write(t.Speakers)
	h.Write(t.Segments)
	t.ContentHash = hex.EncodeToString(h.Sum(nil))
	return t, true, nil
}

// marshal encodes JSON without escaping <, > and & (transcripts are served as JSON, not HTML).
func marshal(v any) (json.RawMessage, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// --- one show -----------------------------------------------------------------------------------

func show(ctx context.Context, db *sql.DB, dir, folder string, cat *catalog, log io.Writer) (Stats, error) {
	var st Stats
	s := store.Store{DB: db}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	pid, err := s.UpsertPodcast(ctx, tx, store.Podcast{Slug: cat.slug(folder), Folder: folder, Title: cat.title(folder), FeedURL: cat.feedURL()})
	if err != nil {
		return st, err
	}
	st.Podcasts = 1

	// Episodes: the catalog first, then any transcript whose episode the catalog does not list.
	var eps []store.Episode
	keyOf := map[int64]string{} // episode number -> stable key
	seen := map[string]int64{}  // stable key -> episode number that claimed it
	add := func(e store.Episode) {
		if prev, dup := seen[e.StableKey]; dup {
			fmt.Fprintf(log, "  episodes %d and %d share id %s; keeping %d\n", prev, e.Number, e.StableKey, prev)
			keyOf[e.Number] = e.StableKey
			return
		}
		seen[e.StableKey] = e.Number
		keyOf[e.Number] = e.StableKey
		eps = append(eps, e)
	}
	nums := make([]int64, 0, len(cat.Episodes))
	byNum := map[int64]catalogEntry{}
	for k, e := range cat.Episodes {
		n := int64(e.Episode)
		if v, err := strconv.ParseInt(k, 10, 64); err == nil && n == 0 {
			n = v
		}
		if _, dup := byNum[n]; !dup {
			nums = append(nums, n)
		}
		byNum[n] = e
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	for _, n := range nums {
		e := byNum[n]
		pub := isoTime(e.PublishedAt)
		if pub == "" {
			pub = isoTime(e.Published)
		}
		add(store.Episode{StableKey: stableKey(e.StableKey, e.GUID, e.EpisodeURL, n), Number: n, GUID: e.GUID,
			Title: titleOr(e.Title, n), PublishedAt: pub, EpisodeURL: e.EpisodeURL, AudioURL: e.AudioURL})
	}

	type pending struct {
		number int64
		file   string
		t      store.Transcript
	}
	var transcripts []pending
	for _, src := range []struct {
		sub      string
		pipeline bool
	}{{filepath.Join("audio_pipeline", "metadata"), true}, {"metadata", false}} {
		files, err := filepath.Glob(filepath.Join(dir, src.sub, "[0-9]*.json"))
		if err != nil {
			return st, err
		}
		sort.Strings(files)
		for _, f := range files {
			b, err := os.ReadFile(f)
			var m metaFile
			if err == nil {
				err = json.Unmarshal(b, &m)
			}
			var t store.Transcript
			ok := false
			if err == nil {
				t, ok, err = buildTranscript(&m, src.pipeline)
			}
			if err != nil {
				fmt.Fprintf(log, "  skip %s: %v\n", f, err)
				st.Errors++
				continue
			}
			if !ok {
				continue // crawler bookkeeping without a transcript
			}
			n := int64(m.Episode)
			if n == 0 {
				n, _ = strconv.ParseInt(strings.TrimSuffix(filepath.Base(f), ".json"), 10, 64)
			}
			if _, known := keyOf[n]; !known {
				add(store.Episode{StableKey: stableKey("", m.GUID, m.EpisodeURL, n), Number: n, GUID: m.GUID,
					Title: titleOr(m.Title, n), PublishedAt: isoTime(m.PublishedAt), EpisodeURL: m.EpisodeURL, AudioURL: m.AudioURL})
			}
			transcripts = append(transcripts, pending{n, f, t})
		}
	}

	changed, err := s.UpsertEpisodes(ctx, tx, pid, eps)
	if err != nil {
		return st, fmt.Errorf("episodes: %w", err)
	}
	st.Episodes, st.EpisodesChanged = len(eps), changed
	ids, err := s.EpisodeIDs(ctx, tx, pid)
	if err != nil {
		return st, err
	}
	hashes, err := s.TranscriptHashes(ctx, tx, pid)
	if err != nil {
		return st, err
	}
	for _, p := range transcripts {
		eid := ids[keyOf[p.number]]
		st.Transcripts++
		if hashes[store.TranscriptKey{EpisodeID: eid, Source: p.t.Source}] == p.t.ContentHash {
			continue // unchanged: don't send it again
		}
		ch, err := s.UpsertTranscript(ctx, tx, eid, p.t)
		if err != nil {
			return st, fmt.Errorf("transcript %s: %w", p.file, err)
		}
		if ch {
			st.TranscriptsChanged++
		}
	}
	return st, tx.Commit()
}

func titleOr(t string, n int64) string {
	if t = strings.TrimSpace(t); t != "" {
		return t
	}
	return fmt.Sprintf("Episode %d", n)
}
