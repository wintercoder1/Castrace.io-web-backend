# CastTrace API reference

The CastTrace API is a read-only JSON API over podcast transcripts. It provides:

- the podcasts it has,
- each podcast's episodes,
- each episode's transcript, with timestamps and speaker names.

This page covers everything a client (a website, an app, a script) needs. The examples use the made-up shows in `testdata/`, so their IDs and text are invented, but every response shown is what the server actually returns for that data.

**Base URL:** `https://api.casttrace.io`. Every data endpoint is under `/v1`.

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://api.casttrace.io/v1/podcasts
```

Contents:

- [Authentication](#authentication)
- [Calling the API from a website](#calling-the-api-from-a-website)
- [Conventions](#conventions)
- [Endpoints](#endpoints)
- [Objects](#objects)
- [Errors](#errors)
- [Caching](#caching)
- [TypeScript types and client](#typescript-types-and-client)
- [Building the usual screens](#building-the-usual-screens)
- [Things to know](#things-to-know)

## Authentication

Every `/v1` request needs an API key. Send it in either header:

```
Authorization: Bearer <key>
X-API-Key: <key>
```

A missing or wrong key gets `401` with a `WWW-Authenticate: Bearer realm="casttrace"` header:

```json
{"error":{"code":"unauthorized","message":"send an API key as 'Authorization: Bearer <key>' or 'X-API-Key: <key>'"}}
```

`/healthz`, `/readyz` and `/robots.txt` don't need a key, and neither does a CORS preflight (`OPTIONS`).

Keys are long random strings, and the server can accept several at once, which is how a key gets replaced without downtime. Treat a key like a password. It belongs in server-side configuration, such as an environment variable, not in code that ships to browsers. The next section covers this for websites.

## Calling the API from a website

Anything in a browser bundle can be read by anyone who opens the developer tools, so a key used from browser code isn't secret. There are two ways to build a web frontend.

**Recommended: call the API from your server.** Server-side rendering (Next.js server components, React Router or Remix loaders, Astro and so on) or a small proxy route keeps the key on the server. The browser only talks to your own site, so CORS doesn't come into it, and you can add your own caching. Here is a Next.js (App Router) proxy that forwards `GET /api/casttrace/...` to `/v1/...`:

```ts
// app/api/casttrace/[...path]/route.ts
export async function GET(req: Request, { params }: { params: Promise<{ path: string[] }> }) {
  const { path } = await params;
  const search = new URL(req.url).search;
  const headers: Record<string, string> = { Authorization: `Bearer ${process.env.CASTTRACE_API_KEY}` };
  const inm = req.headers.get("if-none-match");
  if (inm) headers["If-None-Match"] = inm;

  const res = await fetch(`https://api.casttrace.io/v1/${path.map(encodeURIComponent).join("/")}${search}`, {
    headers,
    cache: "no-store",
  });
  const out = new Headers({ "Content-Type": res.headers.get("Content-Type") ?? "application/json" });
  for (const h of ["ETag", "Cache-Control"]) {
    const v = res.headers.get(h);
    if (v) out.set(h, v);
  }
  return new Response(res.status === 304 ? null : res.body, { status: res.status, headers: out });
}
```

`fetch` on the server decompresses gzip by itself, so the proxy passes on plain bytes and leaves out the upstream `Content-Encoding` header. Your own host compresses again if it's set up to.

**Calling from the browser directly** works too. The key is then effectively public, but that can be acceptable for a demo or an internal tool. The browser also enforces CORS, so the API must list your site's exact origin (scheme + host + port, such as `https://casttrace.io` or `http://localhost:5173`) in its `CASTTRACE_CORS_ORIGINS` setting. Until it does, browsers block the responses. For allowed origins the API answers preflights and sends:

| Header | Value |
|---|---|
| `Access-Control-Allow-Origin` | your origin (or `*` if the server allows any) |
| `Access-Control-Allow-Methods` | `GET, OPTIONS` |
| `Access-Control-Allow-Headers` | `Authorization, X-API-Key, If-None-Match` |
| `Access-Control-Expose-Headers` | `ETag` |
| `Access-Control-Max-Age` | `600` (browsers reuse the preflight for 10 minutes) |

Either way, elements that load URLs by themselves can't send headers. That includes `<track src>` for captions and `<a href>` downloads. Point them at your proxy, or `fetch` the content with the key and use `URL.createObjectURL(blob)`. Episode audio isn't affected: `audio_url` is the publisher's file and needs no key.

## Conventions

