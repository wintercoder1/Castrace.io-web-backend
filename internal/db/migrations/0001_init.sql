-- CastTrace API schema, version 1.
-- Episodes are identified by stable_key (from the feed GUID), which never changes; `number` is the
-- CastTrace episode number shown in file names, which may be renumbered.

CREATE TABLE podcasts (
    id          bigserial PRIMARY KEY,
    slug        text NOT NULL UNIQUE,        -- e.g. 'all_in' (crawler podcast_id)
    folder      text NOT NULL UNIQUE,        -- e.g. 'All_In' (PodcastData folder)
    title       text NOT NULL,
    feed_url    text,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE episodes (
    id            bigserial PRIMARY KEY,
    podcast_id    bigint NOT NULL REFERENCES podcasts(id) ON DELETE CASCADE,
    stable_key    text NOT NULL,
    number        integer NOT NULL,
    guid          text,
    title         text NOT NULL,
    published_at  timestamptz,
    episode_url   text,
    audio_url     text,
    created_at    timestamptz NOT NULL DEFAULT now(),
    updated_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (podcast_id, stable_key)
);

CREATE INDEX episodes_by_date ON episodes (podcast_id, published_at DESC NULLS LAST, number DESC);
CREATE INDEX episodes_by_number ON episodes (podcast_id, number);

-- JSON columns use json (not jsonb) so the stored text, and its key order, is served exactly as written.
CREATE TABLE transcripts (
    episode_id        bigint NOT NULL REFERENCES episodes(id) ON DELETE CASCADE,
    source            text NOT NULL,         -- 'audio_pipeline' (CastTrace) or the publisher/dataset source
    speakers          json  NOT NULL,        -- [{label, name, seconds, named_by, score}]
    speaker_names     json  NOT NULL,        -- ["Jason Calacanis", ...] (named speakers, most talk first)
    segments          json  NOT NULL,        -- [{start, end, speaker, speaker_label, text}]
    segment_count     integer NOT NULL,
    word_count        integer NOT NULL,
    duration_seconds  double precision,
    provenance        json ,
    content_hash      text NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    updated_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (episode_id, source)
);
