# CastTrace API

A small Go server that serves podcast transcripts from PostgreSQL:

- the list of podcasts,
- each podcast's transcribed episodes,
- each episode's transcript, with timestamps and speaker names.

This repository holds the code only; it contains no transcripts. Every `/v1` request needs an API key.

One binary does three jobs:

```
casttrace serve                                              run the HTTP API
casttrace ingest --data s3://bucket/prefix [--show NAME,...]  build the database from the PodcastData store
casttrace migrate                                            create/upgrade the tables
```

The database is derived data. The real store is a `PodcastData` tree in S3 (or a local copy of it), and `ingest` builds the database from it, so the database can always be rebuilt. The tree is laid out like this:

- `<Show>/catalog_all.json`: the show's episodes (title, date, feed GUID, audio URL)
- `<Show>/audio_pipeline/metadata/NNNN.json`: CastTrace transcripts with speaker names
- `<Show>/metadata/NNNN.json`: other transcripts (from the publisher, or Whisper)

`--data` takes `s3://bucket/prefix` or a local folder (default: `$CASTTRACE_DATA`). For S3, credentials are found the way the AWS CLI finds them: environment variables, then the `AWS_PROFILE` profile in `~/.aws`, then an ECS task role or an EC2 instance role. The credentials need `s3:ListBucket` and `s3:GetObject` on the prefix. Profiles that use SSO or assumed roles work via `eval "$(aws configure export-credentials --profile NAME --format env)"`.

Re-running is cheap:

- **Only changed files are downloaded.** Ingest remembers each transcript file's S3 ETag (or a local file's size and modification time). A run with nothing new only reads the catalogs: about a second for thousands of episodes.
- **Unchanged rows are never rewritten.** Episodes are compared field by field, transcripts by a hash of their content.
- **`--full` re-reads every file.** Use it to repair the database, or after a change to how transcripts are built (raising `ingest.FileFormat` does the same on the next run).

New shows appear automatically: the podcast list is a table that grows as shows are added.

## The API

Send the key as `Authorization: Bearer <key>` or `X-API-Key: <key>`. Responses are JSON (gzip when asked), and errors look like `{"error":{"code":"…","message":"…"}}`.

| Endpoint | Returns |
|---|---|
| `GET /v1/podcasts` | podcasts that have transcripts (`?all=true`: every podcast) |
| `GET /v1/podcasts/{podcast}` | one podcast with episode and transcript counts |
| `GET /v1/podcasts/{podcast}/episodes` | transcribed episodes, newest first. Optional: `?limit=50` (max 500), `&offset=0`, `&order=oldest`, `&all=true` (also episodes without a transcript) |
| `GET /v1/podcasts/{podcast}/episodes/{episode}` | one episode; `{episode}` is its `id` or its `number` |
| `GET /v1/podcasts/{podcast}/episodes/{episode}/transcript` | the transcript. `?format=json` (default), `text` or `vtt` (WebVTT subtitles with `<v Speaker>` tags); `?source=official` picks a specific transcript when an episode has several |
| `GET /healthz` · `GET /readyz` | process up · database reachable (no key needed) |

The examples below use the made-up show in `testdata/`.

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://API/v1/podcasts
```
```json
{"podcasts":[{"slug":"demo_show","title":"Demo Show","episodes":3,"transcribed_episodes":2,
  "latest_transcribed_episode_at":"2026-11-20T10:00:00Z"}, …]}
```

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" "https://API/v1/podcasts/demo_show/episodes?limit=1"
```
```json
{"podcast":{"slug":"demo_show","title":"Demo Show"},
 "total":2,"limit":1,"offset":0,"next_offset":1,
 "episodes":[{"id":"demo-key-1","number":1,"title":"Newest episode","published_at":"2026-11-20T10:00:00Z",
   "episode_url":"…","audio_url":"…","transcript_source":"audio_pipeline","transcript_sources":["audio_pipeline","official"],
   "speakers":["Alice Host","Bob Guest"],"segment_count":3,"word_count":13,"duration_seconds":3725}]}
```

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://API/v1/podcasts/demo_show/episodes/demo-key-1/transcript
```
```json
{"podcast":{…},"episode":{…},
 "transcript":{"source":"audio_pipeline","segment_count":3,"word_count":13,"duration_seconds":3725,"updated_at":"…",
   "speakers":[{"label":"SPEAKER_00","name":"Alice Host","seconds":61.3,"named_by":"voice_match","score":0.91}, …],
   "segments":[{"start":0,"end":4.5,"speaker":"Alice Host","speaker_label":"SPEAKER_00","text":"Welcome to the show."},
               {"start":4.5,"end":9.25,"speaker":"Bob Guest","speaker_label":"SPEAKER_02","text":"Thanks for having me."}, …],
   "provenance":{…}}}
