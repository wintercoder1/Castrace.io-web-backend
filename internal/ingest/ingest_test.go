package ingest

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"casttrace.io/api/internal/s3"
	"casttrace.io/api/internal/store"
	"casttrace.io/api/internal/testdb"
)

const fixtures = "../../testdata/PodcastData"

func readMeta(t *testing.T, path string) *metaFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixtures, path))
	if err != nil {
		t.Fatal(err)
	}
	var m metaFile
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestBuildTranscriptPipeline(t *testing.T) {
	tr, ok, err := buildTranscript(readMeta(t, "Demo_Show/audio_pipeline/metadata/0001.json"), true)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if tr.Source != store.SourcePipeline || tr.SegmentCount != 3 || tr.WordCount != 13 || tr.DurationSeconds != 3725 {
		t.Errorf("summary: %+v", tr)
	}
	if got := string(tr.SpeakerNames); got != `["Alice Host","Bob Guest"]` {
		t.Errorf("names %s", got)
	}
	want := `[{"label":"SPEAKER_00","name":"Alice Host","seconds":61.3,"named_by":"voice_match","score":0.91},` +
		`{"label":"SPEAKER_02","name":"Bob Guest","seconds":30,"named_by":"manual"},` +
		`{"label":"SPEAKER_01","name":null,"seconds":12,"named_by":null}]`
	if got := string(tr.Speakers); got != want {
		t.Errorf("speakers\n got %s\nwant %s", got, want)
	}
	if !strings.HasPrefix(string(tr.Segments), `[{"start":0,"end":4.5,"speaker":"Alice Host","speaker_label":"SPEAKER_00","text":"Welcome to the show."}`) {
		t.Errorf("segments %s", tr.Segments)
	}
	if !strings.Contains(string(tr.Segments), `{"start":9.25,"end":3725,"speaker":null,"speaker_label":"SPEAKER_01","text":"Unknown voice here."}`) {
		t.Errorf("unnamed segment %s", tr.Segments)
	}
	if string(tr.Provenance) != `{"tool":"casttrace_audio_pipeline","method":"D"}` {
		t.Errorf("provenance %s", tr.Provenance)
	}
	again, _, _ := buildTranscript(readMeta(t, "Demo_Show/audio_pipeline/metadata/0001.json"), true)
	if again.ContentHash != tr.ContentHash || len(tr.ContentHash) != 64 {
		t.Errorf("hash not stable: %s vs %s", tr.ContentHash, again.ContentHash)
	}
}

func TestBuildTranscriptOfficial(t *testing.T) {
	tr, ok, err := buildTranscript(readMeta(t, "Demo_Show/metadata/0001.json"), false)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if tr.Source != "official" || string(tr.SpeakerNames) != `["ALICE","BOB"]` {
		t.Errorf("%s %s", tr.Source, tr.SpeakerNames)
	}
	if got := string(tr.Speakers); got != `[{"label":null,"name":"ALICE","seconds":5,"named_by":"transcript"},{"label":null,"name":"BOB","seconds":4,"named_by":"transcript"}]` {
		t.Errorf("speakers %s", got)
	}
	if !strings.HasPrefix(string(tr.Segments), `[{"start":0,"end":5,"speaker":"ALICE","speaker_label":null,"text":"Welcome to the show."}`) {
		t.Errorf("segments %s", tr.Segments)
	}
	// Whisper transcripts have no speakers at all.
	tr, _, _ = buildTranscript(readMeta(t, "Lex_Style/metadata/0001.json"), false)
	if tr.Source != "whisper_huggingface" || string(tr.Speakers) != `[]` || string(tr.SpeakerNames) != `[]` || tr.DurationSeconds != 10.88 {
		t.Errorf("whisper: %+v", tr)
	}
	// Crawler bookkeeping files carry no transcript.
	if _, ok, err := buildTranscript(readMeta(t, "Demo_Show/metadata/0003.json"), false); ok || err != nil {
		t.Errorf("bookkeeping file: ok=%v err=%v", ok, err)
	}
}

