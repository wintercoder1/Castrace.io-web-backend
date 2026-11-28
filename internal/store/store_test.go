package store

import (
	"context"
	"strconv"
	"testing"

	"casttrace.io/api/internal/testdb"
)

func TestStore(t *testing.T) {
	d := testdb.New(t)
	ctx := context.Background()
	s := Store{DB: d}

	pid, err := s.UpsertPodcast(ctx, d, Podcast{Slug: "show", Folder: "Show", Title: "Show"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.UpsertPodcast(ctx, d, Podcast{Slug: "show", Folder: "Show", Title: "Show"}) // unchanged
	if err != nil || again != pid {
		t.Fatalf("unchanged upsert: %d %v", again, err)
	}
	if again, _ = s.UpsertPodcast(ctx, d, Podcast{Slug: "show", Folder: "Show", Title: "Show!", FeedURL: "https://x"}); again != pid {
		t.Fatal("changed upsert must keep the id")
	}
	if p, _ := s.GetPodcast(ctx, "show"); p.Title != "Show!" {
		t.Errorf("title not updated: %+v", p)
	}
	if again, _ = s.UpsertPodcast(ctx, d, Podcast{Slug: "show_renamed", Folder: "Show", Title: "Show!"}); again != pid {
		t.Fatal("a new slug for the same folder must keep the row")
	}
	if _, err := s.GetPodcast(ctx, "show"); err != ErrNotFound {
		t.Errorf("old slug still answers: %v", err)
	}
	if _, err := s.UpsertPodcast(ctx, d, Podcast{Slug: "show_renamed", Folder: "Other", Title: "Clash"}); err == nil {
		t.Error("two folders claiming one slug must fail")
	}
	s.UpsertPodcast(ctx, d, Podcast{Slug: "show", Folder: "Show", Title: "Show!"})

	// Episode 5's stable key is "2", which is also episode 2's number: an exact id match wins.
	eps := []Episode{{StableKey: "abc", Number: 2, Title: "Two"}, {StableKey: "2", Number: 5, Title: "Five", PublishedAt: "2026-01-01T00:00:00Z"}}
	if n, err := s.UpsertEpisodes(ctx, d, pid, eps); err != nil || n != 2 {
		t.Fatalf("insert: %d %v", n, err)
	}
	if n, _ := s.UpsertEpisodes(ctx, d, pid, eps); n != 0 {
		t.Errorf("unchanged episodes reported as changed: %d", n)
	}
	eps[0].Title = "Two (fixed)"
	if n, _ := s.UpsertEpisodes(ctx, d, pid, eps); n != 1 {
		t.Errorf("one changed episode: %d", n)
	}
	if e, err := s.GetEpisode(ctx, pid, "2"); err != nil || e.Title != "Five" {
		t.Errorf("ref 2: %+v %v", e, err)
	}
	if e, err := s.GetEpisode(ctx, pid, "abc"); err != nil || e.Number != 2 || e.PublishedAt != "" {
		t.Errorf("ref abc: %+v %v", e, err)
	}
	if _, err := s.GetEpisode(ctx, pid, "5"); err != nil {
		t.Errorf("by number: %v", err)
	}
	if _, err := s.GetEpisode(ctx, pid, "nope"); err != ErrNotFound {
		t.Errorf("missing: %v", err)
	}

	// Many episodes go out in several batches.
	var many []Episode
	for i := 0; i < 1234; i++ {
		many = append(many, Episode{StableKey: "k" + strconv.Itoa(i), Number: int64(100 + i), Title: "Episode"})
	}
	if n, err := s.UpsertEpisodes(ctx, d, pid, many); err != nil || n != 1234 {
		t.Fatalf("batches: %d %v", n, err)
	}
	ids, _ := s.EpisodeIDs(ctx, d, pid)
	if len(ids) != 1236 {
		t.Errorf("ids: %d", len(ids))
	}

	tr := Transcript{Source: "official", Speakers: []byte(`[]`), SpeakerNames: []byte(`[]`), Segments: []byte(`[{"start":0,"end":1,"text":"hi"}]`),
		SegmentCount: 1, WordCount: 1, DurationSeconds: 1, ContentHash: "h1"}
	eid := ids["abc"]
	if ch, err := s.UpsertTranscript(ctx, d, eid, tr); err != nil || !ch {
		t.Fatalf("insert transcript: %v %v", ch, err)
	}
	if ch, _ := s.UpsertTranscript(ctx, d, eid, tr); ch {
		t.Error("same hash reported as changed")
	}
	tr.Source = SourcePipeline
	tr.ContentHash = "h2"
	s.UpsertTranscript(ctx, d, eid, tr)
	hashes, _ := s.TranscriptHashes(ctx, d, pid)
	if len(hashes) != 2 || hashes[TranscriptKey{eid, "official"}] != "h1" {
		t.Errorf("hashes %v", hashes)
	}
	if doc, err := s.GetTranscript(ctx, eid, ""); err != nil || doc.Source != SourcePipeline || doc.Provenance != nil {
		t.Errorf("preferred: %+v %v", doc, err)
	}
	if doc, err := s.GetTranscript(ctx, eid, "official"); err != nil || doc.Source != "official" || string(doc.Segments) != `[{"start":0,"end":1,"text":"hi"}]` {
		t.Errorf("by source: %+v %v", doc, err)
	}
	if _, err := s.GetTranscript(ctx, ids["2"], ""); err != ErrNotFound {
		t.Errorf("no transcript: %v", err)
	}
}