- **Read-only.** Every endpoint answers `GET` and `HEAD`, plus CORS preflights (`OPTIONS`). Any other method gets `405 method_not_allowed`.
- **JSON.** Responses are UTF-8 JSON (`application/json; charset=utf-8`), with snake_case field names. The transcript endpoint can also return plain text or WebVTT.
- **Compression.** Send `Accept-Encoding: gzip` (browsers and most HTTP clients do this by default) and responses come back gzip-compressed.
- **Times** are ISO 8601 in UTC, always in the form `2026-11-20T10:00:00Z`.
- **Timestamps and durations** are in seconds, as numbers with up to millisecond precision (`4.5`, `3725`, `10796.884`). Timestamps count from the start of the audio.
- **Missing optional fields are left out**, not sent as `null`. For example, an episode without a transcript has no `speakers` or `segment_count` field. The fields that do use `null` are listed in [Objects](#objects).
- **Unknown query parameters are ignored.** Boolean parameters are on only when exactly `true`.
- **Podcasts** are identified by `slug`, such as `all_in` or `demo_show`: lowercase and safe in URLs.
- **Episodes** are identified by `id`, an opaque string such as `demo-key-1` or `c166ce73e8cabe3b40b8`. Store and link by `id`; see [Episode `id` vs `number`](#episode-id-vs-number).
- **Versioning.** New fields may appear in responses without notice, so ignore fields you don't know. A breaking change would come as `/v2`.

## Endpoints

| Endpoint | Returns |
|---|---|
| [`GET /v1/podcasts`](#list-podcasts) | the podcasts |
| [`GET /v1/podcasts/{podcast}`](#get-a-podcast) | one podcast |
| [`GET /v1/podcasts/{podcast}/episodes`](#list-episodes) | a page of a podcast's episodes |
| [`GET /v1/podcasts/{podcast}/episodes/{episode}`](#get-an-episode) | one episode |
| [`GET /v1/podcasts/{podcast}/episodes/{episode}/transcript`](#get-a-transcript) | an episode's transcript |
| [`GET /v1/search`](#search) | passages across all transcripts that match a search, best first |
| [`GET /healthz`, `GET /readyz`](#health-checks) | health checks (no key) |

### List podcasts

```
GET /v1/podcasts
```

| Parameter | Default | Meaning |
|---|---|---|
| `all` | `false` | `true` also lists podcasts that have no transcripts yet |

The list is sorted by title and isn't paginated: it's one entry per show.

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" https://api.casttrace.io/v1/podcasts
```

```json
{
  "podcasts": [
    {
      "slug": "demo_show",
      "title": "Demo Show",
      "episodes": 3,
      "transcribed_episodes": 2,
      "latest_transcribed_episode_at": "2026-11-20T10:00:00Z"
    },
    {
      "slug": "lex_style",
      "title": "Lex Style",
      "episodes": 3,
      "transcribed_episodes": 2,
      "latest_transcribed_episode_at": "2020-01-01T00:00:00Z"
    }
  ]
}
```

### Get a podcast

```
GET /v1/podcasts/{podcast}
```

`{podcast}` is the slug. The response has the same fields as an entry in the list. An unknown slug gets `404 podcast_not_found`.

```json
{
  "podcast": {
    "slug": "demo_show",
    "title": "Demo Show",
    "episodes": 3,
    "transcribed_episodes": 2,
    "latest_transcribed_episode_at": "2026-11-20T10:00:00Z"
  }
}
```

### List episodes

```
GET /v1/podcasts/{podcast}/episodes
```

By default this returns only episodes that have a transcript, newest first.

| Parameter | Default | Meaning |
|---|---|---|
| `limit` | `50` | page size, `1`–`500` |
| `offset` | `0` | how many episodes to skip |
| `order` | `newest` | `newest` or `oldest`, by `published_at`; episodes without a date come last with `newest` and first with `oldest` |
| `all` | `false` | `true` includes episodes without a transcript |

The response has the podcast's slug and title, the paging numbers, and the page of episodes. To page through, request `offset = next_offset` until `next_offset` is `null`. `total` counts every episode that matches (with `all`, or without it), not just this page.

```bash
curl -H "Authorization: Bearer $CASTTRACE_API_KEY" "https://api.casttrace.io/v1/podcasts/demo_show/episodes?limit=1"
```

```json
{
  "podcast": { "slug": "demo_show", "title": "Demo Show" },
  "total": 2,
  "limit": 1,
  "offset": 0,
  "next_offset": 1,
  "episodes": [
    {
      "id": "demo-key-1",
      "number": 1,
      "title": "Newest episode",
      "published_at": "2026-11-20T10:00:00Z",
      "episode_url": "https://example.com/1",
      "audio_url": "https://example.com/1.mp3",
      "transcript_source": "audio_pipeline",
      "transcript_sources": ["audio_pipeline", "official"],
      "speakers": ["Alice Host", "Bob Guest"],
      "segment_count": 3,
      "word_count": 13,
      "duration_seconds": 3725
    }
  ]
}
```

With `?all=true&order=oldest`, an episode that hasn't been transcribed yet looks like this. It has no transcript fields, and `transcript_sources` is empty:

```json
{
  "id": "demo-key-3",
  "number": 3,
  "title": "Oldest episode",
  "published_at": "2026-11-06T10:00:00Z",
  "audio_url": "https://example.com/3.mp3",
  "transcript_sources": []
}
```

Bad parameters get `400` with `bad_limit`, `bad_offset` or `bad_order`.

### Get an episode

```
GET /v1/podcasts/{podcast}/episodes/{episode}
```

`{episode}` is the episode's `id`. An all-digit value is also accepted as the episode `number`, so `/episodes/1` works for quick checks. Links your app saves should use `id`. Unknown episodes get `404 episode_not_found`.

```json
{
  "podcast": { "slug": "demo_show", "title": "Demo Show" },
  "episode": {
    "id": "demo-key-1",
    "number": 1,
    "title": "Newest episode",
    "published_at": "2026-11-20T10:00:00Z",
    "episode_url": "https://example.com/1",
    "audio_url": "https://example.com/1.mp3",
    "transcript_source": "audio_pipeline",
    "transcript_sources": ["audio_pipeline", "official"],
    "speakers": ["Alice Host", "Bob Guest"],
    "segment_count": 3,
    "word_count": 13,
    "duration_seconds": 3725
  }
}
```

### Get a transcript

```
GET /v1/podcasts/{podcast}/episodes/{episode}/transcript
```

| Parameter | Default | Meaning |
|---|---|---|
| `format` | `json` | `json`, `text` (readable plain text) or `vtt` (WebVTT captions) |
| `source` | best available | which transcript to return when an episode has several, such as `official`; the episode's `transcript_sources` lists them |

Without `source`, the API returns the episode's preferred transcript: CastTrace's own (`audio_pipeline`) if there is one, then the publisher's (`official`), then any other. That's the one the episode's `transcript_source` names.

An episode without a transcript gets `404 transcript_not_found`, and so does a `source` the episode doesn't have. A bad `format` gets `400 bad_format`.

**`format=json`** returns the podcast, the episode and the transcript:

```json
{
  "podcast": { "slug": "demo_show", "title": "Demo Show" },
  "episode": {
    "id": "demo-key-1",
    "number": 1,
    "title": "Newest episode",
    "published_at": "2026-11-20T10:00:00Z",
    "episode_url": "https://example.com/1",
    "audio_url": "https://example.com/1.mp3",
    "transcript_source": "audio_pipeline",
    "transcript_sources": ["audio_pipeline", "official"],
    "speakers": ["Alice Host", "Bob Guest"],
    "segment_count": 3,
    "word_count": 13,
    "duration_seconds": 3725
  },
  "transcript": {
    "source": "audio_pipeline",
    "segment_count": 3,
    "word_count": 13,
    "duration_seconds": 3725,
    "updated_at": "2026-11-28T22:44:50Z",
    "speakers": [
      { "label": "SPEAKER_00", "name": "Alice Host", "seconds": 61.3, "named_by": "voice_match", "score": 0.91 },
      { "label": "SPEAKER_02", "name": "Bob Guest", "seconds": 30, "named_by": "manual" },
      { "label": "SPEAKER_01", "name": null, "seconds": 12, "named_by": null }
    ],
    "segments": [
      { "start": 0, "end": 4.5, "speaker": "Alice Host", "speaker_label": "SPEAKER_00", "text": "Welcome to the show." },
      { "start": 4.5, "end": 9.25, "speaker": "Bob Guest", "speaker_label": "SPEAKER_02", "text": "Thanks <for> having me & all." },
      { "start": 9.25, "end": 3725, "speaker": null, "speaker_label": "SPEAKER_01", "text": "Unknown voice here." }
    ],
    "provenance": { "tool": "casttrace_audio_pipeline", "method": "D" }
  }
}
```

A publisher's transcript (`?source=official`) has names exactly as the publisher wrote them, and no diarization labels:

```json
{
  "source": "official",
  "segment_count": 2,
  "word_count": 8,
  "duration_seconds": 9,
  "updated_at": "2026-11-28T22:44:50Z",
  "speakers": [
    { "label": null, "name": "ALICE", "seconds": 5, "named_by": "transcript" },
    { "label": null, "name": "BOB", "seconds": 4, "named_by": "transcript" }
  ],
  "segments": [
    { "start": 0, "end": 5, "speaker": "ALICE", "speaker_label": null, "text": "Welcome to the show." },
    { "start": 5, "end": 9, "speaker": "BOB", "speaker_label": null, "text": "Thanks for having me." }
  ],
  "provenance": { "episode_url": "https://example.com/1", "source": "official" }
}
```

A transcript without speaker information (for example a plain Whisper transcript, source `whisper_huggingface`) has `"speakers": []` and `null` for `speaker` and `speaker_label` in every segment.

**`format=text`** (`text/plain; charset=utf-8`) is one paragraph per segment. The time is `HH:MM:SS`; segments without a named speaker have no name:

```
Alice Host [00:00:00]: Welcome to the show.

Bob Guest [00:00:04]: Thanks <for> having me & all.

[00:00:09] Unknown voice here.
```

**`format=vtt`** (`text/vtt; charset=utf-8`) is WebVTT for a `<track>` element. Named speakers get `<v Name>` voice tags, and the text is escaped as WebVTT requires:

```
WEBVTT

1
00:00:00.000 --> 00:00:04.500
<v Alice Host>Welcome to the show.

2
00:00:04.500 --> 00:00:09.250
<v Bob Guest>Thanks &lt;for&gt; having me &amp; all.

3
00:00:09.250 --> 01:02:05.000
Unknown voice here.
```

**Size.** Segments are speaker turns, usually a few sentences each. A 3-hour episode is about 940 segments: roughly 250 KB of JSON, or 75 KB gzipped. A typical 80-minute episode is about half that. Load the whole transcript in one request; for very long ones, render it with a virtualized list.

### Search

```
GET /v1/search?q={text}
```

Finds the passages in transcripts whose meaning is closest to `q`, not only ones that use its words: "why fusion is
closer than people think" also finds a discussion of fusion timelines that never says "closer". Each result is a
passage of about 1.5–2 minutes of talk, best first.

| Parameter | Default | Meaning |
|---|---|---|
| `q` | required | the search, up to 500 characters |
| `model` | `small` | `small` or `large`: which embedding model, each with its own index. Both are live, for comparison. |
| `podcast` | every podcast | slugs: `podcast=all_in`, `podcast=all_in,the_daily`, or the parameter repeated. Up to 25. |
| `from`, `to` | none | episode date range, inclusive: `YYYY-MM-DD` (the whole day, UTC) or an RFC 3339 time. Episodes with no known date are left out when either is set. |
| `speaker` | none | a name exactly as it appears in transcripts: only passages where that person speaks |
| `limit` | `10` | 1 to 50 |
| `group` | `chunk` | `episode`: at most one result per episode (its best passage) |

```
GET /v1/search?q=nuclear+fusion+timeline&podcast=demo_show&from=2026-11-01&limit=1
```

```json
{
  "query": "nuclear fusion timeline",
  "model": "small",
  "group": "chunk",
  "filters": {"podcasts": ["demo_show"], "from": "2026-11-01T00:00:00Z"},
  "results": [
    {
      "score": 0.6123,
      "podcast": {"slug": "demo_show", "title": "Demo Show"},
      "episode": {
        "id": "demo-key-1",
        "number": 1,
        "title": "Newest episode",
        "published_at": "2026-11-20T10:00:00Z",
        "episode_url": "https://example.com/1",
        "audio_url": "https://example.com/1.mp3"
      },
      "start": 1834.2,
      "end": 1931.7,
      "speakers": ["Alice Host", "Bob Guest"],
      "text": "Alice Host: So when do we actually get a working reactor?\nBob Guest: Honestly, sooner than most people think..."
    }
  ],
  "timing_ms": {"embed": 182, "search": 21, "total": 210, "cached": false}
}
```

- **`text`** is the passage as `Name: words` lines, one per change of speaker. Unnamed voices appear as `Speaker`.
  Passages overlap by up to about 40 words, so two results from the same episode can repeat a sentence;
  `group=episode` avoids that.
- **`start` and `end`** are seconds into the episode audio, the same clock as the transcript's segments. Link to
  the episode page at `start` (for example `/{slug}/{episode id}?t=1834`), or set `audio.currentTime = start`.
- **`episode`** has the episode's current details from the database, so renumbering or a title fix shows up in
  search straight away. An episode that's searchable but not loaded into the database yet comes back with the
  details stored in the search index, and without `episode_url` or `audio_url`.
- **`score`** is the similarity between the search and the passage. Use it for ordering only: it's comparable
  within one search and one model, not across models, and it isn't a percentage.
- **`timing_ms`** is for monitoring. `cached` is `true` when the same search ran recently, which skips the call to
  the embedding service. A search usually takes 0.2–0.5 seconds, most of it spent turning `q` into a vector.
- **Coverage.** Only shows whose transcripts have been embedded are searchable. New transcripts become searchable
  once they're embedded and loaded into the index.
- **Privacy.** The server logs a search's length, not its text. `q` is sent to OpenAI to be turned into a vector.
- Responses carry `Cache-Control: private, max-age=60`.

### Health checks

These need no key. They're for uptime monitors, not app logic.

| Endpoint | `200` | Failure |
|---|---|---|
| `GET /healthz` | `{"status":"ok"}`: the server process is up | no answer |
| `GET /readyz` | `{"status":"ok"}`: the database answers as well | `503 {"status":"database unreachable"}` |

`GET /robots.txt` returns `Disallow: /` for every crawler.

## Objects

### Podcast

| Field | Type | Meaning |
|---|---|---|
| `slug` | string | identifier used in URLs |
| `title` | string | the show's name, from its feed |
| `episodes` | number | episodes in the show's catalog, transcribed or not |
| `transcribed_episodes` | number | episodes with at least one transcript |
| `latest_transcribed_episode_at` | string, optional | `published_at` of the newest transcribed episode; absent when none |

In the episode list, episode and transcript responses, `podcast` holds only `slug` and `title`.

### Episode

| Field | Type | Meaning |
|---|---|---|
| `id` | string | stable identifier; use it in URLs and storage |
| `number` | number | CastTrace's file number for the episode (see below); not the publisher's episode number |
| `title` | string | from the feed |
| `published_at` | string, optional | release time from the feed |
| `episode_url` | string, optional | the episode's page on the publisher's site |
| `audio_url` | string, optional | the publisher's audio file (usually MP3), playable in `<audio>` |
| `transcript_sources` | string[] | every transcript this episode has, best first; `[]` when none |
| `transcript_source` | string, optional | the preferred transcript (the first of `transcript_sources`) |
| `speakers` | string[], optional | named speakers of the preferred transcript, most talk time first; can be `[]` |
| `segment_count` | number, optional | segments in the preferred transcript |
| `word_count` | number, optional | words in the preferred transcript |
| `duration_seconds` | number, optional | where the preferred transcript ends: close to the audio length. Absent when that transcript has no end times ([see below](#transcripts-with-missing-times)). |

The last five fields appear only when the episode has a transcript.

#### Episode `id` vs `number`

`id` is derived from the episode's feed GUID (or its link, when the feed has no GUID) and doesn't change. `number` is the number CastTrace's files use. It usually follows release order, but it isn't guaranteed to, and it can change if the archive is ever renumbered (`id` stays the same). Sort by `published_at` and link by `id`. `number` is fine for display in admin or debugging views.

### Transcript

| Field | Type | Meaning |
|---|---|---|
| `source` | string | where it came from: `audio_pipeline` (CastTrace's own, with identified speakers), `official` (the publisher's), or another name such as `whisper_huggingface` |
| `segment_count` | number | |
| `word_count` | number | |
| `duration_seconds` | number | end of the last segment; `0` when the transcript has no end times |
| `updated_at` | string | when this transcript last changed in the API |
| `speakers` | Speaker[] | every voice, most talk time first; `[]` when the source has no speaker information |
| `segments` | Segment[] | the text, in order |
| `provenance` | object, optional | how the transcript was made (tools, models, original URL). Informational, and its fields vary by source, so don't build on them. |

### Speaker

| Field | Type | Meaning |
|---|---|---|
| `label` | string or `null` | the diarization label, such as `SPEAKER_00`, which tells voices apart within one episode. Usually `null` in publisher transcripts. Labels are per episode: `SPEAKER_00` is a different person in a different episode. |
| `name` | string or `null` | the person's name; `null` when the voice wasn't identified |
| `seconds` | number | total talk time |
| `named_by` | string or `null` | how the name was assigned: `voice_match` (matched to a known voice), `voice_match_extra` (a second label matched to the same person, usually when one voice was split in two), `manual` (set by hand), `title` (the guest named in the episode title, given to the one main voice nobody else had named; a good guess, not a voice match) or `transcript` (written in the publisher's transcript). `null` when `name` is `null`. |
| `score` | number, optional | for voice matches: similarity from 0 to 1 |

The same `name` can appear on two labels (see `voice_match_extra`), so group by `name` when you show per-person statistics.

### Segment

| Field | Type | Meaning |
|---|---|---|
| `start` | number | seconds from the start of the audio (`0` throughout when the transcript has no times; see below) |
| `end` | number | seconds (`0` when the transcript gives start times only) |
| `speaker` | string or `null` | the speaker's name; `null` when unknown |
| `speaker_label` | string or `null` | the diarization label, which separates unknown voices from each other; `null` when the source has none |
| `text` | string | plain text (not HTML), trimmed |

Segments come in transcript order, which is time order apart from a few dozen glitches across the whole archive. Sort a copy by `start` if your code depends on strict order. There are no word-level timestamps, so highlighting follows the audio one segment at a time.

#### Transcripts with missing times

CastTrace's own transcripts (`audio_pipeline`) and Whisper transcripts always have start and end times. Some publisher transcripts (`official`) don't:

| Timing | What the data looks like | Seen in |
|---|---|---|
| full | `start` and `end` set | most transcripts |
| start only | `start` set, `end` is `0`; the transcript's `duration_seconds` is `0` and the episode has no `duration_seconds` | some Lex Fridman and This American Life episodes |
| none | `start` and `end` are `0` in every segment; `duration_seconds` is `0` | the Freakonomics Radio and Radiolab publisher transcripts |

Work out which kind you have before showing timestamps or syncing audio:

```ts
export function timing(t: Transcript): "full" | "start_only" | "none" {
  if (!t.segments.some((s) => s.start > 0)) return "none";
  return t.segments.some((s) => s.end > 0) ? "full" : "start_only";
}

/** A segment's end time, using the next segment's start when the end is missing. */
export function endOf(segments: Segment[], i: number): number {
  const s = segments[i];
  if (s.end > s.start) return s.end;
  return segments[i + 1]?.start ?? s.start;
}
```

With `none`, hide timestamps and audio sync and show the text as paragraphs. `format=text` prints `[00:00:00]` on every line for these, and `format=vtt` isn't usable for `start_only` or `none`. A handful of segments elsewhere also have `end` equal to or slightly before `start`; `endOf` handles those too.

## Errors

Every error has the same shape. `code` is stable, so check it in code. `message` is for people and may change.

```json
{"error":{"code":"episode_not_found","message":"no episode \"999\" in demo_show"}}
```

| Status | `code` | When |
|---|---|---|
| 400 | `bad_limit` | `limit` isn't a whole number from 1 to 500 (1 to 50 for search) |
| 400 | `bad_offset` | `offset` isn't a whole number, 0 or more |
| 400 | `bad_order` | `order` isn't `newest` or `oldest` |
| 400 | `bad_format` | `format` isn't `json`, `text` or `vtt` |
| 400 | `missing_query` | search: no `q`, or only spaces |
| 400 | `query_too_long` | search: `q` is over 500 characters |
| 400 | `bad_model` | search: `model` isn't `small` or `large` |
| 400 | `bad_group` | search: `group` isn't `chunk` or `episode` |
| 400 | `bad_date` | search: `from` or `to` isn't `YYYY-MM-DD` or an RFC 3339 time |
| 400 | `bad_date_range` | search: `from` is after `to` |
| 400 | `too_many_podcasts` | search: more than 25 podcasts |
| 401 | `unauthorized` | the key is missing or wrong |
| 404 | `podcast_not_found` | no podcast with that slug (also for a search's `podcast` filter) |
| 404 | `episode_not_found` | no episode with that `id` (or number) in the podcast |
| 404 | `transcript_not_found` | the episode has no transcript yet, or none from the requested `source` |
| 404 | `not_found` | no such endpoint |
| 405 | `method_not_allowed` | anything other than `GET`, `HEAD` or a CORS preflight `OPTIONS` |
| 500 | `internal` | a server error. Retrying later is reasonable. |
| 502 | `search_failed` | the embedding service or the search index failed. Retry. |
| 503 | `search_unavailable` | search isn't set up on this server |
| 503 | `search_index_missing` | the index for that `model` isn't loaded yet |
| 503 | `search_busy` | the embedding service is rate-limiting. Retry after the `Retry-After` header's seconds. |
| 504 | `timeout` | the database took more than 15 seconds, or a search more than 20. Retry. |

There's no rate limiting today. Cache what you can (see below), and don't fetch every transcript on page load.

## Caching

The data changes only when new transcripts are loaded into the API, which happens in batches as shows are transcribed.

- **Transcripts** carry `Cache-Control: private, max-age=300` and an `ETag`. Browsers reuse them for 5 minutes, then revalidate: they send the ETag back as `If-None-Match`, and the server answers `304 Not Modified` with no body if the transcript hasn't changed. `fetch` in a browser does this on its own. In your own server code or proxy, pass `If-None-Match` and `ETag` through (the proxy example above does). The ETag is different for each `format`.
- **Lists and episodes** send no caching headers. On a server, caching them for a few minutes (for example Next.js `fetch(url, { next: { revalidate: 300 } })`) is safe and saves round trips.

## TypeScript types and client

```ts
// casttrace.ts

export interface Podcast {
  slug: string;
  title: string;
  episodes: number;
  transcribed_episodes: number;
  latest_transcribed_episode_at?: string;
}

export interface PodcastRef {
  slug: string;
  title: string;
}

/** "audio_pipeline" | "official" | another source name */
export type TranscriptSource = string;

export interface Episode {
  id: string;
  number: number;
  title: string;
  published_at?: string;
  episode_url?: string;
  audio_url?: string;
  transcript_sources: TranscriptSource[];
  transcript_source?: TranscriptSource;
  speakers?: string[];
  segment_count?: number;
  word_count?: number;
  duration_seconds?: number;
}

export interface Speaker {
  label: string | null;
  name: string | null;
  seconds: number;
  /** "voice_match" | "voice_match_extra" | "manual" | "title" | "transcript" */
  named_by: string | null;
  score?: number;
}

export interface Segment {
  start: number;
  end: number;
  speaker: string | null;
  speaker_label: string | null;
  text: string;
}

export interface Transcript {
  source: TranscriptSource;
  segment_count: number;
  word_count: number;
  duration_seconds: number;
  updated_at: string;
  speakers: Speaker[];
  segments: Segment[];
  provenance?: Record<string, unknown>;
}

export interface PodcastsResponse { podcasts: Podcast[] }
export interface PodcastResponse { podcast: Podcast }
export interface EpisodesResponse {
  podcast: PodcastRef;
  total: number;
  limit: number;
  offset: number;
  next_offset: number | null;
  episodes: Episode[];
}
export interface EpisodeResponse { podcast: PodcastRef; episode: Episode }
export interface TranscriptResponse extends EpisodeResponse { transcript: Transcript }

export type SearchModel = "small" | "large";

export interface SearchResult {
  score: number;
  podcast: PodcastRef;
  episode: Pick<Episode, "id" | "number" | "title" | "published_at" | "episode_url" | "audio_url">;
  start: number;
  end: number;
  speakers: string[];
  text: string;
}

export interface SearchResponse {
  query: string;
  model: SearchModel;
  group: "chunk" | "episode";
  filters: { podcasts: string[]; from?: string; to?: string; speaker?: string };
  results: SearchResult[];
  timing_ms: { embed: number; search: number; total: number; cached: boolean };
}

export interface SearchOptions {
  model?: SearchModel;
  podcasts?: string[];
  from?: string;      // "2024-01-01" or an RFC 3339 time
  to?: string;
  speaker?: string;
  limit?: number;     // 1-50
  group?: "chunk" | "episode";
}

export type ErrorCode =
  | "bad_limit" | "bad_offset" | "bad_order" | "bad_format"
  | "missing_query" | "query_too_long" | "bad_model" | "bad_group" | "bad_date" | "bad_date_range" | "too_many_podcasts"
  | "unauthorized" | "podcast_not_found" | "episode_not_found" | "transcript_not_found"
  | "not_found" | "method_not_allowed" | "internal" | "timeout"
  | "search_failed" | "search_unavailable" | "search_index_missing" | "search_busy";

export class CastTraceError extends Error {
  constructor(public status: number, public code: ErrorCode | string, message: string) {
    super(message);
  }
}

// Server-side client: the key comes from the environment, never from the browser.
const BASE = process.env.CASTTRACE_API_URL ?? "https://api.casttrace.io";

async function get<T>(path: string, params: Record<string, string | number | undefined> = {}): Promise<T> {
  const url = new URL("/v1" + path, BASE);
  for (const [k, v] of Object.entries(params)) if (v !== undefined) url.searchParams.set(k, String(v));
  const res = await fetch(url, { headers: { Authorization: `Bearer ${process.env.CASTTRACE_API_KEY}` } });
  if (!res.ok) {
    const body = await res.json().catch(() => null);
    throw new CastTraceError(res.status, body?.error?.code ?? `http_${res.status}`, body?.error?.message ?? res.statusText);
  }
  return res.json() as Promise<T>;
}

const enc = encodeURIComponent;

export const castTrace = {
  podcasts: (opts: { all?: boolean } = {}) =>
    get<PodcastsResponse>("/podcasts", { all: opts.all ? "true" : undefined }),
  podcast: (slug: string) =>
    get<PodcastResponse>(`/podcasts/${enc(slug)}`),
  episodes: (slug: string, opts: { limit?: number; offset?: number; order?: "newest" | "oldest"; all?: boolean } = {}) =>
    get<EpisodesResponse>(`/podcasts/${enc(slug)}/episodes`, {
      limit: opts.limit, offset: opts.offset, order: opts.order, all: opts.all ? "true" : undefined,
    }),
  episode: (slug: string, id: string) =>
    get<EpisodeResponse>(`/podcasts/${enc(slug)}/episodes/${enc(id)}`),
  transcript: (slug: string, id: string, opts: { source?: string } = {}) =>
    get<TranscriptResponse>(`/podcasts/${enc(slug)}/episodes/${enc(id)}/transcript`, { source: opts.source }),
  search: (q: string, opts: SearchOptions = {}) =>
    get<SearchResponse>("/search", {
      q, model: opts.model, podcast: opts.podcasts?.join(","), from: opts.from, to: opts.to,
      speaker: opts.speaker, limit: opts.limit, group: opts.group,
    }),
};
```

## Building the usual screens

**Show list.** `GET /v1/podcasts` gives every show with transcripts and its counts. `latest_transcribed_episode_at` works as a "new" badge or a sort key.

**Show page.** `GET /v1/podcasts/{slug}` for the header, and `GET /v1/podcasts/{slug}/episodes?limit=50` for the list. For "load more" or infinite scroll, keep requesting `offset=next_offset` until it's `null`. `total` gives the count to show. Add `all=true` if you also want to list episodes that aren't transcribed yet. For those, `transcript_sources` is `[]`.

**Episode page.** `GET .../episodes/{id}/transcript` returns everything the page needs in one request: the show, the episode and the transcript. Suggested routes: `/{slug}` and `/{slug}/{episode id}`, optionally with `?t=754` to start at a time.

**Following along with the audio.** Play `audio_url` in an `<audio>` element. On `timeupdate`, highlight the segment that contains the current time. This works for every transcript with start times; hide it for those with none (see [Transcripts with missing times](#transcripts-with-missing-times)).

```ts
/** Index of the segment playing at time t (seconds), or -1 before the first one. */
export function segmentAt(segments: Segment[], t: number): number {
  let lo = 0, hi = segments.length - 1, found = -1;
  while (lo <= hi) {
    const mid = (lo + hi) >> 1;
    if (segments[mid].start <= t) { found = mid; lo = mid + 1; } else hi = mid - 1;
  }
  return found;
}
```

Clicking a segment's timestamp sets `audio.currentTime = segment.start`. To format a timestamp as `1:02:05`:

```ts
export function clock(sec: number): string {
  const s = Math.floor(sec), h = Math.floor(s / 3600), m = Math.floor(s / 60) % 60, r = s % 60;
  const mm = h ? String(m).padStart(2, "0") : String(m);
  return (h ? `${h}:` : "") + `${mm}:${String(r).padStart(2, "0")}`;
}
```

**Speakers.** Show `segment.speaker`, and when it's `null` show something like "Unknown speaker". Use `speaker_label` (or the name, if there's no label) as the key for a speaker's color, so two unknown voices still look different. Consecutive segments by the same speaker can be merged into one block. The transcript's `speakers` array, already sorted by talk time, can drive a "who's in this episode" list or a filter. Merge entries with the same `name` first.

**Captions.** `?format=vtt` plugs into `<track kind="captions" srclang="en" src="...">`. The `src` request can't carry the key, so point it at your proxy (see [Calling the API from a website](#calling-the-api-from-a-website)). Speaker names arrive as WebVTT voice tags, which players can display or style with `::cue(v[voice="Alice Host"])`.

**Search across shows.** `GET /v1/search?q=...` returns passages, best first. Show each with the podcast and
episode title, the date, `clock(start)`, the speakers and the text, and link it to the episode page at that time
(`/{slug}/{episode id}?t={Math.floor(start)}`). A show picker maps to `podcast`, a date range to `from`/`to`, and
`group=episode` gives a "one result per episode" list. To compare the two models, run the same search with
`model=small` and `model=large` side by side.

**Search within an episode.** The whole transcript is loaded on the page, so filter `segments` in the browser. To show context, scroll to the matching segment and highlight it.

**Download or copy.** `?format=text` is a readable plain-text version for a "copy transcript" or "download" button. Like captions, a download link needs to go through your proxy.

## Things to know

- **Text is plain text, never HTML.** It can contain `<`, `>` and `&` (see the examples). React escapes text by default, so don't use `dangerouslySetInnerHTML` with it.
- **Names come from different places.** In `audio_pipeline` transcripts, names come from CastTrace's voice matching or were set by hand. In `official` transcripts, they're whatever the publisher wrote, which may be all caps (`ALICE`) or a first name only. Show them as they are, or tidy the case for display.
- **Some transcripts have no speakers at all.** Whisper transcripts without speaker information have `"speakers": []`, and every segment has `speaker: null`. Render them as plain timestamped paragraphs.
- **Timestamps match the audio as it was transcribed.** Many podcast hosts insert ads dynamically, so today's `audio_url` file can carry different ads than the copy CastTrace processed. After an ad break, the highlighted text can then be ahead or behind by the difference. Episodes without inserted ads line up exactly.
- **Audio isn't served by this API.** `audio_url` and `episode_url` point at the publisher. Playing the audio in `<audio>` needs no CORS. Reading its bytes from JavaScript (for example to draw a waveform with Web Audio) depends on the publisher's CORS policy.
- **Not in the API yet:** show artwork, and show or episode descriptions. A frontend has to do without these for now, or get them elsewhere (artwork and descriptions are in each show's RSS feed).