func TestPlaceholderSpeakers(t *testing.T) {
	sp := func(s string) *string { return &s }
	f := func(v float64) *float64 { return &v }
	m := &metaFile{Source: "official", Segments: []rawSegment{
		{Text: "a", Speaker: sp("SPEAKER_03"), StartS: f(0), EndS: f(2)},
		{Text: "b", Speaker: sp("Unknown"), StartS: f(2), EndS: f(3)},
		{Text: "c", Speaker: sp("Jane Doe"), StartS: f(3), EndS: f(7)},
		{Text: "d", Speaker: sp("  "), StartS: f(7), EndS: f(8)},
	}}
	tr, _, err := buildTranscript(m, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(tr.Segments); got != `[{"start":0,"end":2,"speaker":null,"speaker_label":"SPEAKER_03","text":"a"},`+
		`{"start":2,"end":3,"speaker":null,"speaker_label":"Unknown","text":"b"},`+
		`{"start":3,"end":7,"speaker":"Jane Doe","speaker_label":null,"text":"c"},`+
		`{"start":7,"end":8,"speaker":null,"speaker_label":null,"text":"d"}]` {
		t.Errorf("segments %s", got)
	}
	if got := string(tr.Speakers); got != `[{"label":null,"name":"Jane Doe","seconds":4,"named_by":"transcript"},`+
		`{"label":"SPEAKER_03","name":null,"seconds":2,"named_by":null},{"label":"Unknown","name":null,"seconds":1,"named_by":null}]` {
		t.Errorf("speakers %s", got)
	}
	if string(tr.SpeakerNames) != `["Jane Doe"]` {
		t.Errorf("names %s", tr.SpeakerNames)
	}
	for _, s := range []string{"SPEAKER_1", "speaker 12", "Speaker-3", "UNKNOWN", "unknown speaker", "Unidentified"} {
		if !placeholder.MatchString(s) {
			t.Errorf("%q should be a placeholder", s)
		}
	}
	for _, s := range []string{"Speaker Pelosi", "Unknown Mortal Orchestra", "DUBNER", "Brit Prawat"} {
		if placeholder.MatchString(s) {
			t.Errorf("%q is a name", s)
		}
	}
}

func TestIsoTimeAndStableKey(t *testing.T) {
	for in, want := range map[string]string{
		"2026-11-13T10:00:00-05:00":       "2026-11-13T15:00:00Z",
		"2026-11-13T10:00:00.123456Z":     "2026-11-13T10:00:00Z",
		"Thu, 07 Nov 2019 17:47:59 +0000": "2019-11-07T17:47:59Z",
		"Fri, 8 Nov 2019 09:00:00 -0500":  "2019-11-08T14:00:00Z",
		"2026-01-02":                      "2026-01-02T00:00:00Z",
		"":                                "",
		"next tuesday":                    "",
	} {
		if got := isoTime(in); got != want {
			t.Errorf("isoTime(%q) = %q, want %q", in, got, want)
		}
	}
	if stableKey("given", "g", "u", 1) != "given" || stableKey("", "", "", 5) != "n5" {
		t.Error("stableKey fallbacks")
	}
	a, b := stableKey("", "https://lex.example/?p=1", "", 1), stableKey("", "https://lex.example/?p=1", "other", 99)
	if a != b || len(a) != 20 {
		t.Errorf("guid keys %q %q", a, b)
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRun(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	root := t.TempDir()
	copyTree(t, fixtures, root)
	var log strings.Builder

	st, err := Run(ctx, d, Options{DataRoot: root, Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{Podcasts: 2, Episodes: 6, EpisodesChanged: 6, Transcripts: 5, TranscriptsChanged: 5, Errors: 1}
	// 7 transcript files: 5 transcripts, 1 bookkeeping file without one, 1 malformed (Lex_Style 0002)
	if st != want {
		t.Fatalf("first run %+v, want %+v\n%s", st, want, log.String())
	}
	if !strings.Contains(log.String(), "0002.json") {
		t.Errorf("the malformed file is not reported:\n%s", log.String())
	}

	// Nothing changed: no transcript file is read again (only the malformed one, which is retried).
	st, err = Run(ctx, d, Options{DataRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	// (5 episodes: Lex_Style's episode 7 is only known from its transcript file, which was skipped; it stays in the database)
	if want := (Stats{Podcasts: 2, Episodes: 5, Unchanged: 6, Errors: 1}); st != want {
		t.Errorf("second run %+v, want %+v", st, want)
	}
	// --full reads everything again but still writes nothing.
	if st, _ = Run(ctx, d, Options{DataRoot: root, Full: true}); st.Transcripts != 5 || st.TranscriptsChanged != 0 || st.Unchanged != 0 {
		t.Errorf("full run %+v", st)
	}

	// A renamed speaker and a retitled episode are picked up; only those rows change.
	p := filepath.Join(root, "Demo_Show/audio_pipeline/metadata/0002.json")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.ReplaceAll(string(b), "Alice Host", "Alice H.")), 0o644)
	p = filepath.Join(root, "Lex_Style/catalog_all.json")
	b, _ = os.ReadFile(p)
	os.WriteFile(p, []byte(strings.Replace(string(b), "Talk One", "Talk One (remastered)", 1)), 0o644)
	st, err = Run(ctx, d, Options{DataRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if st.EpisodesChanged != 1 || st.TranscriptsChanged != 1 || st.Transcripts != 1 || st.Unchanged != 5 {
		t.Errorf("third run %+v", st)
	}

	s := store.Store{DB: d}
	lex, err := s.GetPodcast(ctx, "lex_style")
	if err != nil || lex.Title != "Lex Style" || lex.Episodes != 3 || lex.TranscribedEpisodes != 2 {
		t.Fatalf("lex %+v %v", lex, err)
	}
	e2, err := s.GetEpisode(ctx, lex.ID, "2")
	if err != nil || e2.Title != "Episode 2" || e2.PublishedAt != "2019-11-08T14:00:00Z" || len(e2.TranscriptSources) != 0 {
		t.Errorf("untitled episode %+v %v", e2, err)
	}
	e7, err := s.GetEpisode(ctx, lex.ID, "7")
	if err != nil || e7.Title != "Not in the catalog" || e7.TranscriptSource != "official" {
		t.Errorf("episode only known from its transcript %+v %v", e7, err)
	}

	// --show limits the run to the named shows (folder or slug).
	for _, only := range [][]string{{"lex_style"}, {"Lex_Style"}} {
		st, err = Run(ctx, d, Options{DataRoot: root, Shows: only})
		if err != nil || st.Podcasts != 1 || st.Episodes != 2 {
			t.Errorf("--show %v: %+v %v", only, st, err)
		}
	}
}

// fakeS3 serves a folder the way S3 does (path-style ListObjectsV2 and GetObject), counting GETs.
type fakeS3 struct {
	root, bucket, prefix string
	mu                   sync.Mutex
	gets                 []string
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDTEST/") {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket != f.bucket {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if key == "" {
		q := r.URL.Query()
		prefix, delim := q.Get("prefix"), q.Get("delimiter")
		type obj struct{ Key, ETag string }
		var res struct {
			XMLName        xml.Name `xml:"ListBucketResult"`
			Contents       []obj
			CommonPrefixes []struct{ Prefix string }
		}
		seen := map[string]bool{}
		filepath.Walk(f.root, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(f.root, p)
			k := f.prefix + filepath.ToSlash(rel)
			if !strings.HasPrefix(k, prefix) {
				return nil
			}
			if rest := k[len(prefix):]; delim != "" && strings.Contains(rest, delim) {
				if d := prefix + rest[:strings.Index(rest, delim)+1]; !seen[d] {
					seen[d] = true
					res.CommonPrefixes = append(res.CommonPrefixes, struct{ Prefix string }{d})
				}
				return nil
			}
			b, _ := os.ReadFile(p)
			res.Contents = append(res.Contents, obj{k, fmt.Sprintf(`"%x"`, md5.Sum(b))})
			return nil
		})
		xml.NewEncoder(w).Encode(res)
		return
	}
	f.mu.Lock()
	f.gets = append(f.gets, strings.TrimPrefix(key, f.prefix))
	f.mu.Unlock()
	b, err := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(strings.TrimPrefix(key, f.prefix))))
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(b)))
	w.Write(b)
}

func (f *fakeS3) takeGets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	g := f.gets
	f.gets = nil
	sort.Strings(g)
	return g
}

