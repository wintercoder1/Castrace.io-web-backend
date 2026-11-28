-- Which PodcastData files ingest has already loaded, so a re-run downloads only what changed.
-- tag is the S3 ETag (or size and modification time of a local file); format is ingest's
-- FileFormat, so a change to how transcripts are built re-reads everything.
CREATE TABLE ingested_files (
    podcast_id bigint      NOT NULL REFERENCES podcasts (id) ON DELETE CASCADE,
    path       text        NOT NULL,
    tag        text        NOT NULL,
    format     int         NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (podcast_id, path)
);
