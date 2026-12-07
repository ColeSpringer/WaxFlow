# WaxFlow HTTP API

Status: progressive v0, the first service surface. This file is the
committed API contract: golden response fixtures in
`server/testdata/golden/` are asserted in tests, and the `client` package
is the reference consumer. Endpoints marked *later* are designed but not
yet served; requesting them returns the 404 envelope.

Conventions:

- Default port **4418**. No `/api/v1` prefix; JSON bodies carry
  `"schemaVersion": 1` instead.
- Errors are always the family envelope, kebab-case codes shared with the
  CLI exit-code contract (`waxflow exit-codes`):

      {"error": "human text", "code": "not-found", "schemaVersion": 1}

- A message a client reads (the envelope's `error`, a job's error, wait
  and warnings) names no path of the daemon's: where the system's
  error quoted one, its operation and cause stay (`open: permission
  denied`) and the path goes, while a reference under a library root
  stays. `GET /roots` shows paths by design.
- Codes: `invalid-request unauthorized signature-invalid
  signature-expired source-changed not-found unsupported-format
  unsupported-source malformed-input payload-too-large source-unreadable
  output-unwritable overloaded canceled catalog-unavailable
  root-unavailable internal`.
- `unsupported-format` and `malformed-input` are different answers and are
  worth telling apart: the first is a well-formed stream this build does not
  cover (a codec it has no decoder for, a spec its encoders cannot produce),
  which a client can act on by asking for something else; the second is a file
  whose bytes deviate from their own format, which nothing can convert.
- Status mapping: 400 invalid-request, 401 unauthorized, 403
  signature-invalid/expired, 404 not-found, 410 source-changed, 413
  payload-too-large, 415 unsupported-format, 416 (range refusal, code
  invalid-request), 422 malformed-input, 501 unsupported-source, 503
  overloaded, catalog-unavailable and root-unavailable (each with
  `Retry-After: 2`), 500 the rest.
- `root-unavailable` is a configured library root whose folder does not open,
  or opens empty (an unplugged drive, a mount point whose drive or share has
  not arrived, a mount that failed). The daemon serves its other roots
  meanwhile, and the first request after the folder opens with something in
  it mounts it, so retrying is the right answer; `GET /roots` says which
  roots are down and why. A folder that stops answering before it mounts (a
  dead network mount) costs a request 5 s once, then answers at once; one
  that hangs while mounted holds the requests reading it, as any blocked read
  does.
- A JSON body holding a value of the wrong type is `400` naming the key
  path and the type it wants (`request body: srcs.from: want an integer`),
  and one holding a number its key cannot hold names the number
  (`request body: vorbisQuality: 1e400 is out of range`).
- A query parameter that holds a number, a boolean or an `id` pin refuses an
  empty value, `400` naming what omitting it means (`from is present but
  empty; omit it to start at the source's start`): absent is its only
  spelling of the default. A named choice (`format`, `container`, `gain`,
  `dynamics`, `q`) takes an empty value as its default.
- A path that exists under other methods answers **405** with an `Allow`
  header listing them, and code `invalid-request` (no code maps to 405).
  A path no endpoint claims stays 404 `not-found`.

## Authentication

Control endpoints require an API key: `X-API-Key: <key>` or
`Authorization: Bearer <key>` (SHA-256 + constant-time compare, multiple
keys supported). Playback endpoints (`/stream`) accept an API key **or**
a signed query. A valid API key wins outright: signature parameters on a
keyed request (even stale or tampered ones) are ignored, so a trusted
caller re-fetching an expired signed URL with its key just works. Source
identity is separate from auth: any request carrying `id` gets `410
source-changed` when the file changed, keys included; drop `id` to opt
out of pinning.

**Fail closed:** with a non-loopback `addr` and no `apiKeys`, the daemon
refuses to start unless `allowUnauthenticated: true` is explicit.

### Signed URLs (ADR-0003)

`exp` (unix seconds) + `kid` (key id) + `sig` = base64url (no padding) of
HMAC-SHA256 over:

    "waxflow-v1" "\n" method "\n" path "\n" canonicalQuery

- `canonicalQuery`: every query parameter except `sig`, percent-encoded
  per RFC 3986 (uppercase hex, `%20` for space, `~` bare), sorted by key
  then value, joined with `&`. Every playback-affecting parameter is
  inside the signature.
- **HEAD signs and verifies as GET**, so players' preflight HEADs pass.
- Expiry leeway: **60 seconds** of clock skew is tolerated.
- Signed URLs must carry `id=<size>-<mtimeNS>`, the source identity they
  were minted for. If the file changed, playback returns `410
  source-changed` and the client re-mints. Key-authed requests may send
  `id` voluntarily to get the same pinning.
- Default TTL: `max(6h, 2 x source duration)`.

Mint with `POST /sign`, the `client` package (`client.MintURL` offline),
or `waxflow sign`.

## Endpoints