```

Notes:

- **Episode `id` vs `number`.** An episode's `id` comes from its feed GUID and never changes, so apps should store `id`. `number` is CastTrace's file number. If episodes are ever renumbered, re-running ingest updates `number` in place and every `id` stays the same.
- **`speaker`** is the speaker's name. It is `null` when the voice wasn't identified; `speaker_label` still tells unknown voices apart.
- **Transcript preference.** When an episode has several transcripts, the API serves CastTrace's own (`audio_pipeline`) first, then `official`, then the others.
- **Caching.** Transcript responses carry an `ETag`; send it back as `If-None-Match` to get `304 Not Modified`.
- **Crawlers.** `GET /robots.txt` asks every crawler to stay out.

## Run it locally

You need Go 1.24 or newer and a PostgreSQL. One way to get Postgres: `docker run -d -p 5432:5432 -e POSTGRES_PASSWORD=dev postgres:17`.

```bash
go mod tidy
export DATABASE_URL="postgres://postgres:dev@localhost:5432/postgres?sslmode=disable"
go run ./cmd/casttrace ingest --data testdata/PodcastData
CASTTRACE_API_KEYS=dev-key go run ./cmd/casttrace serve
curl -H "Authorization: Bearer dev-key" localhost:8080/v1/podcasts
```

`go mod tidy` is only needed the first time: it fetches the pgx Postgres driver and writes `go.sum`.

### Tests

The database tests need a PostgreSQL that accepts the `postgres` user without a password on `127.0.0.1` (trust auth), for example:

```bash
docker run -d -p 55432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust postgres:17
CASTTRACE_TEST_PG=127.0.0.1:55432 go test ./...
```

Each test makes its own throwaway database. Without `CASTTRACE_TEST_PG`, the database tests are skipped.

## Configuration

| Variable | Meaning |
|---|---|
| `DATABASE_URL` | `postgres://user:pass@host:5432/db?sslmode=verify-full&sslrootcert=/path/to/ca.pem` (required) |
| `CASTTRACE_API_KEYS` | comma-separated keys that clients may use. List two while you rotate a key. |
| `CASTTRACE_ALLOW_ANONYMOUS` | `true` serves without keys, and only when no keys are set. Without either setting the server refuses to start. |
| `CASTTRACE_CORS_ORIGINS` | browser origins allowed to call the API, e.g. `https://example.com` (`*` = any). Leave it unset when nothing calls the API from a browser. |
| `CASTTRACE_MIGRATE` | `false` = don't migrate at startup. Use it when the server connects as a read-only database user. |
| `PORT` | default `8080` |
| `CASTTRACE_DATA` | default for `ingest --data`, e.g. `s3://bucket/PodcastData` |
| `AWS_PROFILE`, `AWS_REGION`, `AWS_ENDPOINT_URL_S3` | for an `s3://` source, as with the AWS CLI |

## Deploying

`docker build -t casttrace-api .` builds a small image: a static binary on a distroless base, running as a non-root user and listening on `$PORT`. Anything that runs a container and can reach Postgres can host it.

- **Secrets:** pass `DATABASE_URL` and `CASTTRACE_API_KEYS` from your platform's secret store, not from files or the image.
- **Database users:** run the server as a read-only user with `CASTTRACE_MIGRATE=false`. Run `migrate` and `ingest` as a user that owns the tables.
- **Health checks:** point the load balancer at `/healthz`, which doesn't touch the database, so a database outage doesn't get healthy containers replaced. `/readyz` also checks the database.
- **Logs:** one JSON line per request on stdout.
- **Shutdown:** on SIGTERM the server stops taking new requests and finishes the ones in flight (up to 20 s).

## Code layout

```
cmd/casttrace/          main: serve | ingest | migrate; driver_pgx.go (production), driver_pgtest.go (-tags pgtest)
internal/api/           HTTP handlers, auth, gzip, CORS, logging
internal/store/         every SQL query
internal/ingest/        PodcastData (S3 or a folder) → database
internal/s3/            a small S3 reader (Signature V4, no SDK)
internal/db/            connection + embedded migrations (migrations/*.sql, applied once, in order)
internal/pgtest/        a tiny test-only Postgres driver (lets the tests run without downloading pgx)
internal/testdb/        a fresh database per test
testdata/PodcastData/   small made-up shows used by the tests
```