func TestRunFromS3(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	root := t.TempDir()
	copyTree(t, fixtures, root)
	fake := &fakeS3{root: root, bucket: "casttrace.io-bucket", prefix: "casttrace/PodcastData/"}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := &s3.Client{Bucket: fake.bucket, Region: "us-east-1", Endpoint: srv.URL, HTTP: srv.Client()}
	c.SetCredentials(s3.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "x"})
	src := &S3Source{Client: c, Prefix: "casttrace/PodcastData/"}
	if src.Name() != "s3://casttrace.io-bucket/casttrace/PodcastData/" {
		t.Error(src.Name())
	}

	st, err := Run(ctx, d, Options{Source: src})
	if err != nil {
		t.Fatal(err)
	}
	if want := (Stats{Podcasts: 2, Episodes: 6, EpisodesChanged: 6, Transcripts: 5, TranscriptsChanged: 5, Errors: 1}); st != want {
		t.Fatalf("first run from S3 %+v, want %+v", st, want)
	}
	if got := len(fake.takeGets()); got != 2+7+1 { // 2 catalogs + 7 transcript files + No_Catalog's missing catalog
		t.Errorf("first run downloaded %d files", got)
	}

	// Unchanged: only the catalogs (and the malformed file, which is retried) are downloaded.
	st, _ = Run(ctx, d, Options{Source: src})
	if st.Unchanged != 6 || st.Transcripts != 0 {
		t.Errorf("second run %+v", st)
	}
	if got := strings.Join(fake.takeGets(), " "); got != "Demo_Show/catalog_all.json Lex_Style/catalog_all.json Lex_Style/metadata/0002.json No_Catalog/catalog_all.json" {
		t.Errorf("second run downloaded %s", got)
	}

	// One transcript renamed in S3: only that file is downloaded and rewritten.
	p := filepath.Join(root, "Demo_Show/audio_pipeline/metadata/0002.json")
	b, _ := os.ReadFile(p)
	os.WriteFile(p, []byte(strings.ReplaceAll(string(b), "Alice Host", "Alice H.")), 0o644)
	st, _ = Run(ctx, d, Options{Source: src, Shows: []string{"demo_show"}})
	if st.Podcasts != 1 || st.Transcripts != 1 || st.TranscriptsChanged != 1 || st.Unchanged != 3 {
		t.Errorf("third run %+v", st)
	}
	if got := strings.Join(fake.takeGets(), " "); got != "Demo_Show/audio_pipeline/metadata/0002.json Demo_Show/catalog_all.json" {
		t.Errorf("third run downloaded %s", got) // demo_show matches the folder Demo_Show: no other catalog is read
	}
	tr, err := store.Store{DB: d}.GetTranscript(ctx, mustEpisode(t, d, "demo_show", "2"), "")
	if err != nil || !strings.Contains(string(tr.Speakers), "Alice H.") {
		t.Errorf("renamed transcript not loaded: %s %v", tr.Speakers, err)
	}

	// A folder filter needs no other catalog; a value that is no folder name may be a slug, so
	// then the catalogs are read to look for it.
	Run(ctx, d, Options{Source: src, Shows: []string{"Lex_Style"}})
	if got := strings.Join(fake.takeGets(), " "); got != "Lex_Style/catalog_all.json Lex_Style/metadata/0002.json" {
		t.Errorf("folder filter downloaded %s", got)
	}
	if st, _ = Run(ctx, d, Options{Source: src, Shows: []string{"no_such_show"}}); st.Podcasts != 0 {
		t.Errorf("unknown show: %+v", st)
	}
	if got := strings.Join(fake.takeGets(), " "); got != "Demo_Show/catalog_all.json Lex_Style/catalog_all.json No_Catalog/catalog_all.json" {
		t.Errorf("slug search downloaded %s", got)
	}
}

func mustEpisode(t *testing.T, d *sql.DB, slug, ref string) int64 {
	t.Helper()
	s := store.Store{DB: d}
	p, err := s.GetPodcast(context.Background(), slug)
	if err != nil {
		t.Fatal(err)
	}
	e, err := s.GetEpisode(context.Background(), p.ID, ref)
	if err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func TestOpenSource(t *testing.T) {
	if s, err := OpenSource("s3://casttrace.io-bucket/casttrace/PodcastData"); err != nil || s.Name() != "s3://casttrace.io-bucket/casttrace/PodcastData/" {
		t.Errorf("%v %v", s, err)
	}
	if s, err := OpenSource(fixtures); err != nil || s.Name() != fixtures {
		t.Errorf("%v %v", s, err)
	}
	if _, err := OpenSource("/no/such/folder"); err == nil {
		t.Error("missing folder accepted")
	}
}