| Method and path | Auth | Purpose |
|---|---|---|
| `GET /ping` | none | liveness (Docker HEALTHCHECK): `{"status":"ok","schemaVersion":1}` |
| `GET /version` | key | `{"schemaVersion":1,"version":"v1.0.0"}`; `version` is the build's `git describe` stamp (a tag, a tag-commit-SHA, or `dev` for a plain `go build`), not a fixed constant |
| `GET /caps` | key | capability discovery (see below) |
| `GET/POST /probe` | key | container/track/warning report for a source |
| `POST /sign` | key | mint a signed playback URL |
| `GET/HEAD /stream` | key or sig | progressive stream (decision ladder) |
| `POST /transcode` | key | synchronous one-shot; the response body is the transcode |
| `GET /hls/master.m3u8` | key or sig | HLS master playlist (ladder; see the HLS section) |
| `GET /hls/media.m3u8`, `/hls/init.mp4`, `/hls/seg/{n}.m4s` | key or sig | HLS variant playlist, init header, media segments |
| `POST /hls/timeline` | key | mint a multi-source timeline (a play queue) into a `tl` digest |
| `GET /cache/stats`, `POST /cache/gc` | key | cache operations |
| `POST /roots/reload` | key | reconcile library roots from the re-read config (present only when wired; see `delivery.rootsReload`) |
| `GET /roots` | key | every library root, mounted or not, with the reason one is not (see `delivery.rootsStatus`) |
| `GET /metrics` | key or metricsKey | Prometheus text exposition |
| `GET /demo` | none (dev mode only, `demo: true`) | browser test page |
| `POST /uploads`, `DELETE /uploads/{id}` | key | spool one-shot sources; reference as `src=upload:<id>` |
| `POST /jobs`, `GET /jobs[/{id}]`, `DELETE /jobs/{id}` | key | async full-file transcode/analyze/merge/split jobs |
| `GET /jobs/{id}/events` | key or sig | server-sent job progress events (`EventSource` cannot set headers) |
| `GET /jobs/{id}/result[/{n}]` | key or sig | finished output file (full ranges), or the job's product as JSON when it wrote no file |
| `GET /art`, `GET /lyrics` | key or sig | embedded cover art / lyrics passthrough (raw bytes, ETag'd, no resizing) |

## Source references

A source reference names one input, wherever one is taken: `src`, a job's
`srcs` and `cue`, a timeline member's `src`.

- `<root>/<relative/path>`: a file under a configured library root.
- `upload:<id>`: a spooled one-shot upload (POST /uploads).
- `pid:<id>`: an item the daemon's pid lookup maps to a root-relative
  reference (`pidLookupURL`, see [`pid:` lookup host](#pid-lookup-host)) or a
  catalog resolver serves (`delivery.pid` in `/caps`), and `501
  unsupported-source` where neither is configured. A pid reference
  re-resolves to the item's current path on every request, or as often as
  the host's `Cache-Control: max-age` allows, so renames and moves are
  transparent: the source identity pins bytes, not locations.

A reference is a byte string, because a file name is: on Linux a name is
any bytes, and on Windows it can hold a lone surrogate. A query string
carries those bytes as it carries any (`src=music/caf%E9.flac`). JSON
cannot. A JSON string is UTF-8, and an encoder writes U+FFFD for a stray
byte, which names another file. So a reference has a **text form**, and
that is what every JSON document here carries:

- A reference that is valid UTF-8 is its own text form.
- Any other is `pct:` followed by the reference with each stray byte, and
  each `%`, written `%XX`: `pct:music/Artist/caf%E9.flac`.

Text that does not start with `pct:` is read as the reference. After
`pct:`, `%XX` (two hex digits, either case) is one byte and every other
byte is itself: `+` is a plus sign, and a literal `%` is `%25`. A `%`
without two hex digits after it is `400 invalid-request`, and so is `pct:`
with nothing after it. Any reference may be written this way, whether or
not it needs it (`"pct:" + url.PathEscape(ref)` in Go), and the two
spellings of one reference are one reference: they share cache entries,
and a timeline of either has one digest.

The form is read wherever a reference is: the bodies of `POST /probe`,
`/sign`, `/jobs` and `/hls/timeline`, query strings (which never need
it), `waxflow sign --src`, and a pid lookup host's answer. The daemon
writes it wherever it puts a reference into JSON: a job document's
`request.src` and `request.srcs`, and its own stored jobs, timelines and
HLS descriptors. A URL it mints carries the reference's bytes
percent-encoded in the query, with no marker unless the reference itself
starts with `pct:`. The Go `client` package takes a reference's own bytes
and writes the form itself.

A reference in JSON has to be one a decoder reads as written. A stray byte
in it, or a `\uDXXX` escape of half a surrogate pair (how Python's
`json.dumps` writes a `surrogateescape` name, `caf\udce9`), would be read
as U+FFFD, so either is `400 invalid-request` with the form to use
instead. Only the reference is held to that: a stray byte in a field
beside it reads as it always did.

A name the platform cannot hold names no file. On Windows a name is
UTF-16, so a reference whose bytes are neither UTF-8 nor a lone surrogate
is `404 not-found`, where the conversion would otherwise open the name
with U+FFFD in its place.

A message that quotes a name, or bytes of the file, goes out with each
stray byte written `\xNN`: the error envelope, a job document's error,
wait and warnings, and a probe's warnings and notes.

A path in the configuration is bytes too, and takes the same form:
`roots[].path`, `dataDir`, `cacheDir`, `scratchDir`, `tlsCert`, `tlsKey`
and `catalogDB`, in the file or in their `WAXFLOW_*` variables, are read
from it, and `GET /roots` writes it.

## `pid:` lookup host

A `pid:<id>` reference names an item by the id its host (WaxDeck, say)
hands out instead of by location. The stock daemon resolves it by asking
that host over HTTP when `pidLookupURL` is configured
([configuration](configuration.md#pid-sources)); without it, every build
here answers `pid:` with `501 unsupported-source`.

The host's side of the contract:

- **Request.** `GET <pidLookupURL>/<id>` with `Accept: application/json`,
  `User-Agent: waxflow`, and `Authorization: Bearer <pidLookupKey>` when a
  key is configured. The id is 1 to 128 characters of `A-Z a-z 0-9 _ -` (a
  WaxBin ULID, or a prefixed id); anything else is refused as
  `400 invalid-request` before any request is made. The daemon connects to
  the host directly; the proxy environment variables are not consulted.
- **Answer.** `200` with a JSON object whose `ref` is a root-relative
  reference under one of the daemon's roots,
  `{"ref": "music/Artist/Album/01.flac"}`; other fields are ignored and the
  body is capped at 64 KiB. `ref` is the reference's text form
  ([Source references](#source-references)), which is how a host names a
  file whose name is not UTF-8, as JSON holds no such bytes:
  `{"ref": "pct:music/Artist/caf%E9.flac"}`, each stray byte and each `%`
  written `%XX` behind the `pct:` marker. A host may write every answer
  that way (`"pct:" + url.PathEscape(ref)` in Go, or `source.Ref(ref).Text()`
  with this module, which escapes only what needs it). `404` or `410` means
  no such item (`not-found` to the client); `400` or `422` means the host
  rejected the id (`invalid-request`). `401`, `403`, `408`, `429`, any
  `5xx`, a connection failure or an answer slower than 5 s read as the host
  being down: clients get `503 catalog-unavailable` with `Retry-After: 2`,
  and jobs wait for it (`waiting`) as they wait for an unmounted root; a
  refused key is logged once and is the operator's to fix. Any other
  status, redirects included, a `200` whose body is not that shape, or a
  `ref` the roots refuse (no root, a scheme, a path that escapes its root,
  a directory) is `500 internal`: the host is broken, not down. So is a
  `ref` a JSON decoder would read as another name (a stray byte, or a
  `\udXXX` escape of half a surrogate pair, which is how Python's
  `json.dumps` writes such a name), and a `pct:` reference with a malformed
  escape. Envelope text names the pid and a status, never the host or a
  path (a signed URL's holder reads it); what the host answered, and why it
  could not be reached, go to the daemon log, once per outage. Callers
  asking for one pid at the same time share one request.
- **Caching.** The daemon asks on every resolution unless the answer
  carries `Cache-Control: max-age=N`, which lets it remember the reference
  for N seconds (an hour at most; `no-store` or `no-cache` beside it means
  do not). An answer is remembered only once its file opened, and a
  remembered path that turns out gone is asked again once, so a rename the
  host tracks heals on the next request. A path reused for a different
  file inside the window is served under the stale pid until it expires: a
  signed URL answers `410` (its identity no longer matches), while a keyed
  request or a job, which pins no identity, gets the new file's bytes.
- **Health.** `waxflow doctor` asks for the id `00000000000000000000000000`
  and passes when the answer is one a client would get as `not-found`
  (`404`, `410`) or `invalid-request` (`400`, `422`), or a `200` whose file
  opens. An answer clients would get as `503` or `500`, such as a `200`
  whose `ref` the roots refuse, fails it. The daemon itself never waits on
  the host at startup.

The resolved file keeps `pid:<id>` as its reference, so signed URLs and
cache keys are keyed by pid: a rename or move the host tracks keeps a
minted URL playing and its cache entries warm, while replaced bytes still
die with `410 source-changed` (identity pins bytes, not locations,
ADR-0003). Every surface that takes a source reference takes a pid
(`/stream`, `/probe`, `/sign`, jobs, HLS, timelines, and
`waxflow probe|transcode|split|sign`), and `/caps` reports `delivery.pid`.

## GET /probe, POST /probe

`GET /probe?src=<ref>[&strict=1]` or `POST /probe` with
`{"src": "<ref>", "strict": false}`. Both forms reject names they do not
know: `src` and `strict` are the whole surface, and a misspelled `strict`
would otherwise return the opposite of what was asked. For the same reason
GET reads `strict` as `1`, `true` or `yes` and `0`, `false` or `no` in any
case, and refuses any other value, `400` (`strict "maybe": want a boolean`).

    {
      "schemaVersion": 1,
      "container": "wav",
      "tracks": [{
        "id": 0, "codec": "pcm", "rate": 44100, "channels": 2,
        "layout": "FL|FR", "sampleType": "int", "bitDepth": 16,
        "samples": 2205, "durationSeconds": 0.05, "default": true,
        "samplesExact": true
      }],
      "warnings": ["..."],
      "notes": ["..."]
    }

The body also carries the source's tag summary when present: `tags`
(canonical uppercase keys to value lists, ReplayGain included; the lyric
sheet is excluded, `hasLyrics` plus `GET /lyrics` cover it), `hasArt`,
and `hasLyrics`.

`tags` and `chapters` (`[{"startSeconds", "endSeconds", "title"}]`) both
need **no** mapper: a container that parses them surfaces them either
way, so a daemon embedded without one still reports what the file
carries. A mapper's values win when one is wired, since a tag library may
know forms and containers the container package does not. `endSeconds` is
omitted for the start-only chapter forms (Musepack SV8 chapter packets,
ASF markers, and the last chapter of a Nero `chpl`, whose others end at
the next start) that mean "until the next chapter, or end of stream"; a
caller deriving a span from chapter *n* reads it when present and chapter
*n+1*'s `startSeconds` when not.

`hasArt` and `GET /art` do still need a mapper, and that is deliberate
rather than an oversight: `hasArt` reports what `/art` **can serve**, and
`/art` serves only what the mapper hands it, so reporting `true` from a
cover-art atom the container merely saw would promise a payload the
endpoint then 404s. Text tags are what the container fallback covers.

`bitDepth` is the depth the **source** stores samples at. It is not
always the depth the pipeline decodes to: the signal path is float32, so
a 64-bit float source decodes at 32 bits and reports `bitDepth: 64`.
The companded and block-coded codecs go the other way: a G.711 track
reports `bitDepth: 8` and an IMA or MS ADPCM track `bitDepth: 4`, both
with `sampleType: "int"`, while all three decode to 16-bit samples. Those
are the numbers `ffprobe` puts in `bits_per_sample` for the same files.
`sampleType` (`"int"` or `"float"`) is the float discriminator; a client
must not infer one from a depth.

`warnings` lists input damage the tolerant parser worked around, and
`strict` turns damage into errors. On a frame-indexed payload (MP3, bare
or in a WAV or AIFF-C; ADTS) `strict` also walks the payload to its end, so
its verdict covers the whole file at the cost of reading it; without it a
probe reads headers, and damage past the head of such a payload is reported
by the read that reaches it (a transcode or analyze job lists it under
`warnings` with an `input damage:` prefix once the read has covered the
file; a merge job prefixes each finding with the member it came from,
`member 1:`). A strict probe takes a live slot for its walk, the way a
stream does, so a daemon whose pool is full answers it `503 overloaded`; a
tolerant probe takes none.
A strict probe of a frame-indexed payload reports the walked length as
exact: a count its headers stated is confirmed, or replaced by what a read
delivers when the run comes up short, which is reported as damage. Every
Matroska track joins those payloads: reading one exactly means walking its
clusters, which no open pays, so a tolerant probe reports the Info Duration
instead, or `samples: -1` where the file states none, and a strict one walks.
A read of such a file is gapless either way, because Matroska states its tail
trim per block rather than as a total. Any block may carry one, not just the
last (mkvmerge writes one at each append seam), and a laced block's trim
spreads over its laces from the last one backwards, as the spec places it at
the block's end; the timeline excludes the frames it names, so a seek across
one lands exactly. A packet copy of such a file into anything but Matroska is
declined for the transcode rung, which trims in PCM; a cut is declined the
same way when a kept packet carries a trim, and serves any destination when
the trimmed packets are dropped. MP3 files joined end to end (a bare MP3,
not one in a WAV or AIFF-C) play each as it plays alone: a joined file's
Xing, Info or VBRI frame is no audio, its encoder delay comes off where it
begins, and the file in front of it loses its end padding there, so
`samples` is the files' own lengths added up and a seek lands on the
timeline those trims leave. ID3 tags between the files (an ID3v1 tag closing
one, ID3v2 tags opening the next) pass with a note, not as damage. A Xing or
Info header that states no frame count still states its trims, and `samples`
is `-1` until a strict probe or a read counts the frames. A free-format
stream, whose frame headers state no bit rate, is read by the distance
between its headers, under the rule the tag library reads by; inside a WAV
or AIFF-C it is refused as before. A packet copy to MP3 is declined for the
transcode rung wherever the copy could not decode as its source does: a
joined file, a free-format stream, a head trim shorter than the decoder's
own 529 samples, an end trim with no head trim or on a run of no stated
length, and MP3 carried in Matroska or MP4 whose trims have not been
measured, which a copy measures first. Free-format frames joined behind
frames of stated rates are a walk's finding: a strict probe or a measure
marks the track, and a copy of a source nothing walked stops with an error
at the first of them. `samplesExact` and `samplesAdvisory` say which kind
of number `samples` is: `samplesExact` a measured one, `samplesAdvisory` a
rounded total fit for display and not for arithmetic that has to add up
(ASF's ticks, a Matroska Info Duration, a WAV fact chunk over MP3 frames),
and neither the headers' own count taken at its word. FLAC, WavPack and
Ogg-FLAC report `samplesExact` from a tolerant probe: their opens verify the
declared total against the payload in both directions, from one read of the
tail, and report a shortfall as damage and an overrun as a note. Ogg-FLAC
checks STREAMINFO's total against its frames, from the first to the end of the
last whole frame in its tail, since each FLAC frame states its own position; a
read finds any damage earlier in the file, where it is, and fills a lost
frame with silence so what follows keeps its place. Native and Ogg FLAC read
frame numbers that skip with every frame intact (frames deleted without
renumbering) the same way, as a hole, where the stream could hold the
frames; a first frame lost to damage is a hole from sample 0, not a stream
that starts late. A native FLAC or WavPack
whose measurement had to cross damage keeps the corrected length without the
flag, since an authoritative length caps a decode and one walked past a hole
should not. A progressive MP4 with no iTunSMPB takes its trims from its edit
list: the front one from the media time, and the played length from the
duration, with a delay or without. A duration in a timescale coarser than the
sample rate is read as the longest length it can be the rounding of, so a
millisecond edit that only restates the sample table trims nothing. A list
of several edits is a cut list and states no length. A
fragmented MP4 states its length in an edit list where it has
one; where it does not, a segment index (`sidx`) covering the whole file is
read as the headers' own count, the same declared tier a progressive sample
table sits in. An index covering only the first fragment is ignored rather
than believed, and a movie header duration is advisory. A strict probe walks
the fragments once, which reads their headers and reports either count as
`samplesExact`. A fragmented MP4 cut short at a fragment boundary reads to a
clean end, and the read that reaches it reports the fragments short of the
declared count as damage, as the walk does. `notes` is the other half and is never damage: what this build did
with a file that is perfectly well formed, such
as ignoring a stream it cannot use, capping a chapter list at its own limit,
rescaling a timeline whose timescale is not the sample rate, or reporting a
band it does not synthesize. `strict` never refuses over a note, which is the
whole reason the two are separate fields; a client leading with "input
damage" wants `warnings` alone. `samples: -1` means unknown length. This is
byte-identical to `waxflow probe --json`.

`truncatedSamples` is how many samples the default track's header declares
past the end of what the file holds, at that track's rate: what a file cut
short lost off its end. `samples` is the length that is there, so the two
together are what the file claimed, and a caller that must not take part of
a track for the whole reads this field instead of a warning's wording. It is
counted on the played timeline, as `samples` is, so a cut that took only an
encoder's end padding counts nothing. It is counted wherever a short payload
is reported as damage and the shorter length adopted. A probe knows it for
FLAC (native and Ogg), WavPack, Musepack, WAV, AIFF and a progressive MP4's
sample table. An MP3 (bare or in a WAV or AIFF-C) and a fragmented MP4 are
held against their declared count only where a read reaches the end of the
payload, which a tolerant probe leaves to the read, so theirs is on the
result of a job that read the file (below) and not here. A WavPack or FLAC
whose read from the start ends short of the length its open checked counts
the rest too, so a job's count can exceed the probe's. A probe knows it for
Monkey's Audio as well: the descriptor counts the frame data, so a cut file
is known at open, where the frame the cut fell in is tried and counted with
the frames behind it when it no longer decodes. A file of a version before
3.98 carries no such count: one cut inside its last frame is not detected
at open and fails at that frame. The field is absent for a whole file, for a
header that states no length to fall short of, and for a length that is not
stated in samples (ASF, Matroska).

## GET /stream

    /stream?src=<ref>&format=auto|wav|flac|alac|wavpack|mp3|aac|he-aac|opus|vorbis&rate=&ch=&bits=16|24&bitrate=|q=&hev2=&container=&gain=&dynamics=&t=&from=&to=&track=&maxBitRate=
    /stream?tl=<digest>&format=...&rate=&ch=&bits=&bitrate=|q=&hev2=&container=&gain=&dynamics=&t=&crossfadeSeconds=&maxBitRate=

The second form streams a minted multi-source timeline instead of one
source (see Multi-source timelines below).

`src` is a source reference (see Source references above).

Parameters (unknown parameter names are rejected):

- `format`: `auto` (default) engages the decision ladder; `wav` forces a
  WAV transcode; `flac` a FLAC one (lossless, level 5; a FLAC source
  under `format=flac` with no transforming parameters direct-plays
  instead); `alac` a lossless Apple Lossless stream in progressive
  fragmented MP4 (`audio/mp4`); `mp3` a baseline CBR MP3 (128 kbit/s
  default, `bitrate`/`q` select it); `aac` an AAC-LC stream in
  progressive fragmented MP4 (`audio/mp4`, 128 kbit/s default,
  `bitrate`/`q` select it; the init header's edit list carries the
  gapless trims); `he-aac` an HE-AAC v1 stream in the same wrappers
  (64 kbit/s default, `bitrate`/`q` select it, output rates
  32/44.1/48 kHz; a copyable HE-AAC source under `format=aac` remuxes
  rather than re-encoding, so
  `he-aac` is for encoding *to* SBR), or HE-AAC v2 under `hev2=1`
  (parametric stereo over a mono SBR core, 32 kbit/s default, stereo
  sources only); `opus` an Ogg-Opus stream (`audio/ogg`, 96 kbit/s
  default, `bitrate`/`q` select it) from the full Opus encoder: SILK,
  hybrid, and CELT modes with analyser-driven speech/music selection;
  `wavpack` a lossless native .wv stream (`audio/x-wavpack`), whose
  compression level is a job or CLI parameter rather than a /stream one,
  like FLAC's. Its metadata is an APEv2 block after the audio, written by
  the muxer itself rather than by the tagging post-pass: text tags only,
  under APEv2's own key spellings (`Track`, `Year`, `Album Artist`), with
  multi-valued fields NUL-joined into one item per key as the format
  requires, and none under a name the format forbids (one byte long, or a
  Cover Art name). Cover art and chapters do not survive a .wv output.
  Other formats
  join as encoders land (`/caps` is the truth). `aiff` and `ape` exist for
  jobs but have no streaming form: 415. Monkey's Audio has no streaming form
  at all, not merely an inconvenient one -- a .ape opens with a seek table
  that is its only index, and with totals nothing knows until the audio has
  gone out. It carries its metadata the same way `wavpack` does, as an APEv2
  block the muxer writes after the audio. Live FLAC and ALAC streams omit the size hints
  and byte-rate pacing: a lossless encoder's output size is signal-dependent
  and unknown up front. CBR MP3 and Opus carry a size estimate. Completed
  cache entries serve with exact sizes like any other.
- `rate`, `ch`, `bits`: output sample rate, channel count (1, 2, or a
  conventional wider layout the source is mixed into with the positions it
  does not have left silent), bit depth (16 or 24, dithered when reducing).
  **Absent** keeps the source's; omitting the parameter is the only
  spelling of that. `rate=0`, `ch=0`, `bits=0`, `maxBitRate=0`, and a bare `rate=` are 400, because zero is
  not a rate, a channel count, a depth, or a cap. The HLS master form reads
  `format`, `rate`, `ch`, `bits`, `bitrate` and `hev2` through the same
  parser, so each parse refusal is the same answer in the same words on both
  (`rate "0": want a positive integer`), in one order: `rate`, `ch`,
  `bits`, `bitrate`, then `q`, then `hev2`, then the `bits` and kbit/s
  bounds. A lossy format's encoder owns its sample format,
  so `bits` does not apply to `mp3`, `aac`, `he-aac`, `opus` or `vorbis`
  and is ignored there; it is an output shape, not an encoder knob.

  "Keeps the source's" has one exception, and it is the lossy/lossless
  split rather than a per-encoder quirk. A source wider than the output
  format can hold (5.1 to `aac`, `mp3` or `opus`, none of which encode
  more than two channels) is **downmixed to stereo** with a BS.775
  matrix, on `/stream` and on HLS alike, and the daemon logs it at
  `warn`. Lossless outputs refuse instead: `alac`, `wavpack` and `ape`
  answer 415, because a lossless file that silently dropped four channels
  would be lying about what it holds. `ape` applies the same rule to depth:
  it holds 8, 16 and 24-bit, and a 32-bit source is refused rather than
  narrowed, since every other lossless output here carries 32-bit through.
  An explicit `bits=24` still converts it, because then the caller asked. `flac`, `vorbis`, `wav` and `aiff` carry
  multichannel natively and are untouched. An explicit `ch` is never
  overridden in either direction; one wider than the source places the
  source's channels and leaves the rest silent, and one whose layout has no
  place for a source position (a back pair meeting a side pair) is 415.

  The fold is the re-encoding rung's, which is the only rung that can
  fold: direct play ships the source's own bytes and a container rewrite
  moves the source's own packets, so both deliver the source's layout
  whatever it is. A 5.1 AAC file requested as `format=aac` is therefore
  served as 5.1, by packet move, while the same content as FLAC is
  re-encoded and folded. That is not a special case to remember, it is
  what those rungs are; `ch=2` asks for stereo specifically and gets it
  from every rung, because a channel count the source does not already
  have declines the passthrough rungs by construction.

  On a timeline (`tl=`) the count is applied per member, before the seam,
  so a member's level is its own fold's rather than the assembled
  envelope's. See the `tl` section below.
- `gain`: `off`, `track` (default), `album`, or an explicit `+/-dB`
  number. `track` and `album` resolve against the source's ReplayGain
  2 tags (Opus `R128_*` tags convert from the -23 LUFS reference), fall
  back from album to track, and resolve to 0 dB when the source carries
  none. Exact measured loudness belongs to jobs (`loudness: "analyze"`).
  Positive gain engages the true-peak limiter and is **clamped at
  +12 dB, or +24 dB with `dynamics=voice`** (see below). Read the
  ceiling off `/caps` (`dsp.gainMaxDb`, `dsp.gainMaxVoiceDb`) rather
  than assuming one.
- `dynamics`: `off` (default) or `voice`. `voice` is a spoken-word
  leveller: a gentle 2.5:1 compressor with makeup gain, meant to make an
  audiobook or podcast intelligible at low volume, where the quiet half
  of a wide-range reading otherwise falls under the room. It is
  deliberately audible: that is the feature. It always engages the
  true-peak limiter.

  **Dynamics acts on the post-gain signal, and composes with `gain`
  rather than replacing it.** The preset's curve has a fixed threshold,
  so level the signal to a known point first and let the preset shape it:

      /stream?src=book.m4b&format=opus&gain=-6.2&dynamics=voice

  The daemon cannot do the levelling for you on a live stream, because it
  cannot measure one before serving it; that is what analyze jobs are
  for. A client with a measured loudness sends the exact dB.

  **The gain ceiling is a function of this parameter**, which is worth
  stating plainly rather than leaving to be discovered: `gain=16` alone
  resolves to +12 dB, and `gain=16&dynamics=voice` resolves to 16. The
  +12 bound is calibrated for ReplayGain-style music normalization, where
  more is amplifying noise. Spoken word is a different taste: amateur
  podcast and audiobook recordings sit near -30 LUFS routinely and cannot
  reach a -14 LUFS target in one pass under +12. Declaring the source is
  speech raises the ceiling to +24. Both bounds are taste rather than
  safety: the true-peak limiter is what makes either one safe, and a
  dynamics preset always engages it.

  What the limiter guarantees, precisely: for any legal `gain`, the PCM it
  emits holds `truePeakCeilingDb` as measured by its own 4x detector. Two
  caveats worth budgeting for, because measuring the output will show them:

  - **Any other detector may read slightly higher.** `/analyze` measures
    with a different 4x design and reads about 0.04 dB over on broadband
    transients; that is detector disagreement, not headroom lost. It also
    follows BS.1770-4's rate schedule (4x below 96 kHz, 2x to 192 kHz,
    none above), so at high rates it is not measuring the same quantity
    the limiter bounds.
  - **Lossy output is bounded at the encoder's input.** For `wav` and
    `flac` the guarantee reaches the file (dither adds below it). For
    `opus`, `vorbis`, `aac` and `mp3` a decoder can reconstruct a true
    peak a few tenths of a dB above what the encoder was handed.

  A `dynamics` request never direct-plays: unlike `gain=track` on an
  untagged file, which resolves to 0 dB and is a genuine no-op, a preset
  has no no-op state.
- `t`: start position in **seconds** (decimal allowed), converted to the
  nearest sample. Seeks are sample-exact: the decoder pre-rolls from the
  nearest sync point. A `t>0` request is always a transcode (a new request
  per seek; live streams are not byte-addressable). Seeking at or past the
  end of the track is not an error: the response is a valid empty stream
  (`X-Content-Duration: 0.000`).
- `from`, `to`: bound the stream to a **sample range** of the source, `to`
  exclusive. This is the virtual-track surface: one offset range of one
  file, served as a stream in its own right. `from` defaults to the start
  and `to` to the end; `to=0` is `400` (the span would be empty; omit the
  parameter to mean the end). A range outside the source is `400` rather
  than clamped, since a cut point past the end means the caller's cut
  points describe a different file.

  A span is held to the source's measured length, `to` omitted or not: a
  source that delivers less fails the run rather than ending it early.
  The code says whose fault it is: `malformed-input` when the length is
  the file's own claim, and `internal` when it was counted by decoding the
  same source (WMA Pro, Voice and Lossless in ASF), since two decodes of
  one file then disagree. A source that reports damage on the way ends an
  open span where its read ends, as a whole-file run does.

  A span is streamed, not seeked: `plan.Samples`, `X-Content-Duration`,
  and the HLS segment count all describe the span, so
  `/hls/master.m3u8?v={...,"from":10804500,"to":18744300}` is a
  playlist for the virtual track alone. A spanned request never
  direct-plays, including one that only sets `to`.

  **Samples, not seconds, and the difference is load-bearing.** `t` is a
  seek, where a sample either way is meaningless, so it takes seconds. A
  span is not a seek: it declares *which samples are this track*, so it is
  content identity. A CUE boundary at 245.32 s is not exactly
  representable in binary (`245.32 * 44100` floors to 10818611, not
  10818612), which puts a one-sample error at every track boundary of a
  gapless album. That is exactly the failure a CUE split exists to avoid.

  The two compose, with different jobs: `from`/`to` say which samples the
  track is, `t` seeks **within** it.

      /stream?src=rip.flac&from=10804500&to=18744300        the virtual track
      /stream?src=rip.flac&from=10804500&to=18744300&t=30   30 s into it

  A span can also join a play queue: a timeline member takes the same
  `from`/`to` window, so consecutive carves of one rip play gaplessly
  inside a multi-source timeline (see Multi-source timelines).

  A span with no rate change is bit-exact: the same samples a split job
  writes for the same cut points. An Opus or AAC-LC span requested in its
  own `format` goes further and skips the decoder altogether, moving the
  source's own packets (the cut rung below). A **resampled** span is primed rather
  than started cold, which matters because HLS Opus is always 48 kHz and a
  CUE rip is 44.1 kHz, so a virtual track is resampled by construction.
  Unlike a file, a span has real audio ahead of its own first sample, and
  the segmented path feeds the resampler from it and discards the
  pre-roll. Its first samples are therefore the ones a continuous run of
  the whole source delivers at that offset, not a transient out of a
  zero-filled filter window. (The progressive form does not prime, matching
  what `t=` has always done at a seek; HLS is where a virtual track is
  served.)
- `track`: must name the default track until multi-track containers
  land.
- `bitrate`, `q`: lossy quality selection, mutually exclusive. `bitrate`
  is an explicit CBR rate in kbit/s and needs a format that takes one
  (`mp3`, `aac`, `he-aac`, `opus`). `q` is a preset, resolved for the
  format after `format=auto` resolves: a bit rate where the format takes
  one (`low` 96, `med` 128, `high` 192 kbit/s), and on `vorbis`, which is
  quality-driven, a Vorbis quality (`low` 2, `med` 4, `high` 6 on
  libvorbis's `-q` scale). On a lossless output both are `415`, and so
  under `format=auto`, which resolves to `wav`; a `q` refusal names the
  formats `q` serves ("q applies to lossy output (opus, vorbis, mp3, aac,
  he-aac); flac is lossless"). A `bitrate` on `vorbis` is `415` "bitrate
  does not apply to vorbis, which is quality-driven; use q=low, med, or
  high". A `bitrate`/`q` request forces a re-encode (never direct-play),
  and the resolved bit rate or quality is part of the cache key, so two
  presets that encode differently never share an entry. Every kbit/s value
  a surface takes (`bitrate`, `maxBitRate`, an HLS `bitrates` rung, a job's
  `bitrate`, the CLI's `--bitrate`) is refused above 2147483, the engine's
  `MaxBitrate` (`math.MaxInt32` bits per second) over 1000, with `400`
  (exit 2 on the CLI), before it is multiplied.
- `hev2`: boolean, selects HE-AAC v2 (parametric stereo, `mp4a.40.29`)
  for `format=he-aac`; any other format is `415`. Selection is explicit
  rather than bitrate-automatic, and the flag is part of the cache key:
  v1 and v2 at one bitrate are two different codecs and never share an
  entry. Mono sources are refused (encode v1 instead); the v2 default
  bitrate is 32 kbit/s.

  **Encoder knobs.** A knob is taken only by the formats below. Every
  surface refuses one set on any other format with `415`
  (`unsupported-format`, exit 5 on the CLI), naming the knob in its own
  spelling, the format, and the formats that take it; nothing ignores a
  knob silently. Unset, each keeps the encoder's default. A CLI knob flag
  counts as set whenever it is given, whatever its value, so `--bitrate 0`
  on flac is refused too.

  | knob | `/stream` | HLS | jobs | CLI | formats that take it |
  |---|---|---|---|---|---|
  | `Bitrate` | `bitrate`, `q` | `bitrate`, `bitrates` | `bitrate` | `--bitrate` | `opus`, `mp3`, `aac`, `he-aac` |
  | `VBR` | | | | `--vbr` | `opus`, `mp3` |
  | `VorbisQuality` | `q` | | `vorbisQuality` | `--vorbis-quality` | `vorbis` |
  | `HEAACv2` | `hev2` | `hev2` | `hev2` | `--he-v2` | `he-aac` |
  | `FLACLevel` | | | `flacLevel` | `--flac-level` | `flac` |
  | `WavPackLevel` | | | `wavpackLevel` | `--wavpack-level` | `wavpack` |
  | `APELevel` | | | `apeLevel` | `--ape-level` | `ape` |
  | `OpusComplexity` | | | | `--opus-complexity` | `opus` |
  | `OpusSignal` | | | | `--opus-signal` | `opus` |

  The first column is the `TranscodeOptions` field. The CLI's
  `--bitrate` is kbit/s, as every surface's bit rate is; on vorbis its
  refusal names `--vorbis-quality`. `--vorbis-quality` takes libvorbis's
  -1 to 10 scale, and an explicit 0 is refused (exit 2) because the
  encoder reads 0 as its default, 3. HLS serves only its segmented
  formats, so its bit-rate refusal names `opus`, `aac` and `he-aac`.
  `bits` is not a knob: a lossy format ignores it (see `rate`, `ch`,
  `bits` above).
- `container`: overrides the format's packaging where an alternative
  exists. It requires an explicit `format`, and a name the format cannot
  produce is `400` rather than a silent fall back to the default form.
  A container override never direct-plays: direct play serves the file in
  the wrapper it already has, so an override is always a request for bytes
  rung 1 does not hold. Where the codec survives, rung 2 answers it without
  re-encoding. The available forms, by format:

  | format | `container=` |
  |---|---|
  | `aac` | `adts`, `progressive`, `fragmented`, `mka` (empty is fragmented MP4) |
  | `he-aac` | `adts`, `progressive`, `fragmented`, `mka` (empty is fragmented MP4) |
  | `alac` | `progressive`, `fragmented` (empty is fragmented MP4) |
  | `flac` | `mka`, `ogg` (empty is native FLAC) |
  | `opus` | `mka`, `webm` (empty is Ogg) |
  | `vorbis` | `mka`, `webm` (empty is Ogg) |
  | `wav` | `mka` (empty is RIFF) |

  `container=adts` selects the raw ADTS elementary stream (`audio/aac`), a
  legacy opt-out for players without fMP4 support; it carries no gapless
  signaling, which is why fMP4 is the default. `container=progressive`
  flattens the MP4 boxes (`moov`+`mdat`, the `.m4a` most players expect)
  and back-patches its header, so it needs a seekable destination and is
  not a streaming form: `/stream` refuses it and a job output takes it.
  `container=fragmented` names the CMAF form explicitly. It is what the
  empty override already means on `/stream` and HLS, and it exists because
  the empty override no longer means it everywhere: every **file** output
  rewrites empty to `progressive`, since a file can satisfy the back-patch
  and streaming buys it nothing. That is all three job types (transcode,
  split, merge) plus `waxflow transcode` and `waxflow split`, through one
  engine-side rule so the set cannot drift. Naming `fragmented` is how a
  file output asks for the delivery form anyway. `webm` is Opus and Vorbis
  only, which is webm's audio subset.
- `maxBitRate`: a kbit/s cap for the decision ladder. For direct play the
  cap is checked against whole-file bytes over duration (tags and
  embedded art included): direct play ships the entire file, so the wire
  cost is what the cap protects. A VBR-lossless plan has no fixed rate to
  hold under the cap, so a cap on it is `415` rather than silently
  unenforced. Omitting it is the only spelling of no cap: a value that is
  not a positive integer is `400` (`maxBitRate "0": want a positive
  integer`), as an empty one is.
- `tl`, `crossfadeSeconds`: stream a minted timeline (the digest
  `POST /hls/timeline` returns) as one live encode over every member, in
  place of `src`. `tl` refuses `src`, `from`, `to`, `id` and `track` by
  name, since a member's window is minted into the timeline and the digest
  pins every member's identity; everything else means what it means for one
  source, `t` seeking on the timeline's clock. A timeline is always the
  transcode rung, because no copy joins several sources. `crossfadeSeconds`
  blends each seam as on HLS, and a positive one is `400` on a `src` URL,
  which has no seam. See Multi-source timelines.

**Decision ladder (v1)**, cheapest first:

1. **Direct play.** The source already satisfies the request (`format=auto`
   or a matching container, no `container` override, no transforming
   parameters, under `maxBitRate` if given), so the original bytes are
   served: `200`, `Content-Type` per container, strong identity `ETag`,
   `Accept-Ranges: bytes` with full RFC 7233 range and `If-None-Match`
   support. A coding no general-purpose player decodes as it stands (G.711,
   IMA and MS ADPCM, free-format MP3), and MP3 inside a WAV or AIFF-C, take
   the transcode rung instead. A free-format stream joined behind frames of
   stated rates is served as it stands, since direct play waits on no walk.
2. **Transmux.** The codec survives but the wrapper does not: the request
   names a container the source is not in, and nothing asks for a sample
   transform. The container is rewritten around the source's own packets,
   so there is no decode, no re-encode, and no generation loss for a lossy
   source. Gapless trims are carried across and re-signalled in whatever
   the target container uses (iTunSMPB, an edit list, an Ogg pre-skip).
   Fragmented MP4 states an end trim that has no delay beside it as its edit
   list's length, written ahead of the audio, so the copy of a Matroska
   source that declares no delay takes its end trim from the measure the
   plan made of it. Matroska states an end trim as a `DiscardPadding`, which
   trims the block it rides on, so `container=mka` spreads one longer than
   the last packet over the final blocks. `container=webm` states it on the
   last block alone, and a copy whose trim no packet of the codec can hold
   falls through to the transcode.
   `format=flac&container=mka` on a FLAC file is this rung, as is
   `format=opus` on an Opus file over HLS. A FLAC copy numbers its frames
   from 0, carries a hole damage left in the source as silent frames, and
   keeps the source's MD5 signature only in a header it can patch once the
   copy is done and only if it filled no hole: a streamed or segmented copy
   states none ("not computed"), which `flac -t` accepts.
3. **Transcode.** Anything else: decode, DSP, encode.

**The cut** sits between transmux and transcode for a `from`/`to` span. When
the source codec survives being repositioned (Opus or AAC-LC; HE-AAC cuts
exist but only for spans keeping the stream head, so they go unadvertised)
and the requested `format` matches it (`format=opus`, or `format=aac` for
AAC-LC), the span is
served by moving the source's own packets into a new stream: no decode, no
re-encode, no generation loss. The head and tail land exactly where asked, since
their snap-to-packet slop becomes the stream's gapless trims.

A cut of more than one span has interior joins, and those are not exact: no
container but Matroska states a trim per packet, so every interior edge snaps
INWARD onto the packet grid (ADR-0011). It used to snap outward with the
codec's decode pre-roll in front of it, which delivered 21 ms of the removed
span on AAC-LC, 80 ms on Opus and half a second on HE-AAC, at every join. A
cut therefore never delivers audio from outside the request, and gives up
under one packet of wanted audio at each interior edge; `CutPlan.Landed`
reports where every span really fell. Spans that touch share one boundary, so
a range named in two pieces still arrives whole. A span left holding no whole
packet declines to the transcode rung. The decoder
is not reset at a join either, so the first packet after one decodes against
the previous span's state for as long as that codec's memory runs, which is
the artefact every stream-copy tool has. `TranscodeOptions.SpliceTrims` buys
exact interior tails and an inaudible decoded pre-roll where the destination
can carry them, which is mka and webm alone; with it set every other
destination falls through to a re-encode, and Firefox rejects a file carrying
more than one `DiscardPadding`. It needs a
source-matching format, because `format=auto` resolves to `wav` and would
transcode, so a span that must not re-encode names its codec explicitly. A
client can feature-detect the formats that engage this rung from `/caps`
`delivery.cutFormats` instead of inferring cut availability from the source
codec plus a source-matching `format=`. It
serves both progressive `/stream` and segmented HLS: over HLS each media segment
holds the kept access units, and a worker restarted at a mid-stream segment
reproduces a continuous run's segment bytes exactly, since the packets are the
source's own and need no priming. `waxflow_cut_total` in `/metrics` counts the
pipelines it served, on either surface.

Transmux declines, and the request then tries the cut (for a span) before
falling to a transcode, whenever the codec would not survive (`track.Codec` is
not the output format's), any parameter transforms samples (`rate`, `ch`,
`bits`, `gain`, `dynamics`, `t=`, `bitrate`/`q`), the request names a span
(`from`/`to` cut at an arbitrary sample, which means mid-packet), the URL names
a timeline (one fMP4 timeline carries one edit list, and the packets at a seam
overlap), the source trims samples inside its run and the destination is not
Matroska (only a container that states its trims per packet can carry one),
the destination's muxer would refuse the track (an AAC program config element
asked as MP4 or ADTS, an AAC config longer than an MP4 esds holds, a FLAC
STREAMINFO the native muxer cannot write), or `maxBitRate` is set (this rung
reads headers, and a source's real bit rate is in its packets). Over HLS it
also declines a source whose packet durations vary, since there is then no
grid to lay segment boundaries on.
`waxflow_remux_total` counts the pipelines it served. The cut declines in turn
(a codec off the Opus, AAC-LC and HE-AAC allowlist, an HE-AAC span that does
not keep the stream head, a declared delay outside the timeline a cut computes
in, `maxBitRate` set, a snapped window the destination cannot express, a
track the destination's muxer would refuse, a span that keeps no whole packet,
two spans closer together than the windows can be kept apart, a source that
trims samples inside its run at places the measure did not record, a kept
packet that carries such a trim and a destination other than Matroska, or a
source whose packet durations vary and so give no grid to cut on) and falls to
a transcode of the same span, so a span is always served: zero-generation
when it can be, sample-exact through the decoder when it cannot. A cut plans
its windows on the source's raw packet timeline, past every trim before them,
so a span past a trim, or one whose gap holds it, moves the source's own
packets like any other.

**Live transcode responses**: `200` chunked, `Accept-Ranges: none`,
`Cache-Control: no-store`, `X-Accel-Buffering: no`, plus hints
`X-Content-Duration` (seconds) and `X-Estimated-Content-Length`. A source
whose headers only estimate its length (ASF, Matroska) is measured once for
that header, memoized per source, and so is a Matroska that states none at all,
since only a walk finds a trim inside its run and the copy rungs plan from one.
A source whose headers count is taken at its word, and one that states no length
in a container that cannot hide a trim (an untagged MP3, a bare ADTS stream)
sends no duration hint rather than reading the whole file to compute one before
the first byte goes out. For a whole-file run the measure is a hint, not a
bound: the body is whatever the file decodes to, so a source whose measure and
whose decode disagree streams whole rather than being cut to the advertised
number. A span is held to it instead (see `from`, `to`).
Range
policy per RFC 9110's permission to ignore: `Range: bytes=0-` gets the
plain 200 full stream (Safari/AVPlayer attach it to everything); any
nonzero offset gets `416` plus an envelope hinting at `t=`. Delivery
bursts `paceBurstSeconds` of audio then caps at `paceFactor` x realtime.
A write stalled for 60 s kills the session.

The encode behind a live response is shared: a second request for the same
output reads it from its start, and a client leaving does not stop it. Once
every client reading it has been gone for `liveIdleGrace` (5 s by default)
it stops and caches nothing, freeing its live slot then even if it is stalled
on its source, and a request after that starts the encode again. An encode that finishes inside the grace caches as
before, and `0` lets every encode run on into the cache.
`waxflow_sessions_abandoned_total{kind="live"}` counts the ones stopped.

**Cached responses**: the pipeline writes through the transcode cache;
once the entry completes the same URL serves it with real
`Content-Length`, full ranges, and the cache key as strong `ETag`.

**HEAD** never spawns a pipeline: headers and hints come from probe/cache
metadata only.

## POST /transcode

Same query parameters as `/stream` except `tl`, which is `400`: one file of
a timeline is what a merge job writes. The response body is the transcode
(uncacheable, ring-fed, dies with the request). Sets
`Content-Disposition: attachment`. Counts against live admission slots
for its whole duration, so scripts do not starve playback.

## HLS

Stateless CMAF/fMP4 delivery: every HLS URL carries a `v=` descriptor
(base64url JSON) holding the complete output selection plus the source
identity, so segments regenerate after eviction or restart with zero
session state. Descriptor schema (version 1):

    {"ver":1, "src":"lib/a.flac", "id":"<size-mtimeNS>", "format":"opus",
     "bitrate":96, "bitrates":[64,96,160], "bits":16, "rate":48000,
     "ch":2, "gain":"track", "dynamics":"off", "segDur":4,
     "from":10804500, "to":18744300}

A `he-aac` descriptor may also carry `"hev2":true` (HE-AAC v2 selection;
the field is omitted when false, and refused on other formats).

`from`/`to` are the virtual-track span: samples on the source timeline,
`to` exclusive and omitted for the end. They mint from `from=`/`to=`
parameters exactly as `/stream` spells them, and they are `int64` samples
rather than `segDur`'s float seconds for the reason `/stream` gives above
(a span is content identity, a segment duration is a target the plan snaps
anyway). The playlist then describes the span alone: segment 0 is the
span's first sample and the segment count covers `to-from`. A span is
exclusive with `tl`, since it bounds one source and a timeline is several.

`bitrates` (the ladder) appears only in master URLs; every other URL is
per-variant. A rung that is not positive is `400` ("ladder bitrate -5 is
not positive") before anything resolves. At the mint (the keyed master form
and `POST /sign`), `bitrates`, `segDur` and `crossfadeSeconds` present but
empty are `400`, as `/stream` treats `crossfadeSeconds`: omitting one is its
only spelling of the default. Descriptors are minted by the daemon
(`POST /sign` with `path:/hls/master.m3u8`, or the keyed raw-parameter
master form below), never hand-built by clients. Auth is an
API key or the signed query, like `/stream`; playlist child URLs come out
signed (when signing is configured) with the parent's expiry, so one minting
governs a playback session.

| Path | Purpose |
|---|---|
| `GET /hls/master.m3u8?v=...` | master playlist: one rung per ladder bitrate with `BANDWIDTH` and `CODECS` (`Opus`, `fLaC`, `alac`, `mp4a.40.2`; `format=he-aac` encodes and advertises `mp4a.40.5`, or `mp4a.40.29` under `hev2`, and an HE-AAC remux advertises its own signalling, `mp4a.40.5` or `mp4a.40.29`). With an API key, raw parameters (`src`, `format`, `bitrate` or `bitrates`, `hev2`, `bits`, `rate`, `ch`, `gain`, `dynamics`, `segDur`, and `crossfadeSeconds` for a `tl` timeline) also work; the daemon builds the descriptor. |
| `GET /hls/media.m3u8?v=...` | variant VOD playlist: `EXT-X-VERSION:7`, `EXT-X-MAP`, `EXT-X-INDEPENDENT-SEGMENTS`, every segment listed with its exact duration, `EXT-X-ENDLIST`. Unknown source lengths are measured (frame-index walk), never estimated. |
| `GET /hls/init.mp4?v=...` | the CMAF init header (codec config; the edit list carries encoder delay and the exact length) |
| `GET /hls/seg/{n}.m4s?v=...` | media segment n (0-based). Cached segments serve with ranges and strong ETags; misses wait on the variant worker (within a 3-segment lookahead) or restart it at n. A worker nobody has fetched a segment from, cached or not, for `hlsIdleGrace` (60 s by default; `0` never) stops, and the next miss restarts it there. |

Segments are `styp` + `moof`+`mdat` fragments, boundaries snapped to
whole encoder frames (`segDur` is a target, in seconds, non-negative and
finite, else a 400; the playlist carries exact
durations), all sync samples, decode timeline in sample units. Formats
with a segmented form: `opus`, `flac`, `aac`, `alac` (see `/caps`
`delivery.hlsFormats`); of these, `opus` and `aac` also cut over HLS without
re-encoding (see `/caps` `delivery.cutFormats`). A `410 source-changed` means
the file changed since minting: re-mint and reload.

A cache that cannot be written (a full or failing volume) does not stop a
stream. A refused write, of a segment or of the init header, makes the
variant known to refuse them. From then on each segment request makes its
own segment, started there as a restarted worker starts, and answers it
whole from memory with `Accept-Ranges: none`, `Cache-Control: no-store` and
no `ETag`, and the init header is built per request with no write tried. A
lossless, remuxed or cut stream is byte for byte the one a healthy daemon
serves, and a lossy one has every segment encoded on its own, as the first
segment after a seek is. A variant in this state holds one live slot at a
time, whoever asks: its requests take turns, each for no longer than it
would wait for a worker before it is answered `503 overloaded`, as it is
when no live slot is free for its segment. Every ten seconds one of them
has a worker try the cache again, so a cache that heals is noticed within
that and the stream, init header included, goes back to it. The try has
two seconds, or a segment's duration where that is longer, and ends with
its listener: a worker that has not written by then is stopped, and the
listener gets its segment as between tries, whatever the try came to. A
worker that wrote as the time ran out healed the variant all the same. An
outage is one warning per variant for each thing it has to say (a worker's
refused write, the first segment and the first init header served
uncached, the first try given up), and past 1024 variants at once one for
all the rest, which then share one try every ten seconds until a write
lands. `waxflow_session_degradations_total` counts each segment served
uncached.

The playlist text is public: `m3u8.Media` over a plan's
`SegmentPlan.MediaSegments` renders the media playlist the daemon serves for
that plan, given its own URIs, and `SegmentPlan.MasterVariant` is the plan's
rung for `m3u8.Master`, whose `MasterPlaylist` can also list `EXT-X-MEDIA`
renditions a variant names by its `Audio` group (the daemon's masters list
none). The daemon's plan is its rung's. Where the source's own packets serve
the variant it is `PlanRemuxSegments` (or `PlanCutSegments` for a span) over
the source's `PacketGrid`, whose delay, segment grid and CODECS come from the
source; otherwise it is `PlanSegments`. Each planner takes the grid as a
function and measures it only once the request's headers allow a copy, so a
variant whose format or options rule out a copy never walks the source's
packets.

### Multi-source timelines (`tl`)

A play queue can be streamed as one gapless timeline: several files
delivered as a single continuous stream, so a gapless album crosses its
track boundaries with no seam, no re-buffer, and no gap. It is one media
playlist, one init header, and one edit list, with no
`EXT-X-DISCONTINUITY` anywhere, because a concatenated timeline really is
continuous.

Mint the queue first, then sign a master against the digest. A member may be
a whole file or a `from`/`to` sample window of one (here, the virtual track
from the `/stream` example, joined to a queue):

    POST /hls/timeline
    {"srcs": [{"src": "lib/Album/01.flac"},
              {"src": "lib/rip.flac", "from": 10804500, "to": 18744300}]}

    201 {"schemaVersion": 1, "tl": "kJ3n...pQ", "members": 2, "durationSeconds": 1680.0408163265306,
         "envelopeRate": 44100,
         "boundaries": [{"offsetSamples": 0, "durationSamples": 66150000},
                        {"offsetSamples": 66150000, "durationSamples": 7939800}]}

    POST /sign
    {"path": "/hls/master.m3u8", "params": {"tl": "kJ3n...pQ", "format": "opus", "gain": "off"}}

`tl` and `src` are exclusive: a URL names one stream or one timeline.
Everything else (`format`, `bitrate`/`bitrates`, `hev2`, `bits`, `rate`,
`ch`, `dynamics`, `segDur`) means what it means for a single source.

**A minted `tl` serves both surfaces.** The same digest also plays as one
progressive stream, for a player that cannot play HLS (a Subsonic client
playing a book in parts as one song):

    POST /sign
    {"path": "/stream", "params": {"tl": "kJ3n...pQ", "format": "mp3", "gain": "off"}}

It is one encode over every member, gapless at every seam, holding one live
slot for the whole run, and it is a `/stream` in every other way: `t=` seeks
on the timeline's clock (the envelope's rate), HEAD answers from the plan,
the encode writes through the cache under the digest, a signed URL extends
the stored timeline as a playlist read does, and an encode nobody reads stops
after `liveIdleGrace`. Every live format serves it, each muxer handed the
timeline's exact length before its first byte; `aiff` and `ape` stay
job-only. `src`, `from`, `to`, `id` and `track` are refused beside `tl`, since
a member's window is minted into the timeline and the digest pins every
member's identity. A refusal the query alone decides (a tag-derived gain,
an unknown format or a container it has no form for, a knob the format
does not take) answers before any member resolves, here and on HLS, so it
costs no member read and no `410` hides it. To start at a member, send
its `offsetSamples / envelopeRate` from the mint as `t`, in enough digits
to round back (the shortest decimal that round-trips a float64
does): `t` names the nearest sample. Send it only when `/caps`
`delivery.timelineStream` is true: an older daemon `400`s `tl` on `/stream`
as an unknown parameter, and one with timelines off `415`s it.

Things worth knowing before you build on it:

- **The digest is the identity.** It covers every member's reference and
  its source identity, so a member replaced on disk yields a different
  digest and the old URL is a `410 source-changed`, exactly as for a
  single source. Minting the same queue twice returns the same digest, so
  a client that did not keep it pays nothing to ask again.
- **`gain=track` and `gain=album` are refused.** A timeline is one
  processing chain, so it has one gain, and there is no honest single
  answer to read out of several members' tags; per-track gain would step
  the level at every track boundary, which is the artifact album gain
  exists to prevent. Pass `gain=off` or the dB you want. Note that this
  bites a request with no `gain=` at all when the daemon's default is a
  tag mode, which is why the refusal names the default rather than a
  parameter you did not send.
- **Members are normalized, not refused.** Mixed rates, channel counts,
  and bit depths are converted to the envelope no member loses information
  reaching (the maximum of each). A uniform queue, which is what a gapless
  album is, is passed through untouched and costs nothing.
- **A timeline is built at the width it is delivered at.** When the
  delivered channel count differs from the envelope's and the members do
  not all share the envelope's count, each member is conformed to the
  delivered count by its own conversion before it reaches the seam: a
  narrower member is placed, a wider one folded, each at its own width.
  Folding the assembled envelope instead would be wrong by an exact
  scalar, up to 6 dB, because the downmix matrix normalizes each output
  row over every source column and a placed member's silent columns still
  count in the divisor. The daemon resolves the width itself; a library
  caller sets `waxflow.ConcatOptions.Channels` from
  `Engine.TimelineChannels`, and a conversion applied to a mixed-width
  timeline afterwards is a 400.
- **Members take `from`/`to` sample windows.** A member may bound itself
  to a sample range of its own source: the virtual-track span (`/stream`'s
  `from`/`to`, with its exact semantics), joined to the queue as a member
  in its own right, so a client-computed CUE carve plays gaplessly inside
  a timeline. Source samples, `to` exclusive, `0` (or absent) running to
  the end; samples rather than seconds for the span's reason (a CUE
  boundary at 245.32 s is not exactly representable in binary, and a
  timeline puts that error at every seam); a window that does not fit the
  measured source is a `400`, never clamped. The identity rule is the
  opposite of `crossfadeSeconds`' and worth internalizing: a window says
  *which samples are this member*, so it joins the digest, and two
  windowings of one file are two timelines with two `tl`s. Consecutive
  windows tiling one file join gaplessly, byte-identically to streaming
  the file whole. One nuance: a windowed member that must **resample** to
  the envelope primes cold at its first samples (the same status quo as
  crossfade-seek exactness), while the motivating same-file carve is
  uniform and exact. Send windows only when `/caps`
  `delivery.timelineMemberWindows` is true: an older daemon `400`s them
  as unknown fields, so absent means fall back to per-item URLs.
- **`boundaries` say where each member lands.** `envelopeRate` is the
  timeline's normalized rate (the maximum member rate), and each
  `boundaries[i]` gives that member's `offsetSamples` (its start on the
  timeline) and `durationSamples` (its own length), both on that clock, so
  a client need not probe the members itself. They are derived from the
  measured members, not part of the identity, so the digest does not cover
  them. With no crossfade the members tile exactly:
  `offsetSamples[i+1] == offsetSamples[i] + durationSamples[i]`, and the
  last member's end is `durationSeconds * envelopeRate`. Under a crossfade
  the members overlap, so `offsetSamples + durationSamples` can exceed the
  next member's `offsetSamples`. Build on the offsets, not on the tiling.
- **`crossfadeSeconds` blends the seams, and is a render option.** Pass it
  in the mint body to shape this response's `durationSeconds` and
  `boundaries`: an equal-power blend of `crossfadeSeconds` at each of the
  `members - 1` seams shortens the timeline by `(members - 1) *
  crossfadeSeconds`. Then pass the **same** value on the signed
  `master.m3u8` or `/stream` URL you build, exactly as you pass `format`,
  because the mint's boundaries reflect the crossfade minted with and a
  stream rendered with a different one disagrees with them. It is a render
  option, not identity:
  the digest covers the members alone, so a queue minted with two different
  crossfades keeps one `tl` and the two renders are kept apart by the cache.
  Omit it (or send `0`) for a gapless butt-join, which is the default and
  what a gapless album needs. A positive one is refused on a single `src`
  URL (which has no seam, being one file rather than a queue), when it is
  longer than the shortest member can carry, or when it exceeds the largest
  blend buffer (tens of seconds, the one bound that applies to a timeline of
  any length).
  A one-member timeline is not refused for want of a seam, though: it has zero
  seams, so an ordinary crossfade meets none of them (a butt-join), which lets
  a queue-driven client send one render config whatever the queue length. Only
  the blend-buffer bound can still refuse it.
- **`202` means the mint had to measure.** A timeline's positions are a
  prefix sum, so every member's length is measured rather than read off
  its headers. That is a sub-millisecond walk for formats whose demuxer
  can find its end from a table (FLAC, WAV, Ogg, mp4), and a whole-file
  walk for a member whose demuxer defers one: MP3 (bare or in a WAV or
  AIFF-C), ADTS, any Matroska file, whose cluster walk no open pays, and a
  WMA v1/v2 file, whose frame counts are walked out of every packet. WMA Pro,
  Voice and Lossless are slower still: ASF names their positions in
  milliseconds, so no walk or seek can answer exactly and the measure is a
  decode. A cold mint over any of these answers `202` rather than `201`. A
  WMA v1/v2 count long enough to cost anything is kept in the index sidecar,
  and a `/stream` of the file from its start takes the count as it plays, so
  only the first mint over a file nothing has read yet pays; later ones,
  after a restart too, mint inline.
  When a cold queue needs enough of the latter to be worth it,
  the response is `202` with a job instead of `201` with a digest; poll
  `GET /jobs/{id}` or follow its events, and the finished job's `timeline`
  field carries the same values the `201` body would. The cost is once per
  file, so the same queue mints in one round trip afterwards, and a member
  whose index sidecar is already complete mints inline from the start.
- **`404 not-found` on a timeline means re-mint it.** A stored timeline
  outlives every URL minted against it, so a correct client does not hit
  this during normal playback; it means the daemon's store was wiped or
  the timeline aged out unused. Re-mint from the queue you still have and
  carry on. Do **not** reset the queue position: the digest is a function
  of the members, so the re-minted timeline is the same timeline.
- **`maxTimelineMembers`** (in `/caps`) bounds one timeline at 1000. A
  timeline is a play queue, not a library.

## POST /sign

    {"path": "/stream", "params": {"src": "lib/a.flac", "format": "wav"}, "ttlSeconds": 3600}

`path` defaults to `/stream`. Also signable: `/hls/master.m3u8` (its
`params` are the raw HLS master parameters above, `src` or `tl`, and
every rung is planned at mint time so a URL that mints is a URL that
plays), `/art`
and `/lyrics` (`params` take only `src`; identity is embedded), and
`/jobs/<id>/events` / `/jobs/<id>/result` / `/jobs/<id>/result/<n>` (no
`params`; the signature pins the job id, and the index, through the path;
the index is checked for shape only, since a URL worth signing is minted
while the job is still queued and has no outputs yet). `params` are
validated like a live request, the source identity is resolved and
embedded (an `id` in `params` is replaced, not checked, so re-signing an
old URL's query pins the file as it is now), and the response is below. A
single-source `/stream` URL is answered as a `HEAD` of it would be, so a
URL that signs plays. What the
query alone decides (an unknown format, a container the format has no
form for, a knob the format does not take) is refused before the source
resolves, so no `404` hides it; a source container's own name such as
`format=ogg`, which may direct-play, is decided against the source unless
the query already rules direct play out. A `/stream` URL naming `tl` in
place of `src` is planned at sign time, as an HLS master is, every member
resolved and checked, and pins no `id`, since the digest pins every
member's. The URL's `src` is the reference's own bytes, percent-encoded as
a query string encodes any, whichever spelling `params` used (see Source
references). An HLS master refuses `src` beside `tl` by presence, as
`/stream` does, so an empty `src` is not dropped:

    {"schemaVersion": 1, "url": "/stream?exp=...&format=wav&id=...&kid=1&sig=...&src=...", "exp": 1767225600}

## GET /caps

    {
      "schemaVersion": 1,
      "inputs": ["flac", "wav", "aiff", "ogg", "mp4", "mka", "adts", "ape", "wavpack", "wma", "musepack", "mp3"],
      "decoders": ["pcm", "alaw", "mulaw", "ima-adpcm", "ms-adpcm", "flac", "mp3", "alac", "aac-lc", "he-aac", "wavpack", "ape", "wma", "wmalossless", "wmapro", "wmavoice", "musepack", "vorbis", "opus"],
      "outputs": [{"name": "wav", "live": true, "exts": ["wav", "wave", "rf64", "bw64"]},
                   {"name": "opus", "live": true, "exts": ["opus"]},
                   {"name": "vorbis", "live": true, "exts": ["ogg", "oga"]},
                   {"name": "aiff", "live": false, "exts": ["aif", "aiff", "aifc", "afc"]},
                   {"name": "flac", "live": true, "exts": ["flac"]},
                   {"name": "mp3", "live": true, "exts": ["mp3", "mpga"]},
                   {"name": "aac", "live": true, "exts": ["m4a", "aac", "m4b"]},
                   {"name": "he-aac", "live": true, "exts": []},
                   {"name": "alac", "live": true, "exts": []},
                   {"name": "wavpack", "live": true, "exts": ["wv"]},
                   {"name": "ape", "live": false, "exts": ["ape"]}],
      "delivery": {"progressive": true, "hls": true, "hlsFormats": ["opus", "flac", "aac", "he-aac", "alac"],
                   "cutFormats": ["opus", "aac"],
                   "jobs": false, "uploads": false, "pid": false,
                   "timelines": true, "maxTimelineMembers": 1000,
                   "timelineMemberWindows": true, "timelineStream": true,
                   "rootsReload": true, "rootsStatus": true},
      "profiles": {
        "apple-native": {
          "delivery": "hls",
          "progressive": ["aac", "mp3", "flac", "alac", "opus"],
          "hls": ["aac", "alac", "flac", "opus"],
          "basis": "vendor-documented + manual checklist (docs/client-matrix.md)",
          "notes": ["hls opus needs iOS/tvOS 17 or macOS 14", "..."]
        },
        "hls-js": {"delivery": "hls", "progressive": ["opus", "flac", "mp3", "aac", "wav"],
                   "hls": ["opus", "flac", "aac"],
                   "basis": "automated: hls.js + <audio> in Chromium (make client-e2e, nightly)",
                   "notes": ["12- and 20-bit FLAC sources are widened to 16/24 bits losslessly for HLS, which re-encodes them instead of remuxing (Chromium's MP4 parser accepts only 8/16/24/32)"]},
        "android-exoplayer": {"...": "..."},
        "desktop-mpv": {"...": "..."}
      }
    }

Capability-gated: only what works is listed. `delivery.jobs` and
`delivery.uploads` report whether this daemon runs with a job store and
an upload spool (the CLI daemon always does; a bare library embedding
may not). `delivery.pid` reports whether `pid:<id>` source references
resolve (a pid lookup URL or a catalog resolver is configured).
`delivery.timelines` reports whether `POST /hls/timeline` and the `tl`
parameter are served, and `maxTimelineMembers` bounds one timeline.
`delivery.timelineMemberWindows` reports that timeline members take
`from`/`to` sample windows; route by its presence, because a daemon too
old to have it `400`s a windowed member as an unknown field (fall back to
per-item URLs rather than trying). `delivery.timelineStream` reports that
`/stream` takes `tl`, under the same presence rule: absent is a daemon too
old to have it, which `400`s it as an unknown parameter (play the timeline
over HLS), or one with timelines off (`delivery.timelines` false), which
`415`s it.
`delivery.rootsReload` reports whether `POST /roots/reload` is served (see
that endpoint): `true` only for a file-configured daemon whose roots are
not pinned by `WAXFLOW_ROOTS`. It is always sent (`true` or `false`), so a
client detects support before calling; absent means a server too old to
advertise it. `delivery.rootsStatus` reports whether `GET /roots` is served
(the CLI daemon always does; an embedding with its own resolver may not),
under the same always-sent rule.

`dsp` is the signal-processing surface, so a format policy routes by
capability instead of sniffing a version:

    "dsp": {
      "gainModes": ["off", "track", "album"],
      "gainMaxDb": 12, "gainMaxVoiceDb": 24,
      "dynamics": ["off", "voice"],
      "loudness": ["analyze"],
      "silenceDetector": "silence-1",
      "truePeakCeilingDb": -1
    }

Every advertised value parses, which is why `gainModes` does not list a
`"<db>"` placeholder for the scalar escape hatch: a dB number is always
accepted, and the two ceilings are what a client actually needs to know
about it. **Read both ceilings, not one.** The clamp on positive gain
depends on `dynamics` (see /stream), so `gainMaxDb` alone does not tell
you whether `gain=16` is legal. `loudness` is jobs-only by construction:
a live stream cannot be measured before it is served.
`silenceDetector` is the silence detector's algorithm revision, the same
value a silence map's own `version` field carries (see Silence
detection): a caller that persists maps invalidates any whose version
differs, without running a job to find out. Like `loudness`, it is
advertised even when `delivery.jobs` is false, because the dsp slot
describes the build's signal path, not this daemon's enabled routes. A
daemon new enough to have the field always sends it non-empty, so absent
(or empty) means a server too old to advertise the detector: fall back
to reading versions off the maps themselves, do not read it as every
cached map being stale (the same rule `cutFormats` states).

`dsp` is deliberately orthogonal to `profiles`. Profiles are about what a
client can decode; dynamics is server-side and client-agnostic, so no
profile has anything to say about it.

`profiles` are the named delivery profiles: per client family, the
formats verified to play on each surface, in preference order (first is
the default choice), plus the recommended surface (`delivery`). Pick
the profile matching your player stack instead of guessing codecs:
`apple-native` (AVPlayer/Safari), `hls-js` (browser web players),
`android-exoplayer` (Media3), `desktop-mpv` (libmpv/ffmpeg players).
Each profile states the `basis` for its facts; the per-cell evidence
and the manual checklists live in docs/client-matrix.md. Profile lists
are filtered against this build's real outputs, so they never advertise
more than the daemon serves.

## Uploads

`POST /uploads` spools the raw request body as a one-shot source and
returns

    {"schemaVersion": 1, "id": "01J...", "ref": "upload:01J...", "name": "in.flac", "bytes": 123, "expiresAt": 1767225600}

The optional `name` query parameter supplies the original filename (its
extension seeds the probe hint). Reference the upload anywhere a `src`
is accepted, `upload:<id>`. Uploads expire `uploadTTL` after creation
(default 1 h; `expiresAt` is absent when expiry is off) and are capped
by `uploadMaxBytes` each and `scratchMaxBytes` together.
`DELETE /uploads/{id}` removes one immediately (204).

The `client` package wraps both (`client.Upload`, `client.DeleteUpload`).

## Jobs

Async full-file work that outlives any request, persisted under
`dataDir/jobs`: completed results survive daemon restarts, and a job
interrupted mid-run restarts cleanly from zero on the next start. A job
whose source is unavailable for now when it runs (`root-unavailable`,
`catalog-unavailable`) goes back to `queued` rather than failing, with
`waiting` saying why (`code`, `message`, and `until`, when it runs again),
and reruns from zero at `until`, the wait doubling from 10 s to 5 minutes.
So a daemon that starts before its library mounts finishes the jobs it was
interrupted in.

The `client` package wraps the whole surface (`client.CreateJob`,
`Job`, `Jobs`, `DeleteJob`, `JobResult`, `JobEvents`), with envelope
errors decoded to waxerr codes like every other method.

`POST /jobs` with a JSON body:

    {"type": "transcode", "src": "lib/a.flac", "format": "opus", "bitrate": 96}
    {"type": "transcode", "src": "lib/a.flac", "format": "flac", "loudness": "analyze"}
    {"type": "analyze", "src": "lib/a.flac"}
    {"type": "analyze", "src": "lib/a.flac", "silence": true}
    {"type": "merge", "srcs": ["lib/ch1.flac", "lib/ch2.flac"], "format": "alac"}
    {"type": "split", "src": "lib/album.flac", "format": "flac", "cuts": [10584000, 21344400]}
    {"type": "split", "src": "lib/game.flac", "format": "flac", "cuts": [5292000, 21344400], "skip": [0]}
    {"type": "split", "src": "lib/album.flac", "format": "flac", "cue": "lib/album.cue"}

Transcode jobs take the /stream shaping parameters (`format` required,
plus `container`, `rate`, `ch`, `bits`, `bitrate`, `hev2`, `gain`,
`vorbisQuality`, `flacLevel`, `wavpackLevel`, `apeLevel`; a knob the format
does not take is `415` at creation, see Encoder knobs)
and, unlike /stream, may target non-streaming formats (`aiff`, `ape`): job
outputs are seekable files, so every muxer back-patch applies (exact WAV
sizes, FLAC seek tables, the MP4 `iTunSMPB` gapless atom, the Monkey's Audio
seek table and file MD5). `loudness:
"analyze"` selects the two-pass form: measure the source, apply the
exact gain to the ReplayGain reference (replacing `gain`), and write
measured `REPLAYGAIN_TRACK_*` tags describing the finished output. Three
outputs get a projection there instead of a measurement, because their
muxer takes its tags before the encode and cannot be patched after it:
Ogg-FLAC, WavPack, and Monkey's Audio. The job's `analysis` still carries
the measurement in every case; only the file carries the estimate.
Creation refuses what the request alone decides (a field the type does not
take, a missing format, a bad `bits` or `bitrate`, a knob the format does not
take or a level or quality outside its range, `flacLevel 9: want -1 to 8`)
before any source, sheet or merge member resolves or is measured, so a
missing source cannot hide it and a long merge measures nothing first. A
negative `rate`, `ch` or `bitrate` names the field, its value and what 0 means
there (`rate -1: want 0 for the source's value or a positive integer`).
Vorbis is quality-driven: `vorbisQuality` is its quality on libvorbis's `-q`
scale (-1..10, 0 keeps the encoder default), and a `bitrate` on it is `415`
"bitrate does not apply to vorbis, which is quality-driven; use
vorbisQuality". A queued job is held again, when it runs,
to every rule creation applies to its type from the request alone, and fails
in the same words and order: which fields its type takes, its sources' shape
(`src`, or `srcs` and the member bound), the format, the shaping parameters and
their knobs, `loudness`, `gain`'s spelling, the silence parameters and a merge's
title per member. The `cue` rules are creation's alone, since a job carries the
cut points its sheet resolved to.
Analyze jobs measure EBU R128 loudness (integrated LUFS, loudness
range, true peak, sample peak) without producing audio.

An album measurement is a library call rather than a job type:
`Engine.AnalyzeGroup` takes the members and returns the group's numbers
beside each member's own, from one decode per member. Each member is
metered at the width it will be DELIVERED at (`GroupMember.Channels`, read
off that member's own transcode plan), because a member measured inside a
wider envelope is not measuring its own fold: a mono member inside a stereo
one reads 3.01 dB hot, since the envelope duplicates it (ADR-0010). The
group's gates then run over the union of the members' blocks, which is what
makes one gain right for all of them. A member is handed open
(`GroupMember.Media`, the caller's to close) or opened on demand
(`GroupMember.Open`, the shape `ConcatSource.Open` has): the engine opens
such a member when the run reaches it and closes it before opening the
next, so a group of such members holds one descriptor at a time however
long the album, and the damage each member's read found comes back on that
member's
`AnalyzeResult.InputWarnings`, as it does for every `Analyze`. Its
`LostSamples` and `TruncatedSamples` say how much of that member's
measurement was silence standing in for a hole and how much more its file
declared than it held, which is what tells a caller a shared gain would be
computed from part of a track; the group's own result carries the totals. A
silence map and a tap are refused for a group, since both are properties of
one source's timeline.

Each field belongs to a specific set of job types, and a field on a type
that does not take it is a 400 rather than a field silently ignored at
run time: `srcs` is merge-only, `titles` merge's and split's, `cuts`,
`skip` and `cue` split-only (`cue` exclusive with the other two and with
`titles`), the silence fields
analyze-only, `gain`
and `loudness` transcode-only, and the shaping parameters belong to
transcode, merge, and split. `src` is required by every type but merge,
which refuses it.

### Merge and split

`merge` concatenates `srcs` into one output, gaplessly: it is the same
timeline primitive `tl=` streams over HLS and `/stream`, pointed at a file.
A `/stream?tl=` of the same members is the same encode delivered live: an MP3
of it matches the merge frame for frame after the Info frame, which a live
stream cannot back-patch with its byte counts. Members are
normalized to a common envelope (the maximum rate and channel count, so
no member loses information), and their lengths are **measured** rather
than trusted, since a timeline's positions are a prefix sum and an
advisory length that is two samples out desyncs every seam after it. That
measuring is what a `POST /jobs` for a cold MP3 queue waits on; a queue
already minted as a timeline (or any queue of FLACs) measures nothing.

**A merge always decodes and re-encodes its members**, so any mix of codecs
merges. There is no copy merge, by decision: joining a lossy codec's parts
(MP3, AAC, Opus, Vorbis) without re-encoding would not be gapless, since each
part's encoder priming and flush stay inside the joined stream, and no
container every player honours can trim them mid-stream (ADR-0011). A
caller merging lossy parts should pass a `bitrate` derived from its sources
rather than take the encoder default, which can land above what the parts
carried.

`split` cuts one `src` at `cuts` into N+1 pieces and writes the ones it
does not `skip`, one output each. Cut points are **source sample offsets,
strictly ascending, and interior**: `0` is implied before
the first and the source's end after the last, so N cuts make N+1 pieces
and piece *i* runs `[cuts[i-1], cuts[i])`. A leading `0`, a cut at or past
the end, a repeat, or a descending pair each ask for an empty piece or for
samples the source does not have, and are all a 400 at creation rather
than a job that dies on piece 7. The end is the source's measured length
where its headers only estimate one (ASF, a Matroska Info Duration) or state
none, and for the last piece also where they declare one nothing has checked
(an MP3's Xing count), so a last cut past the audio a short file holds is a
400 too. Samples rather than seconds for the same
reason a span is: a cut declares which samples are this piece, so it is
content identity, and 245.32 s at 44100 floors to one sample short of the
boundary a CUE sheet's CD-frame arithmetic names exactly.

**`skip` lists pieces the split does not write**, as 0-based indices into
those N+1 pieces, strictly ascending. The outputs are the remaining pieces
in order, and a list naming every piece is a 400. It is how a sheet's data
track reaches the job (below); a client cutting by hand may name pieces of
its own.

**`cue` names a CUE sheet instead**, exclusive with `cuts` and `skip`. It
is a source reference like `src`, so the sheet can be uploaded
(`upload:<id>`) or sit in a library root beside its rip, and it resolves
through the same resolver. The sheet's track boundaries become this
split's cut points at creation: a first track starting at frame 0 is
dropped (a cut there would ask for an empty piece), so the usual sheet of
N audio tracks yields N-1 cuts and N pieces; a first track starting past
frame 0 is kept, and the audio before it (a pregap, or hidden track one
audio) becomes the first piece, so N tracks yield N cuts and N+1 pieces. A
data track (`TRACK 01 MODE1/2352`, which a mixed-mode disc's sheet lists
ahead of its audio and an Enhanced CD's after it) is a piece too, since
the boundaries partition the whole file, and it resolves into `skip`
rather than into a piece of noise named after a song: the audio before it
ends at its `INDEX 00`, the audio after it begins at its own `INDEX 01`
(the mode change puts data-mode sectors inside that pregap), and a data
track occupying none of the file (EAC lists it at frame 0 beside the audio
it ripped; an Enhanced CD's sits in a second session past the rip) is no
piece at all and adds no cut. Whether it lies past the file is decided
against the same length the cuts are held to, which no demuxer delivers
audio past. A cooked data track (`MODE1/2048`) occupying the file ahead of
audio is a 400, since only 2352-byte sectors keep the sheet's frames on
samples past it. The daemon
reads the sheet strictly: a line it cannot read is a 400 naming the line,
since a skipped line would be a silently wrong cut. A sheet that names no
FILE indexes `src`.

The daemon parses the sheet rather than making each client do it, and that
is the point of the field. A CD frame is 1/75 s, which no nanosecond clock
can represent, so the obvious conversion lands a sample short at every
boundary; every CD-family rate divides by 75 exactly (44100/75 = 588), so
frames convert to samples directly and exactly. Pushing that to each
client is pushing each client to rediscover the same off-by-one. Sheets
are decoded best-effort (BOM stripped, UTF-8 when valid, CP1252
otherwise), and a sheet indexing several files is refused, since its tracks
are already separate and there is nothing to cut, unless only one of them
holds audio: a data track given a FILE of its own beside the rip is how EAC
and XLD write a mixed-mode disc, and the audio file is the one cut.

The sheet does not reach the job. It is resolved into `cuts` and `skip`,
and its tracks into `pieces` and `trackTotal` (below), which is what the
job carries, so `GET /jobs/{id}` shows the boundaries the 201 accepted and
an edit to the sheet afterward cannot change what runs. Sending `cue` and
sending the samples it means cut the identical pieces.

The pair is exact, and that is the property worth having: **a split to a
lossless format at the source rate rejoins bit for bit through a merge**,
less any piece it skipped.
No resampler and no limiter means nothing to prime, so each piece's sample
0 is the source's sample `from` exactly. Ask for a rate change and each
piece carries the same ~1.5 ms head transient a seek already does.

**A split's pieces carry the source's tags**, as `waxflow split`'s do: the
source's tags over its container's, without its ReplayGain, its chapters or
its synced lyrics (each describes the whole rip, not a piece), and its front
cover, with each piece's own `TRACKNUMBER`, `TRACKTOTAL` and `TITLE` on top.
The tags are embedded by the muxer where it takes them and written by the
tagging post-pass otherwise; a piece the post-pass could not tag is a job
warning naming it. `titles`, a string per piece of the N+1 `cuts` open
(skipped ones included) or none, titles the pieces, which are numbered from
1 and total N+1; a blank title keeps the source's `TITLE`. With `cue` the
sheet names them instead, and `titles` is a 400: a piece is its track's
number and title, the lead-in is track 0 with the source's title, and the
total is the disc's track count (every track up to the last audio one, a
mixed-mode disc's leading data track included), and never less than any
audio track's number. The job echoes the result as `pieces` (`[{"number",
"title"}]`, index-aligned with the pieces) and `trackTotal`, which a body
may not send. A stored split with no `pieces` numbers each piece by its
place from 1.

A piece's own `TRACKNUMBER`, `TRACKTOTAL` and `TITLE` are the caller's, so
they are never dropped: a title too large to embed with them in the block
the pieces' muxer writes (48 KiB; the MP4 family's has no cap, and a form
whose muxer writes no tags, WAV, AIFF, ADTS or Matroska, refuses none) is a
400 at creation, `titles[1]: a 60000-byte title is too large to embed in a
piece's tags`, or `cue: track 2: ...` for a sheet's (a skipped data track's
title is not checked).

Every tag set a job hands a muxer is fitted to that muxer's own block: the
source's tags, then the job's own (a split piece's number, total and title,
or the ReplayGain a `loudness: "analyze"` job embeds), which are never
dropped. The source's tags go whole when the set fits; otherwise they are
walked in order, each kept if it still fits. A source tag left out is a
warning, `tag COMMENT is too large for the output and was not embedded`
(once per key, however many of its values were left out), only where it is
lost: the output's muxer is the final tag writer (WavPack, APE, the MP4
family, FLAC in Ogg), or the daemon has no tag library to run the tagging
post-pass with. Elsewhere the post-pass writes the full set and nothing is
warned. Under the same condition the source tags the muxer has no form for
(a name its tag block forbids or has no place for, or one that would read
back as another key; every tag, for a muxer that writes none) are one
warning: `tag X has no form in the output and was not embedded`, or `tags
X, Y have no form in the output and were not embedded`.

Two kinds of source tag never reach an output as the source held them. The
stamps of the source's own encoding (`ENCODER` and mp3gain's `MP3GAIN_*`
records) are left behind with no warning: the output is a fresh encode, and
they would be false on it. `ENCODEDBY`, `ENCODING_HISTORY` and
`ACOUSTID_FINGERPRINT` are carried.
Text no tag writer stores as given, a value holding a NUL byte or invalid
UTF-8, is written cut at the NUL with the invalid bytes replaced by U+FFFD,
under a warning that names the field: `tag ARTIST held a NUL byte or
invalid UTF-8 and is written repaired`.

Neither takes `gain` or `loudness`. Both answer "how loud should this one
track be", against that track's own measurement or its own ReplayGain
tags; a merge has N tracks in and one file out and a split one in and N
out, so either would have to apply one source's number to things it does
not describe. Normalize with a transcode job after the cut, where the
numbers name what they measure. A merge carries no source tags and a split
no chapters; an mp4-family merge stamps chapter markers, one per member
(below).

An mp4-family merge (`alac`, `aac`) writes the **flat** MP4 form by
default, `container: "progressive"`, which is what the job document will
say. That is the shape most players expect from an `.m4a`/`.m4b`, and the
only one that can carry a chapter text track; the fragmented CMAF form is
the row default only because `/stream` needs a container that streams, and
a job writes to a seekable file where the flat form's back-patch applies.
An explicit `container` wins, which also means a merge cannot ask for the
fragmented form: omitting the field is how you get the flat one.

That chapter text track is one chapter per member, at the member's start
on the concatenated timeline (the same boundaries `POST /hls/timeline`
reports). Title them with the optional `titles`, a string per member
index-aligned to `srcs` (a title per member, or none, else a 400). A
member's chapter title is its `titles` entry when non-empty, else the
member's own `TITLE` tag when a metadata mapper is wired, else a generated
`Chapter N`. An empty `titles[i]` does not force a blank title: it falls
through to the tag or the generated name, since the precedence cannot spell
"deliberately blank". A title past the text track's per-entry byte cap is
truncated on a rune boundary. Chapters are stamped only on the
flat/progressive form (the one that carries the track), so a merge to any
other format writes none and reads no per-member titles.

A fifth type, `timeline`, appears in `GET /jobs` but cannot be created
here: `POST /hls/timeline` creates one on its own when a cold queue needs
enough measuring to be worth it (see the HLS section). Its product is the
`timeline` field, `{"tl", "members", "durationSeconds"}`, rather than an
output file, since a timeline lives in the timeline store under the digest
that is its identity. The restart contract still holds, by
content-addressing rather than by the usual rule: re-running the mint from
zero writes the same digest.

Every job's sources are pinned by identity at creation, so a source
replaced before the job ran fails with `source-changed` rather than
quietly producing different audio. A merge pins each member, and the error
names the index that moved (`member 2 (lib/ch3.flac): the source changed
since the job was created`): naming one of forty candidates is the
difference between re-uploading a file and re-uploading a library. A member
whose file fails to close costs the merge nothing, since every sample it
declared was read first: the job finishes and carries a warning that names
the member (`member 2 (lib/ch3.flac): source: closing the file: ...`).

### Silence detection

`silence: true` on an analyze job maps the source's silent spans from
the same decode the loudness measurement runs on, so it costs no extra
I/O. Two optional parameters shape it:

| field | default | range |
|---|---|---|
| `silenceThresholdDb` | -50 | -90 up to (not including) 0 |
| `silenceMinSeconds` | 0.5 | above 0, at most 60 |

Either without `silence: true` is a 400 rather than a silently ignored
field. These are raw numbers rather than named levels, unlike `gain` and
`dynamics`, and deliberately: a closed vocabulary belongs where a value
enters a cache key or a validated signal path, where it must mean the
same thing forever. These do neither. They shape a report, nothing is
keyed by them, and **the right threshold is a property of the content**,
which the caller knows and the daemon does not, because what counts as
silence is wherever the source's own noise floor sits: a studio podcast or
any clean digital capture near -80 dBFS, an audiobook's room tone near
-55, an analog or vinyl transfer near -40.

Getting it wrong does not fail cleanly. A threshold below the source's
noise floor makes the signal cross it repeatedly, which fragments one
long silence into many short ones that each fall under
`silenceMinSeconds` and are dropped, reporting a plainly quiet source as
having **no silence at all**. `droppedSeconds` is how that shows up: read
it against the source's duration. A healthy source leaves it a fraction
of a percent; a sizeable share of the stream means the threshold is
wrong for this source rather than that the source is loud.

Read `dropped` (the count) only alongside it, never alone. Ordinary audio
dips under any threshold at every zero crossing, so even a clean source
with well-formed silences drops hundreds of one-sample runs per second
and the count is large either way.

The job carries only the summary:

    "silence": {"version": "silence-1", "thresholdDb": -50, "minSeconds": 0.5,
                "spans": 12, "dropped": 431, "droppedSeconds": 0.009, "totalSeconds": 84.2}

The spans themselves are the job's **output file**, served by `GET
/jobs/{id}/result`, because a 40-hour audiobook pausing every 30 s is
~4800 spans and the job document is broadcast whole on every progress
event. It is `silence.json` (`client.SilenceMap`):

    {"schemaVersion": 1, "version": "silence-1", "thresholdDb": -50, "minSeconds": 0.5,
     "rate": 44100, "samples": 220500, "durationSeconds": 5,
     "spans": [{"fromSample": 44100, "toSample": 88200, "fromSeconds": 1, "toSeconds": 2}],
     "dropped": 431, "droppedSeconds": 0.009, "totalSeconds": 3}

Spans are half-open (`toSample` exclusive) and carry both spellings.
The samples are the exact ones, and are what a cut-point list wants;
the seconds are the convenience. `version` is the detector revision: a
caller caching the map needs it to know when the map went stale, and
`/caps` advertises the current one as `dsp.silenceDetector`, so a cached
map whose `version` differs can be invalidated without re-running a job.
Detection matches ffmpeg's `silencedetect` exactly (a frame is silent
when every channel is strictly inside the threshold band), which is what
lets the differential test assert span counts rather than approximate
them.

The response (and `GET /jobs/{id}`) is the job document:

    {"schemaVersion": 2, "id": "01J...", "type": "transcode", "state": "queued",
     "request": {...}, "created": "...",
     "progress": {"phase": "transcode", "done": 123, "total": 456, "percent": 26.9},
     "outputs": [{"file": "out.opus", "mediaType": "audio/ogg", "container": "opus", "bytes": 1, "samples": 1, "rate": 48000}],
     "analysis": {"integratedLufs": -17.2, "loudnessRange": 4.1, "truePeakDb": -0.9, ...},
     "error": {"code": "...", "message": "..."}}

`outputs` is a list because a split has one entry per piece it writes, in
cut order; every other type has at most one. Its index is what `GET
/jobs/{id}/result/{n}` takes.

An output and `analysis` each carry two counts of what the source lost, at
that entry's own `rate` and absent when zero. `lostSamples` is the samples
that are silence standing in for audio damage took: a FLAC (native or in
Ogg) that lost frames, or a WavPack that lost blocks, keeps its length and
reads silence where they were, so `samples` does not shrink and this is the
only number that says how much of the result is the file's own. A copy of a codec whose
packets state their own positions (WavPack) counts the gap its packets
carry, and writes no silence. `truncatedSamples` is what the source's
header declares past the end of what it holds, as /probe reports it, and
here it covers an MP3 and a fragmented MP4 too, since the job's read reaches
the end where theirs is found. A transcode that resamples states both at the
output's rate. A split's pieces count their own windows: a hole is counted
in the piece it falls in, and a truncation only by a piece that runs to the
end of the source. A job that found either says so once per output in
`warnings`, under the `input damage:` prefix, which is the line for a
person; the fields are the ones to compute with.

States: `queued`, `running`, then one of `done`, `failed`, `canceled`.
`analysis` peak and loudness fields are `null` for digital silence
(negative infinity does not survive JSON). Jobs queue beyond the
`jobSlots` worker count, and running jobs pause between chunks while
the live pool is saturated: interactive streams always win.

`GET /jobs` lists all jobs (`{"schemaVersion": 1, "jobs": [...]}`).
`DELETE /jobs/{id}` cancels the job if running and removes it (204).

`GET /jobs/{id}/events` is a server-sent event stream (`client.JobEvents`):
one `event: job` per state or progress update, each `data:` line a full
job document, ending after the terminal event (comment heartbeats every
15 s keep proxies from timing it out).

`GET /jobs/{id}/result/{n}` serves the job's nth output file
(`client.JobResult`; real `Content-Length`, full ranges, strong
per-output `ETag`, `Content-Disposition: attachment`): a transcode's or
a merge's audio, one piece of a split, or an analyze job's
`silence.json`. An index the job does not have is a 404. A queued or
running job answers 400, a failed one replays its error envelope.

`GET /jobs/{id}/result`, no index, answers **only where it cannot be
wrong**: the single output of a job that has one, and a 400 naming the
indexed form for a job with several. Handing back piece 1 of 12 to a
caller who never learned the pieces existed would be a plausible-looking
wrong answer, and refusing is what the daemon does with every other
ambiguity it meets. A job whose product is not a file answers with the
product as JSON instead: an analyze job's `analysis`, a timeline job's
`{"tl", "members", "durationSeconds"}`.

Both accept signed URLs, because a browser `EventSource` and a plain
download link cannot set headers. `/jobs/<id>/result/<n>` is signable, so
a split's pieces can be handed out as N links.

## GET /art, GET /lyrics

`?src=<ref>` (plus optional `id` identity pin; both signable). `/art`
serves the source's embedded cover art verbatim, preferring the front
cover, with its own MIME type and a strong identity-derived `ETag`: a
remote player streaming through WaxFlow has no other channel for
artwork. `/lyrics` serves embedded lyrics as `text/plain` (unsynced
text, or an LRC rendering of synced lyrics when that is all the source
has). Sources without the datum answer 404.

## Cache operations

`GET /cache/stats` returns
`{"schemaVersion":1,"entries":n,"bytes":n,"hits":n,"misses":n}`.
`POST /cache/gc` runs eviction now and returns
`{"schemaVersion":1,"removed":n,"freedBytes":n,"timelinesRemoved":n}`.
It also sweeps stored timelines past their expiry, which is why the last
field is there: timelines are not cache entries and free no cache bytes,
so they are counted apart, but they are too small and too rarely minted
to be worth a janitor of their own.

## POST /roots/reload

Re-reads the daemon's configuration and reconciles its live library roots
to match, so a root added at runtime streams without a restart
(`client.ReloadRoots`). Empty body; returns

    {"schemaVersion":1,"added":["B"],"removed":[],"changed":[],"roots":["A","B"],
     "unmounted":[],"remounted":[]}

`added`, `removed`, and `changed` report what moved (`changed` is a root
whose name stayed but whose path was re-pointed); `roots` is the full set
after the reload, in configuration order, and `unmounted` the roots among
them whose folder did not open. A reload also retries every unmounted root,
and `remounted` names the unchanged ones that opened this time. Every list
is always an array. A root the reload keeps mounted is not checked: a folder
that went away since is caught by the next request on it or within 10 s by
the sweep. Every open a reload makes runs in a check it waits on for 5 s at
most, so a folder that stops answering leaves its root in `unmounted` (still
opening) rather than holding the reload; a re-pointed root is briefly still
opening, and a request on it meanwhile waits for that open.

The reconcile scope is exactly the fields the resolver owns, the library
`roots` and `sourceMaxBytes`, so a reload loads byte-for-byte what a
restart would. Everything else (`addr`, cache, slots, TLS, ...) belongs to
subsystems built once at startup and still needs a restart. A new root is
opened, a dropped one closed, and a re-pointed one swapped; in-flight
streams already resolved from a removed or re-pointed root run to
completion, later requests for a removed root `404`. A path that does not
open is no failure: the rest of the reload lands, the root is listed in
`unmounted` and answers `503 root-unavailable` until its folder opens, and
a re-pointed root whose new path fails stops serving the old one. A bad
config edit (missing or unreadable file, invalid or duplicate root name, a
root with no path, or any other key whose value the configuration refuses,
though the reload applies only the roots) is refused synchronously as
`400 invalid-request` with
nothing changed, so the caller learns at once instead of after a `200` that
did nothing; a wired endpoint never answers `404`, so that status
unambiguously means the endpoint is not served here. To avoid a reload
racing a half-written file, the writer updates the config **atomically**
(write a temp file, then rename).

The endpoint exists only when a reload could actually do something: the
daemon has a config file and `WAXFLOW_ROOTS` is not pinning roots (that
env variable replaces file roots wholesale and is read once at startup, so
a reload could never reflect a file edit). Otherwise the route `404`s and
`delivery.rootsReload` is `false`, so a client detects support at
capability-probe time. An env-only or no-config deployment keeps serving
runtime-added roots by direct download instead. `client.ReloadRoots`
should be gated on `delivery.rootsReload` rather than on the status it
gets back: an unwired daemon's `404` and a proxy that lost the route are
not distinguishable from the client side.

## GET /roots

Every configured library root, in configuration order (`client.Roots`):

    {"schemaVersion":1,"roots":[
      {"name":"A","path":"/music","mounted":true,"since":"2026-10-30T09:00:00Z"},
      {"name":"B","path":"/mnt/usb","mounted":false,
       "error":"open /mnt/usb: no such file or directory","since":"2026-10-30T09:00:00Z"}]}

`error` is why an unmounted root is not mounted (the open's error, "the
folder is empty", "still opening the folder", or "the folder is not
answering" once a check has run 5 s), and `since` is when the root entered
its current state. A root whose folder is missing or empty at start,
or goes away later, does not stop the daemon: requests on it answer `503
root-unavailable`, and it is mounted again by the first request after its
folder opens with something in it, or within 10 s by the daemon's own
sweep. Paths are shown
because the endpoint is key-gated, like the configuration they come from;
the `503` a playback URL gets names the root alone. `path` is in the text
form a reference takes (see Source references), as the configuration
spells it, since a folder's path need not be UTF-8 either, and `error`
quotes it the same way; `client.Roots` hands back the path's own bytes.
The route exists when
`delivery.rootsStatus` is `true`.

## GET /metrics

Prometheus text: `waxflow_build_info`, `waxflow_sessions_active`,
`waxflow_sessions_total{kind}` (live, sync, hls),
`waxflow_sessions_abandoned_total{kind}` (live, hls: stopped because nobody
was left to read them),
`waxflow_direct_play_total`, `waxflow_remux_total`, `waxflow_cut_total`,
`waxflow_hls_segments_total`,
`waxflow_cache_{hits,misses}_total`, `waxflow_cache_{bytes,entries}`,
`waxflow_admission_rejects_total`, `waxflow_admission_in_use{pool}`,
`waxflow_roots_unmounted` (when `delivery.rootsStatus` is `true`),
`waxflow_session_degradations_total`, `waxflow_ttfb_seconds` histogram.
